// SPDX-License-Identifier: AGPL-3.0-or-later

package chatworkconnector

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"
	"mime"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/rs/zerolog"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/database"
	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/bridgev2/simplevent"
	"maunium.net/go/mautrix/event"

	"oncemsg/bridges/chatworkapi"
)

func (cc *ChatworkClient) convertMessage(ctx context.Context, portal *bridgev2.Portal, intent bridgev2.MatrixAPI, msg *chatworkapi.Message) (*bridgev2.ConvertedMessage, error) {
	if isDeletedBody(msg.Body) {
		return nil, bridgev2.ErrIgnoringRemoteEvent
	}
	roomID, ok := parsePortalID(portal.ID)
	if !ok {
		return nil, fmt.Errorf("invalid portal ID %q", portal.ID)
	}
	text := chatworkToMatrix(ctx, cc, roomID, msg.Body)
	hash := hashBody(msg.Body)
	converted := &bridgev2.ConvertedMessage{ReplyTo: text.ReplyTo}
	for _, fileID := range text.Files {
		content := cc.convertFile(ctx, portal, intent, roomID, fileID)
		converted.Parts = append(converted.Parts, &bridgev2.ConvertedMessagePart{
			Type:       event.EventMessage,
			Content:    content,
			DBMetadata: &MessageMetadata{BodyHash: hash},
		})
	}
	if text.HasText() || len(converted.Parts) == 0 {
		converted.Parts = append(converted.Parts, &bridgev2.ConvertedMessagePart{
			Type:       event.EventMessage,
			Content:    text.Content,
			DBMetadata: &MessageMetadata{BodyHash: hash, HasText: true},
		})
	}
	for i, part := range converted.Parts {
		if i > 0 {
			part.ID = networkid.PartID(strconv.Itoa(i))
		}
	}
	return converted, nil
}

// handleExisting handles a message that's already bridged: it bridges
// edits and deletions, and otherwise records the body.
func (cc *ChatworkClient) handleExisting(ctx context.Context, portal *bridgev2.Portal, intent bridgev2.MatrixAPI, existing []*database.Message, msg *chatworkapi.Message) (bridgev2.UpsertResult, error) {
	if len(existing) == 0 {
		return bridgev2.UpsertResult{}, nil
	}
	if isDeletedBody(msg.Body) {
		return bridgev2.UpsertResult{SubEvents: []bridgev2.RemoteEvent{&simplevent.MessageRemove{
			EventMeta: simplevent.EventMeta{
				Type:      bridgev2.RemoteEventMessageRemove,
				PortalKey: portal.PortalKey,
				Sender:    cc.makeEventSender(msg.Account.AccountID),
				Timestamp: time.Now(),
			},
			TargetMessage: existing[0].ID,
		}}}, nil
	}
	hash := hashBody(msg.Body)
	textPart := findTextPart(existing)
	stored := existing[0].Metadata.(*MessageMetadata).BodyHash
	if textPart != nil {
		stored = textPart.Metadata.(*MessageMetadata).BodyHash
	}
	if stored == hash {
		return bridgev2.UpsertResult{}, nil
	}
	for _, part := range existing {
		part.Metadata.(*MessageMetadata).BodyHash = hash
	}
	if stored == "" || textPart == nil {
		// Sent from Matrix (or only files): adopt what Chatwork made of it.
		return bridgev2.UpsertResult{SaveParts: true}, nil
	}
	sender := cc.makeEventSender(msg.Account.AccountID)
	sender.ForceEditOrigSender = true
	ts := time.Now()
	if msg.UpdateTime > 0 {
		ts = time.Unix(msg.UpdateTime, 0)
	}
	return bridgev2.UpsertResult{
		SaveParts: true,
		SubEvents: []bridgev2.RemoteEvent{&simplevent.Message[*chatworkapi.Message]{
			EventMeta: simplevent.EventMeta{
				Type:      bridgev2.RemoteEventEdit,
				PortalKey: portal.PortalKey,
				Sender:    sender,
				Timestamp: ts,
			},
			Data:            msg,
			ID:              existing[0].ID,
			TargetMessage:   existing[0].ID,
			ConvertEditFunc: cc.convertEdit,
		}},
	}, nil
}

func findTextPart(parts []*database.Message) *database.Message {
	for _, part := range parts {
		if meta, ok := part.Metadata.(*MessageMetadata); ok && meta.HasText {
			return part
		}
	}
	return nil
}

// convertEdit edits the text of a message. Files can't be edited.
func (cc *ChatworkClient) convertEdit(ctx context.Context, portal *bridgev2.Portal, intent bridgev2.MatrixAPI, existing []*database.Message, msg *chatworkapi.Message) (*bridgev2.ConvertedEdit, error) {
	part := findTextPart(existing)
	if part == nil {
		return nil, bridgev2.ErrIgnoringRemoteEvent
	}
	roomID, _ := parsePortalID(portal.ID)
	text := chatworkToMatrix(ctx, cc, roomID, msg.Body)
	if !text.HasText() {
		return nil, bridgev2.ErrIgnoringRemoteEvent
	}
	meta := part.Metadata.(*MessageMetadata)
	meta.BodyHash = hashBody(msg.Body)
	return &bridgev2.ConvertedEdit{
		ModifiedParts: []*bridgev2.ConvertedEditPart{{
			Part:    part,
			Type:    event.EventMessage,
			Content: text.Content,
			// Mentions in an edit don't ping again.
			NewMentions: &event.Mentions{},
		}},
	}, nil
}

// convertFile downloads a Chatwork file and uploads it to Matrix. Failures
// become a notice part, so the rest of the message still comes through.
func (cc *ChatworkClient) convertFile(ctx context.Context, portal *bridgev2.Portal, intent bridgev2.MatrixAPI, roomID, fileID int64) *event.MessageEventContent {
	log := zerolog.Ctx(ctx).With().Int64("file_id", fileID).Logger()
	content, err := cc.reuploadFile(ctx, portal, intent, roomID, fileID)
	if err == nil {
		return content
	}
	log.Err(err).Msg("Failed to bridge Chatwork file")
	notice := "Couldn't bridge a file from Chatwork."
	var tooLarge *chatworkapi.TooLargeError
	if errors.As(err, &tooLarge) {
		notice = "A file from Chatwork was too large to bridge."
	}
	return &event.MessageEventContent{MsgType: event.MsgNotice, Body: notice}
}

func (cc *ChatworkClient) reuploadFile(ctx context.Context, portal *bridgev2.Portal, intent bridgev2.MatrixAPI, roomID, fileID int64) (*event.MessageEventContent, error) {
	be, err := cc.getBackend()
	if err != nil {
		return nil, err
	}
	maxSize := cc.Main.MaxFileSize
	if maxSize <= 0 {
		maxSize = 100 * 1000 * 1000
	}
	file, err := be.downloadFile(ctx, roomID, fileID, maxSize)
	if err != nil {
		return nil, err
	}
	data := file.Data
	name := file.Name
	if name == "" {
		name = "file"
	}
	mimeType := detectMimeType(name, data)
	content := &event.MessageEventContent{
		MsgType: msgTypeForMime(mimeType),
		Body:    name,
		Info: &event.FileInfo{
			MimeType: mimeType,
			Size:     len(data),
		},
	}
	if content.MsgType == event.MsgImage {
		if cfg, _, err := image.DecodeConfig(bytes.NewReader(data)); err == nil {
			content.Info.Width = cfg.Width
			content.Info.Height = cfg.Height
		}
	}
	content.URL, content.File, err = intent.UploadMedia(ctx, portal.MXID, data, name, mimeType)
	if err != nil {
		return nil, fmt.Errorf("failed to upload file to Matrix: %w", err)
	}
	return content, nil
}

func detectMimeType(name string, data []byte) string {
	if byExt := mime.TypeByExtension(strings.ToLower(filepath.Ext(name))); byExt != "" {
		mediaType, _, err := mime.ParseMediaType(byExt)
		if err == nil {
			return mediaType
		}
	}
	mediaType, _, _ := mime.ParseMediaType(http.DetectContentType(data))
	if mediaType == "" {
		return "application/octet-stream"
	}
	return mediaType
}

func msgTypeForMime(mimeType string) event.MessageType {
	switch {
	case strings.HasPrefix(mimeType, "image/"):
		return event.MsgImage
	case strings.HasPrefix(mimeType, "video/"):
		return event.MsgVideo
	case strings.HasPrefix(mimeType, "audio/"):
		return event.MsgAudio
	default:
		return event.MsgFile
	}
}
