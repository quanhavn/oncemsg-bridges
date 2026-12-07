// SPDX-License-Identifier: AGPL-3.0-or-later

package chatworkconnector

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"time"

	"github.com/rs/zerolog"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/database"
	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/bridgev2/simplevent"

	"oncemsg/bridges/chatworkapi"
	"oncemsg/bridges/chatworkweb"
)

// Syncing a web login works like the web client: init_load gives the rooms
// and a cursor, and get_update says what changed since the cursor, room by
// room. New messages then come from get_room_info, edits and reactions from
// get_message; deletes only need the message ID.

// initialSync loads the rooms and contacts, and queues resyncs of the rooms
// to catch up on.
func (wb *webBackend) initialSync(ctx context.Context) error {
	cc := wb.cc
	wb.lock.Lock()
	init := wb.initCache
	wb.initCache = nil
	wb.lock.Unlock()
	if init == nil {
		if wb.web.MyID() == "" {
			if _, err := wb.web.Bootstrap(ctx); err != nil {
				return err
			}
		}
		var err error
		if init, err = wb.web.InitLoad(ctx); err != nil {
			return err
		}
	}
	if init.LastID == "" {
		return fmt.Errorf("%w: init_load has no update cursor", chatworkweb.ErrPageChanged)
	}
	cc.updateProfile(ctx, webAccountMe(ctx, wb.web, init, cc.accountID()))
	for key, acc := range init.Contacts {
		wb.cacheAccount(key, acc)
	}
	rooms := make(map[int64]chatworkweb.RoomData, len(init.Rooms))
	list := make([]*chatworkapi.Room, 0, len(init.Rooms))
	for key, rd := range init.Rooms {
		rid, err := strconv.ParseInt(key, 10, 64)
		if err != nil || rid <= 0 {
			continue
		}
		rooms[rid] = rd
		list = append(list, wb.apiRoom(rid, rd.Room()))
	}
	wb.lock.Lock()
	wb.rooms = rooms
	wb.lastID = init.LastID.String()
	wb.pusher = init.Pusher
	wb.lock.Unlock()
	queued := cc.resyncRooms(ctx, list, wb.queueRoomResync)
	zerolog.Ctx(ctx).Info().Int("room_count", len(list)).Int("queued", queued).Msg("Synced Chatwork rooms")
	return nil
}

// queueRoomResync queues a resync that backfills if the room changed after
// the last bridged message.
func (wb *webBackend) queueRoomResync(room *chatworkapi.Room) {
	lastUpdate := room.LastUpdateTime
	wb.cc.queueChatResync(room, nil, func(ctx context.Context, latest *database.Message) (bool, error) {
		return latest == nil || lastUpdate > latest.Timestamp.Unix(), nil
	})
}

// syncUpdates asks what changed since the cursor and bridges it.
func (wb *webBackend) syncUpdates(ctx context.Context) error {
	wb.lock.Lock()
	lastID := wb.lastID
	wb.lock.Unlock()
	if lastID == "" {
		return wb.initialSync(ctx)
	}
	update, err := wb.web.GetUpdate(ctx, lastID)
	if err != nil {
		var gerr *chatworkweb.GatewayError
		if errors.As(err, &gerr) {
			// The cursor is too old or otherwise refused: start over.
			zerolog.Ctx(ctx).Warn().Err(err).Msg("Chatwork refused the update cursor, syncing again")
			return wb.initialSync(ctx)
		}
		return err
	}
	// The cursor only moves on once the changes are bridged, so a failure
	// gets them again.
	if err = wb.applyUpdate(ctx, update); err != nil {
		return err
	}
	if update.LastID != "" {
		wb.lock.Lock()
		wb.lastID = update.LastID.String()
		wb.lock.Unlock()
	}
	return nil
}

// roomChanges is what an update needs fetched.
type roomChanges struct {
	req chatworkweb.RoomInfoRequest
	// fresh rooms have no bridged messages to fetch after: they're
	// resynced with backfill instead.
	fresh map[int64]bool
	// refresh rooms had their members or description change.
	refresh map[int64]bool
	links   []chatworkweb.MessageLink
	edited  map[chatworkweb.MessageLink]bool
	reacted map[chatworkweb.MessageLink]bool
}

func (rc *roomChanges) addLink(link chatworkweb.MessageLink, set map[chatworkweb.MessageLink]bool) {
	if !rc.edited[link] && !rc.reacted[link] {
		rc.links = append(rc.links, link)
	}
	set[link] = true
}

func (wb *webBackend) applyUpdate(ctx context.Context, update *chatworkweb.Update) error {
	info := update.Info
	if changed := slices.Concat(info.Account.Changed, info.Contact.Added); len(changed) > 0 {
		wb.refreshAccounts(ctx, changed)
	}
	if len(info.Rooms) == 0 {
		return nil
	}
	rc := &roomChanges{
		req:     chatworkweb.RoomInfoRequest{Info: make(map[string]chatworkweb.RoomCursor)},
		fresh:   make(map[int64]bool),
		refresh: make(map[int64]bool),
		edited:  make(map[chatworkweb.MessageLink]bool),
		reacted: make(map[chatworkweb.MessageLink]bool),
	}
	keys := make([]string, 0, len(info.Rooms))
	for key := range info.Rooms {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	for _, key := range keys {
		rid, err := strconv.ParseInt(key, 10, 64)
		if err != nil || rid <= 0 {
			continue
		}
		wb.planRoom(ctx, rc, key, rid, info.Rooms[key])
	}
	if req := rc.req; len(req.Info)+len(req.Personal)+len(req.Members)+len(req.Description) > 0 {
		rooms, err := wb.web.GetRoomInfo(ctx, req)
		if err != nil {
			return fmt.Errorf("failed to get room changes: %w", err)
		}
		for key, rd := range rooms {
			if rid, err := strconv.ParseInt(key, 10, 64); err == nil && rid > 0 {
				wb.applyRoom(ctx, rid, rd, rc.fresh[rid], rc.refresh[rid])
			}
		}
	}
	if len(rc.links) > 0 {
		messages, err := wb.web.GetMessages(ctx, rc.links)
		if err != nil {
			return fmt.Errorf("failed to get changed messages: %w", err)
		}
		wb.applyMessageChanges(ctx, rc, messages)
	}
	return nil
}

// planRoom adds what a room's change flags need to the request.
func (wb *webBackend) planRoom(ctx context.Context, rc *roomChanges, key string, rid int64, ru chatworkweb.RoomUpdate) {
	if ru.Removed {
		wb.forgetRoom(rid)
		wb.cc.queueChatDelete(rid)
		return
	}
	cached := wb.cachedRoom(rid)
	known := cached != nil
	if bool(ru.Info) || bool(ru.Added) || !known {
		cursor := chatworkweb.RoomCursor{
			LastMessageID: wb.lastMessageID(ctx, rid),
			LastUpdate:    int64(ru.LastUpdate),
		}
		if known {
			cursor.MessageNum = int(cached.MessageNum)
			cursor.Unread = cached.Unread()
			if cursor.LastUpdate == 0 {
				cursor.LastUpdate = int64(cached.LastUpdate)
			}
		}
		if cursor.LastMessageID == "" {
			rc.fresh[rid] = true
		}
		rc.req.Info[key] = cursor
	}
	if bool(ru.Personal) || bool(ru.Added) || !known {
		rc.req.Personal = append(rc.req.Personal, key)
	}
	if bool(ru.Members) || bool(ru.Added) || !known {
		rc.req.Members = append(rc.req.Members, key)
		rc.refresh[rid] = true
	}
	if ru.Description || ru.Added {
		rc.req.Description = append(rc.req.Description, key)
		rc.refresh[rid] = true
	}
	for _, mid := range ru.Edited {
		rc.addLink(chatworkweb.MessageLink{RoomID: rid, MessageID: mid}, rc.edited)
	}
	for _, mid := range ru.Reacted {
		rc.addLink(chatworkweb.MessageLink{RoomID: rid, MessageID: mid}, rc.reacted)
	}
	for _, mid := range ru.Deleted {
		wb.queueDelete(ctx, rid, mid)
	}
}

// applyRoom bridges what get_room_info returned for a room: new messages,
// and reads in other clients.
func (wb *webBackend) applyRoom(ctx context.Context, rid int64, rd chatworkweb.RoomData, fresh, refresh bool) {
	prev := wb.cachedRoom(rid)
	merged := wb.mergeRoom(rid, rd).Room()
	room := wb.apiRoom(rid, merged)
	if fresh || prev == nil {
		wb.queueRoomResync(room)
		return
	}
	if refresh {
		wb.cc.queueChatInfoRefresh(rid)
	}
	messages := sortedMessages(rd.Room().Messages)
	wb.ensureAccounts(ctx, messageSenders(messages))
	wb.noteLastMessage(rid, messages)
	for _, msg := range messages {
		if msg.Deleted() {
			continue
		}
		wb.cc.queueMessage(rid, wb.apiMessage(msg), false)
		if len(msg.Reactions) > 0 {
			wb.queueReactionSync(rid, msg)
		}
	}
	if len(messages) == 0 {
		before, after := prev.Unread(), merged.Unread()
		switch {
		case before > 0 && after == 0:
			wb.cc.queueReadState(room, false)
		case after > before:
			wb.cc.queueReadState(room, true)
		}
	}
}

// applyMessageChanges bridges edits and reactions.
func (wb *webBackend) applyMessageChanges(ctx context.Context, rc *roomChanges, messages chatworkweb.Map[chatworkweb.Map[*chatworkweb.Message]]) {
	var all []*chatworkweb.Message
	for _, link := range rc.links {
		if msg := messages[strconv.FormatInt(link.RoomID, 10)][link.MessageID]; msg != nil {
			all = append(all, msg)
		}
	}
	wb.ensureAccounts(ctx, messageSenders(all))
	for _, link := range rc.links {
		msg := messages[strconv.FormatInt(link.RoomID, 10)][link.MessageID]
		if msg == nil {
			continue
		}
		if rc.edited[link] {
			wb.cc.queueMessage(link.RoomID, wb.apiMessage(msg), true)
		}
		if rc.reacted[link] && !msg.Deleted() {
			wb.queueReactionSync(link.RoomID, msg)
		}
	}
}

// queueDelete bridges a deleted message, if it was bridged.
func (wb *webBackend) queueDelete(ctx context.Context, rid int64, mid string) {
	msg, err := wb.cc.Main.Bridge.DB.Message.GetFirstPartByID(ctx, wb.cc.UserLogin.ID, makeMessageID(rid, mid))
	if err != nil {
		zerolog.Ctx(ctx).Warn().Err(err).Int64("room_id", rid).Str("message_id", mid).Msg("Failed to look up deleted message")
		return
	} else if msg == nil {
		return
	}
	sender, _ := parseUserID(msg.SenderID)
	wb.cc.queueRemove(rid, mid, sender)
}

// queueReactionSync sets a message's reactions to what Chatwork has.
func (wb *webBackend) queueReactionSync(roomID int64, msg *chatworkweb.Message) {
	data := &bridgev2.ReactionSyncData{
		Users:       make(map[networkid.UserID]*bridgev2.ReactionSyncUser),
		HasAllUsers: true,
	}
	for _, reaction := range wb.backfillReactions(msg) {
		user := data.Users[reaction.Sender.Sender]
		if user == nil {
			user = &bridgev2.ReactionSyncUser{HasAllReactions: true, MaxCount: 1}
			data.Users[reaction.Sender.Sender] = user
		}
		user.Reactions = append(user.Reactions, reaction)
	}
	mid := msg.ID.String()
	wb.cc.UserLogin.QueueRemoteEvent(&simplevent.ReactionSync{
		EventMeta: simplevent.EventMeta{
			Type: bridgev2.RemoteEventReactionSync,
			LogContext: func(c zerolog.Context) zerolog.Context {
				return c.Int64("room_id", roomID).Str("message_id", mid)
			},
			PortalKey: wb.cc.makePortalKey(roomID),
			Timestamp: time.Now(),
		},
		TargetMessage: makeMessageID(roomID, mid),
		Reactions:     data,
	})
}

// refreshAccounts fetches profiles that changed and updates their ghosts.
func (wb *webBackend) refreshAccounts(ctx context.Context, keys []string) {
	cc := wb.cc
	accounts, err := wb.web.GetAccountInfo(ctx, keys)
	if err != nil {
		zerolog.Ctx(ctx).Warn().Err(err).Msg("Failed to get changed Chatwork profiles")
		return
	}
	for key, acc := range accounts {
		aid := wb.cacheAccount(key, acc)
		if aid == 0 {
			continue
		}
		if aid == cc.accountID() {
			me := &chatworkapi.Me{
				AccountID:        aid,
				Name:             acc.Name(),
				ChatworkID:       acc.ChatworkID.String(),
				OrganizationName: acc.OrgName(),
				AvatarImageURL:   acc.AvatarURL(wb.web.CDNPath()),
				RoomID:           acc.MyChatRoomID.Int64(),
			}
			cc.updateProfile(ctx, me)
			continue
		}
		ghost, err := cc.Main.Bridge.GetExistingGhostByID(ctx, makeUserID(aid))
		if err != nil || ghost == nil {
			continue
		}
		if user, ok := cc.users.get(aid); ok {
			ghost.UpdateInfo(ctx, cc.wrapUserInfo(user))
		}
	}
}

// pusherConfig is the Pusher channel from init_load.
func (wb *webBackend) pusherConfig(ctx context.Context) (chatworkweb.PusherConfig, error) {
	wb.lock.Lock()
	params := wb.pusher
	wb.lock.Unlock()
	if params.Key == "" {
		init, err := wb.web.InitLoad(ctx)
		if err != nil {
			return chatworkweb.PusherConfig{}, err
		}
		params = init.Pusher
		wb.lock.Lock()
		wb.pusher = params
		wb.lock.Unlock()
	}
	if params.Key == "" || params.ChannelName == "" {
		return chatworkweb.PusherConfig{}, fmt.Errorf("%w: init_load has no Pusher channel", chatworkweb.ErrPageChanged)
	}
	event := params.EventName
	if event == "" {
		event = "_update"
	}
	return chatworkweb.PusherConfig{
		Key:     params.Key,
		Cluster: params.Cluster,
		Channel: params.ChannelName,
		Event:   event,
	}, nil
}

func (wb *webBackend) pusherAuth(ctx context.Context, socketID, channel string) (string, error) {
	return wb.web.PusherAuth(ctx, socketID, channel)
}
