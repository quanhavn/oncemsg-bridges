// SPDX-License-Identifier: AGPL-3.0-or-later

package chatworkconnector

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/database"
	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/bridgev2/simplevent"

	"oncemsg/bridges/chatworkapi"
)

func testClient(t *testing.T) *ChatworkClient {
	t.Helper()
	cc := &ChatworkConnector{}
	if err := yaml.Unmarshal([]byte(ExampleConfig), &cc.Config); err != nil {
		t.Fatal(err)
	}
	return &ChatworkClient{
		Main:      cc,
		UserLogin: &bridgev2.UserLogin{UserLogin: &database.UserLogin{ID: "3003"}},
		Meta:      &UserLoginMetadata{},
		users:     newUserCache(),
	}
}

func TestExampleConfig(t *testing.T) {
	cfg := testClient(t).Main.Config
	if cfg.PollInterval != 5 || cfg.IdlePollInterval != 10 || cfg.SyncRooms != 30 || cfg.RateLimitReserve != 30 {
		t.Errorf("unexpected config: %+v", cfg)
	}
	if cfg.activeInterval() != 5*time.Second || cfg.idleInterval() != 10*time.Second {
		t.Errorf("intervals = %s, %s", cfg.activeInterval(), cfg.idleInterval())
	}
	cases := []struct {
		params DisplaynameParams
		want   string
	}{
		{DisplaynameParams{Name: "山田 太郎", ChatworkID: "taro"}, "山田 太郎"},
		{DisplaynameParams{ChatworkID: "taro"}, "taro"},
		{DisplaynameParams{}, "Unknown user"},
	}
	for _, c := range cases {
		if got := cfg.FormatDisplayname(c.params); got != c.want {
			t.Errorf("FormatDisplayname(%+v) = %q, want %q", c.params, got, c.want)
		}
	}
	short := Config{PollInterval: 0, IdlePollInterval: 1}
	if short.activeInterval() != 2*time.Second || short.idleInterval() != 2*time.Second {
		t.Errorf("short intervals = %s, %s", short.activeInterval(), short.idleInterval())
	}
}

func TestIDs(t *testing.T) {
	cc := testClient(t)
	if cc.accountID() != 3003 {
		t.Errorf("accountID = %d", cc.accountID())
	}
	self := cc.makeEventSender(3003)
	if !self.IsFromMe || self.Sender != "3003" || self.SenderLogin != "3003" {
		t.Errorf("self sender = %+v", self)
	}
	if other := cc.makeEventSender(4004); other.IsFromMe || other.Sender != "4004" {
		t.Errorf("other sender = %+v", other)
	}
	if key := cc.makePortalKey(55); key.ID != "55" || key.Receiver != "3003" {
		t.Errorf("portal key = %+v", key)
	}
	msgID := makeMessageID(55, "1234567890123456789")
	room, mid, ok := parseMessageID(msgID)
	if !ok || room != 55 || mid != "1234567890123456789" {
		t.Errorf("parseMessageID(%q) = %d, %q, %v", msgID, room, mid, ok)
	}
	if _, _, ok := parseMessageID("nope"); ok {
		t.Error("parsed an invalid message ID")
	}
	if _, ok := parsePortalID("abc"); ok {
		t.Error("parsed an invalid portal ID")
	}
	if hashBody("a") == hashBody("b") || hashBody("a") != hashBody("a") {
		t.Error("body hash isn't stable")
	}
}

func msg(id string, sendTime int64, body string) *chatworkapi.Message {
	return &chatworkapi.Message{
		MessageID: chatworkapi.FlexString(id),
		Account:   chatworkapi.Account{AccountID: 101, Name: "Taro"},
		Body:      body,
		SendTime:  sendTime,
	}
}

func kinds(changes []messageChange) string {
	var out []string
	for _, c := range changes {
		id := c.messageID
		if c.message != nil {
			id = c.message.MessageID.String()
		}
		out = append(out, [...]string{"new", "updated", "removed"}[c.kind]+":"+id)
	}
	return strings.Join(out, ",")
}

func TestRoomDiff(t *testing.T) {
	st := &roomState{}
	st.setKnown([]*chatworkapi.Message{msg("1", 100, "a"), msg("2", 101, "b"), msg("3", 102, "c")})

	// A new message and an edit.
	edited := msg("2", 101, "b2")
	edited.UpdateTime = 200
	got := kinds(st.diff([]*chatworkapi.Message{msg("1", 100, "a"), edited, msg("3", 102, "c"), msg("4", 103, "d")}, false))
	if got != "updated:2,new:4" {
		t.Errorf("diff = %s", got)
	}
	// A deleted message is only removed after missing twice.
	after := []*chatworkapi.Message{msg("1", 100, "a"), edited, msg("4", 103, "d")}
	if got := kinds(st.diff(after, false)); got != "" {
		t.Errorf("first miss = %s", got)
	}
	if got := kinds(st.diff(after, false)); got != "removed:3" {
		t.Errorf("second miss = %s", got)
	}
	// A message that comes back in between isn't removed.
	st.setKnown([]*chatworkapi.Message{msg("1", 100, "a"), msg("2", 101, "b")})
	st.diff([]*chatworkapi.Message{msg("1", 100, "a")}, false)
	st.diff([]*chatworkapi.Message{msg("1", 100, "a"), msg("2", 101, "b")}, false)
	if got := kinds(st.diff([]*chatworkapi.Message{msg("1", 100, "a")}, false)); got != "" {
		t.Errorf("flapping message = %s", got)
	}
	// Limited (free plan) fetches don't remove anything.
	st.setKnown([]*chatworkapi.Message{msg("1", 100, "a"), msg("2", 101, "b")})
	for range 3 {
		if got := kinds(st.diff([]*chatworkapi.Message{msg("2", 101, "b")}, true)); got != "" {
			t.Errorf("limited fetch = %s", got)
		}
	}
	// A deleted body is a removal.
	st.setKnown([]*chatworkapi.Message{msg("1", 100, "a")})
	if got := kinds(st.diff([]*chatworkapi.Message{msg("1", 100, "[deleted]")}, false)); got != "removed:1" {
		t.Errorf("deleted body = %s", got)
	}
}

func TestRoomDiffFullPage(t *testing.T) {
	// Messages older than a full page fall out of it without being deleted.
	var page []*chatworkapi.Message
	for i := range chatworkapi.MaxMessagesPerFetch {
		page = append(page, msg(string(rune('a'+i%26))+string(rune('a'+i/26)), int64(1000+i), "x"))
	}
	st := &roomState{}
	st.setKnown(append([]*chatworkapi.Message{msg("old", 999, "x")}, page[:len(page)-1]...))
	for range 3 {
		if got := kinds(st.diff(page, false)); strings.Contains(got, "removed") {
			t.Fatalf("full page diff = %s", got)
		}
	}
	if _, ok := st.known["old"]; ok {
		t.Error("message that fell out of the page is still tracked")
	}
}

func TestCheckRoom(t *testing.T) {
	ps := newPollState()
	now := time.Unix(10_000, 0)
	room := &chatworkapi.Room{RoomID: 55, LastUpdateTime: 100, UnreadNum: 2}
	if check := ps.checkRoom(room, now); !check.fetch || !check.isNew {
		t.Errorf("new room check = %+v", check)
	}
	if check := ps.checkRoom(&chatworkapi.Room{RoomID: 55, LastUpdateTime: 100, UnreadNum: 2}, now); check.fetch || check.read {
		t.Errorf("unchanged room check = %+v", check)
	}
	if check := ps.checkRoom(&chatworkapi.Room{RoomID: 55, LastUpdateTime: 100, UnreadNum: 0}, now); check.fetch || !check.read {
		t.Errorf("read room check = %+v", check)
	}
	if check := ps.checkRoom(&chatworkapi.Room{RoomID: 55, LastUpdateTime: 100, UnreadNum: 1}, now); check.fetch || !check.markUnread {
		t.Errorf("marked unread check = %+v", check)
	}
	if check := ps.checkRoom(&chatworkapi.Room{RoomID: 55, LastUpdateTime: 101, UnreadNum: 2}, now); !check.fetch || check.prev.LastUpdateTime != 100 {
		t.Errorf("updated room check = %+v", check)
	}

	// Rooms with recent messages are refetched now and then.
	list := &chatworkapi.MessageList{Messages: []*chatworkapi.Message{msg("1", 100, "a")}}
	if _, ok := ps.applyFetch(55, list, now, -1); ok {
		t.Error("first fetch wasn't reported as a first fetch")
	}
	list.Messages = append(list.Messages, msg("2", 101, "b"))
	if changes, ok := ps.applyFetch(55, list, now, -1); !ok || kinds(changes) != "new:2" {
		t.Errorf("second fetch = %s, %v", kinds(changes), ok)
	}
	same := &chatworkapi.Room{RoomID: 55, LastUpdateTime: 101, UnreadNum: 2}
	if check := ps.checkRoom(same, now.Add(time.Minute)); check.fetch {
		t.Error("refetched too soon")
	}
	if check := ps.checkRoom(same, now.Add(2*time.Minute)); !check.fetch {
		t.Error("active room wasn't refetched")
	}
	if check := ps.checkRoom(same, now.Add(time.Hour)); check.fetch {
		t.Error("idle room was refetched")
	}
}

func TestApplyFetchWithoutBackfill(t *testing.T) {
	ps := newPollState()
	list := &chatworkapi.MessageList{Messages: []*chatworkapi.Message{msg("1", 100, "a"), msg("2", 150, "b")}}
	changes, ok := ps.applyFetch(55, list, time.Now(), 120)
	if !ok || kinds(changes) != "new:2" {
		t.Errorf("changes = %s, %v", kinds(changes), ok)
	}
}

func TestStretchInterval(t *testing.T) {
	now := time.Unix(1000, 0)
	rl := chatworkapi.RateLimit{Limit: 300, Remaining: 290, Reset: now.Add(5 * time.Minute)}
	if got := stretchInterval(5*time.Second, rl, 30, 1, now); got != 5*time.Second {
		t.Errorf("plenty of budget = %s", got)
	}
	// 3 requests a poll with 60 left over the reserve: one poll per 15s.
	rl.Remaining = 90
	if got := stretchInterval(5*time.Second, rl, 30, 3, now); got != 15*time.Second {
		t.Errorf("tight budget = %s", got)
	}
	rl.Remaining = 20
	if got := stretchInterval(5*time.Second, rl, 30, 1, now); got != 5*time.Minute {
		t.Errorf("no budget = %s", got)
	}
	if got := stretchInterval(5*time.Second, chatworkapi.RateLimit{}, 30, 1, now); got != 5*time.Second {
		t.Errorf("unknown limit = %s", got)
	}
}

func TestMessagesAfter(t *testing.T) {
	messages := []*chatworkapi.Message{msg("1", 100, "a"), msg("2", 100, "[deleted]"), msg("3", 101, "c"), msg("4", 102, "d")}
	ids := func(list []*chatworkapi.Message) string {
		var out []string
		for _, m := range list {
			out = append(out, m.MessageID.String())
		}
		return strings.Join(out, ",")
	}
	if got := ids(messagesAfter(55, messages, nil)); got != "1,3,4" {
		t.Errorf("no anchor = %s", got)
	}
	anchor := &database.Message{ID: makeMessageID(55, "3"), Timestamp: time.Unix(101, 0)}
	if got := ids(messagesAfter(55, messages, anchor)); got != "4" {
		t.Errorf("anchor by ID = %s", got)
	}
	gone := &database.Message{ID: makeMessageID(55, "file:9"), Timestamp: time.Unix(101, 0)}
	if got := ids(messagesAfter(55, messages, gone)); got != "3,4" {
		t.Errorf("anchor by time = %s", got)
	}
	newest := &database.Message{ID: makeMessageID(55, "4"), Timestamp: time.Unix(102, 0)}
	if got := ids(messagesAfter(55, messages, newest)); got != "" {
		t.Errorf("anchor at the end = %s", got)
	}
}

func TestNeedsBackfill(t *testing.T) {
	messages := []*chatworkapi.Message{msg("1", 100, "a"), msg("2", 101, "b")}
	if !needsBackfill(55, messages, nil) {
		t.Error("empty portal doesn't need backfill")
	}
	if needsBackfill(55, messages, &database.Message{ID: makeMessageID(55, "2"), Timestamp: time.Unix(101, 0)}) {
		t.Error("up to date portal needs backfill")
	}
	if !needsBackfill(55, messages, &database.Message{ID: makeMessageID(55, "1"), Timestamp: time.Unix(100, 0)}) {
		t.Error("outdated portal doesn't need backfill")
	}
	if needsBackfill(55, nil, nil) {
		t.Error("empty room needs backfill")
	}
}

func TestReadState(t *testing.T) {
	messages := []*chatworkapi.Message{msg("1", 100, "a"), msg("2", 101, "b"), msg("3", 102, "c")}
	if markRead, _ := readState(&chatworkapi.Room{UnreadNum: 0}, messages); !markRead {
		t.Error("read room isn't marked read")
	}
	markRead, upTo := readState(&chatworkapi.Room{UnreadNum: 2}, messages)
	if markRead || !upTo.Equal(time.Unix(100, 0)) {
		t.Errorf("two unread = %v, %s", markRead, upTo)
	}
	if markRead, upTo := readState(&chatworkapi.Room{UnreadNum: 5}, messages); markRead || !upTo.IsZero() {
		t.Errorf("all unread = %v, %s", markRead, upTo)
	}
}

func TestHandleExisting(t *testing.T) {
	cc := testClient(t)
	portal := &bridgev2.Portal{Portal: &database.Portal{PortalKey: cc.makePortalKey(55)}}
	parts := func(hash string) []*database.Message {
		return []*database.Message{{ID: makeMessageID(55, "1"), Metadata: &MessageMetadata{BodyHash: hash, HasText: true}}}
	}
	ctx := context.Background()

	// Same body: nothing to do.
	res, err := cc.handleExisting(ctx, portal, nil, parts(hashBody("a")), msg("1", 100, "a"))
	if err != nil || res.SaveParts || len(res.SubEvents) != 0 {
		t.Errorf("same body = %+v, %v", res, err)
	}
	// Sent from Matrix: adopt the body without an edit.
	existing := parts("")
	res, _ = cc.handleExisting(ctx, portal, nil, existing, msg("1", 100, "a"))
	if !res.SaveParts || len(res.SubEvents) != 0 || existing[0].Metadata.(*MessageMetadata).BodyHash != hashBody("a") {
		t.Errorf("adopted body = %+v", res)
	}
	// Changed body: an edit from the original sender.
	edited := msg("1", 100, "b")
	edited.UpdateTime = 200
	res, _ = cc.handleExisting(ctx, portal, nil, parts(hashBody("a")), edited)
	if !res.SaveParts || len(res.SubEvents) != 1 {
		t.Fatalf("edit = %+v", res)
	}
	edit, ok := res.SubEvents[0].(*simplevent.Message[*chatworkapi.Message])
	if !ok || edit.GetType() != bridgev2.RemoteEventEdit || !edit.GetSender().ForceEditOrigSender || edit.TargetMessage != makeMessageID(55, "1") {
		t.Errorf("edit event = %+v", res.SubEvents[0])
	}
	// Deleted body: a removal.
	res, _ = cc.handleExisting(ctx, portal, nil, parts(hashBody("a")), msg("1", 100, "[deleted]"))
	if len(res.SubEvents) != 1 || res.SubEvents[0].GetType() != bridgev2.RemoteEventMessageRemove {
		t.Errorf("deletion = %+v", res)
	}
}

func TestConvertEdit(t *testing.T) {
	cc := testClient(t)
	portal := &bridgev2.Portal{Portal: &database.Portal{PortalKey: cc.makePortalKey(55)}}
	existing := []*database.Message{
		{ID: "55-1", Metadata: &MessageMetadata{}},
		{ID: "55-1", PartID: "1", Metadata: &MessageMetadata{HasText: true}},
	}
	cc.users.put(101, cachedUser{Name: "Taro"})
	edit, err := cc.convertEdit(context.Background(), portal, nil, existing, msg("1", 100, "new text"))
	if err != nil {
		t.Fatal(err)
	}
	if len(edit.ModifiedParts) != 1 || edit.ModifiedParts[0].Part != existing[1] || edit.ModifiedParts[0].Content.Body != "new text" {
		t.Errorf("edit = %+v", edit.ModifiedParts[0])
	}
	if _, err := cc.convertEdit(context.Background(), portal, nil, existing[:1], msg("1", 100, "x")); !errors.Is(err, bridgev2.ErrIgnoringRemoteEvent) {
		t.Errorf("edit of a file = %v", err)
	}
}

func TestUserCache(t *testing.T) {
	uc := newUserCache()
	uc.put(101, cachedUser{Name: "Taro", ChatworkID: "taro", AvatarURL: "https://example.com/a.png"})
	uc.put(101, cachedUser{Name: "Taro Y"})
	user, ok := uc.get(101)
	if !ok || user.Name != "Taro Y" || user.ChatworkID != "taro" || user.AvatarURL == "" {
		t.Errorf("merged user = %+v", user)
	}
	uc.put(0, cachedUser{Name: "nobody"})
	if _, ok := uc.get(0); ok {
		t.Error("cached account 0")
	}
}

func TestValidateToken(t *testing.T) {
	if token, err := validateToken("  abc123\n"); err != nil || token != "abc123" {
		t.Errorf("validateToken = %q, %v", token, err)
	}
	for _, bad := range []string{"", "   ", "abc def"} {
		if _, err := validateToken(bad); err == nil {
			t.Errorf("validateToken(%q) passed", bad)
		}
	}
}

func TestLoginErrors(t *testing.T) {
	cases := []struct {
		status int
		body   string
		want   error
	}{
		{http.StatusUnauthorized, `{"errors":["Invalid API token"]}`, ErrLoginInvalidToken},
		{http.StatusForbidden, `{"errors":["API is not allowed"]}`, ErrLoginAPINotAllowed},
		{http.StatusTooManyRequests, `{"errors":["Rate limit exceeded"]}`, ErrLoginRateLimited},
	}
	for _, c := range cases {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("x-chatworktoken") != "secret-token" {
				t.Errorf("token header = %q", r.Header.Get("x-chatworktoken"))
			}
			w.Header().Set("x-ratelimit-reset", "1")
			w.WriteHeader(c.status)
			_, _ = w.Write([]byte(c.body))
		}))
		cc := &ChatworkConnector{}
		api := cc.newAPIClient("secret-token")
		api.BaseURL = srv.URL
		_, err := api.Me(context.Background())
		srv.Close()
		got := loginError(err)
		if !errors.Is(got, c.want) {
			t.Errorf("status %d: loginError = %v, want %v", c.status, got, c.want)
		}
		if strings.Contains(got.Error(), "secret-token") {
			t.Errorf("status %d: error contains the token", c.status)
		}
	}
	if err := loginError(errors.New("dial tcp: no route")); !strings.Contains(err.Error(), "failed to reach Chatwork") {
		t.Errorf("network error = %v", err)
	}
}

func TestReplyTarget(t *testing.T) {
	if got := replyTarget(55, 55, "9"); got == nil || got.MessageID != "55-9" {
		t.Errorf("same room = %+v", got)
	}
	if got := replyTarget(55, 56, "9"); got != nil {
		t.Errorf("other room = %+v", got)
	}
}

func TestDetectMimeType(t *testing.T) {
	if got := detectMimeType("photo.PNG", nil); got != "image/png" {
		t.Errorf("by extension = %q", got)
	}
	if got := detectMimeType("noext", []byte("%PDF-1.4")); got != "application/pdf" {
		t.Errorf("by content = %q", got)
	}
	if msgTypeForMime("video/mp4") != "m.video" || msgTypeForMime("application/zip") != "m.file" {
		t.Error("wrong message types")
	}
}

var _ networkid.MessageID
