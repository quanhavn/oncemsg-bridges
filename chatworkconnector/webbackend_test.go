// SPDX-License-Identifier: AGPL-3.0-or-later

package chatworkconnector

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/database"

	"oncemsg/bridges/chatworkapi"
	"oncemsg/bridges/chatworkweb"
)

func TestReactionTable(t *testing.T) {
	if len(chatworkReactions) != 49 || len(reactionsByID) != 49 || len(reactionsByEmoji) != 49 {
		t.Fatalf("reactions: %d listed, %d IDs, %d emoji", len(chatworkReactions), len(reactionsByID), len(reactionsByEmoji))
	}
	cases := map[string]string{
		"👍":       "yes",
		"👍🏽":      "yes",
		"❤":       "heart",
		"❤️":      "heart",
		"☕️":      "coffee",
		"😮‍💨":     "whew",
		":ec14:":  "ec14",
		":roger:": "roger",
	}
	for key, want := range cases {
		if got, ok := reactionForEmoji(key); !ok || got.ID != want {
			t.Errorf("reactionForEmoji(%q) = %+v, %v; want %s", key, got, ok, want)
		}
	}
	for _, bad := range []string{"🦄", "", "::", ":a b:", "yes"} {
		if got, ok := reactionForEmoji(bad); ok {
			t.Errorf("reactionForEmoji(%q) = %+v", bad, got)
		}
	}
	if got := reactionForID("roger"); got.Emoji != "👌" {
		t.Errorf("roger = %+v", got)
	}
	if got := reactionForID("ec14"); got.Emoji != ":ec14:" {
		t.Errorf("unknown reaction = %+v", got)
	}
	// What a Matrix client picks from the allowed list maps back.
	for _, emoji := range allowedReactions {
		if _, ok := reactionForEmoji(emoji); !ok {
			t.Errorf("allowed reaction %q doesn't map", emoji)
		}
	}
}

func testWebBackend(t *testing.T) *webBackend {
	t.Helper()
	return newWebBackend(testClient(t), chatworkweb.NewClient(http.DefaultClient, map[string]string{"cwssid": "sess"}))
}

func TestWebConversions(t *testing.T) {
	wb := testWebBackend(t)
	var rd chatworkweb.RoomData
	if err := json.Unmarshal([]byte(`{"tp":"2","c":10,"r":"7","mn":1,"lt":1733200000,"ic":"3","m":{"3003":1,"4004":2}}`), &rd); err != nil {
		t.Fatal(err)
	}
	room := wb.apiRoom(55, rd.Room())
	if room.Type != chatworkapi.RoomTypeDirect || room.UnreadNum != 3 || room.MentionNum != 1 || room.LastUpdateTime != 1733200000 ||
		room.IconPath != "https://appdata.chatwork.com/icon/ico_document.png" || room.Name != "" {
		t.Errorf("room = %+v", room)
	}
	members := wb.members(t.Context(), rd.Room())
	if len(members) != 2 || members[0].AccountID != 3003 || members[0].Role != "admin" || members[1].Role != "member" {
		t.Errorf("members = %+v", members)
	}

	wb.cc.users.put(4004, cachedUser{Name: "Hanako", AvatarURL: "https://appdata.chatwork.com/avatar/h.png"})
	msg := &chatworkweb.Message{ID: "900", AccountID: "4004", Body: "hi", SendTime: 100, UpdateTime: 0}
	converted := wb.apiMessage(msg)
	if converted.MessageID != "900" || converted.Account.Name != "Hanako" || converted.Body != "hi" || converted.SendTime != 100 {
		t.Errorf("message = %+v", converted)
	}
	msg.Type = "delete_message_type"
	if converted = wb.apiMessage(msg); !isDeletedBody(converted.Body) {
		t.Errorf("deleted message body = %q", converted.Body)
	}
	if !isDeletedBody("[deleted_by_admin]") {
		t.Error("admin deletion not recognized")
	}

	sorted := sortedMessages([]*chatworkweb.Message{{ID: "12"}, {ID: "9"}, {ID: "100"}})
	if sorted[0].ID != "9" || sorted[1].ID != "12" || sorted[2].ID != "100" {
		t.Errorf("sorted = %v %v %v", sorted[0].ID, sorted[1].ID, sorted[2].ID)
	}

	var reacted chatworkweb.Message
	_ = json.Unmarshal([]byte(`{"id":"900","aid":4004,"reactions":[{"reaction_type":"yes","accounts":[{"id":"3003"},{"id":5005}]},{"reaction_type":"ec14","accounts":[{"id":"6006"}]}]}`), &reacted)
	reactions := wb.backfillReactions(&reacted)
	if len(reactions) != 3 || !reactions[0].Sender.IsFromMe || reactions[0].Emoji != "👍" || reactions[1].Sender.Sender != "5005" ||
		reactions[2].EmojiID != "ec14" || reactions[2].Emoji != ":ec14:" {
		t.Errorf("reactions = %+v %+v %+v", reactions[0], reactions[1], reactions[2])
	}
}

func TestWebAccountMe(t *testing.T) {
	var init chatworkweb.InitLoad
	err := json.Unmarshal([]byte(`{"last_id":"1_2","room_dat":{"77":{"tp":3},"78":{"tp":1}},
		"contact_dat":{"3003":{"aid":3003,"nm":"Taro","cwid":"taro","onm":"Org","av":""}}}`), &init)
	if err != nil {
		t.Fatal(err)
	}
	web := chatworkweb.NewClient(http.DefaultClient, nil)
	me := webAccountMe(t.Context(), web, &init, 3003)
	if me.Name != "Taro" || me.ChatworkID != "taro" || me.OrganizationName != "Org" || me.RoomID != 77 ||
		me.AvatarImageURL != "https://appdata.chatwork.com/avatar/ico_default_red.png" {
		t.Errorf("me = %+v", me)
	}
}

func TestReadNumCache(t *testing.T) {
	wb := testWebBackend(t)
	wb.mergeRoom(55, chatworkweb.RoomData{"c": json.RawMessage(`10`), "r": json.RawMessage(`4`)})
	wb.setReadNum(55, &chatworkweb.ReadResult{ReadNum: 10})
	if room := wb.cachedRoom(55); room.Unread() != 0 || room.MessageNum != 10 {
		t.Errorf("room after read = %+v", room)
	}
	wb.noteLastMessage(55, []*chatworkweb.Message{{ID: "12"}, {ID: "100"}, {ID: "9"}})
	wb.noteLastMessage(55, []*chatworkweb.Message{{ID: "50"}})
	if last := wb.lastMessageID(t.Context(), 55); last != "100" {
		t.Errorf("last message = %q", last)
	}
}

// fakeWeb answers the web client's requests in process.
type fakeWeb map[string]func(q map[string][]string) any

func (fw fakeWeb) RoundTrip(r *http.Request) (*http.Response, error) {
	rec := httptest.NewRecorder()
	if r.URL.Path == "/" {
		_, _ = io.WriteString(rec, `<script>var ACCESS_TOKEN = 'tok'; var MYID = "3003"; var CLIENT_VER = '1.80a'; var LANGUAGE = 'en';</script>`)
		return rec.Result(), nil
	}
	cmd := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/gateway/"), ".php")
	handler := fw[cmd]
	if handler == nil {
		return nil, fmt.Errorf("unexpected command %s", cmd)
	}
	_ = json.NewEncoder(rec).Encode(map[string]any{"status": map[string]any{"success": true}, "result": handler(r.URL.Query())})
	return rec.Result(), nil
}

// chatList is messages from first to last, in the order given.
func chatList(ids ...int) map[string]any {
	list := make([]map[string]any, len(ids))
	for i, id := range ids {
		list[i] = map[string]any{"id": strconv.Itoa(id), "aid": 4004, "msg": "m", "type": "text_message_type", "tm": 1733200000 + id}
	}
	return map[string]any{"chat_list": list, "message_limit_dat": map[string]any{"unbrowsable_message_list": []any{}}}
}

func span(from, to, step int) []int {
	var ids []int
	for id := from; id != to+step; id += step {
		ids = append(ids, id)
	}
	return ids
}

func TestReachAnchor(t *testing.T) {
	var calls []string
	fw := fakeWeb{"load_old_chat": func(q map[string][]string) any {
		first := q["first_chat_id"][0]
		calls = append(calls, first)
		switch first {
		case "150":
			return chatList(span(149, 140, -1)...) // newest first
		case "140":
			return chatList(span(139, 90, -1)...)
		}
		t.Errorf("unexpected load_old_chat from %s", first)
		return chatList()
	}}
	wb := newWebBackend(testClient(t), chatworkweb.NewClient(&http.Client{Transport: fw}, map[string]string{"cwssid": "sess"}))
	if _, err := wb.web.Bootstrap(t.Context()); err != nil {
		t.Fatal(err)
	}
	latest := make([]*chatworkweb.Message, 0, 11)
	for _, id := range span(150, 160, 1) {
		latest = append(latest, &chatworkweb.Message{ID: chatworkweb.Str(strconv.Itoa(id))})
	}
	params := bridgev2.FetchMessagesParams{Forward: true, Count: 2000, AnchorMessage: &database.Message{ID: "55-100"}}
	got := wb.reachAnchor(t.Context(), 55, params, latest)
	if len(got) != 71 || got[0].ID != "90" || got[len(got)-1].ID != "160" || strings.Join(calls, ",") != "150,140" {
		t.Errorf("got %d messages from %s to %s after loading from %v", len(got), got[0].ID, got[len(got)-1].ID, calls)
	}
	// Already reached: no extra pages.
	calls = nil
	params.AnchorMessage.ID = "55-155"
	if got = wb.reachAnchor(t.Context(), 55, params, latest); len(got) != 11 || calls != nil {
		t.Errorf("got %d messages after loading from %v", len(got), calls)
	}
	// Enough messages for the backfill: stop there.
	params.AnchorMessage.ID = "55-100"
	params.Count = 20
	if got = wb.reachAnchor(t.Context(), 55, params, latest); len(got) != 21 || strings.Join(calls, ",") != "150" {
		t.Errorf("got %d messages after loading from %v", len(got), calls)
	}
}

func TestAlreadyRead(t *testing.T) {
	if !alreadyRead(&chatworkapi.Error{StatusCode: http.StatusBadRequest, Messages: []string{"The messages is already marked as read."}}) {
		t.Error("already read not recognized")
	}
	if alreadyRead(&chatworkapi.Error{StatusCode: http.StatusBadRequest, Messages: []string{"Invalid message_id"}}) || alreadyRead(nil) {
		t.Error("other errors taken as already read")
	}
}

func TestMemberIDFromCache(t *testing.T) {
	wb := testWebBackend(t)
	var init chatworkweb.InitLoad
	if err := json.Unmarshal([]byte(`{"last_id":"1_2","room_dat":{"55":{"mid":"8801","tp":3,"c":3,"r":3}}}`), &init); err != nil {
		t.Fatal(err)
	}
	wb.mergeRoom(55, init.Rooms["55"])
	if mid, err := wb.memberID(t.Context(), 55); err != nil || mid != "8801" {
		t.Errorf("member ID = %q, %v", mid, err)
	}
}
