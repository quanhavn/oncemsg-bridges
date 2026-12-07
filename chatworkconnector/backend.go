// SPDX-License-Identifier: AGPL-3.0-or-later

package chatworkconnector

import (
	"context"

	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/event"

	"oncemsg/bridges/chatworkapi"
)

// backend is how a login talks to Chatwork. Logins from the website use
// webBackend, which speaks the web client's own protocol and hears about
// changes right away. Logins with an API token use apiBackend, which has
// to poll the public REST API.
//
// Methods return errors the connector can pass on to bridgev2 as they are:
// session errors wrap bridgev2.ErrNotLoggedIn, and refusals are already
// message statuses.
type backend interface {
	// run syncs the chats, then turns Chatwork's changes into remote
	// events until ctx ends. It sends the login's bridge states.
	run(ctx context.Context)
	// noteActivity says the user just did something in a chat.
	noteActivity()
	// capabilities are the room features chats of this backend have.
	capabilities() *event.RoomFeatures

	postMessage(ctx context.Context, roomID int64, body string) (messageID string, err error)
	editMessage(ctx context.Context, roomID int64, messageID, body string) error
	deleteMessage(ctx context.Context, roomID int64, messageID string) error
	// uploadFile sends a file with an optional message and returns the ID
	// of the message that holds it.
	uploadFile(ctx context.Context, roomID int64, file *outgoingFile) (messageID string, err error)
	// maxUploadSize is the largest file uploadFile takes.
	maxUploadSize() int64
	// markRead marks a room read up to a message (all of it without one).
	markRead(ctx context.Context, roomID int64, messageID string) error
	// markUnread marks a room unread from a message on.
	markUnread(ctx context.Context, roomID int64, messageID string) error

	// chatInfo returns a room and its members.
	chatInfo(ctx context.Context, roomID int64) (*chatworkapi.Room, []*chatworkapi.Member, error)
	fetchMessages(ctx context.Context, params bridgev2.FetchMessagesParams) (*bridgev2.FetchMessagesResponse, error)
	// downloadFile downloads a file sent in a room.
	downloadFile(ctx context.Context, roomID, fileID, maxSize int64) (*remoteFile, error)
	// download downloads an avatar or room icon.
	download(ctx context.Context, url string, maxSize int64) ([]byte, error)
}

// reactingBackend is a backend that can react to messages.
type reactingBackend interface {
	backend
	// setReaction adds or removes one of Chatwork's reactions.
	setReaction(ctx context.Context, roomID int64, messageID, reaction string, add bool) error
}

type outgoingFile struct {
	Name     string
	MimeType string
	Data     []byte
	// Caption is the message sent with the file, in Chatwork notation.
	Caption string
}

type remoteFile struct {
	Name string
	Data []byte
}
