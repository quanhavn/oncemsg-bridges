// SPDX-License-Identifier: AGPL-3.0-or-later

package threadsconnector

import (
	"bytes"
	"context"
	"fmt"
	"time"

	"github.com/rs/zerolog"
	"go.mau.fi/util/ptr"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/bridgev2/simplevent"

	"oncemsg/bridges/threadsmeow"
)

func (tc *ThreadsClient) handleDelta(ctx context.Context, d *threadsmeow.Delta) error {
	threadID := d.GetThreadFBID()
	log := zerolog.Ctx(ctx).With().
		Str("delta_type", d.Typename).
		Str("thread_id", threadID).
		Logger()
	ctx = log.WithContext(ctx)
	if threadID == "" {
		log.Debug().RawJSON("delta", d.Raw).Msg("Ignoring delta without a thread")
		return nil
	}
	portalKey := tc.makePortalKey(threadID)
	logContext := func(c zerolog.Context) zerolog.Context {
		return c.Str("thread_id", threadID).Str("delta_type", d.Typename)
	}

	var evt bridgev2.RemoteEvent
	switch d.Typename {
	case threadsmeow.DeltaNewMessage, threadsmeow.DeltaNewRavenMsg, threadsmeow.DeltaAdminMessage:
		evt = tc.wrapNewMessage(d, portalKey)
	case threadsmeow.DeltaCreateReaction, threadsmeow.DeltaDeleteReaction:
		evt = tc.wrapReaction(ctx, d, portalKey)
	case threadsmeow.DeltaEditMessage:
		evt = tc.wrapEdit(d, portalKey)
	case threadsmeow.DeltaDeleteMessage:
		if d.MessageID == "" {
			break
		}
		evt = &simplevent.MessageRemove{
			EventMeta: simplevent.EventMeta{
				Type:       bridgev2.RemoteEventMessageRemove,
				LogContext: logContext,
				PortalKey:  portalKey,
			},
			TargetMessage: makeMessageID(d.MessageID),
		}
	case threadsmeow.DeltaMarkRead:
		readUpTo := d.ReadTimestampMS.Time()
		if readUpTo.IsZero() {
			readUpTo = time.Now()
		}
		evt = &simplevent.Receipt{
			EventMeta: simplevent.EventMeta{
				Type:       bridgev2.RemoteEventReadReceipt,
				LogContext: logContext,
				PortalKey:  portalKey,
				Sender:     tc.selfEventSender(),
			},
			ReadUpTo: readUpTo,
		}
	case threadsmeow.DeltaReadReceipt:
		rr := d.ReadReceipt
		if rr == nil || rr.ParticipantFBID == "" {
			break
		}
		evt = &simplevent.Receipt{
			EventMeta: simplevent.EventMeta{
				Type:       bridgev2.RemoteEventReadReceipt,
				LogContext: logContext,
				PortalKey:  portalKey,
				Sender:     tc.makeEventSender(rr.ParticipantFBID.String()),
			},
			ReadUpTo: rr.WatermarkTimestampMS.Time(),
		}
	case threadsmeow.DeltaMarkUnread, threadsmeow.DeltaIGMarkUnread:
		unread := true
		if bytes.Contains(d.Raw, []byte(`"marked_as_unread"`)) {
			unread = d.MarkedAsUnread
		}
		evt = &simplevent.MarkUnread{
			EventMeta: simplevent.EventMeta{
				Type:       bridgev2.RemoteEventMarkUnread,
				LogContext: logContext,
				PortalKey:  portalKey,
				Sender:     tc.selfEventSender(),
			},
			Unread: unread,
		}
	case threadsmeow.DeltaDeleteThread:
		evt = &simplevent.ChatDelete{
			EventMeta: simplevent.EventMeta{
				Type:       bridgev2.RemoteEventChatDelete,
				LogContext: logContext,
				PortalKey:  portalKey,
				Sender:     tc.selfEventSender(),
			},
			OnlyForMe: true,
		}
	case threadsmeow.DeltaMuteSettings:
		evt = tc.wrapChatInfoChange(portalKey, logContext, &bridgev2.ChatInfo{
			UserLocal: &bridgev2.UserLocalPortalInfo{
				MutedUntil: mutedUntil(d.MuteUntilTimeMS, d.IsMutedNow),
			},
		})
	case threadsmeow.DeltaThreadFolder:
		if d.Folder == "" {
			break
		}
		evt = tc.wrapChatInfoChange(portalKey, logContext, &bridgev2.ChatInfo{
			MessageRequest: ptr.Ptr(isRequestFolder(d.Folder)),
		})
	case threadsmeow.DeltaThreadName:
		if d.ThreadName != "" {
			evt = tc.wrapChatInfoChange(portalKey, logContext, &bridgev2.ChatInfo{Name: &d.ThreadName})
		} else {
			go tc.resyncThread(threadID)
		}
	case threadsmeow.DeltaThreadImage, threadsmeow.DeltaParticipantsIn, threadsmeow.DeltaParticipantOut:
		go tc.resyncThread(threadID)
	default:
		log.Debug().RawJSON("delta", d.Raw).Msg("Unhandled delta type")
	}
	if evt == nil {
		return nil
	}
	res := tc.UserLogin.QueueRemoteEvent(evt)
	if !res.Success {
		if res.Error != nil {
			return fmt.Errorf("failed to handle %s: %w", d.Typename, res.Error)
		}
		return fmt.Errorf("failed to handle %s", d.Typename)
	}
	return nil
}

func (tc *ThreadsClient) wrapNewMessage(d *threadsmeow.Delta, portalKey networkid.PortalKey) bridgev2.RemoteEvent {
	msg := d.Message
	data := msg.Data()
	if data == nil {
		return nil
	}
	tc.cacheUser(data.Sender)
	senderID := data.SenderFBID.String()
	if senderID == "" && data.Sender != nil {
		senderID = data.Sender.ID.String()
	}
	otid := data.OfflineThreadingID.String()
	if otid == "" {
		otid = d.OfflineThreadingID.String()
	}
	convert := tc.convertMessage
	if d.Typename == threadsmeow.DeltaAdminMessage || isAdminMessage(msg) {
		convert = tc.convertAdminMessage
	}
	msgID := msg.MessageID()
	return &simplevent.Message[*threadsmeow.Message]{
		EventMeta: simplevent.EventMeta{
			Type: bridgev2.RemoteEventMessage,
			LogContext: func(c zerolog.Context) zerolog.Context {
				return c.Str("message_id", msgID).Str("sender_id", senderID)
			},
			PortalKey:    portalKey,
			Sender:       tc.makeEventSender(senderID),
			CreatePortal: true,
			Timestamp:    data.TimestampMS.Time(),
		},
		Data:               msg,
		ID:                 makeMessageID(msgID),
		TransactionID:      networkid.TransactionID(otid),
		ConvertMessageFunc: convert,
	}
}

func (tc *ThreadsClient) wrapReaction(ctx context.Context, d *threadsmeow.Delta, portalKey networkid.PortalKey) bridgev2.RemoteEvent {
	r := d.Reaction
	if d.MessageID == "" || r == nil || r.SenderFBID == "" {
		zerolog.Ctx(ctx).Warn().RawJSON("delta", d.Raw).Msg("Ignoring reaction delta without target or sender")
		return nil
	}
	evtType := bridgev2.RemoteEventReaction
	if d.Typename == threadsmeow.DeltaDeleteReaction {
		evtType = bridgev2.RemoteEventReactionRemove
	}
	return &simplevent.Reaction{
		EventMeta: simplevent.EventMeta{
			Type: evtType,
			LogContext: func(c zerolog.Context) zerolog.Context {
				return c.Str("target_message_id", d.MessageID).Str("sender_id", r.SenderFBID.String())
			},
			PortalKey: portalKey,
			Sender:    tc.makeEventSender(r.SenderFBID.String()),
			Timestamp: r.ReactionTimestampMS.Time(),
		},
		TargetMessage: makeMessageID(d.MessageID),
		Emoji:         r.Reaction,
	}
}

func (tc *ThreadsClient) wrapEdit(d *threadsmeow.Delta, portalKey networkid.PortalKey) bridgev2.RemoteEvent {
	if d.MessageID == "" {
		return nil
	}
	text := d.TextBody
	var ts time.Time
	if d.EditEntry != nil {
		if text == "" {
			text = d.EditEntry.Text()
		}
		ts = d.EditEntry.TimestampMS.Time()
	}
	return &simplevent.Message[string]{
		EventMeta: simplevent.EventMeta{
			Type: bridgev2.RemoteEventEdit,
			LogContext: func(c zerolog.Context) zerolog.Context {
				return c.Str("target_message_id", d.MessageID)
			},
			PortalKey: portalKey,
			Sender:    bridgev2.EventSender{ForceEditOrigSender: true},
			Timestamp: ts,
		},
		Data:            text,
		ID:              makeMessageID(d.MessageID),
		TargetMessage:   makeMessageID(d.MessageID),
		ConvertEditFunc: tc.convertEdit,
	}
}

func (tc *ThreadsClient) wrapChatInfoChange(
	portalKey networkid.PortalKey, logContext func(zerolog.Context) zerolog.Context, info *bridgev2.ChatInfo,
) bridgev2.RemoteEvent {
	return &simplevent.ChatInfoChange{
		EventMeta: simplevent.EventMeta{
			Type:       bridgev2.RemoteEventChatInfoChange,
			LogContext: logContext,
			PortalKey:  portalKey,
			Sender:     tc.selfEventSender(),
		},
		ChatInfoChange: &bridgev2.ChatInfoChange{ChatInfo: info},
	}
}

// resyncThread refetches a thread after a change the delta doesn't fully
// describe, such as a new photo or member.
func (tc *ThreadsClient) resyncThread(threadID string) {
	ctx := tc.UserLogin.Log.With().Str("action", "resync thread").Str("thread_id", threadID).Logger().
		WithContext(tc.Main.Bridge.BackgroundCtx)
	cli := tc.Client
	if cli == nil {
		return
	}
	thread, err := cli.GetThread(ctx, threadID)
	if err != nil {
		zerolog.Ctx(ctx).Err(err).Msg("Failed to refetch thread")
		return
	}
	tc.cacheThreadMembers(thread)
	tc.UserLogin.QueueRemoteEvent(&simplevent.ChatResync{
		EventMeta: simplevent.EventMeta{
			Type: bridgev2.RemoteEventChatResync,
			LogContext: func(c zerolog.Context) zerolog.Context {
				return c.Str("thread_id", threadID)
			},
			PortalKey: tc.makePortalKey(threadID),
		},
		ChatInfo: tc.wrapChatInfo(thread),
	})
}
