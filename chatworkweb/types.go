// SPDX-License-Identifier: AGPL-3.0-or-later

package chatworkweb

import (
	"bytes"
	"encoding/json"
	"maps"
	"slices"
	"strconv"
)

// The gateway is PHP behind the scenes: the same field can come as a
// number or a string, an empty object comes as [], and flags are 0 and 1
// as often as booleans. These types take any of those.

// Str is a string the gateway may send as a number. null is "".
type Str string

func (s *Str) UnmarshalJSON(data []byte) error {
	data = bytes.TrimSpace(data)
	switch {
	case len(data) == 0 || bytes.Equal(data, []byte("null")):
		*s = ""
	case data[0] == '"':
		var v string
		if err := json.Unmarshal(data, &v); err != nil {
			return err
		}
		*s = Str(v)
	case bytes.Equal(data, []byte("true")), bytes.Equal(data, []byte("false")):
		*s = Str(data)
	default:
		var n json.Number
		if err := json.Unmarshal(data, &n); err != nil {
			return err
		}
		*s = Str(n.String())
	}
	return nil
}

func (s Str) String() string {
	return string(s)
}

// Int64 parses the string as an ID, or returns 0.
func (s Str) Int64() int64 {
	n, _ := strconv.ParseInt(string(s), 10, 64)
	return n
}

// Int is a number the gateway may send as a string, boolean or null.
type Int int64

func (i *Int) UnmarshalJSON(data []byte) error {
	var s Str
	if err := s.UnmarshalJSON(data); err != nil {
		return err
	}
	switch s {
	case "", "false":
		*i = 0
	case "true":
		*i = 1
	default:
		f, err := strconv.ParseFloat(string(s), 64)
		if err != nil {
			*i = 0
			return nil
		}
		*i = Int(f)
	}
	return nil
}

// Bool is a flag: true, 1, "1" or a non-empty object are true.
type Bool bool

func (b *Bool) UnmarshalJSON(data []byte) error {
	data = bytes.TrimSpace(data)
	switch {
	case len(data) == 0:
		*b = false
	case data[0] == '{' || data[0] == '[':
		var v []json.RawMessage
		if json.Unmarshal(data, &v) == nil {
			*b = len(v) > 0
			return nil
		}
		var m map[string]json.RawMessage
		if err := json.Unmarshal(data, &m); err != nil {
			return err
		}
		*b = len(m) > 0
	default:
		var s Str
		if err := s.UnmarshalJSON(data); err != nil {
			return err
		}
		*b = s != "" && s != "0" && s != "false"
	}
	return nil
}

// Map is an object keyed by ID, which is [] when empty.
type Map[V any] map[string]V

func (m *Map[V]) UnmarshalJSON(data []byte) error {
	data = bytes.TrimSpace(data)
	if len(data) == 0 || data[0] != '{' {
		var list []json.RawMessage
		if bytes.Equal(data, []byte("null")) || json.Unmarshal(data, &list) == nil && len(list) == 0 {
			*m = nil
			return nil
		}
	}
	var v map[string]V
	if err := json.Unmarshal(data, &v); err != nil {
		return err
	}
	*m = v
	return nil
}

// unmarshalObject decodes an object into v, and leaves v empty when the
// gateway sends [], null or false instead.
func unmarshalObject(data []byte, v any) error {
	data = bytes.TrimSpace(data)
	if len(data) == 0 || data[0] != '{' {
		return nil
	}
	return json.Unmarshal(data, v)
}

// Keys are the keys of an object like {"<id>":1}, or the items of a list.
type Keys []string

func (k *Keys) UnmarshalJSON(data []byte) error {
	data = bytes.TrimSpace(data)
	if len(data) > 0 && data[0] == '[' {
		var list []Str
		if err := json.Unmarshal(data, &list); err != nil {
			return err
		}
		*k = make(Keys, 0, len(list))
		for _, item := range list {
			*k = append(*k, item.String())
		}
		return nil
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(data, &m); err != nil {
		return err
	}
	*k = slices.Sorted(maps.Keys(m))
	return nil
}

// Room types (tp).
const (
	RoomTypeGroup  = 1
	RoomTypeDirect = 2
	RoomTypeMy     = 3
)

// Member roles in Room.Members.
const (
	RoleAdmin    = 1
	RoleMember   = 2
	RoleReadonly = 3
)

// RoomData is a room as the gateway sends it. Only the fields that changed
// or were asked for are there, so the client merges them into what it has.
type RoomData map[string]json.RawMessage

// Merge copies the room fields of other over rd. Messages and files are
// not room fields.
func (rd RoomData) Merge(other RoomData) {
	for key, value := range other {
		switch key {
		case "chat_list", "file_list", "message_limit_dat", "task_dat", "bookmark_list":
			continue
		}
		rd[key] = value
	}
}

// Room decodes the room.
func (rd RoomData) Room() *Room {
	data, _ := json.Marshal(map[string]json.RawMessage(rd))
	var room Room
	_ = json.Unmarshal(data, &room)
	return &room
}

// Room is a room's fields, with Chatwork's short keys.
type Room struct {
	Name *string `json:"n"`
	Type Int     `json:"tp"`
	// MessageNum and ReadNum count messages; their difference is unread.
	MessageNum Int `json:"c"`
	ReadNum    Int `json:"r"`
	MentionNum Int `json:"mn"`
	FileNum    Int `json:"f"`
	TaskNum    Int `json:"t"`
	Sticky     Int `json:"s"`
	Mute       Int `json:"mute"`
	// LastUpdate is when something last happened in the room.
	LastUpdate Int `json:"lt"`
	// MemberID is the account's membership in the room, which read takes.
	MemberID Str `json:"mid"`
	// Icon is a preset number (1 to 17) or an icon file.
	Icon        Str      `json:"ic"`
	Description *string  `json:"d"`
	Members     Map[Int] `json:"m"`

	Messages     []*Message   `json:"chat_list"`
	Files        []*File      `json:"file_list"`
	MessageLimit MessageLimit `json:"message_limit_dat"`
}

// Unread is how many messages are unread.
func (r *Room) Unread() int {
	return max(int(r.MessageNum-r.ReadNum), 0)
}

// MessageLimit lists messages the plan's history limit hides.
type MessageLimit struct {
	Unbrowsable []json.RawMessage `json:"unbrowsable_message_list"`
}

func (ml *MessageLimit) UnmarshalJSON(data []byte) error {
	type plain MessageLimit
	return unmarshalObject(data, (*plain)(ml))
}

// Account is a user, from contact_dat or get_account_info. The web client
// has accepted both the short and long field names.
type Account struct {
	AccountID    Str  `json:"aid"`
	ShortName    Str  `json:"nm"`
	LongName     Str  `json:"name"`
	ShortOrgName Str  `json:"onm"`
	LongOrgName  Str  `json:"orgname"`
	ShortAvatar  Str  `json:"av"`
	LongAvatar   Str  `json:"avid"`
	ChatworkID   Str  `json:"cwid"`
	Department   Str  `json:"dp"`
	Title        Str  `json:"tt"`
	OrgID        Str  `json:"gid"`
	DirectRoomID Str  `json:"rid"`
	MyChatRoomID Str  `json:"mrid"`
	Deleted      Bool `json:"is_deleted"`
}

func (a *Account) Name() string {
	return firstNonEmpty(a.ShortName, a.LongName)
}

func (a *Account) OrgName() string {
	return firstNonEmpty(a.ShortOrgName, a.LongOrgName)
}

func (a *Account) Avatar() string {
	return firstNonEmpty(a.ShortAvatar, a.LongAvatar)
}

func firstNonEmpty(values ...Str) string {
	for _, v := range values {
		if v != "" {
			return string(v)
		}
	}
	return ""
}

var defaultAvatarColors = []string{"blue", "green", "orange", "red", "violet", "yellow"}

// AvatarURL is where the web client loads the account's picture from.
func (a *Account) AvatarURL(cdnPath string) string {
	if av := a.Avatar(); av != "" {
		return cdnPath + "/avatar/" + av
	}
	if a.Deleted {
		return cdnPath + "/avatar/ico_avatar_notfound.png"
	}
	id := a.AccountID.Int64()
	return cdnPath + "/avatar/ico_default_" + defaultAvatarColors[(id%6+6)%6] + ".png"
}

var roomIconPresets = []string{
	"group", "check", "document", "meeting", "event", "project", "business", "study", "security",
	"star", "idea", "heart", "magcup", "beer", "music", "sports", "travel",
}

// RoomIconURL is where the web client loads a room icon from.
func RoomIconURL(cdnPath string, icon Str) string {
	if icon == "" {
		return ""
	}
	if n := icon.Int64(); n >= 1 && int(n) <= len(roomIconPresets) && strconv.FormatInt(n, 10) == string(icon) {
		return cdnPath + "/icon/ico_" + roomIconPresets[n-1] + ".png"
	}
	return cdnPath + "/icon/" + string(icon)
}

// Message is a chat message ("chat entry").
type Message struct {
	ID        Str `json:"id"`
	AccountID Str `json:"aid"`
	// Body is in Chatwork notation: "[deleted]" once deleted.
	Body string `json:"msg"`
	Type string `json:"type"`
	// SendTime and UpdateTime are unix seconds. UpdateTime is 0 until the
	// message is edited or deleted.
	SendTime   Int         `json:"tm"`
	UpdateTime Int         `json:"utm"`
	Index      Int         `json:"index"`
	Reactions  []*Reaction `json:"reactions"`
}

// Deleted reports whether the message was deleted.
func (m *Message) Deleted() bool {
	return m.Body == "[deleted]" || m.Body == "[deleted_by_admin]" || m.Type == "delete_message_type"
}

// Reaction is one reaction type on a message and who chose it. Each
// account has at most one reaction on a message.
type Reaction struct {
	Type     string `json:"reaction_type"`
	Accounts []struct {
		ID Str `json:"id"`
	} `json:"accounts"`
}

// File is a file sent in a room.
type File struct {
	ID        Str `json:"id"`
	AccountID Str `json:"aid"`
	RoomID    Str `json:"rid"`
	// MessageID is the message the file came with.
	MessageID Str `json:"cid"`
	Name      Str `json:"fn"`
	Size      Int `json:"fz"`
	Status    Str `json:"st"`
}

// PusherParams is the Pusher channel init_load gives.
type PusherParams struct {
	Key         string `json:"key"`
	Cluster     string `json:"cluster"`
	ChannelName string `json:"channel_name"`
	EventName   string `json:"event_name"`
}

// ReactionType is a reaction the account may use.
type ReactionType struct {
	Type    string `json:"type"`
	Caption string `json:"caption"`
	Status  string `json:"status"`
}
