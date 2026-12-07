// SPDX-License-Identifier: AGPL-3.0-or-later

package threadsmeow

import (
	"encoding/json"
	"testing"
	"time"
)

func TestFlexInt(t *testing.T) {
	cases := map[string]int64{
		`123`:               123,
		`"456"`:             456,
		`""`:                0,
		`null`:              0,
		`1.7e3`:             1700,
		`"1733200000000"`:   1733200000000,
		`"1733200000000.0"`: 1733200000000,
	}
	for in, want := range cases {
		var f FlexInt
		if err := json.Unmarshal([]byte(in), &f); err != nil {
			t.Fatalf("%s: %v", in, err)
		}
		if int64(f) != want {
			t.Errorf("%s: got %d, want %d", in, f, want)
		}
	}
	if !FlexInt(0).Time().IsZero() {
		t.Error("zero FlexInt should give zero time")
	}
	if got := FlexInt(1000).Time(); !got.Equal(time.UnixMilli(1000)) {
		t.Errorf("Time() = %v", got)
	}
}

func TestFlexString(t *testing.T) {
	cases := map[string]string{
		`"abc"`:             "abc",
		`12345678901234567`: "12345678901234567",
		`null`:              "",
	}
	for in, want := range cases {
		var f FlexString
		if err := json.Unmarshal([]byte(in), &f); err != nil {
			t.Fatalf("%s: %v", in, err)
		}
		if f.String() != want {
			t.Errorf("%s: got %q, want %q", in, f, want)
		}
	}
	if FlexString("42").Int64() != 42 {
		t.Error("Int64() failed")
	}
}

func TestParseBarcelonaSharedData(t *testing.T) {
	page := []byte(`<script>require([["BarcelonaSharedData",[],{"device_id":"dev-1","viewer":` +
		`{"fbid":"1001","id":"2002","interop_messaging_user_fbid":"3003","username":"someone","full_name":""}},42]])</script>`)
	data, err := ParseBarcelonaSharedData(page)
	if err != nil {
		t.Fatal(err)
	}
	if data.DeviceID != "dev-1" {
		t.Errorf("device ID = %q", data.DeviceID)
	}
	if got := data.Viewer.MessagingID(); got != "3003" {
		t.Errorf("MessagingID() = %q", got)
	}
	if got := data.Viewer.DisplayName(); got != "someone" {
		t.Errorf("DisplayName() = %q", got)
	}
	if _, err = ParseBarcelonaSharedData([]byte("<html></html>")); err == nil {
		t.Error("expected an error for a page without the define")
	}
}

func TestViewerMessagingIDFallback(t *testing.T) {
	v := &Viewer{FBID: "1001"}
	if v.MessagingID() != "1001" {
		t.Errorf("MessagingID() = %q", v.MessagingID())
	}
	var nilViewer *Viewer
	if nilViewer.MessagingID() != "" || nilViewer.DisplayName() != "" {
		t.Error("nil viewer should give empty strings")
	}
}

const sampleDelta = `{"data":{"slide_delta_processor":[` +
	`{"__typename":"SlideUQPPNewMessage","uq_seq_id":"77","thread_fbid":"5005","offline_threading_id":"9009",` +
	`"message":{"__typename":"SlideMessage","id":"node-1","as_micg_interface":{"message_id":"mid.$fake1",` +
	`"thread_fbid":"5005","sender_fbid":"3003","timestamp_ms":"1733200000000","offline_threading_id":"9009",` +
	`"replied_to_message":{"as_micg_interface":{"message_id":"mid.$fake0"}},` +
	`"content":{"__typename":"SlideMessageTextContent","text_body":"hello"}}}},` +
	`{"__typename":"SlideUQPPCreateReaction","uq_seq_id":78,"thread_fbid":"5005","message_id":"mid.$fake1",` +
	`"reaction":{"reaction":"❤","sender_fbid":"4004","reaction_timestamp_ms":1733200001000}}` +
	`]}}`

func TestParseDeltaPayload(t *testing.T) {
	deltas, err := ParseDeltaPayload([]byte(sampleDelta))
	if err != nil {
		t.Fatal(err)
	}
	if len(deltas) != 2 {
		t.Fatalf("got %d deltas", len(deltas))
	}
	msg := deltas[0]
	if msg.Typename != DeltaNewMessage || msg.UQSeqID != 77 || msg.GetThreadFBID() != "5005" {
		t.Errorf("unexpected message delta: %+v", msg)
	}
	data := msg.Message.Data()
	if msg.Message.MessageID() != "mid.$fake1" || data.SenderFBID != "3003" || data.Content.TextBody != "hello" {
		t.Errorf("unexpected message: %+v", data)
	}
	if data.RepliedToMessage.GetID() != "mid.$fake0" {
		t.Errorf("reply ID = %q", data.RepliedToMessage.GetID())
	}
	if len(msg.Raw) == 0 {
		t.Error("raw JSON should be kept")
	}
	react := deltas[1]
	if react.Typename != DeltaCreateReaction || react.Reaction.Reaction != "❤" || react.Reaction.SenderFBID != "4004" {
		t.Errorf("unexpected reaction delta: %+v", react)
	}

	arr, err := ParseDeltaPayload([]byte("[" + sampleDelta + "," + sampleDelta + "]"))
	if err != nil {
		t.Fatal(err)
	}
	if len(arr) != 4 {
		t.Errorf("array form: got %d deltas", len(arr))
	}
}

func TestDeltaThreadFromMessage(t *testing.T) {
	d := &Delta{Message: &Message{Inner: &MessageInner{ThreadFBID: "6006"}}}
	if d.GetThreadFBID() != "6006" {
		t.Errorf("GetThreadFBID() = %q", d.GetThreadFBID())
	}
}

func TestMessageContentHelpers(t *testing.T) {
	var content MessageContent
	err := json.Unmarshal([]byte(`{
		"images":[{"attachment_cdn_url":"https://cdn.example/a.jpg"}],
		"videos":[{"__typename":"SlideVideo","attachment_mp4_url":"https://cdn.example/b.mp4"}],
		"placeholder":{"title":"Photo unavailable"},
		"threads_post_json":"{\"code\":\"ABC\",\"user\":{\"username\":\"poster\"},\"caption\":{\"text\":\"hi\"}}"
	}`), &content)
	if err != nil {
		t.Fatal(err)
	}
	media := content.Media()
	if len(media) != 2 || media[0].IsVideo() || !media[1].IsVideo() {
		t.Errorf("unexpected media: %+v", media)
	}
	if content.PlaceholderText() != "Photo unavailable" {
		t.Errorf("PlaceholderText() = %q", content.PlaceholderText())
	}
	post := content.SharedPost()
	if post == nil || post.Code != "ABC" || post.User.Username != "poster" || post.Caption.Text != "hi" {
		t.Errorf("SharedPost() = %+v", post)
	}

	ordered := MessageContent{OrderedImagesVideos: []*Attachment{{CDNURL: "x"}}, Images: []*Attachment{{}, {}}}
	if len(ordered.Media()) != 1 {
		t.Error("ordered media should win")
	}
	var nilContent *MessageContent
	if nilContent.Media() != nil || nilContent.PlaceholderText() != "" || nilContent.SharedPost() != nil {
		t.Error("nil content helpers should return zero values")
	}
	str := MessageContent{Placeholder: json.RawMessage(`"Message unavailable"`)}
	if str.PlaceholderText() != "Message unavailable" {
		t.Errorf("string placeholder = %q", str.PlaceholderText())
	}
}

func TestThreadHelpers(t *testing.T) {
	var thread Thread
	err := json.Unmarshal([]byte(`{
		"id":"5005",
		"as_micg_interface":{"thread_type":"GROUP_THREAD","thread_name":"Friends"},
		"members":{"nodes":[
			{"id":"3003","as_micg_interface":{"name":"Me","username":"me"}},
			{"id":"4004"},
			{"id":""}
		]}
	}`), &thread)
	if err != nil {
		t.Fatal(err)
	}
	if thread.ThreadFBID() != "5005" || !thread.IsGroup() {
		t.Errorf("unexpected thread: %+v", thread)
	}
	members := thread.AllMembers()
	if len(members) != 2 || members[0].ID != "3003" || members[1].ID != "4004" {
		t.Errorf("AllMembers() = %+v", members)
	}
	dm := Thread{Info: &ThreadInfo{ID: "7007", ThreadType: "ONE_TO_ONE"}}
	if dm.ThreadFBID() != "7007" || dm.IsGroup() {
		t.Errorf("unexpected DM: %+v", dm)
	}
}

func TestGenerateOTID(t *testing.T) {
	a, b := GenerateOTID(), GenerateOTID()
	if a == "" || a == b {
		t.Errorf("OTIDs should be unique: %q %q", a, b)
	}
	if FlexString(a).Int64() <= 0 {
		t.Errorf("OTID should be a positive integer: %q", a)
	}
}
