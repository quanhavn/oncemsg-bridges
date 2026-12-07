// SPDX-License-Identifier: AGPL-3.0-or-later

package threadsconnector

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/rs/zerolog"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/database"
	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/event"

	"go.mau.fi/mautrix-meta/pkg/messagix/table"
	"go.mau.fi/mautrix-meta/pkg/msgconv/mediadl"

	"oncemsg/bridges/threadsmeow"
)

func (tc *ThreadsClient) convertMessage(ctx context.Context, portal *bridgev2.Portal, intent bridgev2.MatrixAPI, msg *threadsmeow.Message) (*bridgev2.ConvertedMessage, error) {
	return tc.convertToMatrix(ctx, portal, intent, msg, false), nil
}

func (tc *ThreadsClient) convertAdminMessage(ctx context.Context, portal *bridgev2.Portal, intent bridgev2.MatrixAPI, msg *threadsmeow.Message) (*bridgev2.ConvertedMessage, error) {
	return tc.convertToMatrix(ctx, portal, intent, msg, true), nil
}

// isAdminMessage reports whether a message is a system notice, such as a
// member joining or the chat being renamed.
func isAdminMessage(msg *threadsmeow.Message) bool {
	if msg == nil {
		return false
	}
	if strings.Contains(strings.ToUpper(msg.ContentType), "ADMIN") {
		return true
	}
	data := msg.Data()
	return data != nil && data.Content != nil && strings.Contains(data.Content.Typename, "Admin")
}

func (tc *ThreadsClient) convertToMatrix(
	ctx context.Context, portal *bridgev2.Portal, intent bridgev2.MatrixAPI, msg *threadsmeow.Message, notice bool,
) *bridgev2.ConvertedMessage {
	converted := &bridgev2.ConvertedMessage{}
	data := msg.Data()
	if data == nil {
		converted.Parts = []*bridgev2.ConvertedMessagePart{noticePart("Unsupported message")}
		return converted
	}
	if replyID := data.RepliedToMessage.GetID(); replyID != "" {
		converted.ReplyTo = &networkid.MessageOptionalPartID{MessageID: makeMessageID(replyID)}
	}

	ctx = context.WithValue(ctx, mediadl.ContextKeyPortal, portal)
	ctx = context.WithValue(ctx, mediadl.ContextKeyIntent, intent)
	ctx = context.WithValue(ctx, mediadl.ContextKeyUserLogin, tc.UserLogin)

	content := data.Content
	var parts []*bridgev2.ConvertedMessagePart
	for _, att := range content.Media() {
		if att != nil {
			parts = append(parts, tc.convertAttachment(ctx, att))
		}
	}
	if text := messageText(content); text != "" {
		msgType := event.MsgText
		if notice {
			msgType = event.MsgNotice
		}
		parts = append(parts, &bridgev2.ConvertedMessagePart{
			Type:    event.EventMessage,
			Content: &event.MessageEventContent{MsgType: msgType, Body: text},
		})
	}
	if len(parts) == 0 {
		text := content.PlaceholderText()
		if text == "" {
			text = "Unsupported message"
			zerolog.Ctx(ctx).Debug().Str("message_id", msg.MessageID()).
				Str("content_type", msg.ContentType).Msg("Message has no content the bridge understands")
		}
		parts = append(parts, noticePart(text))
	}
	for i, part := range parts {
		if i > 0 {
			part.ID = networkid.PartID(strconv.Itoa(i))
		}
		part.DBMetadata = &MessageMetadata{}
	}
	converted.Parts = parts
	return converted
}

func noticePart(text string) *bridgev2.ConvertedMessagePart {
	return &bridgev2.ConvertedMessagePart{
		Type:       event.EventMessage,
		Content:    &event.MessageEventContent{MsgType: event.MsgNotice, Body: text},
		DBMetadata: &MessageMetadata{},
	}
}

// messageText builds the text of a message, including links for shared
// posts and link previews.
func messageText(content *threadsmeow.MessageContent) string {
	if content == nil {
		return ""
	}
	var lines []string
	add := func(s string) {
		s = strings.TrimSpace(s)
		if s == "" {
			return
		}
		for _, existing := range lines {
			if existing == s {
				return
			}
		}
		lines = append(lines, s)
	}
	add(cmp.Or(content.TextBody, content.ThreadsPostShareTextBody))
	if post := content.SharedPost(); post != nil {
		if post.Caption != nil && content.ThreadsPostTextBody == "" {
			add(post.Caption.Text)
		}
		add(content.ThreadsPostTextBody)
		add(sharedPostURL(post))
	} else if xma := content.XMA; xma != nil {
		add(content.XMATextBody)
		add(xma.HeaderTitleText)
		add(xma.TitleText)
		add(cmp.Or(xma.CaptionBodyText, xma.SubtitleText))
		add(xma.TargetURL)
	} else {
		add(content.XMATextBody)
	}
	return strings.Join(lines, "\n")
}

func sharedPostURL(post *threadsmeow.ThreadsPost) string {
	if post == nil || post.Code == "" {
		return ""
	}
	if post.User != nil && post.User.Username != "" {
		return fmt.Sprintf("%s/@%s/post/%s", threadsmeow.BaseURL, post.User.Username, post.Code)
	}
	return fmt.Sprintf("%s/t/%s", threadsmeow.BaseURL, post.Code)
}

func isAnimated(att *threadsmeow.Attachment) bool {
	kind := strings.ToUpper(att.Typename + " " + att.AttachmentType)
	return strings.Contains(kind, "ANIMATED") || strings.Contains(kind, "GIF")
}

func (tc *ThreadsClient) convertAttachment(ctx context.Context, att *threadsmeow.Attachment) *bridgev2.ConvertedMessagePart {
	params := mediadl.ReuploadParams{
		Width:         int(att.Width),
		Height:        int(att.Height),
		PreviewWidth:  int(att.PreviewWidth),
		PreviewHeight: int(att.PreviewHeight),
		MaxFileSize:   tc.Main.MaxFileSize,
	}
	switch {
	case att.IsSticker:
		params.AttachmentType = table.AttachmentTypeSticker
		params.URL = cmp.Or(att.CDNURL, att.WebPURL, att.CDNFallbackURL, att.PreviewURL)
	case isAnimated(att):
		params.AttachmentType = table.AttachmentTypeAnimatedImage
		params.URL = cmp.Or(att.MP4URL, att.WebPURL, att.CDNURL, att.CDNFallbackURL)
	case att.IsVideo():
		params.AttachmentType = table.AttachmentTypeVideo
		params.URL = cmp.Or(att.MP4URL, att.CDNURL, att.CDNFallbackURL)
	default:
		params.AttachmentType = table.AttachmentTypeImage
		params.URL = cmp.Or(att.CDNURL, att.CDNFallbackURL, att.PreviewURL)
	}
	part, err := mediadl.ReuploadFileToMatrix(ctx, params)
	if err != nil {
		zerolog.Ctx(ctx).Err(err).Str("attachment_type", att.AttachmentType).Msg("Failed to bridge attachment")
		text := "Failed to bridge media"
		if errors.Is(err, mediadl.ErrTooLargeFile) {
			text = "Media is too large to bridge"
		}
		return noticePart(text)
	}
	return part
}

func (tc *ThreadsClient) convertEdit(
	ctx context.Context, portal *bridgev2.Portal, intent bridgev2.MatrixAPI, existing []*database.Message, text string,
) (*bridgev2.ConvertedEdit, error) {
	if len(existing) == 0 {
		return nil, fmt.Errorf("no parts to edit")
	}
	// Only text can be edited, and text is the last part of a message.
	target := existing[len(existing)-1]
	return &bridgev2.ConvertedEdit{
		ModifiedParts: []*bridgev2.ConvertedEditPart{{
			Part: target,
			Type: event.EventMessage,
			Content: &event.MessageEventContent{
				MsgType: event.MsgText,
				Body:    text,
			},
		}},
	}, nil
}
