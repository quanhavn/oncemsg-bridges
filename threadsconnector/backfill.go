// SPDX-License-Identifier: AGPL-3.0-or-later

package threadsconnector

import (
	"context"
	"slices"
	"time"

	"github.com/rs/zerolog"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/networkid"

	"oncemsg/bridges/threadsmeow"
)

const (
	backfillPageSize = 20
	// minBackfillPages is how far back any fetch may walk to find its anchor;
	// a fetch for more messages may walk as far as its count needs, up to
	// maxBackfillPages (catching up after a long time offline asks for 2000).
	minBackfillPages = 15
	maxBackfillPages = 100
)

// backfillPageLimit is how many pages a fetch for count messages may walk.
func backfillPageLimit(count int) int {
	return min(max(minBackfillPages, count/backfillPageSize+2), maxBackfillPages)
}

func (tc *ThreadsClient) FetchMessages(ctx context.Context, params bridgev2.FetchMessagesParams) (*bridgev2.FetchMessagesResponse, error) {
	cli, err := tc.getClient()
	if err != nil {
		return nil, err
	}
	threadID := string(params.Portal.ID)
	count := params.Count
	if count <= 0 {
		count = backfillPageSize
	}
	log := zerolog.Ctx(ctx).With().
		Str("action", "fetch messages").
		Bool("forward", params.Forward).
		Int("count", count).
		Logger()
	ctx = log.WithContext(ctx)

	var thread *threadsmeow.Thread
	var page *threadsmeow.MessageConnection
	if params.Cursor != "" {
		page, err = cli.GetOlderMessages(ctx, threadID, string(params.Cursor), min(count, backfillPageSize*2))
		if err != nil {
			return nil, tc.wrapError(ctx, err)
		}
	} else {
		thread, _ = params.BundledData.(*threadsmeow.Thread)
		if thread == nil || thread.Messages == nil {
			thread, err = cli.GetThread(ctx, threadID)
			if err != nil {
				return nil, tc.wrapError(ctx, err)
			}
		}
		tc.cacheThreadMembers(thread)
		page = thread.Messages
	}

	anchor := params.AnchorMessage
	msgTime := func(msg *threadsmeow.Message) time.Time {
		return msg.Data().TimestampMS.Time()
	}
	isAnchor := func(msg *threadsmeow.Message) bool {
		return anchor != nil && makeMessageID(msg.MessageID()) == anchor.ID
	}
	// Pages are newest first. Forward fetches stop at the newest bridged
	// message; backward fetches without a cursor skip to the oldest one.
	stopAtAnchor := params.Forward && anchor != nil
	skipNewer := !params.Forward && params.Cursor == "" && anchor != nil

	var collected []*threadsmeow.Message
	var cursor string
	hasMore := false
	pageLimit := backfillPageLimit(count)
pages:
	for pageNum := 0; page != nil; pageNum++ {
		for _, edge := range page.Edges {
			if edge == nil || edge.Node == nil || edge.Node.Data() == nil {
				continue
			}
			msg := edge.Node
			if stopAtAnchor && (isAnchor(msg) || !msgTime(msg).After(anchor.Timestamp)) {
				hasMore = false
				break pages
			}
			if skipNewer && (isAnchor(msg) || !msgTime(msg).Before(anchor.Timestamp)) {
				continue
			}
			collected = append(collected, msg)
			// Stop mid-page only when the edge has its own cursor to resume from.
			if len(collected) >= count && edge.Cursor != "" {
				cursor = edge.Cursor
				hasMore = true
				break pages
			}
		}
		info := page.PageInfo
		if !info.HasNextPage || info.EndCursor == nil || *info.EndCursor == "" {
			hasMore = false
			break
		}
		cursor = *info.EndCursor
		hasMore = true
		if len(collected) >= count || pageNum+1 >= pageLimit {
			break
		}
		page, err = cli.GetOlderMessages(ctx, threadID, cursor, backfillPageSize)
		if err != nil {
			if len(collected) == 0 {
				return nil, tc.wrapError(ctx, err)
			}
			log.Warn().Err(err).Msg("Failed to fetch older messages, returning what was fetched")
			break
		}
	}

	slices.Reverse(collected)
	resp := &bridgev2.FetchMessagesResponse{
		Messages: make([]*bridgev2.BackfillMessage, 0, len(collected)),
		Cursor:   networkid.PaginationCursor(cursor),
		HasMore:  hasMore,
		Forward:  params.Forward,
	}
	for _, msg := range collected {
		resp.Messages = append(resp.Messages, tc.wrapBackfillMessage(ctx, params.Portal, msg))
	}
	if params.Forward && thread != nil && thread.Info != nil {
		if !thread.Info.IsUnread {
			resp.MarkRead = true
		} else {
			resp.ReadUpTo = tc.ownReadWatermark(thread.Info)
		}
	}
	return resp, nil
}

func (tc *ThreadsClient) ownReadWatermark(info *threadsmeow.ThreadInfo) time.Time {
	for _, rr := range info.ReadReceipts {
		if makeUserLoginID(rr.ParticipantFBID.String()) == tc.UserLogin.ID {
			return rr.WatermarkTimestampMS.Time()
		}
	}
	return time.Time{}
}

func (tc *ThreadsClient) wrapBackfillMessage(ctx context.Context, portal *bridgev2.Portal, msg *threadsmeow.Message) *bridgev2.BackfillMessage {
	data := msg.Data()
	tc.cacheUser(data.Sender)
	senderID := data.SenderFBID.String()
	if senderID == "" && data.Sender != nil {
		senderID = data.Sender.ID.String()
	}
	sender := tc.makeEventSender(senderID)
	intent, ok := portal.GetIntentFor(ctx, sender, tc.UserLogin, bridgev2.RemoteEventBackfill)
	var converted *bridgev2.ConvertedMessage
	if !ok {
		converted = &bridgev2.ConvertedMessage{Parts: []*bridgev2.ConvertedMessagePart{noticePart("Unsupported message")}}
	} else {
		converted = tc.convertToMatrix(ctx, portal, intent, msg, isAdminMessage(msg))
	}
	reactions := make([]*bridgev2.BackfillReaction, 0, len(data.Reactions))
	for _, r := range data.Reactions {
		if r == nil || r.SenderFBID == "" || r.Reaction == "" {
			continue
		}
		reactions = append(reactions, &bridgev2.BackfillReaction{
			Timestamp: r.ReactionTimestampMS.Time(),
			Sender:    tc.makeEventSender(r.SenderFBID.String()),
			Emoji:     r.Reaction,
		})
	}
	return &bridgev2.BackfillMessage{
		ConvertedMessage: converted,
		Sender:           sender,
		ID:               makeMessageID(msg.MessageID()),
		TxnID:            networkid.TransactionID(data.OfflineThreadingID.String()),
		Timestamp:        data.TimestampMS.Time(),
		Reactions:        reactions,
	}
}
