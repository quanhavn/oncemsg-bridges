// SPDX-License-Identifier: AGPL-3.0-or-later

package chatworkconnector

import (
	"context"
	"errors"
	"slices"
	"sync"
	"time"

	"github.com/rs/zerolog"
	"maunium.net/go/mautrix/bridgev2/database"
	"maunium.net/go/mautrix/bridgev2/status"

	"oncemsg/bridges/chatworkapi"
)

// Chatwork has no push API for personal accounts. The connector polls
// GET /rooms and fetches the latest messages of rooms whose
// last_update_time or unread count changed. Edits show up as a changed
// update_time or body, and deletions as messages that disappear from the
// latest 100 (the API has no deletion event).

const (
	// activeWindow is how long after activity (a sent or received message)
	// the poller uses the active interval.
	activeWindow = 2 * time.Minute
	// recheckWindow and recheckEvery: rooms that had messages recently are
	// refetched now and then even when the room list doesn't change, to
	// catch edits and deletions that may not touch last_update_time.
	recheckWindow = 10 * time.Minute
	recheckEvery  = 90 * time.Second
	// missingThreshold is how many fetches in a row a message has to be
	// missing from before it's treated as deleted.
	missingThreshold = 2
	maxRetryDelay    = 5 * time.Minute
)

type knownMessage struct {
	sender     int64
	sendTime   int64
	updateTime int64
	hash       string
}

type roomState struct {
	room *chatworkapi.Room

	lastActive time.Time
	lastFetch  time.Time

	// initialized is set once the room's messages were fetched this
	// session; until then, changes go through a resync with backfill.
	initialized bool
	known       map[string]knownMessage
	missing     map[string]int
}

type pollState struct {
	lock         sync.Mutex
	lastActivity time.Time
	rooms        map[int64]*roomState
}

func newPollState() *pollState {
	return &pollState{rooms: make(map[int64]*roomState)}
}

func (ps *pollState) touch() {
	ps.lock.Lock()
	ps.lastActivity = time.Now()
	ps.lock.Unlock()
}

func (ps *pollState) active(now time.Time) bool {
	ps.lock.Lock()
	defer ps.lock.Unlock()
	return now.Sub(ps.lastActivity) < activeWindow
}

// getRoom returns the latest room list entry of a room.
func (ps *pollState) getRoom(roomID int64) *chatworkapi.Room {
	ps.lock.Lock()
	defer ps.lock.Unlock()
	if st := ps.rooms[roomID]; st != nil {
		return st.room
	}
	return nil
}

// setUnread records an unread count the bridge caused (by marking a room
// read or unread), so the next poll doesn't echo it back.
func (ps *pollState) setUnread(roomID int64, unread int) {
	ps.lock.Lock()
	defer ps.lock.Unlock()
	if st := ps.rooms[roomID]; st != nil && st.room != nil {
		room := *st.room
		room.UnreadNum = unread
		st.room = &room
	}
}

// forget drops a message the bridge deleted, so it isn't reported as
// deleted again.
func (ps *pollState) forget(roomID int64, messageID string) {
	ps.lock.Lock()
	defer ps.lock.Unlock()
	if st := ps.rooms[roomID]; st != nil {
		delete(st.known, messageID)
		delete(st.missing, messageID)
	}
}

// seedKnown marks a room's messages as seen, if the poller hasn't fetched
// the room yet. Backfill calls it, so the next change of the room is
// handled as live messages.
func (ps *pollState) seedKnown(roomID int64, messages []*chatworkapi.Message) {
	ps.lock.Lock()
	defer ps.lock.Unlock()
	st := ps.rooms[roomID]
	if st == nil {
		st = &roomState{}
		ps.rooms[roomID] = st
	}
	if st.initialized {
		return
	}
	st.setKnown(messages)
}

func (st *roomState) setKnown(messages []*chatworkapi.Message) {
	st.initialized = true
	st.known = make(map[string]knownMessage, len(messages))
	st.missing = make(map[string]int)
	for _, msg := range messages {
		st.known[msg.MessageID.String()] = makeKnown(msg)
	}
}

func makeKnown(msg *chatworkapi.Message) knownMessage {
	return knownMessage{
		sender:     msg.Account.AccountID,
		sendTime:   msg.SendTime,
		updateTime: msg.UpdateTime,
		hash:       hashBody(msg.Body),
	}
}

// messageChange is one message event a fetch found.
type messageChange struct {
	kind    changeKind
	message *chatworkapi.Message
	// For removals of messages that are gone from the API.
	messageID string
	sender    int64
}

type changeKind int

const (
	changeNew changeKind = iota
	changeUpdated
	changeRemoved
)

// diff compares a fetch with what the room had, records the fetch and
// returns what changed. limited is set when the free plan hides older
// messages, which makes missing messages unreliable.
func (st *roomState) diff(messages []*chatworkapi.Message, limited bool) []messageChange {
	var changes []messageChange
	seen := make(map[string]struct{}, len(messages))
	for _, msg := range messages {
		mid := msg.MessageID.String()
		if mid == "" {
			continue
		}
		seen[mid] = struct{}{}
		delete(st.missing, mid)
		next := makeKnown(msg)
		prev, ok := st.known[mid]
		st.known[mid] = next
		switch {
		case !ok:
			if !isDeletedBody(msg.Body) {
				changes = append(changes, messageChange{kind: changeNew, message: msg})
			}
		case isDeletedBody(msg.Body):
			if prev.hash != next.hash {
				changes = append(changes, messageChange{kind: changeRemoved, message: msg, messageID: mid, sender: prev.sender})
			}
		case prev.updateTime != next.updateTime || prev.hash != next.hash:
			changes = append(changes, messageChange{kind: changeUpdated, message: msg})
		}
	}
	if limited || len(messages) == 0 {
		return changes
	}
	// The API returns the latest 100 messages. A full page may have pushed
	// out the oldest ones, so only messages newer than the page's oldest
	// can be missing because they were deleted.
	full := len(messages) >= chatworkapi.MaxMessagesPerFetch
	oldest := messages[0].SendTime
	for _, msg := range messages {
		oldest = min(oldest, msg.SendTime)
	}
	for mid, known := range st.known {
		if _, ok := seen[mid]; ok {
			continue
		}
		if full && known.sendTime <= oldest {
			delete(st.known, mid)
			delete(st.missing, mid)
			continue
		}
		st.missing[mid]++
		if st.missing[mid] >= missingThreshold {
			changes = append(changes, messageChange{kind: changeRemoved, messageID: mid, sender: known.sender})
			delete(st.known, mid)
			delete(st.missing, mid)
		}
	}
	return changes
}

// isDeletedBody reports whether a body is what Chatwork leaves in place of
// a deleted message.
func isDeletedBody(body string) bool {
	return body == "[deleted]" || body == "[deleted_by_admin]"
}

// roomCheck is why a room should be fetched.
type roomCheck struct {
	fetch      bool
	isNew      bool
	read       bool // unread went to zero without new messages
	markUnread bool // unread went up without new messages
	prev       *chatworkapi.Room
}

// checkRoom records a room list entry and says what to do with it.
func (ps *pollState) checkRoom(room *chatworkapi.Room, now time.Time) roomCheck {
	ps.lock.Lock()
	defer ps.lock.Unlock()
	st := ps.rooms[room.RoomID]
	if st == nil || st.room == nil {
		if st == nil {
			st = &roomState{}
			ps.rooms[room.RoomID] = st
		}
		st.room = room
		return roomCheck{fetch: true, isNew: true}
	}
	prev := st.room
	st.room = room
	check := roomCheck{prev: prev}
	switch {
	case room.LastUpdateTime != prev.LastUpdateTime:
		check.fetch = true
	case room.UnreadNum == 0 && prev.UnreadNum > 0:
		check.read = true
	case room.UnreadNum > prev.UnreadNum:
		check.markUnread = prev.UnreadNum == 0
	}
	if !check.fetch && st.initialized && now.Sub(st.lastActive) < recheckWindow && now.Sub(st.lastFetch) >= recheckEvery {
		check.fetch = true
	}
	return check
}

// seedRooms records the room list from the initial sync.
func (ps *pollState) seedRooms(rooms []*chatworkapi.Room) {
	ps.lock.Lock()
	defer ps.lock.Unlock()
	for _, room := range rooms {
		st := ps.rooms[room.RoomID]
		if st == nil {
			st = &roomState{}
			ps.rooms[room.RoomID] = st
		}
		st.room = room
	}
}

// applyFetch records a fetch of a room. It returns the changes, or ok=false
// if the room hasn't been fetched before this session.
func (ps *pollState) applyFetch(roomID int64, list *chatworkapi.MessageList, now time.Time, seedBefore int64) (changes []messageChange, ok bool) {
	ps.lock.Lock()
	defer ps.lock.Unlock()
	st := ps.rooms[roomID]
	if st == nil {
		st = &roomState{}
		ps.rooms[roomID] = st
	}
	st.lastFetch = now
	if !st.initialized {
		if seedBefore < 0 {
			st.setKnown(list.Messages)
			return nil, false
		}
		// Without backfill, messages up to the previous room update are
		// treated as already bridged and the rest as new.
		st.setKnown(slices.DeleteFunc(slices.Clone(list.Messages), func(msg *chatworkapi.Message) bool {
			return msg.SendTime > seedBefore
		}))
	}
	changes = st.diff(list.Messages, list.Limited)
	for _, change := range changes {
		if change.kind == changeNew {
			st.lastActive = now
			break
		}
	}
	return changes, true
}

func (ab *apiBackend) run(ctx context.Context) {
	cc := ab.cc
	log := zerolog.Ctx(ctx)
	delay := 5 * time.Second
	for {
		err := ab.initialSync(ctx)
		if err == nil {
			break
		} else if ctx.Err() != nil || ab.handleFatalError(ctx, err) {
			return
		}
		log.Err(err).Dur("retry_in", delay).Msg("Failed to sync with Chatwork")
		cc.UserLogin.BridgeState.Send(status.BridgeState{
			StateEvent: status.StateTransientDisconnect,
			Error:      ChatworkConnectError,
			Info:       map[string]any{"go_error": err.Error()},
		})
		if !sleepCtx(ctx, delay) {
			return
		}
		delay = min(delay*2, maxRetryDelay)
	}
	cc.UserLogin.BridgeState.Send(status.BridgeState{StateEvent: status.StateConnected})
	ab.pollLoop(ctx)
}

func (ab *apiBackend) initialSync(ctx context.Context) error {
	cc := ab.cc
	log := zerolog.Ctx(ctx)
	bg := chatworkapi.Background(ctx)
	me, err := ab.api.Me(bg)
	if err != nil {
		return err
	}
	cc.updateProfile(ctx, me)
	if contacts, err := ab.api.Contacts(bg); err != nil {
		if ab.handleFatalError(ctx, err) {
			return err
		}
		log.Warn().Err(err).Msg("Failed to fetch Chatwork contacts")
	} else {
		for _, contact := range contacts {
			cc.users.put(contact.AccountID, cachedUser{
				Name:         contact.Name,
				ChatworkID:   contact.ChatworkID,
				Organization: contact.OrganizationName,
				AvatarURL:    contact.AvatarImageURL,
			})
		}
	}
	rooms, err := ab.api.Rooms(bg)
	if err != nil {
		return err
	}
	ab.poll.seedRooms(rooms)
	queued := cc.resyncRooms(ctx, rooms, func(room *chatworkapi.Room) {
		ab.queueRoomResync(room, nil)
	})
	log.Info().Int("room_count", len(rooms)).Int("queued", queued).Msg("Synced Chatwork rooms")
	return nil
}

func (ab *apiBackend) pollLoop(ctx context.Context) {
	cc := ab.cc
	log := zerolog.Ctx(ctx)
	cost := 1
	failing := false
	delay := 5 * time.Second
	lastPoll := time.Now()
	for {
		if !ab.waitPoll(ctx, lastPoll, cost) {
			return
		}
		lastPoll = time.Now()
		var err error
		cost, err = ab.pollOnce(ctx)
		if err != nil {
			if ctx.Err() != nil || ab.handleFatalError(ctx, err) {
				return
			}
			log.Warn().Err(err).Dur("retry_in", delay).Msg("Failed to poll Chatwork")
			if !failing {
				failing = true
				cc.UserLogin.BridgeState.Send(status.BridgeState{
					StateEvent: status.StateTransientDisconnect,
					Error:      ChatworkPollError,
					Info:       map[string]any{"go_error": err.Error()},
				})
			}
			if !sleepCtx(ctx, delay) {
				return
			}
			delay = min(delay*2, maxRetryDelay)
			continue
		}
		if failing {
			failing = false
			delay = 5 * time.Second
			cc.UserLogin.BridgeState.Send(status.BridgeState{StateEvent: status.StateConnected})
		}
	}
}

// waitPoll waits until the next poll. Activity shortens the wait.
func (ab *apiBackend) waitPoll(ctx context.Context, lastPoll time.Time, cost int) bool {
	for {
		wait := ab.pollInterval(time.Now(), cost) - time.Since(lastPoll)
		if wait <= 0 {
			return ctx.Err() == nil
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return false
		case <-timer.C:
			return true
		case <-ab.activityCh:
			timer.Stop()
		}
	}
}

// pollInterval is the time between polls: the active or idle interval,
// stretched so that polls costing cost requests leave the reserve for
// sending until the rate limit resets.
func (ab *apiBackend) pollInterval(now time.Time, cost int) time.Duration {
	cc := ab.cc
	interval := cc.Main.Config.idleInterval()
	if ab.poll.active(now) {
		interval = cc.Main.Config.activeInterval()
	}
	if ab.api == nil {
		return interval
	}
	return stretchInterval(interval, ab.api.RateLimit(), ab.api.Reserve, cost, now)
}

func stretchInterval(interval time.Duration, rl chatworkapi.RateLimit, reserve, cost int, now time.Time) time.Duration {
	if !rl.Known() {
		return interval
	}
	untilReset := rl.Reset.Sub(now)
	if untilReset <= 0 {
		return interval
	}
	budget := rl.Remaining - reserve
	if budget <= 0 {
		// Background requests wait for the reset anyway.
		return max(interval, untilReset)
	}
	need := untilReset * time.Duration(max(cost, 1)) / time.Duration(budget)
	return max(interval, need)
}

// pollOnce checks the room list and fetches the rooms that changed. It
// returns how many requests it made.
func (ab *apiBackend) pollOnce(ctx context.Context) (int, error) {
	cc := ab.cc
	log := zerolog.Ctx(ctx)
	bg := chatworkapi.Background(ctx)
	rooms, err := ab.api.Rooms(bg)
	if err != nil {
		return 1, err
	}
	requests := 1
	now := time.Now()
	for _, room := range rooms {
		check := ab.poll.checkRoom(room, now)
		if check.read {
			cc.queueReadState(room, false)
		} else if check.markUnread {
			cc.queueReadState(room, true)
		}
		if !check.fetch {
			continue
		}
		requests++
		if err = ab.syncRoom(ctx, room, check); err != nil {
			if ctx.Err() != nil || errors.Is(err, chatworkapi.ErrUnauthorized) {
				return requests, err
			}
			log.Warn().Err(err).Int64("room_id", room.RoomID).Msg("Failed to fetch Chatwork messages")
			ab.poll.retryRoom(room.RoomID, check.prev)
		}
	}
	return requests, nil
}

// retryRoom restores the previous room list entry after a failed fetch, so
// the next poll tries again.
func (ps *pollState) retryRoom(roomID int64, prev *chatworkapi.Room) {
	ps.lock.Lock()
	defer ps.lock.Unlock()
	if st := ps.rooms[roomID]; st != nil {
		st.room = prev
	}
}

func (ab *apiBackend) syncRoom(ctx context.Context, room *chatworkapi.Room, check roomCheck) error {
	cc := ab.cc
	list, err := ab.api.Messages(chatworkapi.Background(ctx), room.RoomID, true)
	if err != nil {
		return err
	}
	seedBefore := int64(-1)
	if !cc.Main.Bridge.Config.Backfill.Enabled {
		seedBefore = 0
		if check.prev != nil {
			seedBefore = check.prev.LastUpdateTime
		}
	}
	changes, ok := ab.poll.applyFetch(room.RoomID, list, time.Now(), seedBefore)
	if !ok {
		// First fetch of this room in this session: let backfill catch up
		// from the last bridged message, then pick up edits made since.
		ab.queueRoomResync(room, list)
		for _, msg := range list.Messages {
			if msg.UpdateTime > 0 && !isDeletedBody(msg.Body) {
				cc.queueMessage(room.RoomID, msg, true)
			}
		}
		return nil
	}
	for _, change := range changes {
		switch change.kind {
		case changeNew:
			cc.queueMessage(room.RoomID, change.message, false)
		case changeUpdated:
			cc.queueMessage(room.RoomID, change.message, true)
		case changeRemoved:
			cc.queueRemove(room.RoomID, change.messageID, change.sender)
		}
	}
	if len(changes) > 0 {
		ab.noteActivity()
	}
	return nil
}

// roomBundle is the backfill data of a resync: the room and, if the poller
// fetched them, its latest messages.
type roomBundle struct {
	room *chatworkapi.Room
	list *chatworkapi.MessageList
}

func (ab *apiBackend) queueRoomResync(room *chatworkapi.Room, list *chatworkapi.MessageList) {
	roomID := room.RoomID
	lastUpdate := room.LastUpdateTime
	needs := func(ctx context.Context, latest *database.Message) (bool, error) {
		return latest == nil || lastUpdate > latest.Timestamp.Unix(), nil
	}
	if list != nil {
		needs = func(ctx context.Context, latest *database.Message) (bool, error) {
			return needsBackfill(roomID, list.Messages, latest), nil
		}
	}
	ab.cc.queueChatResync(room, &roomBundle{room: room, list: list}, needs)
}

// needsBackfill reports whether fetched messages have anything newer than
// the last bridged message.
func needsBackfill(roomID int64, messages []*chatworkapi.Message, latest *database.Message) bool {
	var newest *chatworkapi.Message
	for _, msg := range messages {
		if !isDeletedBody(msg.Body) {
			newest = msg
		}
	}
	switch {
	case newest == nil:
		return false
	case latest == nil:
		return true
	case makeMessageID(roomID, newest.MessageID.String()) == latest.ID:
		return false
	default:
		return newest.SendTime >= latest.Timestamp.Unix()
	}
}
