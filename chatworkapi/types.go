// SPDX-License-Identifier: AGPL-3.0-or-later

package chatworkapi

import (
	"bytes"
	"encoding/json"
	"strconv"
)

// Room types as GET /rooms reports them.
const (
	RoomTypeMy     = "my"     // the account's own notes room
	RoomTypeDirect = "direct" // a one-to-one chat
	RoomTypeGroup  = "group"
)

// Member roles in a room.
const (
	RoleAdmin    = "admin"
	RoleMember   = "member"
	RoleReadonly = "readonly"
)

// FlexString decodes a JSON string or number into a string. Message IDs are
// documented as strings, but IDs this long are easy to mistype as numbers on
// the server side, so both are accepted.
type FlexString string

func (fs *FlexString) UnmarshalJSON(data []byte) error {
	data = bytes.TrimSpace(data)
	if len(data) > 0 && data[0] == '"' {
		var s string
		if err := json.Unmarshal(data, &s); err != nil {
			return err
		}
		*fs = FlexString(s)
		return nil
	}
	if bytes.Equal(data, []byte("null")) {
		*fs = ""
		return nil
	}
	var n json.Number
	if err := json.Unmarshal(data, &n); err != nil {
		return err
	}
	*fs = FlexString(n.String())
	return nil
}

func (fs FlexString) String() string {
	return string(fs)
}

// Me is GET /me: the account the token belongs to.
type Me struct {
	AccountID        int64  `json:"account_id"`
	RoomID           int64  `json:"room_id"`
	Name             string `json:"name"`
	ChatworkID       string `json:"chatwork_id"`
	OrganizationID   int64  `json:"organization_id"`
	OrganizationName string `json:"organization_name"`
	Department       string `json:"department"`
	Title            string `json:"title"`
	URL              string `json:"url"`
	Introduction     string `json:"introduction"`
	Mail             string `json:"mail"`
	AvatarImageURL   string `json:"avatar_image_url"`
	LoginMail        string `json:"login_mail"`
}

// Room is an item of GET /rooms, or GET /rooms/{room_id} (which adds the
// description).
type Room struct {
	RoomID         int64  `json:"room_id"`
	Name           string `json:"name"`
	Type           string `json:"type"`
	Role           string `json:"role"`
	Sticky         bool   `json:"sticky"`
	UnreadNum      int    `json:"unread_num"`
	MentionNum     int    `json:"mention_num"`
	MytaskNum      int    `json:"mytask_num"`
	MessageNum     int    `json:"message_num"`
	FileNum        int    `json:"file_num"`
	TaskNum        int    `json:"task_num"`
	IconPath       string `json:"icon_path"`
	LastUpdateTime int64  `json:"last_update_time"`
	Description    string `json:"description,omitempty"`
}

// Member is an item of GET /rooms/{room_id}/members.
type Member struct {
	AccountID        int64  `json:"account_id"`
	Role             string `json:"role"`
	Name             string `json:"name"`
	ChatworkID       string `json:"chatwork_id"`
	OrganizationID   int64  `json:"organization_id"`
	OrganizationName string `json:"organization_name"`
	Department       string `json:"department"`
	AvatarImageURL   string `json:"avatar_image_url"`
}

// Contact is an item of GET /contacts. RoomID is the direct chat with them.
type Contact struct {
	AccountID        int64  `json:"account_id"`
	RoomID           int64  `json:"room_id"`
	Name             string `json:"name"`
	ChatworkID       string `json:"chatwork_id"`
	OrganizationID   int64  `json:"organization_id"`
	OrganizationName string `json:"organization_name"`
	Department       string `json:"department"`
	AvatarImageURL   string `json:"avatar_image_url"`
}

// Account is the sender of a message or the uploader of a file.
type Account struct {
	AccountID      int64  `json:"account_id"`
	Name           string `json:"name"`
	AvatarImageURL string `json:"avatar_image_url"`
}

// Message is a chat message. UpdateTime is 0 until the message is edited.
type Message struct {
	MessageID  FlexString `json:"message_id"`
	Account    Account    `json:"account"`
	Body       string     `json:"body"`
	SendTime   int64      `json:"send_time"`
	UpdateTime int64      `json:"update_time"`
}

// File is GET /rooms/{room_id}/files/{file_id}. DownloadURL is set only when
// it was asked for, and is valid for 30 seconds.
type File struct {
	FileID      int64      `json:"file_id"`
	Account     Account    `json:"account"`
	MessageID   FlexString `json:"message_id"`
	Filename    string     `json:"filename"`
	Filesize    int64      `json:"filesize"`
	UploadTime  int64      `json:"upload_time"`
	DownloadURL string     `json:"download_url,omitempty"`
}

// UnreadStatus is what marking a room read or unread returns.
type UnreadStatus struct {
	UnreadNum  int `json:"unread_num"`
	MentionNum int `json:"mention_num"`
}

type postMessageResponse struct {
	MessageID FlexString `json:"message_id"`
}

type uploadFileResponse struct {
	FileID int64 `json:"file_id"`
}

// FormatID formats an account or room ID.
func FormatID(id int64) string {
	return strconv.FormatInt(id, 10)
}

// ParseID parses an account or room ID.
func ParseID(id string) (int64, error) {
	return strconv.ParseInt(id, 10, 64)
}
