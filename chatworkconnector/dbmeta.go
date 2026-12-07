// SPDX-License-Identifier: AGPL-3.0-or-later

package chatworkconnector

import (
	"maunium.net/go/mautrix/bridgev2/database"
)

type UserLoginMetadata struct {
	// Cookies are the www.chatwork.com session cookies of a login from the
	// website. Token is the account's API token of a login with one. A
	// login has one or the other; neither is ever logged.
	Cookies map[string]string `json:"cookies,omitempty"`
	Token   string            `json:"token,omitempty"`

	ChatworkID string `json:"chatwork_id,omitempty"`
	// MyRoomID is the account's own notes room ("My Chat").
	MyRoomID int64 `json:"my_room_id,omitempty"`
}

type GhostMetadata struct {
	ChatworkID string `json:"chatwork_id,omitempty"`
}

type PortalMetadata struct {
	RoomType string `json:"room_type,omitempty"`
}

type MessageMetadata struct {
	// BodyHash is a hash of the Chatwork body the part was last bridged
	// from, to tell edits from refetches. Empty means unknown: the next
	// fetch adopts the body without bridging an edit (used for files sent
	// from Matrix, whose body Chatwork writes).
	BodyHash string `json:"body_hash,omitempty"`
	// HasText is set on the part that holds the message's text.
	HasText bool `json:"has_text,omitempty"`
}

func (cc *ChatworkConnector) GetDBMetaTypes() database.MetaTypes {
	return database.MetaTypes{
		Portal: func() any {
			return &PortalMetadata{}
		},
		Ghost: func() any {
			return &GhostMetadata{}
		},
		Message: func() any {
			return &MessageMetadata{}
		},
		Reaction: nil,
		UserLogin: func() any {
			return &UserLoginMetadata{}
		},
	}
}
