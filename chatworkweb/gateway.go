// SPDX-License-Identifier: AGPL-3.0-or-later

package chatworkweb

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
)

// Client calls the gateway as the web client does, with the session
// cookies of a signed-in browser. Call Bootstrap before anything else.
type Client struct {
	// OnCookies is called with the whole cookie jar when Chatwork changes a
	// session cookie, so the caller can store it. It must not call back
	// into the client.
	OnCookies func(cookies map[string]string)

	base *url.URL
	http *http.Client
	// files follows redirects, for downloads that may lead to storage.
	files   *http.Client
	jar     *cookiejar.Jar
	cookies map[string]string

	lock       sync.RWMutex
	token      string
	myID       string
	clientVer  string
	language   string
	s3Path     string
	cdnPath    string
	refreshGen int

	refreshLock sync.Mutex
	cookieLock  sync.Mutex
}

// Session is what Bootstrap reads from the web client page.
type Session struct {
	MyID      string
	ClientVer string
	Language  string
}

const (
	// defaultS3Path is where uploads went when the page didn't say.
	defaultS3Path = "https://tky-chat-work-appdata.s3.amazonaws.com"
	// defaultCDNPath serves avatars and room icons.
	defaultCDNPath = "https://appdata.chatwork.com"
)

// NewClient makes a client with the given session cookies (name to value,
// as a browser sends them to www.chatwork.com). httpClient supplies the
// transport and timeout; it may be nil.
func NewClient(httpClient *http.Client, cookies map[string]string) *Client {
	return newClient(httpClient, BaseURL, cookies)
}

func newClient(httpClient *http.Client, base string, cookies map[string]string) *Client {
	if httpClient == nil {
		httpClient = http.DefaultClient
	}
	baseURL, err := url.Parse(base)
	if err != nil {
		panic(err)
	}
	jar, _ := cookiejar.New(nil)
	list := make([]*http.Cookie, 0, len(cookies))
	for name, value := range cookies {
		list = append(list, &http.Cookie{Name: name, Value: value, Path: "/"})
	}
	jar.SetCookies(baseURL, list)
	return &Client{
		base: baseURL,
		http: &http.Client{
			Transport: httpClient.Transport,
			Timeout:   httpClient.Timeout,
			Jar:       jar,
			// A redirect means the session ended (it goes to the login
			// page); following it would only fetch that page.
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
		files: &http.Client{
			Transport: httpClient.Transport,
			Jar:       jar,
			// Files redirect to storage, but a redirect to the login page
			// means the session ended.
			CheckRedirect: func(req *http.Request, via []*http.Request) error {
				if req.URL.Host == baseURL.Host && isLoginPath(req.URL.Path) {
					return ErrLoggedOut
				}
				if len(via) >= 10 {
					return errors.New("stopped after 10 redirects")
				}
				return nil
			},
		},
		jar:     jar,
		cookies: maps.Clone(cookies),
		s3Path:  defaultS3Path,
		cdnPath: defaultCDNPath,
	}
}

// HTTPClient is the client's HTTP client, with the session cookies. Its
// timeout fits gateway calls, not long downloads.
func (c *Client) HTTPClient() *http.Client {
	return c.http
}

// Cookies returns the current session cookies.
func (c *Client) Cookies() map[string]string {
	c.cookieLock.Lock()
	defer c.cookieLock.Unlock()
	return maps.Clone(c.cookies)
}

// noteCookies checks whether a response changed the session cookies.
func (c *Client) noteCookies() {
	current := make(map[string]string)
	for _, cookie := range c.jar.Cookies(c.base) {
		current[cookie.Name] = cookie.Value
	}
	c.cookieLock.Lock()
	changed := !maps.Equal(current, c.cookies)
	if changed {
		c.cookies = current
	}
	c.cookieLock.Unlock()
	if changed && c.OnCookies != nil {
		c.OnCookies(maps.Clone(current))
	}
}

// MyID is the account ID of the session, once bootstrapped.
func (c *Client) MyID() string {
	c.lock.RLock()
	defer c.lock.RUnlock()
	return c.myID
}

// ClientVer is the web client version the page asked for.
func (c *Client) ClientVer() string {
	c.lock.RLock()
	defer c.lock.RUnlock()
	return c.clientVer
}

var (
	// The page sets its globals in inline scripts, e.g.
	// var CLIENT_VER = '1.80a'; (BOX_ACCESS_TOKEN must not match).
	pageVarPattern = regexp.MustCompile(`\b(ACCESS_TOKEN|MYID|CLIENT_VER|LANGUAGE|S3_PATH|CF_PATH)\s*=\s*(?:"([^"]*)"|'([^']*)'|(\d+))`)
	loginPathRe    = regexp.MustCompile(`(?i)login\.php|authentication\.php|auth\.chatwork\.com|/signin|/login`)
)

// pageVars reads the inline globals of the web client page.
func pageVars(page []byte) map[string]string {
	vars := make(map[string]string)
	for _, m := range pageVarPattern.FindAllSubmatch(page, -1) {
		name := string(m[1])
		if _, ok := vars[name]; ok {
			continue
		}
		vars[name] = string(m[2]) + string(m[3]) + string(m[4])
	}
	return vars
}

// Bootstrap loads the web client page and reads the session's access
// token, account ID and client version from it. It returns ErrLoggedOut if
// the page sends the browser to sign in.
func (c *Client) Bootstrap(ctx context.Context) (*Session, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.base.String()+"/", nil)
	if err != nil {
		return nil, err
	}
	setBrowserHeaders(req)
	req.Header.Set("Accept", "text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8")
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("chatwork: load web client: %w", err)
	}
	defer resp.Body.Close()
	c.noteCookies()
	switch {
	case resp.StatusCode >= 300 && resp.StatusCode < 400:
		return nil, ErrLoggedOut
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		return nil, ErrLoggedOut
	case resp.StatusCode != http.StatusOK:
		return nil, &HTTPError{Command: "web client page", StatusCode: resp.StatusCode}
	}
	page, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return nil, fmt.Errorf("chatwork: read web client: %w", err)
	}
	vars := pageVars(page)
	if vars["ACCESS_TOKEN"] == "" || vars["MYID"] == "" {
		if loginPathRe.Match(page) && !bytes.Contains(page, []byte("ACCESS_TOKEN")) {
			return nil, ErrLoggedOut
		}
		return nil, ErrPageChanged
	}
	sess := &Session{MyID: vars["MYID"], ClientVer: vars["CLIENT_VER"], Language: vars["LANGUAGE"]}
	if sess.Language == "" {
		sess.Language = "en"
	}
	c.lock.Lock()
	c.token = vars["ACCESS_TOKEN"]
	c.myID = sess.MyID
	c.clientVer = sess.ClientVer
	c.language = sess.Language
	if s3 := vars["S3_PATH"]; c.trustedURL(s3) {
		c.s3Path = strings.TrimSuffix(s3, "/")
	}
	if cdn := vars["CF_PATH"]; c.trustedURL(cdn) {
		c.cdnPath = strings.TrimSuffix(cdn, "/")
	}
	c.refreshGen++
	c.lock.Unlock()
	return sess, nil
}

// trustedURL reports whether a URL from the page may be used: HTTPS, or
// plain HTTP when the client itself talks plain HTTP (in tests).
func (c *Client) trustedURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return false
	}
	return u.Scheme == "https" || u.Scheme == c.base.Scheme
}

// CDNPath is where avatars and room icons are.
func (c *Client) CDNPath() string {
	c.lock.RLock()
	defer c.lock.RUnlock()
	return c.cdnPath
}

func setBrowserHeaders(req *http.Request) {
	req.Header.Set("User-Agent", UserAgent)
	req.Header.Set("Accept-Language", "en-US,en;q=0.9")
}

// envelope is every gateway response.
type envelope struct {
	Status struct {
		Success bool            `json:"success"`
		Message json.RawMessage `json:"message"`
	} `json:"status"`
	Result json.RawMessage `json:"result"`
}

func (e *envelope) message() string {
	raw := bytes.TrimSpace(e.Status.Message)
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return ""
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	return string(raw)
}

// sessionFailures are the status messages the web client treats as the
// end of the session.
var sessionFailures = []string{"NO LOGIN", "INVALID USER", "NO TOKEN", "INVALID TOKEN", "IP ERROR"}

// authFailure reports whether a failed response is about the access token
// or session, which loading the page again may fix.
func authFailure(status int, msg string) bool {
	if status == http.StatusUnauthorized || status == http.StatusForbidden {
		return true
	}
	return slices.Contains(sessionFailures, strings.ToUpper(strings.TrimSpace(msg)))
}

// Form is a gateway request: query parameters next to the common ones,
// and the JSON object the web client sends as pdata.
type Form struct {
	Query url.Values
	Body  any
}

// Call runs a gateway command and decodes its result into out (if not
// nil). If the gateway refuses the access token, it loads the page again
// for a new one and retries once; if that fails, it returns ErrLoggedOut.
func (c *Client) Call(ctx context.Context, cmd string, form Form, out any) error {
	c.lock.RLock()
	gen := c.refreshGen
	c.lock.RUnlock()
	result, err := c.call(ctx, cmd, form)
	var authErr *authError
	if errors.As(err, &authErr) {
		if rerr := c.refreshToken(ctx, gen); rerr != nil {
			return rerr
		}
		result, err = c.call(ctx, cmd, form)
		if errors.As(err, &authErr) {
			return fmt.Errorf("%w (%s)", ErrLoggedOut, authErr.Error())
		}
	}
	if err != nil {
		return err
	}
	if out == nil || len(result) == 0 || bytes.Equal(result, []byte("null")) {
		return nil
	}
	if err = json.Unmarshal(result, out); err != nil {
		return fmt.Errorf("chatwork: %s: bad result: %w", cmd, err)
	}
	return nil
}

type authError struct {
	cmd string
	msg string
}

func (e *authError) Error() string {
	if e.msg == "" {
		return "chatwork: " + e.cmd + ": not signed in"
	}
	return "chatwork: " + e.cmd + ": " + e.msg
}

func (c *Client) gatewayURL(cmd string, query url.Values) string {
	c.lock.RLock()
	params := url.Values{
		"myid": {c.myID},
		"_v":   {c.clientVer},
		"_av":  {"5"},
		"ln":   {c.language},
	}
	c.lock.RUnlock()
	for key, values := range query {
		params[key] = values
	}
	return c.base.String() + "/gateway/" + cmd + ".php?" + params.Encode()
}

func (c *Client) call(ctx context.Context, cmd string, form Form) (json.RawMessage, error) {
	c.lock.RLock()
	token := c.token
	c.lock.RUnlock()
	if token == "" {
		return nil, errors.New("chatwork: not bootstrapped")
	}
	pdata, err := pdataJSON(form.Body, token)
	if err != nil {
		return nil, fmt.Errorf("chatwork: %s: encode request: %w", cmd, err)
	}
	body := strings.NewReader(url.Values{"pdata": {string(pdata)}}.Encode())
	contentType := "application/x-www-form-urlencoded; charset=UTF-8"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.gatewayURL(cmd, form.Query), body)
	if err != nil {
		return nil, err
	}
	setBrowserHeaders(req)
	req.Header.Set("Content-Type", contentType)
	req.Header.Set("Accept", "application/json, text/javascript, */*; q=0.01")
	req.Header.Set("X-Requested-With", "XMLHttpRequest")
	req.Header.Set("Origin", c.base.String())
	req.Header.Set("Referer", c.base.String()+"/")
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("chatwork: %s: %w", cmd, err)
	}
	defer resp.Body.Close()
	c.noteCookies()
	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		return nil, &authError{cmd: cmd, msg: "redirected to sign in"}
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
	if err != nil {
		return nil, fmt.Errorf("chatwork: %s: read response: %w", cmd, err)
	}
	var env envelope
	if jerr := json.Unmarshal(data, &env); jerr != nil {
		if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
			return nil, &authError{cmd: cmd}
		}
		if resp.StatusCode != http.StatusOK {
			return nil, &HTTPError{Command: cmd, StatusCode: resp.StatusCode}
		}
		return nil, fmt.Errorf("chatwork: %s: bad response: %w", cmd, jerr)
	}
	if !env.Status.Success {
		msg := env.message()
		if authFailure(resp.StatusCode, msg) {
			return nil, &authError{cmd: cmd, msg: msg}
		}
		return nil, &GatewayError{Command: cmd, Message: msg, Code: resultError(env.Result)}
	}
	if resp.StatusCode != http.StatusOK {
		return nil, &HTTPError{Command: cmd, StatusCode: resp.StatusCode}
	}
	return env.Result, nil
}

// pdataJSON is the body as the web client sends it: a JSON object with
// the access token as _t.
func pdataJSON(body any, token string) ([]byte, error) {
	tokenJSON, err := json.Marshal(token)
	if err != nil {
		return nil, err
	}
	var data []byte
	if body != nil {
		if data, err = json.Marshal(body); err != nil {
			return nil, err
		}
	}
	data = bytes.TrimSpace(data)
	if len(data) == 0 || bytes.Equal(data, []byte("null")) {
		data = []byte("{}")
	}
	if data[0] != '{' {
		return nil, fmt.Errorf("body is not a JSON object")
	}
	inner := bytes.TrimSpace(data[1 : len(data)-1])
	var buf bytes.Buffer
	buf.WriteString(`{`)
	if len(inner) > 0 {
		buf.Write(inner)
		buf.WriteByte(',')
	}
	buf.WriteString(`"_t":`)
	buf.Write(tokenJSON)
	buf.WriteByte('}')
	return buf.Bytes(), nil
}

// resultError is the error code some commands put in the result.
func resultError(result json.RawMessage) string {
	var withError struct {
		Error json.RawMessage `json:"error"`
	}
	if json.Unmarshal(result, &withError) != nil || len(withError.Error) == 0 {
		return ""
	}
	var code string
	if json.Unmarshal(withError.Error, &code) == nil {
		return code
	}
	return string(withError.Error)
}

// refreshToken loads the page again for a new access token, unless
// another call already did since gen. The gateway's own get_access_token
// is for a different API and doesn't renew it.
func (c *Client) refreshToken(ctx context.Context, gen int) error {
	c.refreshLock.Lock()
	defer c.refreshLock.Unlock()
	c.lock.RLock()
	done := c.refreshGen != gen
	c.lock.RUnlock()
	if done {
		return nil
	}
	_, err := c.Bootstrap(ctx)
	return err
}

// sleepCtx waits for d or until ctx ends, reporting whether it waited.
func sleepCtx(ctx context.Context, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		return true
	case <-ctx.Done():
		return false
	}
}
