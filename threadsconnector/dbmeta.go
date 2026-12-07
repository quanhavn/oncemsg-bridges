// SPDX-License-Identifier: AGPL-3.0-or-later

package threadsconnector

import (
	"go.mau.fi/util/jsontime"
	"maunium.net/go/mautrix/bridgev2/database"

	"go.mau.fi/mautrix-meta/pkg/messagix/cookies"
)

type UserLoginMetadata struct {
	Cookies *cookies.Cookies `json:"cookies,omitempty"`
	// FBID is the account's Threads fbid, which differs from the messaging
	// ID used as the login ID.
	FBID     string `json:"fbid,omitempty"`
	Username string `json:"username,omitempty"`

	SeqID   int64              `json:"seq_id,omitempty"`
	SeqIDTS jsontime.UnixMilli `json:"seq_id_ts,omitempty"`
}

type GhostMetadata struct {
	Username string `json:"username,omitempty"`
}

type PortalMetadata struct{}

type MessageMetadata struct{}

func (tc *ThreadsConnector) GetDBMetaTypes() database.MetaTypes {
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
