// SPDX-License-Identifier: AGPL-3.0-or-later

package threadsconnector

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/rs/zerolog"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/database"
	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/event"

	"oncemsg/bridges/threadsmeow"
)

func (tc *ThreadsClient) HandleMatrixMessage(ctx context.Context, msg *bridgev2.MatrixMessage) (*bridgev2.MatrixMessageResponse, error) {
	cli, err := tc.getClient()
	if err != nil {
		return nil, err
	}
	threadID := string(msg.Portal.ID)
	var replyTo string
	if msg.ReplyTo != nil {
		replyTo = string(msg.ReplyTo.ID)
	}
	content := msg.Content
	otid := threadsmeow.GenerateOTID()

	var sent *threadsmeow.Message
	switch content.MsgType {
	case event.MsgText, event.MsgNotice, event.MsgEmote:
		text := content.Body
		if content.MsgType == event.MsgEmote {
			text = "/me " + text
		}
		msg.AddPendingToIgnore(networkid.TransactionID(otid))
		sent, err = cli.SendText(ctx, threadsmeow.SendTextParams{
			ThreadFBID:         threadID,
			Text:               text,
			OfflineThreadingID: otid,
			ReplyToMessageID:   replyTo,
		})
	case event.MsgImage, event.MsgVideo, event.CapMsgSticker:
		sent, err = tc.sendMedia(ctx, cli, msg, threadID, otid, replyTo)
	default:
		return nil, fmt.Errorf("%w: %s", bridgev2.ErrUnsupportedMessageType, content.MsgType)
	}
	if err != nil {
		return nil, tc.wrapError(ctx, err)
	}

	msgID := sent.MessageID()
	if msgID == "" {
		return nil, fmt.Errorf("threads didn't return the sent message's ID")
	}
	ts := time.Now()
	if data := sent.Data(); data != nil && data.TimestampMS > 0 {
		ts = data.TimestampMS.Time()
	}
	return &bridgev2.MatrixMessageResponse{
		DB: &database.Message{
			ID:        makeMessageID(msgID),
			SenderID:  networkid.UserID(tc.UserLogin.ID),
			Timestamp: ts,
			Metadata:  &MessageMetadata{},
		},
		RemovePending: networkid.TransactionID(otid),
	}, nil
}

func (tc *ThreadsClient) sendMedia(
	ctx context.Context, cli *threadsmeow.Client, msg *bridgev2.MatrixMessage, threadID, otid, replyTo string,
) (*threadsmeow.Message, error) {
	content := msg.Content
	data, err := tc.Main.Bridge.Bot.DownloadMedia(ctx, content.URL, content.File)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", bridgev2.ErrMediaDownloadFailed, err)
	}
	fileName := content.GetFileName()
	mimeType := ""
	if content.Info != nil {
		mimeType = content.Info.MimeType
	}
	attachmentType := threadsmeow.MediaTypeImage
	switch {
	case content.MsgType == event.MsgVideo:
		attachmentType = threadsmeow.MediaTypeVideo
		if mimeType == "" {
			mimeType = "video/mp4"
		}
	case mimeType == "image/gif":
		attachmentType = threadsmeow.MediaTypeAnimated
	case mimeType == "":
		mimeType = "image/jpeg"
	}
	mediaID, err := cli.UploadMedia(ctx, threadID, fileName, mimeType, data)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", bridgev2.ErrMediaReuploadFailed, err)
	}
	msg.AddPendingToIgnore(networkid.TransactionID(otid))
	sent, err := cli.SendMedia(ctx, threadsmeow.SendMediaParams{
		ThreadFBID:         threadID,
		MediaFBID:          mediaID,
		AttachmentType:     attachmentType,
		OfflineThreadingID: otid,
		ReplyToMessageID:   replyTo,
	})
	if err != nil {
		return nil, err
	}
	// Threads has no captions; send the caption as its own message after the media.
	if caption := mediaCaption(content); caption != "" {
		captionOTID := threadsmeow.GenerateOTID()
		msg.AddPendingToIgnore(networkid.TransactionID(captionOTID))
		_, err = cli.SendText(ctx, threadsmeow.SendTextParams{
			ThreadFBID:         threadID,
			Text:               caption,
			OfflineThreadingID: captionOTID,
		})
		if err != nil {
			zerolog.Ctx(ctx).Err(err).Msg("Failed to send media caption")
		}
	}
	return sent, nil
}

func mediaCaption(content *event.MessageEventContent) string {
	if content.FileName == "" || content.Body == content.FileName {
		return ""
	}
	return strings.TrimSpace(content.Body)
}

func (tc *ThreadsClient) HandleMatrixEdit(ctx context.Context, msg *bridgev2.MatrixEdit) error {
	cli, err := tc.getClient()
	if err != nil {
		return err
	}
	text := msg.Content.Body
	if msg.Content.MsgType == event.MsgEmote {
		text = "/me " + text
	}
	err = cli.EditMessage(ctx, string(msg.EditTarget.ID), text)
	if err != nil {
		return tc.wrapError(ctx, err)
	}
	msg.EditTarget.EditCount++
	return nil
}

func (tc *ThreadsClient) PreHandleMatrixReaction(ctx context.Context, msg *bridgev2.MatrixReaction) (bridgev2.MatrixReactionPreResponse, error) {
	return bridgev2.MatrixReactionPreResponse{
		SenderID:     networkid.UserID(tc.UserLogin.ID),
		EmojiID:      "",
		Emoji:        msg.Content.RelatesTo.Key,
		MaxReactions: 1,
	}, nil
}

func (tc *ThreadsClient) HandleMatrixReaction(ctx context.Context, msg *bridgev2.MatrixReaction) (*database.Reaction, error) {
	cli, err := tc.getClient()
	if err != nil {
		return nil, err
	}
	err = cli.SetReaction(ctx, string(msg.TargetMessage.ID), msg.PreHandleResp.Emoji)
	if err != nil {
		return nil, tc.wrapError(ctx, err)
	}
	return &database.Reaction{}, nil
}

func (tc *ThreadsClient) HandleMatrixReactionRemove(ctx context.Context, msg *bridgev2.MatrixReactionRemove) error {
	cli, err := tc.getClient()
	if err != nil {
		return err
	}
	return tc.wrapError(ctx, cli.RemoveReaction(ctx, string(msg.TargetReaction.MessageID)))
}

func (tc *ThreadsClient) HandleMatrixMessageRemove(ctx context.Context, msg *bridgev2.MatrixMessageRemove) error {
	cli, err := tc.getClient()
	if err != nil {
		return err
	}
	return tc.wrapError(ctx, cli.UnsendMessage(ctx, string(msg.TargetMessage.ID)))
}

func (tc *ThreadsClient) HandleMatrixReadReceipt(ctx context.Context, msg *bridgev2.MatrixReadReceipt) error {
	if !msg.ReadUpTo.After(msg.LastRead) {
		return nil
	}
	cli, err := tc.getClient()
	if err != nil {
		return err
	}
	readUpTo := msg.ReadUpTo
	if msg.ExactMessage != nil {
		readUpTo = msg.ExactMessage.Timestamp
	}
	return tc.wrapError(ctx, cli.MarkRead(ctx, string(msg.Portal.ID), readUpTo))
}

func (tc *ThreadsClient) HandleMatrixTyping(ctx context.Context, msg *bridgev2.MatrixTyping) error {
	if tc.Main.Config.DisableTyping || msg.Type != bridgev2.TypingTypeText {
		return nil
	}
	cli, err := tc.getClient()
	if err != nil {
		return err
	}
	return tc.wrapError(ctx, cli.SetTyping(ctx, string(msg.Portal.ID), msg.IsTyping))
}
