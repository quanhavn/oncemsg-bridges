// SPDX-License-Identifier: AGPL-3.0-or-later

package chatworkconnector

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/rs/zerolog"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/status"
	"maunium.net/go/mautrix/event"

	"oncemsg/bridges/chatworkapi"
)

// apiBackend is a login with an API token. The REST API has no push
// channel for personal accounts, so it polls (poll.go), and it has no
// reactions.
type apiBackend struct {
	cc         *ChatworkClient
	api        *chatworkapi.Client
	poll       *pollState
	activityCh chan struct{}
}

var _ backend = (*apiBackend)(nil)

func newAPIBackend(cc *ChatworkClient, api *chatworkapi.Client) *apiBackend {
	return &apiBackend{
		cc:         cc,
		api:        api,
		poll:       newPollState(),
		activityCh: make(chan struct{}, 1),
	}
}

// Chatwork has text with its own notation (mentions, replies, quotes, info
// boxes, code), edits and deletes of the account's own messages, files and
// read markers. The API has no reactions and no typing notifications.
var apiCaps = &event.RoomFeatures{
	ID: "vn.oncemsg.chatwork.capabilities.api.2026_12_03",
	File: event.FileFeatureMap{
		event.MsgImage: fileFeature(chatworkapi.MaxUploadSize),
		event.MsgVideo: fileFeature(chatworkapi.MaxUploadSize),
		event.MsgAudio: fileFeature(chatworkapi.MaxUploadSize),
		event.MsgFile:  fileFeature(chatworkapi.MaxUploadSize),
	},
	Formatting:          formattingFeatures,
	Reply:               event.CapLevelFullySupported,
	Edit:                event.CapLevelFullySupported,
	Delete:              event.CapLevelFullySupported,
	Reaction:            event.CapLevelRejected,
	ReadReceipts:        true,
	TypingNotifications: false,
}

func (ab *apiBackend) capabilities() *event.RoomFeatures {
	return apiCaps
}

// noteActivity tells the poller something happened, so it polls at the
// active interval for a while.
func (ab *apiBackend) noteActivity() {
	ab.poll.touch()
	select {
	case ab.activityCh <- struct{}{}:
	default:
	}
}

// handleAuthError sends a bad credentials state for token errors. It
// reports whether the error was one.
func (ab *apiBackend) handleAuthError(ctx context.Context, err error) bool {
	switch {
	case errors.Is(err, chatworkapi.ErrUnauthorized):
		zerolog.Ctx(ctx).Warn().Err(err).Msg("Chatwork rejected the API token")
		ab.cc.UserLogin.BridgeState.Send(status.BridgeState{
			StateEvent: status.StateBadCredentials,
			Error:      ChatworkInvalidToken,
		})
		return true
	default:
		return false
	}
}

// handleFatalError sends the bridge state for errors that retrying won't
// fix, and reports whether the error was one.
func (ab *apiBackend) handleFatalError(ctx context.Context, err error) bool {
	if ab.handleAuthError(ctx, err) {
		return true
	}
	if errors.Is(err, chatworkapi.ErrForbidden) {
		zerolog.Ctx(ctx).Warn().Err(err).Msg("Chatwork refused API access")
		ab.cc.UserLogin.BridgeState.Send(status.BridgeState{
			StateEvent: status.StateBadCredentials,
			Error:      ChatworkAPINotAllowed,
		})
		return true
	}
	return false
}

func wrapAPIError(err error) error {
	if errors.Is(err, chatworkapi.ErrUnauthorized) {
		return fmt.Errorf("%w: %w", bridgev2.ErrNotLoggedIn, err)
	}
	return err
}

func apiSendError(err error) error {
	switch {
	case errors.Is(err, chatworkapi.ErrUnauthorized):
		return wrapAPIError(err)
	case errors.Is(err, chatworkapi.ErrForbidden):
		return notAllowedInChat(err)
	default:
		return err
	}
}

func (ab *apiBackend) postMessage(ctx context.Context, roomID int64, body string) (string, error) {
	messageID, err := ab.api.PostMessage(ctx, roomID, body, false)
	if err != nil {
		return "", apiSendError(err)
	}
	return messageID, nil
}

func (ab *apiBackend) editMessage(ctx context.Context, roomID int64, messageID, body string) error {
	if err := ab.api.EditMessage(ctx, roomID, messageID, body); err != nil {
		if errors.Is(err, chatworkapi.ErrForbidden) {
			return errNotOwnMessage
		}
		return apiSendError(err)
	}
	return nil
}

func (ab *apiBackend) deleteMessage(ctx context.Context, roomID int64, messageID string) error {
	if err := ab.api.DeleteMessage(ctx, roomID, messageID); err != nil {
		if errors.Is(err, chatworkapi.ErrForbidden) {
			return errNotOwnMessage
		}
		if !errors.Is(err, chatworkapi.ErrNotFound) {
			return apiSendError(err)
		}
	}
	ab.poll.forget(roomID, messageID)
	return nil
}

func (ab *apiBackend) maxUploadSize() int64 {
	return chatworkapi.MaxUploadSize
}

func (ab *apiBackend) uploadFile(ctx context.Context, roomID int64, file *outgoingFile) (string, error) {
	fileID, err := ab.api.UploadFile(ctx, roomID, file.Name, file.MimeType, file.Data, file.Caption)
	if err != nil {
		if errors.Is(err, chatworkapi.ErrFileTooLarge) {
			return "", errFileTooLarge
		}
		return "", apiSendError(err)
	}
	// The upload only returns the file; its message comes from the file info.
	info, err := ab.api.File(ctx, roomID, fileID, false)
	if err != nil || info.MessageID == "" {
		zerolog.Ctx(ctx).Warn().Err(err).Int64("file_id", fileID).Msg("Couldn't find the message of an uploaded file")
		return fmt.Sprintf("file:%d", fileID), nil
	}
	return info.MessageID.String(), nil
}

func (ab *apiBackend) markRead(ctx context.Context, roomID int64, messageID string) error {
	st, err := ab.api.MarkRead(ctx, roomID, messageID)
	if alreadyRead(err) {
		ab.poll.setUnread(roomID, 0)
		return nil
	} else if err != nil {
		return wrapAPIError(err)
	}
	ab.poll.setUnread(roomID, st.UnreadNum)
	return nil
}

// alreadyRead is the API's answer to marking a room read that has nothing
// unread ("The messages is already marked as read."), which is fine.
func alreadyRead(err error) bool {
	var apiErr *chatworkapi.Error
	return errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusBadRequest &&
		slices.ContainsFunc(apiErr.Messages, func(msg string) bool { return strings.Contains(msg, "already marked as read") })
}

func (ab *apiBackend) markUnread(ctx context.Context, roomID int64, messageID string) error {
	st, err := ab.api.MarkUnread(ctx, roomID, messageID)
	if err != nil {
		return wrapAPIError(err)
	}
	ab.poll.setUnread(roomID, st.UnreadNum)
	return nil
}

func (ab *apiBackend) chatInfo(ctx context.Context, roomID int64) (*chatworkapi.Room, []*chatworkapi.Member, error) {
	bg := chatworkapi.Background(ctx)
	room, err := ab.api.Room(bg, roomID)
	if err != nil {
		return nil, nil, wrapAPIError(fmt.Errorf("failed to get room: %w", err))
	}
	members, err := ab.api.Members(bg, roomID)
	if err != nil {
		return nil, nil, wrapAPIError(fmt.Errorf("failed to get room members: %w", err))
	}
	return room, members, nil
}

func (ab *apiBackend) downloadFile(ctx context.Context, roomID, fileID, maxSize int64) (*remoteFile, error) {
	file, err := ab.api.File(chatworkapi.Background(ctx), roomID, fileID, true)
	if err != nil {
		return nil, fmt.Errorf("failed to get file info: %w", err)
	}
	if file.Filesize > maxSize {
		return nil, &chatworkapi.TooLargeError{Size: file.Filesize, Max: maxSize}
	}
	if file.DownloadURL == "" {
		return nil, fmt.Errorf("chatwork didn't return a download URL")
	}
	data, err := ab.api.Download(ctx, file.DownloadURL, maxSize)
	if err != nil {
		return nil, fmt.Errorf("failed to download file: %w", err)
	}
	return &remoteFile{Name: file.Filename, Data: data}, nil
}

func (ab *apiBackend) download(ctx context.Context, url string, maxSize int64) ([]byte, error) {
	return ab.api.Download(ctx, url, maxSize)
}

// FetchMessages backfills a room. The API only returns the latest 100
// messages, so there's no paginating back beyond them.
func (ab *apiBackend) fetchMessages(ctx context.Context, params bridgev2.FetchMessagesParams) (*bridgev2.FetchMessagesResponse, error) {
	cc := ab.cc
	if !params.Forward {
		return &bridgev2.FetchMessagesResponse{HasMore: false, Forward: false}, nil
	}
	roomID, ok := parsePortalID(params.Portal.ID)
	if !ok {
		return nil, fmt.Errorf("invalid portal ID %q", params.Portal.ID)
	}
	bundle, _ := params.BundledData.(*roomBundle)
	var list *chatworkapi.MessageList
	var room *chatworkapi.Room
	if bundle != nil {
		list = bundle.list
		room = bundle.room
	}
	if list == nil {
		var err error
		list, err = ab.api.Messages(chatworkapi.Background(ctx), roomID, true)
		if err != nil {
			return nil, wrapAPIError(fmt.Errorf("failed to fetch messages: %w", err))
		}
	}
	if latest := ab.poll.getRoom(roomID); latest != nil {
		room = latest
	}
	ab.poll.seedKnown(roomID, list.Messages)

	messages := messagesAfter(roomID, list.Messages, params.AnchorMessage)
	if params.Count > 0 && len(messages) > params.Count {
		messages = messages[len(messages)-params.Count:]
	}
	resp := &bridgev2.FetchMessagesResponse{
		HasMore:                 false,
		Forward:                 true,
		AggressiveDeduplication: params.AnchorMessage != nil,
		Messages:                cc.backfillMessages(ctx, params.Portal, roomID, messages),
	}
	resp.MarkRead, resp.ReadUpTo = readState(room, list.Messages)
	return resp, nil
}

// readState says how much of a backfilled room is read: all of it if the
// room has no unread messages, or up to the message before the unread ones.
func readState(room *chatworkapi.Room, messages []*chatworkapi.Message) (markRead bool, readUpTo time.Time) {
	if room == nil {
		return false, time.Time{}
	}
	if room.UnreadNum == 0 {
		return true, time.Time{}
	}
	lastRead := len(messages) - room.UnreadNum - 1
	if lastRead >= 0 && lastRead < len(messages) {
		return false, time.Unix(messages[lastRead].SendTime, 0)
	}
	return false, time.Time{}
}
