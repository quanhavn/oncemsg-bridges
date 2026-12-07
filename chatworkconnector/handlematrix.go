// SPDX-License-Identifier: AGPL-3.0-or-later

package chatworkconnector

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/database"
	"maunium.net/go/mautrix/event"
)

var (
	errEditNotText   = bridgev2.WrapErrorInStatus(errors.New("only text messages can be edited on Chatwork")).WithErrorAsMessage().WithIsCertain(true).WithSendNotice(true).WithErrorReason(event.MessageStatusUnsupported)
	errNotOwnMessage = bridgev2.WrapErrorInStatus(errors.New("Chatwork only allows editing or deleting your own messages")).WithErrorAsMessage().WithIsCertain(true).WithSendNotice(true).WithErrorReason(event.MessageStatusUnsupported)
	errFileTooLarge  = bridgev2.WrapErrorInStatus(errors.New("This file is larger than Chatwork accepts")).WithErrorAsMessage().WithIsCertain(true).WithSendNotice(true).WithErrorReason(event.MessageStatusUnsupported)
)

func notAllowedInChat(err error) error {
	return bridgev2.WrapErrorInStatus(err).WithMessage("Chatwork doesn't allow posting in this chat").WithIsCertain(true).WithSendNotice(true)
}

func (cc *ChatworkClient) HandleMatrixMessage(ctx context.Context, msg *bridgev2.MatrixMessage) (*bridgev2.MatrixMessageResponse, error) {
	be, err := cc.getBackend()
	if err != nil {
		return nil, err
	}
	roomID, ok := parsePortalID(msg.Portal.ID)
	if !ok {
		return nil, fmt.Errorf("invalid portal ID %q", msg.Portal.ID)
	}
	cc.noteActivity()
	content := msg.Content
	prefix := cc.replyPrefix(ctx, roomID, msg.ReplyTo)

	var messageID string
	switch content.MsgType {
	case event.MsgText, event.MsgNotice, event.MsgEmote:
		text := matrixToChatwork(ctx, cc, content)
		if content.MsgType == event.MsgEmote {
			text = "/me " + text
		}
		messageID, err = be.postMessage(ctx, roomID, prefix+text)
		if err != nil {
			return nil, err
		}
	case event.MsgImage, event.MsgVideo, event.MsgAudio, event.MsgFile:
		messageID, err = cc.sendFile(ctx, be, roomID, content, prefix)
		if err != nil {
			return nil, err
		}
	case event.MsgLocation:
		text := content.Body
		if content.GeoURI != "" && !strings.Contains(text, content.GeoURI) {
			text = strings.TrimSpace(text + "\n" + content.GeoURI)
		}
		messageID, err = be.postMessage(ctx, roomID, prefix+text)
		if err != nil {
			return nil, err
		}
	default:
		return nil, bridgev2.ErrUnsupportedMessageType
	}

	return &bridgev2.MatrixMessageResponse{
		DB: &database.Message{
			ID:        makeMessageID(roomID, messageID),
			SenderID:  makeUserID(cc.accountID()),
			Timestamp: time.Now(),
			// No body hash: the next fetch adopts what Chatwork stored
			// instead of treating it as an edit.
			Metadata: &MessageMetadata{HasText: !content.MsgType.IsMedia()},
		},
		StreamOrder: streamOrder(messageID),
	}, nil
}

// replyPrefix is the reply tag for a reply to a message in the room, with
// the name Chatwork's own clients put after it.
func (cc *ChatworkClient) replyPrefix(ctx context.Context, roomID int64, replyTo *database.Message) string {
	if replyTo == nil {
		return ""
	}
	targetRoom, mid, ok := parseMessageID(replyTo.ID)
	if !ok || targetRoom != roomID || !isDigits(mid) {
		return ""
	}
	accountID, ok := parseUserID(replyTo.SenderID)
	if !ok {
		return ""
	}
	_, name := cc.accountInfo(ctx, accountID)
	return fmt.Sprintf("[rp aid=%d to=%d-%s]%s\n", accountID, roomID, mid, name)
}

// sendFile uploads a Matrix file, with its caption as the message.
func (cc *ChatworkClient) sendFile(ctx context.Context, be backend, roomID int64, content *event.MessageEventContent, prefix string) (string, error) {
	maxSize := be.maxUploadSize()
	if content.Info != nil && int64(content.Info.Size) > maxSize {
		return "", errFileTooLarge
	}
	data, err := cc.Main.Bridge.Bot.DownloadMedia(ctx, content.URL, content.File)
	if err != nil {
		return "", fmt.Errorf("%w: %w", bridgev2.ErrMediaDownloadFailed, err)
	}
	if int64(len(data)) > maxSize {
		return "", errFileTooLarge
	}
	fileName := content.GetFileName()
	if fileName == "" {
		fileName = "file"
	}
	var caption string
	if content.FileName != "" && content.Body != "" && content.Body != content.FileName {
		caption = matrixToChatwork(ctx, cc, content)
	}
	if prefix != "" {
		caption = prefix + caption
	}
	mimeType := ""
	if content.Info != nil {
		mimeType = content.Info.MimeType
	}
	if mimeType == "" {
		mimeType = detectMimeType(fileName, data)
	}
	return be.uploadFile(ctx, roomID, &outgoingFile{Name: fileName, MimeType: mimeType, Data: data, Caption: caption})
}

// ownMessage returns the room and Chatwork message ID of a message sent by
// this account.
func (cc *ChatworkClient) ownMessage(msg *database.Message) (int64, string, error) {
	roomID, mid, ok := parseMessageID(msg.ID)
	if !ok || !isDigits(mid) {
		return 0, "", errEditNotText
	}
	if msg.SenderID != "" && msg.SenderID != makeUserID(cc.accountID()) {
		return 0, "", errNotOwnMessage
	}
	return roomID, mid, nil
}

func (cc *ChatworkClient) HandleMatrixEdit(ctx context.Context, msg *bridgev2.MatrixEdit) error {
	be, err := cc.getBackend()
	if err != nil {
		return err
	}
	roomID, mid, err := cc.ownMessage(msg.EditTarget)
	if err != nil {
		return err
	}
	meta := msg.EditTarget.Metadata.(*MessageMetadata)
	if !meta.HasText || msg.Content.MsgType.IsMedia() {
		return errEditNotText
	}
	cc.noteActivity()
	text := matrixToChatwork(ctx, cc, msg.Content)
	if msg.Content.MsgType == event.MsgEmote {
		text = "/me " + text
	}
	// Chatwork replaces the whole body, so the reply tag has to stay.
	if msg.EditTarget.ReplyTo.MessageID != "" {
		target, err := cc.Main.Bridge.DB.Message.GetFirstOrSpecificPartByID(ctx, msg.Portal.Receiver, msg.EditTarget.ReplyTo)
		if err == nil && target != nil {
			text = cc.replyPrefix(ctx, roomID, target) + text
		}
	}
	if err = be.editMessage(ctx, roomID, mid, text); err != nil {
		return err
	}
	// Adopt Chatwork's body on the next fetch instead of bridging it back.
	meta.BodyHash = ""
	return nil
}

func (cc *ChatworkClient) HandleMatrixMessageRemove(ctx context.Context, msg *bridgev2.MatrixMessageRemove) error {
	be, err := cc.getBackend()
	if err != nil {
		return err
	}
	roomID, mid, err := cc.ownMessage(msg.TargetMessage)
	if err != nil {
		return err
	}
	cc.noteActivity()
	return be.deleteMessage(ctx, roomID, mid)
}

func (cc *ChatworkClient) HandleMatrixReadReceipt(ctx context.Context, msg *bridgev2.MatrixReadReceipt) error {
	be, err := cc.getBackend()
	if err != nil {
		return err
	}
	roomID, ok := parsePortalID(msg.Portal.ID)
	if !ok {
		return nil
	}
	target := msg.ExactMessage
	if target == nil {
		target, err = cc.Main.Bridge.DB.Message.GetLastPartAtOrBeforeTime(ctx, msg.Portal.PortalKey, msg.ReadUpTo)
		if err != nil {
			return err
		}
	}
	var mid string
	if target != nil {
		if targetRoom, targetMID, ok := parseMessageID(target.ID); ok && targetRoom == roomID && isDigits(targetMID) {
			mid = targetMID
		}
	}
	return be.markRead(ctx, roomID, mid)
}

func (cc *ChatworkClient) HandleMarkedUnread(ctx context.Context, msg *bridgev2.MatrixMarkedUnread) error {
	be, err := cc.getBackend()
	if err != nil {
		return err
	}
	roomID, ok := parsePortalID(msg.Portal.ID)
	if !ok {
		return nil
	}
	if !msg.Content.Unread {
		return be.markRead(ctx, roomID, "")
	}
	last, err := cc.Main.Bridge.DB.Message.GetLastPartAtOrBeforeTime(ctx, msg.Portal.PortalKey, time.Now().Add(time.Minute))
	if err != nil {
		return err
	} else if last == nil {
		return nil
	}
	_, mid, ok := parseMessageID(last.ID)
	if !ok || !isDigits(mid) {
		return nil
	}
	return be.markUnread(ctx, roomID, mid)
}
