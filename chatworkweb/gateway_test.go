// SPDX-License-Identifier: AGPL-3.0-or-later

package chatworkweb

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// fakeChatwork serves the web client page and gateway commands.
type fakeChatwork struct {
	t        *testing.T
	srv      *httptest.Server
	lock     sync.Mutex
	token    string
	page     string
	loggedIn bool
	// rotate sets a new session cookie on the next gateway response.
	rotate string
	// pageToken is the access token the page hands out.
	pageToken string
	commands  map[string]func(r *http.Request, pdata map[string]any) (any, string)
	calls     []string
	// files are served under /files/.
	files map[string][]byte
	// s3 receives uploads.
	s3 func(r *http.Request)
}

// testPage is the page with %s for the access token. BOX_ACCESS_TOKEN
// must not be taken for it.
const testPage = `<!DOCTYPE html><html><head><script>
var BOX_ACCESS_TOKEN = 'box-token';
var ACCESS_TOKEN = '%s';
var MYID = "4242";
var CLIENT_VER = '1.80a';
var LANGUAGE = 'ja';
var S3_PATH = '%s/s3';
var CF_PATH = 'https://cdn.example';
</script></head><body></body></html>`

func newFakeChatwork(t *testing.T) (*fakeChatwork, *Client) {
	t.Helper()
	fc := &fakeChatwork{t: t, token: "tok-1", pageToken: "tok-1", page: testPage, loggedIn: true, commands: map[string]func(*http.Request, map[string]any) (any, string){}}
	fc.srv = httptest.NewServer(http.HandlerFunc(fc.serve))
	t.Cleanup(fc.srv.Close)
	client := newClient(fc.srv.Client(), fc.srv.URL, map[string]string{"cwssid": "sess-1", "other": "x"})
	return fc, client
}

func bootstrapped(t *testing.T) (*fakeChatwork, *Client) {
	t.Helper()
	fc, client := newFakeChatwork(t)
	if _, err := client.Bootstrap(context.Background()); err != nil {
		t.Fatal(err)
	}
	return fc, client
}

func (fc *fakeChatwork) serve(w http.ResponseWriter, r *http.Request) {
	fc.lock.Lock()
	defer fc.lock.Unlock()
	if r.URL.Path == "/s3" {
		if _, ok := r.Header["Cookie"]; ok {
			fc.t.Errorf("session cookies were sent to storage")
		}
		if fc.s3 != nil {
			fc.s3(r)
		}
		w.WriteHeader(http.StatusNoContent)
		return
	}
	cookie, _ := r.Cookie("cwssid")
	if !fc.loggedIn || cookie == nil || !strings.HasPrefix(cookie.Value, "sess-") {
		http.Redirect(w, r, "/login.php?args=", http.StatusFound)
		return
	}
	if r.URL.Path == "/" {
		fc.token = fc.pageToken
		if strings.Contains(fc.page, "%s") {
			_, _ = fmt.Fprintf(w, fc.page, fc.pageToken, fc.srv.URL)
		} else {
			_, _ = w.Write([]byte(fc.page))
		}
		return
	}
	if r.URL.Path == "/gateway/download_file.php" {
		http.Redirect(w, r, "/files/"+r.URL.Query().Get("file_id"), http.StatusFound)
		return
	}
	if name, ok := strings.CutPrefix(r.URL.Path, "/files/"); ok {
		_, _ = w.Write(fc.files[name])
		return
	}
	cmd, ok := strings.CutPrefix(r.URL.Path, "/gateway/")
	if !ok || !strings.HasSuffix(cmd, ".php") {
		http.NotFound(w, r)
		return
	}
	cmd = strings.TrimSuffix(cmd, ".php")
	fc.calls = append(fc.calls, cmd)
	q := r.URL.Query()
	if q.Get("myid") != "4242" || q.Get("_v") != "1.80a" || q.Get("_av") != "5" || q.Get("ln") != "ja" {
		fc.t.Errorf("%s: missing common parameters: %s", cmd, r.URL.RawQuery)
	}
	if r.Header.Get("X-Requested-With") != "XMLHttpRequest" {
		fc.t.Errorf("%s: not sent as XHR", cmd)
	}
	if fc.rotate != "" {
		http.SetCookie(w, &http.Cookie{Name: "cwssid", Value: fc.rotate, Path: "/"})
		fc.rotate = ""
	}
	_ = r.ParseForm()
	if len(r.PostForm) != 1 {
		fc.t.Errorf("%s: expected only pdata in the form, got %v", cmd, r.PostForm)
	}
	var pdata map[string]any
	if err := json.Unmarshal([]byte(r.PostFormValue("pdata")), &pdata); err != nil {
		fc.t.Errorf("%s: pdata isn't JSON: %v", cmd, err)
	}
	if pdata["_t"] != fc.token {
		writeJSON(w, map[string]any{"status": map[string]any{"success": false, "message": "INVALID TOKEN"}, "result": []any{}})
		return
	}
	delete(pdata, "_t")
	handler := fc.commands[cmd]
	if handler == nil {
		writeJSON(w, map[string]any{"status": map[string]any{"success": false, "message": "unknown command"}})
		return
	}
	result, failure := handler(r, pdata)
	if failure != "" {
		writeJSON(w, map[string]any{"status": map[string]any{"success": false, "message": failure}})
		return
	}
	writeJSON(w, map[string]any{"status": map[string]any{"success": true}, "result": result})
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

func TestBootstrapReadsThePage(t *testing.T) {
	_, client := newFakeChatwork(t)
	sess, err := client.Bootstrap(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if sess.MyID != "4242" || sess.ClientVer != "1.80a" || sess.Language != "ja" || client.MyID() != "4242" {
		t.Errorf("unexpected session %+v", sess)
	}
	if client.token != "tok-1" || client.CDNPath() != "https://cdn.example" || !strings.HasSuffix(client.s3Path, "/s3") {
		t.Errorf("unexpected page values %q %q %q", client.token, client.CDNPath(), client.s3Path)
	}
}

func TestBootstrapLoggedOutAndChangedPage(t *testing.T) {
	fc, client := newFakeChatwork(t)
	fc.loggedIn = false
	if _, err := client.Bootstrap(context.Background()); !errors.Is(err, ErrLoggedOut) {
		t.Errorf("expected ErrLoggedOut, got %v", err)
	}
	fc.loggedIn = true
	fc.page = "<html><script>var SOMETHING_ELSE = 1; var BOX_ACCESS_TOKEN = 'x';</script></html>"
	if _, err := client.Bootstrap(context.Background()); !errors.Is(err, ErrPageChanged) {
		t.Errorf("expected ErrPageChanged, got %v", err)
	}
}

func TestCallSendsPdataAndDecodesResult(t *testing.T) {
	fc, client := newFakeChatwork(t)
	fc.commands["send_chat"] = func(r *http.Request, pdata map[string]any) (any, string) {
		if r.URL.Query().Get("room_id") != "77" || pdata["text"] != "hello" {
			t.Errorf("unexpected send_chat request %s %v", r.URL.RawQuery, pdata)
		}
		return map[string]any{"new_message_id": "1500"}, ""
	}
	fc.commands["fails"] = func(*http.Request, map[string]any) (any, string) { return nil, "room not found" }
	if _, err := client.Bootstrap(context.Background()); err != nil {
		t.Fatal(err)
	}
	var out struct {
		NewMessageID string `json:"new_message_id"`
	}
	err := client.Call(context.Background(), "send_chat", Form{Query: map[string][]string{"room_id": {"77"}}, Body: map[string]any{"text": "hello"}}, &out)
	if err != nil || out.NewMessageID != "1500" {
		t.Fatalf("send_chat: %v %+v", err, out)
	}
	err = client.Call(context.Background(), "fails", Form{}, nil)
	var gerr *GatewayError
	if !errors.As(err, &gerr) || gerr.Message != "room not found" {
		t.Errorf("expected a gateway error, got %v", err)
	}
}

func TestCallRefreshesTheTokenOnce(t *testing.T) {
	fc, client := newFakeChatwork(t)
	fc.commands["get_update"] = func(*http.Request, map[string]any) (any, string) { return map[string]any{"last_id": "9"}, "" }
	if _, err := client.Bootstrap(context.Background()); err != nil {
		t.Fatal(err)
	}
	// The server now wants the token a fresh page hands out.
	fc.token = "tok-expired-on-server"
	fc.pageToken = "tok-2"
	if err := client.Call(context.Background(), "get_update", Form{}, nil); err != nil {
		t.Fatalf("expected the refresh to fix the call: %v", err)
	}
	if got := strings.Join(fc.calls, ","); got != "get_update,get_update" || client.token != "tok-2" {
		t.Errorf("unexpected calls %s with token %s", got, client.token)
	}
	// A session that ended can't be refreshed.
	fc.loggedIn = false
	if err := client.Call(context.Background(), "get_update", Form{}, nil); !errors.Is(err, ErrLoggedOut) {
		t.Errorf("expected ErrLoggedOut, got %v", err)
	}
}

func TestCookieRotationIsReported(t *testing.T) {
	fc, client := newFakeChatwork(t)
	fc.commands["get_update"] = func(*http.Request, map[string]any) (any, string) { return map[string]any{}, "" }
	var got map[string]string
	client.OnCookies = func(cookies map[string]string) { got = cookies }
	if _, err := client.Bootstrap(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got != nil {
		t.Errorf("no cookie changed, but got %v", got)
	}
	fc.rotate = "sess-2"
	if err := client.Call(context.Background(), "get_update", Form{}, nil); err != nil {
		t.Fatal(err)
	}
	if got["cwssid"] != "sess-2" || got["other"] != "x" {
		t.Errorf("expected the rotated jar, got %v", got)
	}
	if client.Cookies()["cwssid"] != "sess-2" {
		t.Errorf("client kept the old cookie")
	}
}
