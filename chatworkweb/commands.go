// SPDX-License-Identifier: AGPL-3.0-or-later

package chatworkweb

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"
)

// The gateway commands the bridge uses, with the parameters the web client
// sends (see docs/chatwork-web-capture.md).

// InitLoad is the start-up state: rooms (without messages), contacts and
// the update cursor.
type InitLoad struct {
	LastID   Str           `json:"last_id"`
	Rooms    Map[RoomData] `json:"room_dat"`
	Contacts Map[*Account] `json:"contact_dat"`
	Pusher   PusherParams  `json:"pusher"`
	// ReactionTypes are the reactions the account can use.
	ReactionTypes []ReactionType `json:"reaction_types"`
}

func (c *Client) InitLoad(ctx context.Context) (*InitLoad, error) {
	var out InitLoad
	err := c.Call(ctx, "init_load", Form{
		Query: url.Values{"rid": {"0"}, "with_unconnected_in_organization": {"1"}},
		Body:  struct{}{},
	}, &out)
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// Update is what changed since a cursor.
type Update struct {
	LastID Str        `json:"last_id"`
	Info   UpdateInfo `json:"update_info"`
}

type UpdateInfo struct {
	Num     Int             `json:"num"`
	Rooms   Map[RoomUpdate] `json:"room"`
	Account AccountUpdate   `json:"account"`
	Contact ContactUpdate   `json:"contact"`
}

// AccountUpdate lists accounts whose profile changed.
type AccountUpdate struct {
	Changed Keys `json:"a"`
}

func (u *AccountUpdate) UnmarshalJSON(data []byte) error {
	type plain AccountUpdate
	return unmarshalObject(data, (*plain)(u))
}

// ContactUpdate is a change of the contact list.
type ContactUpdate struct {
	ListChanged Bool `json:"l"`
	Added       Keys `json:"a"`
}

func (u *ContactUpdate) UnmarshalJSON(data []byte) error {
	type plain ContactUpdate
	return unmarshalObject(data, (*plain)(u))
}

// RoomUpdate is what changed in a room.
type RoomUpdate struct {
	// Info means new messages or a change of the read count: ask
	// get_room_info.
	Info        Bool `json:"i"`
	Personal    Bool `json:"p"`
	Members     Bool `json:"m"`
	Description Bool `json:"d"`
	Added       Bool `json:"a"`
	Removed     Bool `json:"rd"`
	LastUpdate  Int  `json:"lt"`
	// Edited, Deleted and Reacted are message IDs.
	Edited  Keys `json:"ce"`
	Deleted Keys `json:"cd"`
	Reacted Keys `json:"reaction"`
}

// GetUpdate returns what changed since the cursor (from InitLoad or the
// previous update).
func (c *Client) GetUpdate(ctx context.Context, lastID string) (*Update, error) {
	var out Update
	err := c.Call(ctx, "get_update", Form{
		Query: url.Values{
			"account_id": {c.MyID()},
			"last_id":    {lastID},
			"ver":        {c.ClientVer()},
			"new":        {"1"},
		},
		Body: struct{}{},
	}, &out)
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// RoomCursor is what the client has of a room, so get_room_info returns
// only the messages after it.
type RoomCursor struct {
	MessageNum    int    `json:"c"`
	Unread        int    `json:"u"`
	LastMessageID string `json:"l"`
	LastUpdate    int64  `json:"t"`
	IgnoreFiles   int    `json:"force_ignore_files"`
	GetUnread     int    `json:"get_unread,omitempty"`
}

// RoomInfoRequest asks for new messages (Info) and room details.
type RoomInfoRequest struct {
	Info        map[string]RoomCursor
	Personal    []string
	Members     []string
	Description []string
}

// GetRoomInfo returns rooms with what was asked: new messages in
// chat_list for Info rooms, and members or descriptions.
func (c *Client) GetRoomInfo(ctx context.Context, req RoomInfoRequest) (Map[RoomData], error) {
	info := req.Info
	if info == nil {
		info = map[string]RoomCursor{}
	}
	for rid, cursor := range info {
		cursor.MessageNum = max(cursor.MessageNum, 1)
		cursor.IgnoreFiles = 1
		if cursor.Unread > 0 && cursor.LastMessageID == "" {
			cursor.GetUnread = 1
		}
		info[rid] = cursor
	}
	body := map[string]any{
		"i":    info,
		"p":    nonNil(req.Personal),
		"m":    nonNil(req.Members),
		"d":    nonNil(req.Description),
		"t":    map[string]int{},
		"team": []string{},
		"type": "",
	}
	var out struct {
		Rooms Map[RoomData] `json:"room_dat"`
	}
	err := c.Call(ctx, "get_room_info", Form{
		Query: url.Values{"rid": {"0"}, "load_file_version": {"2"}},
		Body:  body,
	}, &out)
	if err != nil {
		return nil, err
	}
	return out.Rooms, nil
}

func nonNil(list []string) []string {
	if list == nil {
		return []string{}
	}
	return list
}

// MessageLink is a message in a room.
type MessageLink struct {
	RoomID    int64
	MessageID string
}

// GetMessages returns messages by room and ID, for edits and reactions.
func (c *Client) GetMessages(ctx context.Context, links []MessageLink) (Map[Map[*Message]], error) {
	parts := make([]string, 0, len(links))
	for _, link := range links {
		parts = append(parts, strconv.FormatInt(link.RoomID, 10)+"-"+link.MessageID)
	}
	var out struct {
		Messages Map[Map[*Message]] `json:"message_dat"`
	}
	err := c.Call(ctx, "get_message", Form{
		Query: url.Values{"mlink": {strings.Join(parts, ",")}},
		Body:  struct{}{},
	}, &out)
	if err != nil {
		return nil, err
	}
	return out.Messages, nil
}

// ChatPage is a page of a room's messages.
type ChatPage struct {
	Messages     []*Message   `json:"chat_list"`
	MessageLimit MessageLimit `json:"message_limit_dat"`
	Description  *string      `json:"description"`
}

// LoadChat returns the latest messages of a room, as when it's opened.
func (c *Client) LoadChat(ctx context.Context, roomID int64, unread int) (*ChatPage, error) {
	var out ChatPage
	err := c.Call(ctx, "load_chat", Form{
		Query: url.Values{
			"room_id":      {strconv.FormatInt(roomID, 10)},
			"last_chat_id": {"0"},
			"unread_num":   {strconv.Itoa(unread)},
			"bookmark":     {"1"},
			"desc":         {"1"},
		},
		Body: map[string]string{"load_file_version": "2"},
	}, &out)
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// LoadOldChat returns the messages before one, newest first.
func (c *Client) LoadOldChat(ctx context.Context, roomID int64, firstMessageID string) (*ChatPage, error) {
	var out ChatPage
	err := c.Call(ctx, "load_old_chat", Form{
		Query: url.Values{
			"room_id":       {strconv.FormatInt(roomID, 10)},
			"first_chat_id": {firstMessageID},
		},
		Body: struct{}{},
	}, &out)
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// SendChat posts a message and returns its ID.
func (c *Client) SendChat(ctx context.Context, roomID int64, text string) (string, error) {
	var out struct {
		MessageID Str `json:"new_message_id"`
	}
	err := c.Call(ctx, "send_chat", Form{
		Query: url.Values{"room_id": {strconv.FormatInt(roomID, 10)}, "read": {"1"}},
		Body:  map[string]string{"text": text},
	}, &out)
	if err != nil {
		return "", err
	}
	if out.MessageID == "" {
		return "", fmt.Errorf("chatwork: send_chat: no message ID in the result")
	}
	return out.MessageID.String(), nil
}

// EditChat replaces the text of one of the account's messages.
func (c *Client) EditChat(ctx context.Context, roomID int64, messageID, text string) error {
	return c.Call(ctx, "send_chat", Form{
		Query: url.Values{"room_id": {strconv.FormatInt(roomID, 10)}, "edit_id": {messageID}, "read": {"1"}},
		Body:  map[string]string{"text": text},
	}, nil)
}

// DeleteChat deletes one of the account's messages.
func (c *Client) DeleteChat(ctx context.Context, roomID int64, messageID string) error {
	return c.Call(ctx, "delete_chat", Form{
		Query: url.Values{"chat_id": {messageID}, "room_id": {strconv.FormatInt(roomID, 10)}},
		Body:  struct{}{},
	}, nil)
}

// ReadResult is the room's read state after Read.
type ReadResult struct {
	ReadNum    Int `json:"read_num"`
	MentionNum Int `json:"mention_num"`
}

// Read marks a room read up to a message (all of it without one), or with
// unread, unread from that message on. memberID is the room's "mid": the
// account's membership in it, not the account ID (Chatwork answers
// "no_member" to that).
func (c *Client) Read(ctx context.Context, roomID int64, memberID, messageID string, unread bool) (*ReadResult, error) {
	if memberID == "" {
		return nil, errors.New("chatwork: read: no member ID for the room")
	}
	query := url.Values{
		"room_id": {strconv.FormatInt(roomID, 10)},
		"mid":     {memberID},
		"unread":  {"0"},
	}
	if messageID != "" {
		query.Set("last_chat_id", messageID)
	}
	if unread {
		query.Set("unread", "1")
	}
	var out ReadResult
	if err := c.Call(ctx, "read", Form{Query: query, Body: struct{}{}}, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// SetReaction sets the account's reaction on a message, replacing the one
// it had.
func (c *Client) SetReaction(ctx context.Context, roomID int64, messageID, reactionType string) error {
	return c.reaction(ctx, "set_reaction", roomID, messageID, map[string][]string{"reaction_type": {reactionType}})
}

// UnsetReaction removes the account's reaction from a message.
func (c *Client) UnsetReaction(ctx context.Context, roomID int64, messageID string) error {
	return c.reaction(ctx, "unset_reaction", roomID, messageID, struct{}{})
}

func (c *Client) reaction(ctx context.Context, cmd string, roomID int64, messageID string, body any) error {
	var out json.RawMessage
	err := c.Call(ctx, cmd, Form{
		Query: url.Values{"room_id": {strconv.FormatInt(roomID, 10)}, "message_id": {messageID}},
		Body:  body,
	}, &out)
	if err != nil {
		return err
	}
	// Success is an empty list; a refusal is {"error": "<code>"}.
	if code := resultError(out); code != "" {
		return &GatewayError{Command: cmd, Code: code}
	}
	return nil
}

// GetAccountInfo returns the profiles of accounts.
func (c *Client) GetAccountInfo(ctx context.Context, accountIDs []string) (Map[*Account], error) {
	ids := make([]int64, 0, len(accountIDs))
	for _, id := range accountIDs {
		if n, err := strconv.ParseInt(id, 10, 64); err == nil {
			ids = append(ids, n)
		}
	}
	var out struct {
		Accounts Map[*Account] `json:"account_dat"`
	}
	err := c.Call(ctx, "get_account_info", Form{
		Body: map[string]any{"aid": ids, "get_private_data": 0},
	}, &out)
	if err != nil {
		return nil, err
	}
	return out.Accounts, nil
}

// GetContactList returns the account's contacts.
func (c *Client) GetContactList(ctx context.Context) (Map[*Account], error) {
	var out struct {
		Contacts Map[*Account] `json:"contact_dat"`
	}
	if err := c.Call(ctx, "get_contact_list", Form{Body: struct{}{}}, &out); err != nil {
		return nil, err
	}
	return out.Contacts, nil
}

// PusherAuth signs a subscription to the account's private channel.
func (c *Client) PusherAuth(ctx context.Context, socketID, channel string) (string, error) {
	var out struct {
		Auth string `json:"auth"`
	}
	err := c.Call(ctx, "get_pusher_auth", Form{
		Query: url.Values{"socket_id": {socketID}, "channel_name": {channel}},
		Body:  struct{}{},
	}, &out)
	if err != nil {
		return "", err
	}
	if out.Auth == "" {
		return "", fmt.Errorf("chatwork: get_pusher_auth: no signature in the result")
	}
	return out.Auth, nil
}

// GetFile returns a file's details.
func (c *Client) GetFile(ctx context.Context, fileID int64) (*File, error) {
	var out struct {
		Files Map[*File] `json:"file_dat"`
	}
	id := strconv.FormatInt(fileID, 10)
	err := c.Call(ctx, "get_file", Form{
		Query: url.Values{"file_id[]": {id}},
		Body:  struct{}{},
	}, &out)
	if err != nil {
		return nil, err
	}
	file := out.Files[id]
	if file == nil {
		return nil, fmt.Errorf("chatwork: get_file: file %s not in the result", id)
	}
	return file, nil
}
