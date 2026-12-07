// SPDX-License-Identifier: AGPL-3.0-or-later

package threadsconnector

import (
	"context"
	"regexp"
	"testing"
	"time"

	"gopkg.in/yaml.v3"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/database"
	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/event"

	"oncemsg/bridges/threadsmeow"
)

func testClient(t *testing.T) *ThreadsClient {
	t.Helper()
	tc := &ThreadsConnector{}
	if err := yaml.Unmarshal([]byte(ExampleConfig), &tc.Config); err != nil {
		t.Fatal(err)
	}
	return &ThreadsClient{
		Main:      tc,
		UserLogin: &bridgev2.UserLogin{UserLogin: &database.UserLogin{ID: "3003"}},
		Meta:      &UserLoginMetadata{},
		userCache: make(map[string]*threadsmeow.User),
	}
}

func TestExampleConfig(t *testing.T) {
	tc := testClient(t).Main
	if tc.Config.InboxPages != 3 || !tc.Config.SyncMessageRequests || tc.Config.DisableTyping {
		t.Errorf("unexpected config: %+v", tc.Config)
	}
	cases := []struct {
		params DisplaynameParams
		want   string
	}{
		{DisplaynameParams{DisplayName: "Some One", Username: "someone"}, "Some One"},
		{DisplaynameParams{Username: "someone"}, "someone"},
		{DisplaynameParams{}, "Unknown user"},
	}
	for _, c := range cases {
		if got := tc.Config.FormatDisplayname(c.params); got != c.want {
			t.Errorf("FormatDisplayname(%+v) = %q, want %q", c.params, got, c.want)
		}
	}
}

func TestEventSenders(t *testing.T) {
	tc := testClient(t)
	self := tc.makeEventSender("3003")
	if !self.IsFromMe || self.Sender != "3003" {
		t.Errorf("self sender = %+v", self)
	}
	other := tc.makeEventSender("4004")
	if other.IsFromMe || other.Sender != "4004" {
		t.Errorf("other sender = %+v", other)
	}
	if empty := tc.makeEventSender(""); empty.Sender != "" || empty.IsFromMe {
		t.Errorf("empty sender = %+v", empty)
	}
	if key := tc.makePortalKey("5005"); key.ID != "5005" || key.Receiver != "3003" {
		t.Errorf("portal key = %+v", key)
	}
}

func TestWrapChatInfoDM(t *testing.T) {
	tc := testClient(t)
	thread := &threadsmeow.Thread{
		ID: "5005",
		Info: &threadsmeow.ThreadInfo{
			ThreadType:  "ONE_TO_ONE",
			Folder:      "PENDING",
			MuteUntilMS: -1,
		},
		Members: &threadsmeow.MemberList{Nodes: []*threadsmeow.Member{
			{ID: "3003", User: &threadsmeow.User{Name: "Me", Username: "me"}},
			{ID: "4004", User: &threadsmeow.User{Name: "Friend", Username: "friend", ProfilePicURI: "https://cdn.example/v/t51/abc_n.jpg?sig=1"}},
		}},
	}
	info := tc.wrapChatInfo(thread)
	if *info.Type != database.RoomTypeDM {
		t.Errorf("type = %v", *info.Type)
	}
	if info.Name != nil {
		t.Errorf("DMs shouldn't get a name, got %q", *info.Name)
	}
	if info.Members.OtherUserID != "4004" || len(info.Members.MemberMap) != 2 || !info.Members.IsFull {
		t.Errorf("members = %+v", info.Members)
	}
	friend := info.Members.MemberMap["4004"].UserInfo
	if friend == nil || *friend.Name != "Friend" || friend.Identifiers[0] != "threads:friend" {
		t.Errorf("friend info = %+v", friend)
	}
	if friend.Avatar == nil || friend.Avatar.ID != "abc_n.jpg" {
		t.Errorf("avatar = %+v", friend.Avatar)
	}
	if info.MessageRequest == nil || !*info.MessageRequest {
		t.Error("pending folder should be a message request")
	}
	if info.UserLocal.MutedUntil == nil || !info.UserLocal.MutedUntil.Equal(event.MutedForever) {
		t.Errorf("muted until = %v", info.UserLocal.MutedUntil)
	}
}

func TestWrapChatInfoGroup(t *testing.T) {
	tc := testClient(t)
	thread := &threadsmeow.Thread{
		ID:   "5005",
		Info: &threadsmeow.ThreadInfo{ThreadName: "Friends", Folder: "INBOX"},
		Members: &threadsmeow.MemberList{Nodes: []*threadsmeow.Member{
			{ID: "4004"}, {ID: "4005"}, {ID: "4006"},
		}},
	}
	info := tc.wrapChatInfo(thread)
	if *info.Type != database.RoomTypeDefault || info.Name == nil || *info.Name != "Friends" {
		t.Errorf("unexpected group info: %+v", info)
	}
	if _, ok := info.Members.MemberMap["3003"]; !ok || len(info.Members.MemberMap) != 4 {
		t.Errorf("own user should be added: %+v", info.Members.MemberMap)
	}
	if info.Members.OtherUserID != "" {
		t.Error("groups have no other user")
	}
	if *info.MessageRequest || !info.UserLocal.MutedUntil.Equal(bridgev2.Unmuted) {
		t.Errorf("unexpected local info: %+v %+v", info.MessageRequest, info.UserLocal)
	}
}

func TestMutedUntil(t *testing.T) {
	future := time.Now().Add(time.Hour).UnixMilli()
	if got := mutedUntil(threadsmeow.FlexInt(future), false); got.UnixMilli() != future {
		t.Errorf("future mute = %v", got)
	}
	past := time.Now().Add(-time.Hour).UnixMilli()
	if got := mutedUntil(threadsmeow.FlexInt(past), false); !got.Equal(bridgev2.Unmuted) {
		t.Errorf("expired mute = %v", got)
	}
	if got := mutedUntil(0, true); !got.Equal(event.MutedForever) {
		t.Errorf("muted now = %v", got)
	}
}

func TestMessageText(t *testing.T) {
	cases := []struct {
		name    string
		content *threadsmeow.MessageContent
		want    string
	}{
		{"plain", &threadsmeow.MessageContent{TextBody: "hello"}, "hello"},
		{"nil", nil, ""},
		{"shared post", &threadsmeow.MessageContent{
			ThreadsPostJSON: `{"code":"ABC","user":{"username":"poster"},"caption":{"text":"post text"}}`,
		}, "post text\nhttps://www.threads.com/@poster/post/ABC"},
		{"shared post with note", &threadsmeow.MessageContent{
			ThreadsPostShareTextBody: "look",
			ThreadsPostTextBody:      "post text",
			ThreadsPostJSON:          `{"code":"ABC"}`,
		}, "look\npost text\nhttps://www.threads.com/t/ABC"},
		{"link preview", &threadsmeow.MessageContent{
			TextBody: "https://example.com",
			XMA:      &threadsmeow.XMA{TitleText: "Example", TargetURL: "https://example.com"},
		}, "https://example.com\nExample"},
	}
	for _, c := range cases {
		if got := messageText(c.content); got != c.want {
			t.Errorf("%s: got %q, want %q", c.name, got, c.want)
		}
	}
}

func TestConvertTextMessage(t *testing.T) {
	tc := testClient(t)
	msg := &threadsmeow.Message{Inner: &threadsmeow.MessageInner{
		MessageID:        "mid.$fake1",
		RepliedToMessage: &threadsmeow.RepliedMessage{MessageID: "mid.$fake0"},
		Content:          &threadsmeow.MessageContent{TextBody: "hi"},
	}}
	converted := tc.convertToMatrix(context.Background(), nil, nil, msg, false)
	if converted.ReplyTo == nil || converted.ReplyTo.MessageID != "mid.$fake0" {
		t.Errorf("reply = %+v", converted.ReplyTo)
	}
	if len(converted.Parts) != 1 || converted.Parts[0].Content.Body != "hi" ||
		converted.Parts[0].Content.MsgType != event.MsgText || converted.Parts[0].ID != "" {
		t.Errorf("parts = %+v", converted.Parts)
	}

	admin := tc.convertToMatrix(context.Background(), nil, nil, msg, true)
	if admin.Parts[0].Content.MsgType != event.MsgNotice {
		t.Error("admin messages should be notices")
	}

	empty := &threadsmeow.Message{Inner: &threadsmeow.MessageInner{
		Content: &threadsmeow.MessageContent{Placeholder: []byte(`"Message unavailable"`)},
	}}
	parts := tc.convertToMatrix(context.Background(), nil, nil, empty, false).Parts
	if len(parts) != 1 || parts[0].Content.Body != "Message unavailable" || parts[0].Content.MsgType != event.MsgNotice {
		t.Errorf("placeholder parts = %+v", parts)
	}
	unknown := tc.convertToMatrix(context.Background(), nil, nil, &threadsmeow.Message{}, false).Parts
	if len(unknown) != 1 || unknown[0].Content.Body != "Unsupported message" {
		t.Errorf("unknown parts = %+v", unknown)
	}
}

func TestConvertEdit(t *testing.T) {
	tc := testClient(t)
	existing := []*database.Message{{ID: "mid.$fake1"}, {ID: "mid.$fake1", PartID: "1"}}
	edit, err := tc.convertEdit(context.Background(), nil, nil, existing, "new text")
	if err != nil {
		t.Fatal(err)
	}
	if len(edit.ModifiedParts) != 1 || edit.ModifiedParts[0].Part.PartID != "1" ||
		edit.ModifiedParts[0].Content.Body != "new text" {
		t.Errorf("edit = %+v", edit.ModifiedParts)
	}
	if _, err = tc.convertEdit(context.Background(), nil, nil, nil, "x"); err == nil {
		t.Error("expected an error without parts")
	}
}

func TestHandleDeltaIgnoresMissingThread(t *testing.T) {
	tc := testClient(t)
	if err := tc.handleDelta(context.Background(), &threadsmeow.Delta{Typename: threadsmeow.DeltaNewMessage}); err != nil {
		t.Errorf("delta without thread should be ignored: %v", err)
	}
}

func TestWrapDeltas(t *testing.T) {
	tc := testClient(t)
	key := tc.makePortalKey("5005")
	deltas, err := threadsmeow.ParseDeltaPayload([]byte(`{"data":{"slide_delta_processor":[` +
		`{"__typename":"SlideUQPPNewMessage","thread_fbid":"5005","message":{"as_micg_interface":` +
		`{"message_id":"mid.$fake1","sender_fbid":"4004","timestamp_ms":1733200000000,"offline_threading_id":"9009",` +
		`"sender":{"id":"4004","name":"Friend","username":"friend"},"content":{"text_body":"hi"}}}},` +
		`{"__typename":"SlideUQPPDeleteReaction","thread_fbid":"5005","message_id":"mid.$fake1",` +
		`"reaction":{"sender_fbid":"3003"}},` +
		`{"__typename":"SlideUQPPEditMessage","thread_fbid":"5005","message_id":"mid.$fake1","text_body":"edited",` +
		`"slide_edit_history_entry":{"timestamp_ms":1733200002000}}` +
		`]}}`))
	if err != nil {
		t.Fatal(err)
	}

	msgEvt := tc.wrapNewMessage(deltas[0], key)
	if msgEvt.GetType() != bridgev2.RemoteEventMessage || msgEvt.GetSender().Sender != "4004" {
		t.Errorf("message event = %+v", msgEvt)
	}
	if txn := msgEvt.(bridgev2.RemoteMessageWithTransactionID).GetTransactionID(); txn != "9009" {
		t.Errorf("transaction ID = %q", txn)
	}
	if tc.getCachedUser("4004") == nil {
		t.Error("message sender should be cached")
	}

	removeEvt := tc.wrapReaction(context.Background(), deltas[1], key)
	if removeEvt.GetType() != bridgev2.RemoteEventReactionRemove || !removeEvt.GetSender().IsFromMe {
		t.Errorf("reaction remove = %+v", removeEvt)
	}
	noSender := &threadsmeow.Delta{Typename: threadsmeow.DeltaDeleteReaction, MessageID: "mid.$fake1"}
	if tc.wrapReaction(context.Background(), noSender, key) != nil {
		t.Error("reaction without sender should be dropped")
	}

	editEvt := tc.wrapEdit(deltas[2], key)
	if editEvt.GetType() != bridgev2.RemoteEventEdit || !editEvt.GetSender().ForceEditOrigSender {
		t.Errorf("edit = %+v", editEvt)
	}
	if target := editEvt.(bridgev2.RemoteEventWithTargetMessage).GetTargetMessage(); target != networkid.MessageID("mid.$fake1") {
		t.Errorf("edit target = %q", target)
	}
}

func TestLoginCookieFields(t *testing.T) {
	step, err := (&CookieLogin{}).Start(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	required := map[string]bool{}
	for _, f := range step.CookiesParams.Fields {
		if f.Required {
			required[f.ID] = true
		}
		if f.Sources[0].CookieDomain != "threads.com" {
			t.Errorf("field %s has domain %q", f.ID, f.Sources[0].CookieDomain)
		}
	}
	for _, name := range []string{"sessionid", "csrftoken", "ds_user_id"} {
		if !required[name] {
			t.Errorf("%s should be required", name)
		}
	}
	re := regexp.MustCompile(step.CookiesParams.WaitForURLPattern)
	for _, u := range []string{
		"https://www.threads.com/",
		"https://www.threads.com/?login_success=1",
		"https://www.threads.com/messages/",
		"https://www.threads.com/@someone",
	} {
		if !re.MatchString(u) {
			t.Errorf("pattern should match %s", u)
		}
	}
	for _, u := range []string{
		"https://www.threads.com/login",
		"https://www.threads.com/login/?next=/",
		"https://www.instagram.com/",
	} {
		if re.MatchString(u) {
			t.Errorf("pattern shouldn't match %s", u)
		}
	}
}

func TestBackfillPageLimit(t *testing.T) {
	cases := map[int]int{
		20:   minBackfillPages,
		50:   minBackfillPages,
		1000: 52,
		2000: maxBackfillPages,
		5000: maxBackfillPages,
	}
	for count, want := range cases {
		if got := backfillPageLimit(count); got != want {
			t.Errorf("backfillPageLimit(%d) = %d, want %d", count, got, want)
		}
	}
}
