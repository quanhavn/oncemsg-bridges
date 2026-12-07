// SPDX-License-Identifier: AGPL-3.0-or-later

package chatworkconnector

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/rs/zerolog"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/event"

	"oncemsg/bridges/chatworkapi"
	"oncemsg/bridges/chatworkweb"
)

// webBackend is a login from chatwork.com. It speaks the web client's own
// protocol: gateway commands with the session cookies, and a Pusher channel
// that says when to ask what changed (webloop.go, websync.go). The protocol
// isn't public and may change when Chatwork updates its web client.
type webBackend struct {
	cc     *ChatworkClient
	web    *chatworkweb.Client
	pokeCh chan struct{}

	lock sync.Mutex
	// initCache is the init_load of the login, so the first sync after
	// it doesn't load it again.
	initCache *chatworkweb.InitLoad
	// lastID is the get_update cursor.
	lastID string
	pusher chatworkweb.PusherParams
	// rooms are the room fields as last merged, without messages.
	rooms map[int64]chatworkweb.RoomData
	// lastMessage is the newest message seen in each room, which
	// get_room_info returns messages after.
	lastMessage map[int64]string

	saveLock sync.Mutex
}

var _ reactingBackend = (*webBackend)(nil)

// webMaxUploadSize caps uploads: the bridge holds the whole file in memory.
// Chatwork itself takes up to 5 GB.
const webMaxUploadSize = 200 * 1000 * 1000

var (
	errStorageFull     = bridgev2.WrapErrorInStatus(errors.New("Chatwork's file storage for this account is full")).WithErrorAsMessage().WithIsCertain(true).WithSendNotice(true).WithErrorReason(event.MessageStatusUnsupported)
	errReactionRefused = bridgev2.WrapErrorInStatus(errors.New("Chatwork refused the reaction")).WithErrorAsMessage().WithIsCertain(true).WithSendNotice(false)
)

// Logins from the website have everything the API has, plus reactions
// (one per person, from Chatwork's own set) and larger files.
var webCaps = &event.RoomFeatures{
	ID: "vn.oncemsg.chatwork.capabilities.web.2026_12_03",
	File: event.FileFeatureMap{
		event.MsgImage: fileFeature(webMaxUploadSize),
		event.MsgVideo: fileFeature(webMaxUploadSize),
		event.MsgAudio: fileFeature(webMaxUploadSize),
		event.MsgFile:  fileFeature(webMaxUploadSize),
	},
	Formatting:          formattingFeatures,
	Reply:               event.CapLevelFullySupported,
	Edit:                event.CapLevelFullySupported,
	Delete:              event.CapLevelFullySupported,
	Reaction:            event.CapLevelFullySupported,
	ReactionCount:       1,
	AllowedReactions:    allowedReactions,
	ReadReceipts:        true,
	TypingNotifications: false,
}

func newWebBackend(cc *ChatworkClient, web *chatworkweb.Client) *webBackend {
	wb := &webBackend{
		cc:          cc,
		web:         web,
		pokeCh:      make(chan struct{}, 1),
		rooms:       make(map[int64]chatworkweb.RoomData),
		lastMessage: make(map[int64]string),
	}
	web.OnCookies = wb.saveCookies
	return wb
}

// saveCookies stores cookies Chatwork changed in the login.
func (wb *webBackend) saveCookies(cookies map[string]string) {
	go func() {
		wb.saveLock.Lock()
		defer wb.saveLock.Unlock()
		if maps.Equal(wb.cc.Meta.Cookies, cookies) {
			return
		}
		wb.cc.Meta.Cookies = cookies
		ctx := wb.cc.UserLogin.Log.WithContext(wb.cc.Main.Bridge.BackgroundCtx)
		if err := wb.cc.UserLogin.Save(ctx); err != nil {
			zerolog.Ctx(ctx).Err(err).Msg("Failed to save Chatwork session cookies")
		}
	}()
}

func (wb *webBackend) capabilities() *event.RoomFeatures {
	return webCaps
}

// noteActivity does nothing: Pusher says when something changes.
func (wb *webBackend) noteActivity() {}

func (wb *webBackend) maxUploadSize() int64 {
	return webMaxUploadSize
}

// webMe returns the account of a web session, and the init_load it came
// from.
func webMe(ctx context.Context, web *chatworkweb.Client, accountID int64) (*chatworkapi.Me, *chatworkweb.InitLoad, error) {
	init, err := web.InitLoad(ctx)
	if err != nil {
		return nil, nil, err
	}
	return webAccountMe(ctx, web, init, accountID), init, nil
}

func webAccountMe(ctx context.Context, web *chatworkweb.Client, init *chatworkweb.InitLoad, accountID int64) *chatworkapi.Me {
	key := strconv.FormatInt(accountID, 10)
	acc := init.Contacts[key]
	if acc == nil {
		accounts, err := web.GetAccountInfo(ctx, []string{key})
		if err != nil {
			zerolog.Ctx(ctx).Warn().Err(err).Msg("Failed to get the Chatwork account's profile")
		}
		acc = accounts[key]
	}
	me := &chatworkapi.Me{AccountID: accountID}
	if acc != nil {
		me.Name = acc.Name()
		me.ChatworkID = acc.ChatworkID.String()
		me.OrganizationName = acc.OrgName()
		me.Department = acc.Department.String()
		me.Title = acc.Title.String()
		me.AvatarImageURL = acc.AvatarURL(web.CDNPath())
		me.RoomID = acc.MyChatRoomID.Int64()
	}
	if me.RoomID == 0 {
		for rid, rd := range init.Rooms {
			if rd.Room().Type == chatworkweb.RoomTypeMy {
				me.RoomID, _ = strconv.ParseInt(rid, 10, 64)
				break
			}
		}
	}
	return me
}

// cacheAccount stores a profile from the gateway.
func (wb *webBackend) cacheAccount(key string, acc *chatworkweb.Account) int64 {
	if acc == nil {
		return 0
	}
	aid := acc.AccountID.Int64()
	if aid == 0 {
		aid, _ = strconv.ParseInt(key, 10, 64)
	}
	wb.cc.users.put(aid, cachedUser{
		Name:         acc.Name(),
		ChatworkID:   acc.ChatworkID.String(),
		Organization: acc.OrgName(),
		AvatarURL:    acc.AvatarURL(wb.web.CDNPath()),
	})
	return aid
}

// ensureAccounts fetches the profiles of accounts the cache doesn't have:
// room members and senders who aren't contacts.
func (wb *webBackend) ensureAccounts(ctx context.Context, accountIDs []int64) {
	var missing []string
	for _, aid := range accountIDs {
		if aid <= 0 {
			continue
		}
		if user, ok := wb.cc.users.get(aid); ok && user.Name != "" {
			continue
		}
		key := strconv.FormatInt(aid, 10)
		if !slices.Contains(missing, key) {
			missing = append(missing, key)
		}
	}
	if len(missing) == 0 {
		return
	}
	accounts, err := wb.web.GetAccountInfo(ctx, missing)
	if err != nil {
		zerolog.Ctx(ctx).Warn().Err(err).Int("count", len(missing)).Msg("Failed to get Chatwork profiles")
		return
	}
	for key, acc := range accounts {
		wb.cacheAccount(key, acc)
	}
}

// mergeRoom merges room fields into the cache and returns the result.
func (wb *webBackend) mergeRoom(roomID int64, rd chatworkweb.RoomData) chatworkweb.RoomData {
	wb.lock.Lock()
	defer wb.lock.Unlock()
	merged := maps.Clone(wb.rooms[roomID])
	if merged == nil {
		merged = make(chatworkweb.RoomData, len(rd))
	}
	merged.Merge(rd)
	wb.rooms[roomID] = merged
	return merged
}

// cachedRoom returns the room's fields, or nil if the room isn't known.
func (wb *webBackend) cachedRoom(roomID int64) *chatworkweb.Room {
	wb.lock.Lock()
	rd := wb.rooms[roomID]
	wb.lock.Unlock()
	if rd == nil {
		return nil
	}
	return rd.Room()
}

// setReadNum stores the read counter after the bridge marked a room, so
// the change doesn't come back as a read in another client.
func (wb *webBackend) setReadNum(roomID int64, res *chatworkweb.ReadResult) {
	if res == nil {
		return
	}
	wb.mergeRoom(roomID, chatworkweb.RoomData{
		"r":  []byte(strconv.FormatInt(int64(res.ReadNum), 10)),
		"mn": []byte(strconv.FormatInt(int64(res.MentionNum), 10)),
	})
}

func (wb *webBackend) forgetRoom(roomID int64) {
	wb.lock.Lock()
	defer wb.lock.Unlock()
	delete(wb.rooms, roomID)
	delete(wb.lastMessage, roomID)
}

// noteLastMessage records the newest message seen in a room.
func (wb *webBackend) noteLastMessage(roomID int64, messages []*chatworkweb.Message) {
	var newest string
	for _, msg := range messages {
		if newest == "" || streamOrder(msg.ID.String()) > streamOrder(newest) {
			newest = msg.ID.String()
		}
	}
	if newest == "" {
		return
	}
	wb.lock.Lock()
	defer wb.lock.Unlock()
	if prev := wb.lastMessage[roomID]; prev == "" || streamOrder(newest) > streamOrder(prev) {
		wb.lastMessage[roomID] = newest
	}
}

// lastMessageID is the newest message of a room the bridge knows, from
// this session or the database.
func (wb *webBackend) lastMessageID(ctx context.Context, roomID int64) string {
	wb.lock.Lock()
	last := wb.lastMessage[roomID]
	wb.lock.Unlock()
	if last != "" {
		return last
	}
	msg, err := wb.cc.Main.Bridge.DB.Message.GetLastNonFakePartAtOrBeforeTime(ctx, wb.cc.makePortalKey(roomID), time.Now().Add(time.Minute))
	if err != nil {
		zerolog.Ctx(ctx).Warn().Err(err).Int64("room_id", roomID).Msg("Failed to get the last bridged message")
		return ""
	} else if msg == nil {
		return ""
	}
	if msgRoom, mid, ok := parseMessageID(msg.ID); ok && msgRoom == roomID && isDigits(mid) {
		return mid
	}
	return ""
}

// apiRoom converts a room to the shape the rest of the connector uses.
func (wb *webBackend) apiRoom(roomID int64, r *chatworkweb.Room) *chatworkapi.Room {
	room := &chatworkapi.Room{
		RoomID:         roomID,
		Sticky:         r.Sticky != 0,
		UnreadNum:      r.Unread(),
		MentionNum:     int(r.MentionNum),
		MessageNum:     int(r.MessageNum),
		FileNum:        int(r.FileNum),
		TaskNum:        int(r.TaskNum),
		LastUpdateTime: int64(r.LastUpdate),
		IconPath:       chatworkweb.RoomIconURL(wb.web.CDNPath(), r.Icon),
	}
	switch r.Type {
	case chatworkweb.RoomTypeDirect:
		room.Type = chatworkapi.RoomTypeDirect
	case chatworkweb.RoomTypeMy:
		room.Type = chatworkapi.RoomTypeMy
	default:
		room.Type = chatworkapi.RoomTypeGroup
	}
	if r.Name != nil {
		room.Name = *r.Name
	}
	if r.Description != nil {
		room.Description = *r.Description
	}
	return room
}

// apiMessage converts a message. Deleted messages get the body the
// connector knows them by.
func (wb *webBackend) apiMessage(m *chatworkweb.Message) *chatworkapi.Message {
	aid := m.AccountID.Int64()
	msg := &chatworkapi.Message{
		MessageID:  chatworkapi.FlexString(m.ID),
		Account:    chatworkapi.Account{AccountID: aid},
		Body:       m.Body,
		SendTime:   int64(m.SendTime),
		UpdateTime: int64(m.UpdateTime),
	}
	if m.Deleted() {
		msg.Body = "[deleted]"
	}
	if user, ok := wb.cc.users.get(aid); ok {
		msg.Account.Name = user.Name
		msg.Account.AvatarImageURL = user.AvatarURL
	}
	return msg
}

// sortedMessages returns messages oldest first; pages come in either order.
func sortedMessages(messages []*chatworkweb.Message) []*chatworkweb.Message {
	out := slices.Clone(messages)
	slices.SortStableFunc(out, func(a, b *chatworkweb.Message) int {
		return cmp.Compare(streamOrder(a.ID.String()), streamOrder(b.ID.String()))
	})
	return out
}

func messageSenders(messages []*chatworkweb.Message) []int64 {
	out := make([]int64, 0, len(messages))
	for _, msg := range messages {
		out = append(out, msg.AccountID.Int64())
		for _, reaction := range msg.Reactions {
			for _, acc := range reaction.Accounts {
				out = append(out, acc.ID.Int64())
			}
		}
	}
	return out
}

// backfillReactions converts the reactions of a message.
func (wb *webBackend) backfillReactions(msg *chatworkweb.Message) []*bridgev2.BackfillReaction {
	var out []*bridgev2.BackfillReaction
	for _, reaction := range msg.Reactions {
		emoji := reactionForID(reaction.Type)
		for _, acc := range reaction.Accounts {
			aid := acc.ID.Int64()
			if aid <= 0 {
				continue
			}
			out = append(out, &bridgev2.BackfillReaction{
				Sender:  wb.cc.makeEventSender(aid),
				EmojiID: networkid.EmojiID(emoji.ID),
				Emoji:   emoji.Emoji,
			})
		}
	}
	return out
}

func wrapWebError(err error) error {
	if errors.Is(err, chatworkweb.ErrLoggedOut) {
		return fmt.Errorf("%w: %w", bridgev2.ErrNotLoggedIn, err)
	}
	return err
}

// webSendError turns a refusal of a gateway command into a message status.
func webSendError(err error) error {
	var gerr *chatworkweb.GatewayError
	if errors.As(err, &gerr) {
		return notAllowedInChat(err)
	}
	return wrapWebError(err)
}

func (wb *webBackend) postMessage(ctx context.Context, roomID int64, body string) (string, error) {
	messageID, err := wb.web.SendChat(ctx, roomID, body)
	if err != nil {
		return "", webSendError(err)
	}
	return messageID, nil
}

func (wb *webBackend) editMessage(ctx context.Context, roomID int64, messageID, body string) error {
	if err := wb.web.EditChat(ctx, roomID, messageID, body); err != nil {
		var gerr *chatworkweb.GatewayError
		if errors.As(err, &gerr) {
			return errNotOwnMessage
		}
		return wrapWebError(err)
	}
	return nil
}

func (wb *webBackend) deleteMessage(ctx context.Context, roomID int64, messageID string) error {
	if err := wb.web.DeleteChat(ctx, roomID, messageID); err != nil {
		var gerr *chatworkweb.GatewayError
		if errors.As(err, &gerr) {
			return errNotOwnMessage
		}
		return wrapWebError(err)
	}
	return nil
}

func (wb *webBackend) uploadFile(ctx context.Context, roomID int64, file *outgoingFile) (string, error) {
	fileID, err := wb.web.UploadFile(ctx, roomID, file.Name, file.Data, file.Caption)
	if err != nil {
		if errors.Is(err, chatworkweb.ErrStorageFull) {
			return "", errStorageFull
		}
		return "", webSendError(err)
	}
	// The upload only returns the file; its message comes from the file info.
	info, err := wb.web.GetFile(ctx, fileID)
	if err != nil || info.MessageID == "" {
		zerolog.Ctx(ctx).Warn().Err(err).Int64("file_id", fileID).Msg("Couldn't find the message of an uploaded file")
		return fmt.Sprintf("file:%d", fileID), nil
	}
	return info.MessageID.String(), nil
}

func (wb *webBackend) markRead(ctx context.Context, roomID int64, messageID string) error {
	if messageID == "" {
		if messageID = wb.lastMessageID(ctx, roomID); messageID == "" {
			return nil
		}
	}
	memberID, err := wb.memberID(ctx, roomID)
	if err != nil {
		return err
	}
	res, err := wb.web.Read(ctx, roomID, memberID, messageID, false)
	if err != nil {
		return wrapWebError(err)
	}
	wb.setReadNum(roomID, res)
	return nil
}

func (wb *webBackend) markUnread(ctx context.Context, roomID int64, messageID string) error {
	memberID, err := wb.memberID(ctx, roomID)
	if err != nil {
		return err
	}
	res, err := wb.web.Read(ctx, roomID, memberID, messageID, true)
	if err != nil {
		return wrapWebError(err)
	}
	wb.setReadNum(roomID, res)
	return nil
}

// memberID is the account's membership ID in a room ("mid" in init_load),
// which read needs.
func (wb *webBackend) memberID(ctx context.Context, roomID int64) (string, error) {
	if room := wb.cachedRoom(roomID); room != nil && room.MemberID != "" {
		return room.MemberID.String(), nil
	}
	rid := strconv.FormatInt(roomID, 10)
	rooms, err := wb.web.GetRoomInfo(ctx, chatworkweb.RoomInfoRequest{Personal: []string{rid}})
	if err != nil {
		return "", wrapWebError(fmt.Errorf("failed to get the room: %w", err))
	}
	if data, ok := rooms[rid]; ok {
		wb.mergeRoom(roomID, data)
	}
	if room := wb.cachedRoom(roomID); room != nil && room.MemberID != "" {
		return room.MemberID.String(), nil
	}
	return "", fmt.Errorf("no member ID for room %d", roomID)
}

func (wb *webBackend) setReaction(ctx context.Context, roomID int64, messageID, reaction string, add bool) error {
	var err error
	if add {
		err = wb.web.SetReaction(ctx, roomID, messageID, reaction)
	} else {
		err = wb.web.UnsetReaction(ctx, roomID, messageID)
	}
	var gerr *chatworkweb.GatewayError
	if errors.As(err, &gerr) {
		zerolog.Ctx(ctx).Warn().Err(err).Msg("Chatwork refused a reaction")
		return errReactionRefused
	}
	return wrapWebError(err)
}

// chatInfo returns a room with its members and description.
func (wb *webBackend) chatInfo(ctx context.Context, roomID int64) (*chatworkapi.Room, []*chatworkapi.Member, error) {
	rid := strconv.FormatInt(roomID, 10)
	rooms, err := wb.web.GetRoomInfo(ctx, chatworkweb.RoomInfoRequest{
		Personal:    []string{rid},
		Members:     []string{rid},
		Description: []string{rid},
	})
	if err != nil {
		return nil, nil, wrapWebError(fmt.Errorf("failed to get room: %w", err))
	}
	if rd, ok := rooms[rid]; ok {
		wb.mergeRoom(roomID, rd)
	}
	room := wb.cachedRoom(roomID)
	if room == nil {
		return nil, nil, fmt.Errorf("chatwork didn't return room %d", roomID)
	}
	return wb.apiRoom(roomID, room), wb.members(ctx, room), nil
}

// members returns the members of a room, fetching profiles the cache
// doesn't have.
func (wb *webBackend) members(ctx context.Context, room *chatworkweb.Room) []*chatworkapi.Member {
	ids := make([]int64, 0, len(room.Members))
	for key := range room.Members {
		if aid, err := strconv.ParseInt(key, 10, 64); err == nil {
			ids = append(ids, aid)
		}
	}
	slices.Sort(ids)
	wb.ensureAccounts(ctx, ids)
	members := make([]*chatworkapi.Member, 0, len(ids))
	for _, aid := range ids {
		member := &chatworkapi.Member{AccountID: aid}
		switch room.Members[strconv.FormatInt(aid, 10)] {
		case chatworkweb.RoleAdmin:
			member.Role = "admin"
		case chatworkweb.RoleReadonly:
			member.Role = "readonly"
		default:
			member.Role = "member"
		}
		if user, ok := wb.cc.users.get(aid); ok {
			member.Name = user.Name
			member.ChatworkID = user.ChatworkID
			member.OrganizationName = user.Organization
			member.AvatarImageURL = user.AvatarURL
		}
		members = append(members, member)
	}
	return members
}

func (wb *webBackend) downloadFile(ctx context.Context, roomID, fileID, maxSize int64) (*remoteFile, error) {
	var name string
	if info, err := wb.web.GetFile(ctx, fileID); err != nil {
		zerolog.Ctx(ctx).Warn().Err(err).Int64("file_id", fileID).Msg("Failed to get file info")
	} else {
		name = info.Name.String()
		if size := int64(info.Size); size > maxSize {
			return nil, &chatworkapi.TooLargeError{Size: size, Max: maxSize}
		}
	}
	data, err := wb.web.DownloadFile(ctx, fileID, maxSize)
	if err != nil {
		var tooLarge *chatworkweb.TooLargeError
		if errors.As(err, &tooLarge) {
			return nil, &chatworkapi.TooLargeError{Size: tooLarge.Size, Max: tooLarge.Max}
		}
		return nil, fmt.Errorf("failed to download file: %w", wrapWebError(err))
	}
	return &remoteFile{Name: name, Data: data}, nil
}

func (wb *webBackend) download(ctx context.Context, url string, maxSize int64) ([]byte, error) {
	return wb.web.Download(ctx, url, maxSize)
}

// fetchMessages backfills a room: forward from the latest page, backward
// page by page until the plan's history limit.
func (wb *webBackend) fetchMessages(ctx context.Context, params bridgev2.FetchMessagesParams) (*bridgev2.FetchMessagesResponse, error) {
	roomID, ok := parsePortalID(params.Portal.ID)
	if !ok {
		return nil, fmt.Errorf("invalid portal ID %q", params.Portal.ID)
	}
	if !params.Forward && params.AnchorMessage != nil {
		return wb.fetchOlder(ctx, params, roomID)
	}
	unread := 0
	if room := wb.cachedRoom(roomID); room != nil {
		unread = room.Unread()
	}
	page, err := wb.web.LoadChat(ctx, roomID, unread)
	if err != nil {
		return nil, wrapWebError(fmt.Errorf("failed to fetch messages: %w", err))
	}
	messages := sortedMessages(page.Messages)
	if params.Forward && params.AnchorMessage != nil && len(page.MessageLimit.Unbrowsable) == 0 {
		messages = wb.reachAnchor(ctx, roomID, params, messages)
	}
	wb.noteLastMessage(roomID, messages)
	wb.ensureAccounts(ctx, messageSenders(messages))
	converted := make([]*chatworkapi.Message, len(messages))
	byID := make(map[string]*chatworkweb.Message, len(messages))
	for i, msg := range messages {
		converted[i] = wb.apiMessage(msg)
		byID[msg.ID.String()] = msg
	}
	anchor := params.AnchorMessage
	if !params.Forward {
		anchor = nil
	}
	selected := messagesAfter(roomID, converted, anchor)
	if params.Count > 0 && len(selected) > params.Count {
		selected = selected[len(selected)-params.Count:]
	}
	resp := &bridgev2.FetchMessagesResponse{
		HasMore:                 !params.Forward && len(page.MessageLimit.Unbrowsable) == 0 && len(messages) > 0,
		Forward:                 params.Forward,
		AggressiveDeduplication: params.AnchorMessage != nil,
		Messages:                wb.withReactions(ctx, params.Portal, roomID, selected, byID),
	}
	if params.Forward {
		var room *chatworkapi.Room
		if cached := wb.cachedRoom(roomID); cached != nil {
			room = wb.apiRoom(roomID, cached)
		}
		resp.MarkRead, resp.ReadUpTo = readState(room, converted)
	}
	return resp, nil
}

// maxGapPages caps how many older pages a catch-up loads to get back to the
// last bridged message (the web client stops at 100 when scrolling back).
const maxGapPages = 100

// reachAnchor adds older pages to a room's latest page until it reaches the
// anchor, so a catch-up after a long time away has no gap. It stops early
// once it has the number of messages the backfill asked for, or at the
// plan's history limit.
func (wb *webBackend) reachAnchor(ctx context.Context, roomID int64, params bridgev2.FetchMessagesParams, messages []*chatworkweb.Message) []*chatworkweb.Message {
	_, anchorID, ok := parseMessageID(params.AnchorMessage.ID)
	if !ok || !isDigits(anchorID) {
		return messages
	}
	target := streamOrder(anchorID)
	for range maxGapPages {
		if len(messages) == 0 || (params.Count > 0 && len(messages) >= params.Count) {
			break
		}
		oldest := messages[0].ID.String()
		if streamOrder(oldest) <= target {
			break
		}
		page, err := wb.web.LoadOldChat(ctx, roomID, oldest)
		if err != nil {
			zerolog.Ctx(ctx).Warn().Err(err).Int64("room_id", roomID).Msg("Failed to load older messages to catch up")
			break
		}
		var older []*chatworkweb.Message
		for _, msg := range sortedMessages(page.Messages) {
			if streamOrder(msg.ID.String()) < streamOrder(oldest) {
				older = append(older, msg)
			}
		}
		if len(older) == 0 {
			break
		}
		messages = append(older, messages...)
		if len(page.MessageLimit.Unbrowsable) > 0 {
			break
		}
	}
	return messages
}

// fetchOlder returns the page before the anchor.
func (wb *webBackend) fetchOlder(ctx context.Context, params bridgev2.FetchMessagesParams, roomID int64) (*bridgev2.FetchMessagesResponse, error) {
	_, anchorID, ok := parseMessageID(params.AnchorMessage.ID)
	if !ok || !isDigits(anchorID) {
		return &bridgev2.FetchMessagesResponse{HasMore: false}, nil
	}
	page, err := wb.web.LoadOldChat(ctx, roomID, anchorID)
	if err != nil {
		return nil, wrapWebError(fmt.Errorf("failed to fetch older messages: %w", err))
	}
	anchor := streamOrder(anchorID)
	var messages []*chatworkweb.Message
	for _, msg := range sortedMessages(page.Messages) {
		if anchor == 0 || streamOrder(msg.ID.String()) < anchor {
			messages = append(messages, msg)
		}
	}
	hasMore := len(messages) > 0 && len(page.MessageLimit.Unbrowsable) == 0
	if params.Count > 0 && len(messages) > params.Count {
		messages = messages[len(messages)-params.Count:]
		hasMore = true
	}
	wb.ensureAccounts(ctx, messageSenders(messages))
	byID := make(map[string]*chatworkweb.Message, len(messages))
	converted := make([]*chatworkapi.Message, 0, len(messages))
	for _, msg := range messages {
		byID[msg.ID.String()] = msg
		if !msg.Deleted() {
			converted = append(converted, wb.apiMessage(msg))
		}
	}
	return &bridgev2.FetchMessagesResponse{
		HasMore:  hasMore,
		Forward:  false,
		Messages: wb.withReactions(ctx, params.Portal, roomID, converted, byID),
	}, nil
}

// withReactions converts messages for backfill, with their reactions.
func (wb *webBackend) withReactions(ctx context.Context, portal *bridgev2.Portal, roomID int64, messages []*chatworkapi.Message, byID map[string]*chatworkweb.Message) []*bridgev2.BackfillMessage {
	out := wb.cc.backfillMessages(ctx, portal, roomID, messages)
	for _, bm := range out {
		if _, mid, ok := parseMessageID(bm.ID); ok {
			if msg := byID[mid]; msg != nil {
				bm.Reactions = wb.backfillReactions(msg)
			}
		}
	}
	return out
}
