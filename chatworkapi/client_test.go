// SPDX-License-Identifier: AGPL-3.0-or-later

package chatworkapi

import (
	"context"
	"errors"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

const testToken = "test-token"

// Response bodies below are the examples from the API reference
// (developer.chatwork.com), trimmed to the fields the bridge reads.

const meJSON = `{
  "account_id": 123,
  "room_id": 322,
  "name": "John Smith",
  "chatwork_id": "tarochatworkid",
  "organization_id": 101,
  "organization_name": "Hello Company",
  "department": "Marketing",
  "avatar_image_url": "https://example.com/abc.png",
  "login_mail": "account@example.com"
}`

const roomsJSON = `[
  {
    "room_id": 123,
    "name": "Group Chat Name",
    "type": "group",
    "role": "admin",
    "sticky": false,
    "unread_num": 10,
    "mention_num": 1,
    "mytask_num": 0,
    "message_num": 122,
    "file_num": 10,
    "task_num": 17,
    "icon_path": "https://example.com/ico_group.png",
    "last_update_time": 1298905200
  }
]`

const messagesJSON = `[
  {
    "message_id": "5",
    "account": {
      "account_id": 123,
      "name": "Bob",
      "avatar_image_url": "https://example.com/ico_avatar.png"
    },
    "body": "Hello Chatwork!",
    "send_time": 1384242850,
    "update_time": 0
  },
  {
    "message_id": 1234567890123456789,
    "account": {"account_id": 456, "name": "Alice", "avatar_image_url": ""},
    "body": "[To:123]Bob edited",
    "send_time": 1384242900,
    "update_time": 1384243000
  }
]`

type recorded struct {
	method, path, query, contentType, token string
	body                                    []byte
}

type fakeServer struct {
	t       *testing.T
	mu      sync.Mutex
	reqs    []recorded
	handler func(w http.ResponseWriter, r *http.Request)
}

func newFake(t *testing.T, handler func(w http.ResponseWriter, r *http.Request)) (*Client, *fakeServer) {
	t.Helper()
	fs := &fakeServer{t: t, handler: handler}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		fs.mu.Lock()
		fs.reqs = append(fs.reqs, recorded{
			method: r.Method, path: r.URL.Path, query: r.URL.RawQuery,
			contentType: r.Header.Get("Content-Type"), token: r.Header.Get("x-chatworktoken"),
			body: body,
		})
		fs.mu.Unlock()
		r.Body = io.NopCloser(strings.NewReader(string(body)))
		handler(w, r)
	}))
	t.Cleanup(srv.Close)
	c := NewClient(testToken, srv.Client())
	c.BaseURL = srv.URL + "/v2"
	return c, fs
}

func (fs *fakeServer) last() recorded {
	fs.mu.Lock()
	defer fs.mu.Unlock()
	if len(fs.reqs) == 0 {
		fs.t.Fatal("no requests")
	}
	return fs.reqs[len(fs.reqs)-1]
}

func (fs *fakeServer) count() int {
	fs.mu.Lock()
	defer fs.mu.Unlock()
	return len(fs.reqs)
}

func writeJSON(w http.ResponseWriter, status int, body string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = io.WriteString(w, body)
}

func TestMe(t *testing.T) {
	c, fs := newFake(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("x-ratelimit-limit", "300")
		w.Header().Set("x-ratelimit-remaining", "299")
		w.Header().Set("x-ratelimit-reset", "1390941626")
		writeJSON(w, 200, meJSON)
	})
	me, err := c.Me(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if me.AccountID != 123 || me.Name != "John Smith" || me.ChatworkID != "tarochatworkid" || me.OrganizationName != "Hello Company" {
		t.Errorf("me = %+v", me)
	}
	req := fs.last()
	if req.method != "GET" || req.path != "/v2/me" || req.token != testToken {
		t.Errorf("request = %+v", req)
	}
	rl := c.RateLimit()
	if rl.Limit != 300 || rl.Remaining != 299 || rl.Reset.Unix() != 1390941626 {
		t.Errorf("rate limit = %+v", rl)
	}
}

func TestInvalidToken(t *testing.T) {
	c, _ := newFake(t, func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 401, `{"errors":["Invalid API token"]}`)
	})
	_, err := c.Me(context.Background())
	if !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("err = %v, want ErrUnauthorized", err)
	}
	var apiErr *Error
	if !errors.As(err, &apiErr) || !apiErr.HasMessage("invalid api token") {
		t.Errorf("err = %#v", err)
	}
	if strings.Contains(err.Error(), testToken) {
		t.Error("error message contains the token")
	}
}

func TestRoomsAndMessages(t *testing.T) {
	c, fs := newFake(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v2/rooms":
			writeJSON(w, 200, roomsJSON)
		case "/v2/rooms/123/messages":
			w.Header().Set("chatwork-message-limitation", "true")
			w.Header().Set("chatwork-message-limitation-summary", "free plan")
			writeJSON(w, 200, messagesJSON)
		case "/v2/rooms/124/messages":
			w.WriteHeader(204)
		default:
			http.NotFound(w, r)
		}
	})
	ctx := context.Background()
	rooms, err := c.Rooms(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(rooms) != 1 || rooms[0].RoomID != 123 || rooms[0].Type != RoomTypeGroup || rooms[0].LastUpdateTime != 1298905200 || rooms[0].UnreadNum != 10 {
		t.Errorf("rooms = %+v", rooms)
	}
	list, err := c.Messages(ctx, 123, true)
	if err != nil {
		t.Fatal(err)
	}
	if req := fs.last(); req.query != "force=1" {
		t.Errorf("query = %q", req.query)
	}
	if len(list.Messages) != 2 || !list.Limited || list.LimitedReason != "free plan" {
		t.Fatalf("list = %+v", list)
	}
	if m := list.Messages[0]; m.MessageID != "5" || m.Account.AccountID != 123 || m.Body != "Hello Chatwork!" || m.UpdateTime != 0 {
		t.Errorf("first = %+v", m)
	}
	// A numeric ID decodes to the same digits rather than a float.
	if m := list.Messages[1]; m.MessageID != "1234567890123456789" || m.UpdateTime != 1384243000 {
		t.Errorf("second = %+v", m)
	}
	empty, err := c.Messages(ctx, 124, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(empty.Messages) != 0 || fs.last().query != "force=0" {
		t.Errorf("empty = %+v, query %q", empty, fs.last().query)
	}
}

func TestPostEditDeleteRead(t *testing.T) {
	c, fs := newFake(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "POST" && r.URL.Path == "/v2/rooms/123/messages":
			writeJSON(w, 200, `{"message_id":"1234"}`)
		case r.Method == "PUT" && r.URL.Path == "/v2/rooms/123/messages/1234":
			writeJSON(w, 200, `{"message_id":"1234"}`)
		case r.Method == "DELETE" && r.URL.Path == "/v2/rooms/123/messages/1234":
			writeJSON(w, 200, `{"message_id":"1234"}`)
		case r.Method == "PUT" && r.URL.Path == "/v2/rooms/123/messages/read":
			writeJSON(w, 200, `{"unread_num":0,"mention_num":0}`)
		case r.Method == "PUT" && r.URL.Path == "/v2/rooms/123/messages/unread":
			writeJSON(w, 200, `{"unread_num":3,"mention_num":0}`)
		default:
			http.NotFound(w, r)
		}
	})
	ctx := context.Background()
	id, err := c.PostMessage(ctx, 123, "Hello & [To:1]こんにちは", false)
	if err != nil || id != "1234" {
		t.Fatalf("post = %q, %v", id, err)
	}
	req := fs.last()
	if req.contentType != "application/x-www-form-urlencoded" || req.query != "" {
		t.Errorf("post request = %+v", req)
	}
	if got := string(req.body); got != "body=Hello+%26+%5BTo%3A1%5D%E3%81%93%E3%82%93%E3%81%AB%E3%81%A1%E3%81%AF&self_unread=0" {
		t.Errorf("post body = %q", got)
	}
	if err = c.EditMessage(ctx, 123, "1234", "edited"); err != nil {
		t.Fatal(err)
	}
	if req = fs.last(); req.method != "PUT" || string(req.body) != "body=edited" {
		t.Errorf("edit request = %+v", req)
	}
	if err = c.DeleteMessage(ctx, 123, "1234"); err != nil {
		t.Fatal(err)
	}
	status, err := c.MarkRead(ctx, 123, "1234")
	if err != nil || status.UnreadNum != 0 {
		t.Fatalf("read = %+v, %v", status, err)
	}
	if req = fs.last(); string(req.body) != "message_id=1234" {
		t.Errorf("read body = %q", req.body)
	}
	status, err = c.MarkUnread(ctx, 123, "1234")
	if err != nil || status.UnreadNum != 3 {
		t.Fatalf("unread = %+v, %v", status, err)
	}
}

func TestEditForbidden(t *testing.T) {
	c, _ := newFake(t, func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 403, `{"errors":["You can only edit the message you sent."]}`)
	})
	err := c.EditMessage(context.Background(), 1, "2", "x")
	if !errors.Is(err, ErrForbidden) || !strings.Contains(err.Error(), "only edit the message you sent") {
		t.Errorf("err = %v", err)
	}
}

func TestUploadFile(t *testing.T) {
	c, fs := newFake(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "POST" && r.URL.Path == "/v2/rooms/123/files":
			writeJSON(w, 200, `{"file_id":3}`)
		case r.Method == "GET" && r.URL.Path == "/v2/rooms/123/files/3":
			writeJSON(w, 200, `{"file_id":3,"account":{"account_id":123,"name":"Bob","avatar_image_url":""},
				"message_id":"22","filename":"README.md","filesize":2232,"upload_time":1384414750,
				"download_url":"https://example.com/link/to/file"}`)
		default:
			http.NotFound(w, r)
		}
	})
	ctx := context.Background()
	fileID, err := c.UploadFile(ctx, 123, `say "hi".txt`, "text/plain", []byte("hello"), "caption")
	if err != nil || fileID != 3 {
		t.Fatalf("upload = %d, %v", fileID, err)
	}
	req := fs.last()
	mediaType, params, err := mime.ParseMediaType(req.contentType)
	if err != nil || mediaType != "multipart/form-data" {
		t.Fatalf("content type = %q", req.contentType)
	}
	mr := multipart.NewReader(strings.NewReader(string(req.body)), params["boundary"])
	fields := map[string]string{}
	var fileName, fileType string
	for {
		part, err := mr.NextPart()
		if err == io.EOF {
			break
		} else if err != nil {
			t.Fatal(err)
		}
		data, _ := io.ReadAll(part)
		fields[part.FormName()] = string(data)
		if part.FormName() == "file" {
			fileName, fileType = part.FileName(), part.Header.Get("Content-Type")
		}
	}
	if fields["file"] != "hello" || fields["message"] != "caption" || fileName != `say "hi".txt` || fileType != "text/plain" {
		t.Errorf("fields = %v, file %q %q", fields, fileName, fileType)
	}
	file, err := c.File(ctx, 123, 3, true)
	if err != nil {
		t.Fatal(err)
	}
	if fs.last().query != "create_download_url=1" || file.MessageID != "22" || file.DownloadURL == "" || file.Filesize != 2232 {
		t.Errorf("file = %+v, query %q", file, fs.last().query)
	}
	if _, err = c.UploadFile(ctx, 123, "big", "", make([]byte, MaxUploadSize+1), ""); !errors.Is(err, ErrFileTooLarge) {
		t.Errorf("big upload err = %v", err)
	}
}

func TestDownloadDoesNotSendToken(t *testing.T) {
	c, fs := newFake(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "0123456789")
	})
	data, err := c.Download(context.Background(), c.BaseURL+"/file", 0)
	if err != nil || string(data) != "0123456789" {
		t.Fatalf("download = %q, %v", data, err)
	}
	if fs.last().token != "" {
		t.Error("download sent the token")
	}
	var tooLarge *TooLargeError
	if _, err = c.Download(context.Background(), c.BaseURL+"/file", 5); !errors.As(err, &tooLarge) {
		t.Errorf("err = %v, want TooLargeError", err)
	}
}

type fakeClock struct {
	mu    sync.Mutex
	now   time.Time
	slept []time.Duration
}

func (fc *fakeClock) Now() time.Time {
	fc.mu.Lock()
	defer fc.mu.Unlock()
	return fc.now
}

func (fc *fakeClock) Sleep(ctx context.Context, d time.Duration) error {
	fc.mu.Lock()
	defer fc.mu.Unlock()
	fc.slept = append(fc.slept, d)
	fc.now = fc.now.Add(d)
	return ctx.Err()
}

func withClock(c *Client, start time.Time) *fakeClock {
	fc := &fakeClock{now: start}
	c.now = fc.Now
	c.sleep = fc.Sleep
	return fc
}

func TestBackgroundLeavesReserve(t *testing.T) {
	start := time.Unix(1_800_000_000, 0)
	c, _ := newFake(t, func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, `[]`)
	})
	fc := withClock(c, start)
	c.rate = RateLimit{Limit: 300, Remaining: DefaultReserve, Reset: start.Add(2 * time.Minute)}

	// The user's own request goes ahead.
	if _, err := c.Rooms(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(fc.slept) != 0 {
		t.Errorf("interactive request slept %v", fc.slept)
	}
	// Background work waits for the window to reset.
	c.rate = RateLimit{Limit: 300, Remaining: DefaultReserve, Reset: start.Add(2 * time.Minute)}
	if _, err := c.Rooms(Background(context.Background())); err != nil {
		t.Fatal(err)
	}
	if len(fc.slept) != 1 || fc.slept[0] < 2*time.Minute || fc.slept[0] > 2*time.Minute+time.Second {
		t.Errorf("background request slept %v", fc.slept)
	}
}

func TestAccountRateLimitRetries(t *testing.T) {
	start := time.Unix(1_800_000_000, 0)
	var calls int
	var mu sync.Mutex
	c, fs := newFake(t, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		calls++
		n := calls
		mu.Unlock()
		if n == 1 {
			w.Header().Set("x-ratelimit-limit", "300")
			w.Header().Set("x-ratelimit-remaining", "0")
			w.Header().Set("x-ratelimit-reset", "1800000020")
			writeJSON(w, 429, `{"errors":["Rate limit exceeded"]}`)
			return
		}
		writeJSON(w, 200, `[]`)
	})
	fc := withClock(c, start)
	if _, err := c.Rooms(context.Background()); err != nil {
		t.Fatal(err)
	}
	if fs.count() != 2 {
		t.Errorf("requests = %d, want 2", fs.count())
	}
	if len(fc.slept) != 1 || fc.slept[0] < 20*time.Second || fc.slept[0] > maxInteractiveWait {
		t.Errorf("slept %v, want about 20s", fc.slept)
	}
}

func TestRoomPostLimitRetries(t *testing.T) {
	var calls int
	var mu sync.Mutex
	c, fs := newFake(t, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		calls++
		n := calls
		mu.Unlock()
		if n == 1 {
			writeJSON(w, 429, `{"errors":["Rate limit for message posting per room exceeded."]}`)
			return
		}
		writeJSON(w, 200, `{"message_id":"9"}`)
	})
	fc := withClock(c, time.Unix(1_800_000_000, 0))
	id, err := c.PostMessage(context.Background(), 1, "hi", false)
	if err != nil || id != "9" {
		t.Fatalf("post = %q, %v", id, err)
	}
	if fs.count() != 2 || len(fc.slept) == 0 || fc.slept[0] != roomPostRetryDelay {
		t.Errorf("requests = %d, slept %v", fs.count(), fc.slept)
	}
}

func TestRateLimitGivesUp(t *testing.T) {
	c, fs := newFake(t, func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 429, `{"errors":["Rate limit exceeded"]}`)
	})
	fc := withClock(c, time.Unix(1_800_000_000, 0))
	// Background work waits for the window and retries.
	_, err := c.Rooms(Background(context.Background()))
	if !errors.Is(err, ErrRateLimited) {
		t.Errorf("err = %v, want ErrRateLimited", err)
	}
	if fs.count() != maxRetries {
		t.Errorf("requests = %d, want %d", fs.count(), maxRetries)
	}
	// Requests the user waits on fail instead of waiting minutes.
	slept := len(fc.slept)
	_, err = c.Rooms(context.Background())
	if !errors.Is(err, ErrRateLimited) {
		t.Errorf("interactive err = %v, want ErrRateLimited", err)
	}
	if fs.count() != maxRetries || len(fc.slept) != slept {
		t.Errorf("interactive request was sent or waited: requests = %d, slept %v", fs.count(), fc.slept)
	}
}
