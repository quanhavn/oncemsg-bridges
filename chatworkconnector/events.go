// SPDX-License-Identifier: AGPL-3.0-or-later

package chatworkconnector

import (
	"cmp"
	"context"
	"slices"
	"strconv"
	"time"

	"github.com/rs/zerolog"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/database"
	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/bridgev2/simplevent"

	"oncemsg/bridges/chatworkapi"
)

// Remote events both backends queue.

// queueChatResync queues a resync of a room: its info, and backfill with
// the backend's bundle if needs says the room is behind.
func (cc *ChatworkClient) queueChatResync(room *chatworkapi.Room, bundle any, needs func(context.Context, *database.Message) (bool, error)) {
	roomID := room.RoomID
	cc.UserLogin.QueueRemoteEvent(&simplevent.ChatResync{
		EventMeta: simplevent.EventMeta{
			Type: bridgev2.RemoteEventChatResync,
			LogContext: func(c zerolog.Context) zerolog.Context {
				return c.Int64("room_id", roomID)
			},
			PortalKey:    cc.makePortalKey(roomID),
			CreatePortal: true,
		},
		GetChatInfoFunc:        cc.chatInfoFunc(room),
		LatestMessageTS:        time.Unix(room.LastUpdateTime, 0),
		BundledBackfillData:    bundle,
		CheckNeedsBackfillFunc: needs,
	})
}

// resyncRooms queues resyncs of rooms, the most recently active first: up
// to sync_rooms of them, and any unread or already bridged room besides.
func (cc *ChatworkClient) resyncRooms(ctx context.Context, rooms []*chatworkapi.Room, queue func(*chatworkapi.Room)) int {
	slices.SortStableFunc(rooms, func(a, b *chatworkapi.Room) int {
		return cmp.Compare(b.LastUpdateTime, a.LastUpdateTime)
	})
	limit := cc.Main.Config.SyncRooms
	queued := 0
	for i, room := range rooms {
		if limit > 0 && i >= limit && room.UnreadNum == 0 {
			// Rooms that are already bridged still catch up on what
			// happened while the bridge was off.
			portal, err := cc.Main.Bridge.GetExistingPortalByKey(ctx, cc.makePortalKey(room.RoomID))
			if err != nil {
				zerolog.Ctx(ctx).Warn().Err(err).Int64("room_id", room.RoomID).Msg("Failed to check for existing portal")
				continue
			} else if portal == nil || portal.MXID == "" {
				continue
			}
		}
		queue(room)
		queued++
	}
	return queued
}

// queueChatInfoRefresh updates an existing room's info with its members.
func (cc *ChatworkClient) queueChatInfoRefresh(roomID int64) {
	cc.UserLogin.QueueRemoteEvent(&simplevent.ChatResync{
		EventMeta: simplevent.EventMeta{
			Type: bridgev2.RemoteEventChatResync,
			LogContext: func(c zerolog.Context) zerolog.Context {
				return c.Int64("room_id", roomID)
			},
			PortalKey: cc.makePortalKey(roomID),
		},
		GetChatInfoFunc: func(ctx context.Context, portal *bridgev2.Portal) (*bridgev2.ChatInfo, error) {
			return cc.fetchChatInfo(ctx, roomID)
		},
	})
}

// queueChatDelete removes a room the account left or that was deleted.
func (cc *ChatworkClient) queueChatDelete(roomID int64) {
	cc.UserLogin.QueueRemoteEvent(&simplevent.ChatDelete{
		EventMeta: simplevent.EventMeta{
			Type: bridgev2.RemoteEventChatDelete,
			LogContext: func(c zerolog.Context) zerolog.Context {
				return c.Int64("room_id", roomID)
			},
			PortalKey: cc.makePortalKey(roomID),
			Sender:    cc.selfEventSender(),
			Timestamp: time.Now(),
		},
		OnlyForMe: true,
	})
}

// queueMessage queues a message upsert. With existingOnly, messages that
// were never bridged are skipped: it's used for edits.
func (cc *ChatworkClient) queueMessage(roomID int64, msg *chatworkapi.Message, existingOnly bool) {
	cc.cacheAccount(&msg.Account)
	mid := msg.MessageID.String()
	ts := time.Unix(msg.SendTime, 0)
	if existingOnly && msg.UpdateTime > 0 {
		ts = time.Unix(msg.UpdateTime, 0)
	}
	evt := &simplevent.Message[*chatworkapi.Message]{
		EventMeta: simplevent.EventMeta{
			Type: bridgev2.RemoteEventMessageUpsert,
			LogContext: func(c zerolog.Context) zerolog.Context {
				return c.Int64("room_id", roomID).Str("message_id", mid).Bool("existing_only", existingOnly)
			},
			PortalKey:    cc.makePortalKey(roomID),
			Sender:       cc.makeEventSender(msg.Account.AccountID),
			CreatePortal: !existingOnly,
			Timestamp:    ts,
			StreamOrder:  streamOrder(mid),
		},
		Data:               msg,
		ID:                 makeMessageID(roomID, mid),
		ConvertMessageFunc: cc.convertMessage,
		HandleExistingFunc: cc.handleExisting,
	}
	if existingOnly {
		evt.ConvertMessageFunc = func(context.Context, *bridgev2.Portal, bridgev2.MatrixAPI, *chatworkapi.Message) (*bridgev2.ConvertedMessage, error) {
			return nil, bridgev2.ErrIgnoringRemoteEvent
		}
	}
	cc.UserLogin.QueueRemoteEvent(evt)
}

// streamOrder orders messages by their ID, which grows over time.
func streamOrder(messageID string) int64 {
	n, err := strconv.ParseInt(messageID, 10, 64)
	if err != nil {
		return 0
	}
	return n
}

func (cc *ChatworkClient) queueRemove(roomID int64, messageID string, sender int64) {
	cc.UserLogin.QueueRemoteEvent(&simplevent.MessageRemove{
		EventMeta: simplevent.EventMeta{
			Type: bridgev2.RemoteEventMessageRemove,
			LogContext: func(c zerolog.Context) zerolog.Context {
				return c.Int64("room_id", roomID).Str("message_id", messageID)
			},
			PortalKey: cc.makePortalKey(roomID),
			Sender:    cc.makeEventSender(sender),
			Timestamp: time.Now(),
		},
		TargetMessage: makeMessageID(roomID, messageID),
	})
}

// queueReadState bridges reading a room (or marking it unread) in another
// Chatwork client.
func (cc *ChatworkClient) queueReadState(room *chatworkapi.Room, unread bool) {
	meta := simplevent.EventMeta{
		PortalKey: cc.makePortalKey(room.RoomID),
		Sender:    cc.selfEventSender(),
		Timestamp: time.Now(),
	}
	if unread {
		meta.Type = bridgev2.RemoteEventMarkUnread
		cc.UserLogin.QueueRemoteEvent(&simplevent.MarkUnread{EventMeta: meta, Unread: true})
		return
	}
	meta.Type = bridgev2.RemoteEventReadReceipt
	cc.UserLogin.QueueRemoteEvent(&simplevent.Receipt{EventMeta: meta, ReadUpTo: time.Now()})
}

// replyTarget is the message ID of a reply tag, or nothing if it points at
// another room.
func replyTarget(roomID, targetRoom int64, targetMessage string) *networkid.MessageOptionalPartID {
	if targetRoom != roomID || targetMessage == "" {
		return nil
	}
	return &networkid.MessageOptionalPartID{MessageID: makeMessageID(roomID, targetMessage)}
}
