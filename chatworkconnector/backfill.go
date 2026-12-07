// SPDX-License-Identifier: AGPL-3.0-or-later

package chatworkconnector

import (
	"context"
	"time"

	"github.com/rs/zerolog"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/database"

	"oncemsg/bridges/chatworkapi"
)

func (cc *ChatworkClient) FetchMessages(ctx context.Context, params bridgev2.FetchMessagesParams) (*bridgev2.FetchMessagesResponse, error) {
	be, err := cc.getBackend()
	if err != nil {
		return nil, err
	}
	return be.fetchMessages(ctx, params)
}

// backfillMessages converts messages (oldest first) for backfill.
func (cc *ChatworkClient) backfillMessages(ctx context.Context, portal *bridgev2.Portal, roomID int64, messages []*chatworkapi.Message) []*bridgev2.BackfillMessage {
	for _, msg := range messages {
		cc.cacheAccount(&msg.Account)
	}
	out := make([]*bridgev2.BackfillMessage, 0, len(messages))
	for _, msg := range messages {
		converted, err := cc.convertMessage(ctx, portal, cc.backfillIntent(ctx, portal, msg), msg)
		if err != nil {
			zerolog.Ctx(ctx).Warn().Err(err).Str("message_id", msg.MessageID.String()).Msg("Failed to convert backfill message")
			continue
		}
		out = append(out, &bridgev2.BackfillMessage{
			ConvertedMessage: converted,
			Sender:           cc.makeEventSender(msg.Account.AccountID),
			ID:               makeMessageID(roomID, msg.MessageID.String()),
			Timestamp:        time.Unix(msg.SendTime, 0),
			StreamOrder:      streamOrder(msg.MessageID.String()),
		})
	}
	return out
}

func (cc *ChatworkClient) backfillIntent(ctx context.Context, portal *bridgev2.Portal, msg *chatworkapi.Message) bridgev2.MatrixAPI {
	intent, ok := portal.GetIntentFor(ctx, cc.makeEventSender(msg.Account.AccountID), cc.UserLogin, bridgev2.RemoteEventBackfill)
	if !ok {
		return cc.Main.Bridge.Bot
	}
	return intent
}

// messagesAfter returns the messages after the last bridged one, skipping
// deleted ones.
func messagesAfter(roomID int64, messages []*chatworkapi.Message, anchor *database.Message) []*chatworkapi.Message {
	start := 0
	if anchor != nil {
		anchorTS := anchor.Timestamp.Unix()
		start = len(messages)
		for i, msg := range messages {
			if makeMessageID(roomID, msg.MessageID.String()) == anchor.ID {
				start = i + 1
				break
			}
			if msg.SendTime >= anchorTS && i < start {
				start = i
			}
		}
	}
	out := make([]*chatworkapi.Message, 0, len(messages)-start)
	for _, msg := range messages[start:] {
		if !isDeletedBody(msg.Body) {
			out = append(out, msg)
		}
	}
	return out
}
