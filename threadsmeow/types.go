// SPDX-License-Identifier: AGPL-3.0-or-later

package threadsmeow

import (
	"bytes"
	"encoding/json"
	"strconv"
	"strings"
	"time"
)

// FlexString accepts a JSON string or number; Threads sends IDs both ways.
type FlexString string

func (f *FlexString) UnmarshalJSON(data []byte) error {
	data = bytes.TrimSpace(data)
	if len(data) == 0 || bytes.Equal(data, []byte("null")) {
		*f = ""
		return nil
	}
	if data[0] == '"' {
		var s string
		if err := json.Unmarshal(data, &s); err != nil {
			return err
		}
		*f = FlexString(s)
		return nil
	}
	*f = FlexString(data)
	return nil
}

func (f FlexString) String() string { return string(f) }

func (f FlexString) Int64() int64 {
	i, _ := strconv.ParseInt(string(f), 10, 64)
	return i
}

// FlexInt accepts a JSON number or a numeric string.
type FlexInt int64

func (f *FlexInt) UnmarshalJSON(data []byte) error {
	data = bytes.TrimSpace(data)
	if len(data) == 0 || bytes.Equal(data, []byte("null")) {
		*f = 0
		return nil
	}
	if data[0] == '"' {
		var s string
		if err := json.Unmarshal(data, &s); err != nil {
			return err
		}
		if s == "" {
			*f = 0
			return nil
		}
		i, err := strconv.ParseInt(s, 10, 64)
		if err != nil {
			fl, ferr := strconv.ParseFloat(s, 64)
			if ferr != nil {
				return err
			}
			i = int64(fl)
		}
		*f = FlexInt(i)
		return nil
	}
	var n json.Number
	if err := json.Unmarshal(data, &n); err != nil {
		return err
	}
	i, err := n.Int64()
	if err != nil {
		fl, ferr := n.Float64()
		if ferr != nil {
			return err
		}
		i = int64(fl)
	}
	*f = FlexInt(i)
	return nil
}

// Time reads the value as Unix milliseconds.
func (f FlexInt) Time() time.Time {
	if f <= 0 {
		return time.Time{}
	}
	return time.UnixMilli(int64(f))
}

// Viewer is the signed-in account, from the BarcelonaSharedData define.
type Viewer struct {
	FBID                     FlexString `json:"fbid"`
	ID                       FlexString `json:"id"`
	InteropMessagingUserFBID FlexString `json:"interop_messaging_user_fbid"`
	Username                 string     `json:"username"`
	FullName                 string     `json:"full_name"`
	ProfilePictureURL        string     `json:"profile_picture_url"`
}

// MessagingID is the ID used for this account in DMs (sender and member IDs).
func (v *Viewer) MessagingID() string {
	if v == nil {
		return ""
	}
	if v.InteropMessagingUserFBID != "" {
		return v.InteropMessagingUserFBID.String()
	}
	return v.FBID.String()
}

// DisplayName returns the best human-readable name.
func (v *Viewer) DisplayName() string {
	if v == nil {
		return ""
	}
	if v.FullName != "" {
		return v.FullName
	}
	return v.Username
}

type barcelonaSharedData struct {
	DeviceID string  `json:"device_id"`
	Viewer   *Viewer `json:"viewer"`
}

// User is a DM participant (a member's as_micg_interface, or a message sender).
type User struct {
	Typename           string     `json:"__typename"`
	ID                 FlexString `json:"id"`
	IGID               FlexString `json:"igid"`
	Name               string     `json:"name"`
	Username           string     `json:"username"`
	ProfilePicURI      string     `json:"profile_pic_uri"`
	IsVerified         bool       `json:"is_verified"`
	Blocking           bool       `json:"blocking"`
	ReachabilityStatus string     `json:"reachability_status"`
}

type Member struct {
	Typename string     `json:"__typename"`
	ID       FlexString `json:"id"`
	User     *User      `json:"as_micg_interface"`
}

// GetUser returns the member's user data, filling the ID from the node when needed.
func (m *Member) GetUser() *User {
	if m == nil {
		return nil
	}
	if m.User == nil {
		return &User{ID: m.ID}
	}
	if m.User.ID == "" {
		m.User.ID = m.ID
	}
	return m.User
}

type MemberList struct {
	Count int       `json:"count"`
	Nodes []*Member `json:"nodes"`
}

type PageInfo struct {
	EndCursor       *string `json:"end_cursor"`
	HasNextPage     bool    `json:"has_next_page"`
	HasPreviousPage bool    `json:"has_previous_page"`
	StartCursor     *string `json:"start_cursor"`
}

type ReadReceipt struct {
	ParticipantFBID      FlexString `json:"participant_fbid"`
	WatermarkTimestampMS FlexInt    `json:"watermark_timestamp_ms"`
}

type SnippetActivity struct {
	ActorFBID       FlexString `json:"actor_fbid"`
	TargetMessageID string     `json:"target_message_id"`
	TimestampMS     FlexInt    `json:"timestamp_ms"`
	Type            string     `json:"type"`
}

type ThreadInfo struct {
	Typename         string           `json:"__typename"`
	ID               FlexString       `json:"id"`
	ParticipantFBIDs []FlexString     `json:"participant_fbids"`
	Folder           string           `json:"folder"`
	ThreadType       string           `json:"thread_type"`
	ThreadName       string           `json:"thread_name"`
	Name             string           `json:"name"`
	MuteUntilMS      FlexInt          `json:"mute_until_ms"`
	TimestampMS      FlexInt          `json:"timestamp_ms"`
	ReadReceipts     []ReadReceipt    `json:"read_receipts"`
	IsUnread         bool             `json:"is_unread"`
	LatestSnippet    *SnippetActivity `json:"latest_snippet_activity_context"`
}

type MessageEdge struct {
	Node   *Message `json:"node"`
	Cursor string   `json:"cursor"`
}

type MessageConnection struct {
	Edges    []*MessageEdge `json:"edges"`
	PageInfo PageInfo       `json:"page_info"`
}

// Thread is a SlideThread node from the mailbox or a thread query.
type Thread struct {
	Typename     string             `json:"__typename"`
	ID           FlexString         `json:"id"`
	Info         *ThreadInfo        `json:"as_micg_interface"`
	Members      *MemberList        `json:"members"`
	Participants *MemberList        `json:"participants"`
	Messages     *MessageConnection `json:"messages"`
}

// ThreadFBID returns the thread ID used by every messaging call.
func (t *Thread) ThreadFBID() string {
	if t == nil {
		return ""
	}
	if t.ID != "" {
		return t.ID.String()
	}
	if t.Info != nil {
		return t.Info.ID.String()
	}
	return ""
}

// IsGroup reports whether the thread is a group chat.
func (t *Thread) IsGroup() bool {
	if t == nil || t.Info == nil {
		return false
	}
	tt := strings.ToUpper(t.Info.ThreadType)
	return strings.Contains(tt, "GROUP") || strings.Contains(t.Info.Typename, "Group")
}

// AllMembers returns the members, falling back to participants.
func (t *Thread) AllMembers() []*User {
	if t == nil {
		return nil
	}
	var list *MemberList
	if t.Members != nil && len(t.Members.Nodes) > 0 {
		list = t.Members
	} else {
		list = t.Participants
	}
	if list == nil {
		return nil
	}
	out := make([]*User, 0, len(list.Nodes))
	for _, m := range list.Nodes {
		if u := m.GetUser(); u != nil && u.ID != "" {
			out = append(out, u)
		}
	}
	return out
}

// Message is a SlideMessage node.
type Message struct {
	Typename    string        `json:"__typename"`
	ID          string        `json:"id"`
	ContentType string        `json:"content_type"`
	Inner       *MessageInner `json:"as_micg_interface"`
}

// Data returns the message's fields; the node is unusable without them.
func (m *Message) Data() *MessageInner {
	if m == nil {
		return nil
	}
	return m.Inner
}

// MessageID returns the mid.$… ID.
func (m *Message) MessageID() string {
	if m == nil {
		return ""
	}
	if m.Inner != nil && m.Inner.MessageID != "" {
		return m.Inner.MessageID
	}
	if m.Inner != nil && m.Inner.ID != "" {
		return m.Inner.ID
	}
	return m.ID
}

type MessageInner struct {
	Typename           string             `json:"__typename"`
	ID                 string             `json:"id"`
	MessageID          string             `json:"message_id"`
	ThreadFBID         FlexString         `json:"thread_fbid"`
	SenderFBID         FlexString         `json:"sender_fbid"`
	Sender             *User              `json:"sender"`
	TimestampMS        FlexInt            `json:"timestamp_ms"`
	OfflineThreadingID FlexString         `json:"offline_threading_id"`
	IsForwarded        bool               `json:"is_forwarded"`
	EditHistory        []EditHistoryEntry `json:"msg_edit_history"`
	RepliedToMessage   *RepliedMessage    `json:"replied_to_message"`
	Reactions          []*Reaction        `json:"reactions"`
	Content            *MessageContent    `json:"content"`
}

type EditHistoryEntry struct {
	Body        string  `json:"body"`
	TextBody    string  `json:"text_body"`
	TimestampMS FlexInt `json:"timestamp_ms"`
}

func (e *EditHistoryEntry) Text() string {
	if e == nil {
		return ""
	}
	if e.Body != "" {
		return e.Body
	}
	return e.TextBody
}

// RepliedMessage is the replied_to_message field; only its ID is used.
type RepliedMessage struct {
	ID        string `json:"id"`
	MessageID string `json:"message_id"`
	Inner     *struct {
		ID        string `json:"id"`
		MessageID string `json:"message_id"`
	} `json:"as_micg_interface"`
}

func (r *RepliedMessage) GetID() string {
	if r == nil {
		return ""
	}
	if r.MessageID != "" {
		return r.MessageID
	}
	if r.Inner != nil {
		if r.Inner.MessageID != "" {
			return r.Inner.MessageID
		}
		if r.Inner.ID != "" {
			return r.Inner.ID
		}
	}
	return r.ID
}

type Reaction struct {
	Reaction            string     `json:"reaction"`
	SenderFBID          FlexString `json:"sender_fbid"`
	ReactionTimestampMS FlexInt    `json:"reaction_timestamp_ms"`
}

// Attachment covers MessageImageAttachment, MessageVideoAttachment and AnimatedImage.
type Attachment struct {
	Typename       string     `json:"__typename"`
	AttachmentType string     `json:"attachment_type"`
	AttachmentFBID FlexString `json:"attachment_fbid"`
	CDNURL         string     `json:"attachment_cdn_url"`
	CDNFallbackURL string     `json:"attachment_cdn_fallback_url"`
	MP4URL         string     `json:"attachment_mp4_url"`
	WebPURL        string     `json:"attachment_webp_url"`
	PreviewURL     string     `json:"preview_cdn_url"`
	Width          FlexInt    `json:"width"`
	Height         FlexInt    `json:"height"`
	PreviewWidth   FlexInt    `json:"preview_width"`
	PreviewHeight  FlexInt    `json:"preview_height"`
	IsSticker      bool       `json:"is_sticker"`
}

// IsVideo reports whether the attachment is a video.
func (a *Attachment) IsVideo() bool {
	return strings.Contains(a.Typename, "Video") || strings.EqualFold(a.AttachmentType, "VIDEO")
}

type XMAImage struct {
	URL string `json:"url"`
}

type XMA struct {
	Typename        string    `json:"__typename"`
	CaptionBodyText string    `json:"caption_body_text"`
	HeaderTitleText string    `json:"header_title_text"`
	SubtitleText    string    `json:"subtitle_text"`
	TitleText       string    `json:"title_text"`
	TargetURL       string    `json:"target_url"`
	PreviewImage    *XMAImage `json:"preview_image"`
}

type ContentRef struct {
	MediaIGID       FlexString `json:"media_igid"`
	OwnerIGID       FlexString `json:"owner_igid"`
	CompoundMediaID string     `json:"compound_media_id"`
}

// MessageContent is the content union (THMessageTextContent, THMessageImagesContent, …).
type MessageContent struct {
	Typename                 string          `json:"__typename"`
	TextBody                 string          `json:"text_body"`
	XMATextBody              string          `json:"xma_text_body"`
	Placeholder              json.RawMessage `json:"placeholder"`
	Images                   []*Attachment   `json:"images"`
	Videos                   []*Attachment   `json:"videos"`
	OrderedImagesVideos      []*Attachment   `json:"ordered_images_videos"`
	AnimatedMedia            []*Attachment   `json:"animated_media"`
	XMA                      *XMA            `json:"xma"`
	ThreadsPostJSON          string          `json:"threads_post_json"`
	ThreadsPostShareTextBody string          `json:"threads_post_share_text_body"`
	ThreadsPostTextBody      string          `json:"threads_post_text_body"`
	ShareContext             string          `json:"text_post_app_share_context"`
	ContentRef               *ContentRef     `json:"content_ref"`
}

// Media returns all media attachments in display order.
func (c *MessageContent) Media() []*Attachment {
	if c == nil {
		return nil
	}
	if len(c.OrderedImagesVideos) > 0 {
		return c.OrderedImagesVideos
	}
	out := make([]*Attachment, 0, len(c.Images)+len(c.Videos)+len(c.AnimatedMedia))
	out = append(out, c.Images...)
	out = append(out, c.Videos...)
	out = append(out, c.AnimatedMedia...)
	return out
}

// PlaceholderText extracts readable text from the placeholder field, if any.
func (c *MessageContent) PlaceholderText() string {
	if c == nil || len(c.Placeholder) == 0 || bytes.Equal(c.Placeholder, []byte("null")) {
		return ""
	}
	var s string
	if json.Unmarshal(c.Placeholder, &s) == nil {
		return s
	}
	var obj map[string]any
	if json.Unmarshal(c.Placeholder, &obj) == nil {
		for _, key := range []string{"text", "title", "body", "message"} {
			if v, ok := obj[key].(string); ok && v != "" {
				return v
			}
		}
	}
	return ""
}

// ThreadsPost is the subset of threads_post_json used to link a shared post.
type ThreadsPost struct {
	Code    string `json:"code"`
	Caption *struct {
		Text string `json:"text"`
	} `json:"caption"`
	User *struct {
		Username string `json:"username"`
	} `json:"user"`
}

// SharedPost parses threads_post_json; it returns nil when absent or invalid.
func (c *MessageContent) SharedPost() *ThreadsPost {
	if c == nil || c.ThreadsPostJSON == "" {
		return nil
	}
	var post ThreadsPost
	if json.Unmarshal([]byte(c.ThreadsPostJSON), &post) != nil {
		return nil
	}
	return &post
}

type ThreadEdge struct {
	Node   *Thread `json:"node"`
	Cursor string  `json:"cursor"`
}

type ThreadConnection struct {
	Edges    []*ThreadEdge `json:"edges"`
	PageInfo PageInfo      `json:"page_info"`
}

type Mailbox struct {
	ID              FlexString        `json:"id"`
	IrisSeqID       FlexInt           `json:"iris_inactive_subscription_uq_seq_id"`
	ThreadsByFolder *ThreadConnection `json:"threads_by_folder"`
}

type mailboxResponse struct {
	Mailbox      *Mailbox `json:"get_slide_mailbox_for_iris_subscription"`
	FetchMailbox *Mailbox `json:"fetch__SlideMailbox"`
}

type threadResponse struct {
	Thread      *Thread `json:"get_slide_thread"`
	FetchThread *Thread `json:"fetch__SlideThread"`
}

// Delta is one entry of slide_delta_processor. Only the fields the bridge
// reads are declared; the rest stays in Raw.
type Delta struct {
	Typename           string            `json:"__typename"`
	UQSeqID            FlexInt           `json:"uq_seq_id"`
	ThreadFBID         FlexString        `json:"thread_fbid"`
	OfflineThreadingID FlexString        `json:"offline_threading_id"`
	Message            *Message          `json:"message"`
	MessageID          string            `json:"message_id"`
	Reaction           *Reaction         `json:"reaction"`
	ReadReceipt        *ReadReceipt      `json:"read_receipt"`
	EditEntry          *EditHistoryEntry `json:"slide_edit_history_entry"`
	TextBody           string            `json:"text_body"`
	MuteUntilTimeMS    FlexInt           `json:"mute_until_time_ms"`
	IsMutedNow         bool              `json:"is_muted_now"`
	ReadTimestampMS    FlexInt           `json:"read_timestamp_ms"`
	MarkedAsUnread     bool              `json:"marked_as_unread"`
	ThreadName         string            `json:"thread_name"`
	Folder             string            `json:"folder"`

	Raw json.RawMessage `json:"-"`
}

type rawDelta Delta

func (d *Delta) UnmarshalJSON(data []byte) error {
	if err := json.Unmarshal(data, (*rawDelta)(d)); err != nil {
		return err
	}
	d.Raw = bytes.Clone(data)
	return nil
}

// GetThreadFBID returns the delta's thread, reading it from the message when needed.
func (d *Delta) GetThreadFBID() string {
	if d.ThreadFBID != "" {
		return d.ThreadFBID.String()
	}
	if d.Message != nil && d.Message.Inner != nil {
		return d.Message.Inner.ThreadFBID.String()
	}
	return ""
}

type deltaWrapper struct {
	Data struct {
		SlideDeltaProcessor []*Delta `json:"slide_delta_processor"`
	} `json:"data"`
}

// ParseDeltaPayload parses a delta operation's JSON, which is either one
// {"data":…} object (seen on threads.com) or an array of them (Instagram).
func ParseDeltaPayload(data []byte) ([]*Delta, error) {
	data = bytes.TrimSpace(data)
	var wrappers []*deltaWrapper
	if len(data) > 0 && data[0] == '[' {
		if err := json.Unmarshal(data, &wrappers); err != nil {
			return nil, err
		}
	} else {
		var single deltaWrapper
		if err := json.Unmarshal(data, &single); err != nil {
			return nil, err
		}
		wrappers = []*deltaWrapper{&single}
	}
	var out []*Delta
	for _, w := range wrappers {
		if w != nil {
			out = append(out, w.Data.SlideDeltaProcessor...)
		}
	}
	return out, nil
}

// Delta type names handled by the bridge. They're shared with Instagram's
// Slide stack, so names seen there are accepted too.
const (
	DeltaNewMessage     = "SlideUQPPNewMessage"
	DeltaNewRavenMsg    = "SlideUQPPNewRavenMessage"
	DeltaAdminMessage   = "SlideUQPPAdminTextMessage"
	DeltaIGMarkUnread   = "SlideUQPPIGMarkThreadUnread"
	DeltaThreadFolder   = "SlideUQPPUpdateThreadFolder"
	DeltaThreadName     = "SlideUQPPThreadName"
	DeltaThreadImage    = "SlideUQPPThreadImage"
	DeltaParticipantsIn = "SlideUQPPParticipantsAddedToGroupThread"
	DeltaParticipantOut = "SlideUQPPParticipantLeftGroupThread"
	DeltaCreateReaction = "SlideUQPPCreateReaction"
	DeltaDeleteReaction = "SlideUQPPDeleteReaction"
	DeltaEditMessage    = "SlideUQPPEditMessage"
	DeltaDeleteMessage  = "SlideUQPPDeleteMessage"
	DeltaMarkRead       = "SlideUQPPMarkRead"
	DeltaMarkUnread     = "SlideUQPPMarkUnread"
	DeltaReadReceipt    = "SlideUQPPReadReceipt"
	DeltaDeleteThread   = "SlideUQPPDeleteThread"
	DeltaMuteSettings   = "SlideUQPPChangeMuteSettings"
)

// Event is anything the client passes to its event handler.
type Event interface{ isEvent() }

func (*Delta) isEvent()              {}
func (*Connected) isEvent()          {}
func (*Disconnected) isEvent()       {}
func (*ResnapshotRequired) isEvent() {}
func (*SeqIDUpdate) isEvent()        {}
func (*AuthError) isEvent()          {}

type Connected struct {
	LatestSeqID     int64
	SubscribedSeqID int64
}

type Disconnected struct {
	Error        error
	FailureCount int
}

type ResnapshotRequired struct{}

type SeqIDUpdate struct {
	SeqID     int64
	Timestamp time.Time
}

type AuthError struct {
	Error error
}
