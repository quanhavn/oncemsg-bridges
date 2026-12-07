// SPDX-License-Identifier: AGPL-3.0-or-later

// Package chatworkapi is a small client for the Chatwork REST API v2
// (https://developer.chatwork.com). It covers what the bridge needs: the
// account, rooms, members, contacts, messages and files. It tracks the
// rate limit headers so background polling leaves room for the user's own
// sends.
package chatworkapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog"
)

const (
	DefaultBaseURL = "https://api.chatwork.com/v2"

	// MaxUploadSize is the largest file POST /rooms/{room_id}/files takes.
	// The docs say 5 MB; the decimal reading is the safe one.
	MaxUploadSize = 5 * 1000 * 1000

	// MaxMessagesPerFetch is the most GET /rooms/{room_id}/messages returns.
	MaxMessagesPerFetch = 100

	// DefaultReserve is how many requests of the rate limit window background
	// work leaves for requests the user is waiting on.
	DefaultReserve = 30

	// roomPostRetryDelay is how long to wait after the per-room posting
	// limit (10 posts per 10 seconds) is hit.
	roomPostRetryDelay = 10 * time.Second
	// maxRateWait caps a wait for the rate limit window to reset, in case
	// the reset header is far off or bogus. Windows are 5 minutes.
	maxRateWait = 6 * time.Minute
	// maxInteractiveWait is the longest a request the user is waiting on
	// (a login, a sent message) waits for the window; past it, the
	// request fails with ErrRateLimited instead of hanging.
	maxInteractiveWait = 30 * time.Second
	maxRetries         = 3
)

var (
	// ErrUnauthorized means the token is invalid or was revoked.
	ErrUnauthorized = errors.New("chatwork: invalid API token")
	ErrForbidden    = errors.New("chatwork: forbidden")
	ErrNotFound     = errors.New("chatwork: not found")
	ErrRateLimited  = errors.New("chatwork: rate limited")
	ErrFileTooLarge = errors.New("chatwork: file is larger than 5 MB")
)

// Error is an error response from the API.
type Error struct {
	StatusCode int
	Messages   []string
}

func (e *Error) Error() string {
	if len(e.Messages) == 0 {
		return fmt.Sprintf("chatwork: HTTP %d", e.StatusCode)
	}
	return fmt.Sprintf("chatwork: HTTP %d: %s", e.StatusCode, strings.Join(e.Messages, "; "))
}

func (e *Error) Is(target error) bool {
	switch target {
	case ErrUnauthorized:
		return e.StatusCode == http.StatusUnauthorized
	case ErrForbidden:
		return e.StatusCode == http.StatusForbidden
	case ErrNotFound:
		return e.StatusCode == http.StatusNotFound
	case ErrRateLimited:
		return e.StatusCode == http.StatusTooManyRequests
	}
	return false
}

// HasMessage reports whether one of the error's messages contains s.
func (e *Error) HasMessage(s string) bool {
	s = strings.ToLower(s)
	for _, msg := range e.Messages {
		if strings.Contains(strings.ToLower(msg), s) {
			return true
		}
	}
	return false
}

// RateLimit is the state of the rate limit window, from the x-ratelimit-*
// response headers.
type RateLimit struct {
	Limit     int
	Remaining int
	Reset     time.Time
}

// Known reports whether a response has reported the rate limit yet.
func (rl RateLimit) Known() bool {
	return rl.Limit > 0
}

type ctxKey int

const backgroundKey ctxKey = iota

// Background marks requests made with the returned context as background
// work, such as polling and backfill. Background requests wait for the next
// rate limit window when fewer than Client.Reserve requests are left, so the
// user's own sends, edits and read markers still go through.
func Background(ctx context.Context) context.Context {
	return context.WithValue(ctx, backgroundKey, true)
}

func isBackground(ctx context.Context) bool {
	bg, _ := ctx.Value(backgroundKey).(bool)
	return bg
}

// Client is a Chatwork API client for one API token. It's safe for
// concurrent use.
type Client struct {
	BaseURL string
	HTTP    *http.Client
	// Reserve is how many requests background work leaves in each window.
	Reserve int

	token string

	rateLock sync.Mutex
	rate     RateLimit

	// Overridable in tests.
	now   func() time.Time
	sleep func(ctx context.Context, d time.Duration) error
}

// NewClient makes a client for an API token. A nil httpClient means
// http.DefaultClient.
func NewClient(token string, httpClient *http.Client) *Client {
	if httpClient == nil {
		httpClient = http.DefaultClient
	}
	return &Client{
		BaseURL: DefaultBaseURL,
		HTTP:    httpClient,
		Reserve: DefaultReserve,
		token:   token,
		now:     time.Now,
		sleep:   sleepCtx,
	}
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// RateLimit returns the last known rate limit state.
func (c *Client) RateLimit() RateLimit {
	c.rateLock.Lock()
	defer c.rateLock.Unlock()
	return c.rate
}

// waitForBudget blocks until the rate limit allows another request, then
// counts it against the window.
func (c *Client) waitForBudget(ctx context.Context) error {
	floor := 0
	if isBackground(ctx) {
		floor = max(c.Reserve, 0)
	}
	for {
		c.rateLock.Lock()
		now := c.now()
		rl := c.rate
		if !rl.Known() || !rl.Reset.After(now) || rl.Remaining > floor {
			if rl.Known() && rl.Reset.After(now) {
				c.rate.Remaining--
			}
			c.rateLock.Unlock()
			return nil
		}
		wait := min(rl.Reset.Sub(now)+500*time.Millisecond, maxRateWait)
		c.rateLock.Unlock()
		if floor == 0 && wait > maxInteractiveWait {
			return fmt.Errorf("%w: the request window resets in %s", ErrRateLimited, wait.Round(time.Second))
		}
		zerolog.Ctx(ctx).Debug().
			Stringer("wait", wait).
			Int("remaining", rl.Remaining).
			Bool("background", floor > 0).
			Msg("Waiting for the Chatwork rate limit window to reset")
		if err := c.sleep(ctx, wait); err != nil {
			return err
		}
		c.rateLock.Lock()
		if !c.rate.Reset.After(c.now()) {
			// The window passed without a response to say what the new one
			// is. Forget the old one rather than waiting on it again.
			c.rate = RateLimit{}
		}
		c.rateLock.Unlock()
	}
}

func (c *Client) updateRateLimit(header http.Header, rateLimited bool) {
	limit, errL := strconv.Atoi(header.Get("x-ratelimit-limit"))
	remaining, errR := strconv.Atoi(header.Get("x-ratelimit-remaining"))
	reset, errT := strconv.ParseInt(header.Get("x-ratelimit-reset"), 10, 64)
	c.rateLock.Lock()
	defer c.rateLock.Unlock()
	if errL == nil && errR == nil && errT == nil && limit > 0 {
		c.rate = RateLimit{Limit: limit, Remaining: remaining, Reset: time.Unix(reset, 0)}
	}
	if rateLimited {
		c.rate.Remaining = 0
		if !c.rate.Known() {
			c.rate.Limit = 1
		}
		if !c.rate.Reset.After(c.now()) {
			c.rate.Reset = c.now().Add(time.Minute)
		}
	}
}

type request struct {
	method      string
	path        string
	query       url.Values
	body        []byte
	contentType string
}

func (c *Client) do(ctx context.Context, req request, out any) (*http.Response, error) {
	var lastErr error
	for attempt := 0; attempt < maxRetries; attempt++ {
		resp, data, err := c.doOnce(ctx, req)
		if err != nil {
			return nil, err
		}
		if resp.StatusCode == http.StatusNoContent {
			return resp, nil
		}
		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			if out != nil && len(bytes.TrimSpace(data)) > 0 {
				if err = json.Unmarshal(data, out); err != nil {
					return resp, fmt.Errorf("chatwork: failed to parse %s %s response: %w", req.method, req.path, err)
				}
			}
			return resp, nil
		}
		apiErr := parseError(resp.StatusCode, data)
		if resp.StatusCode != http.StatusTooManyRequests {
			return resp, apiErr
		}
		lastErr = apiErr
		if apiErr.HasMessage("per room") {
			// The room's posting limit, not the account's: just wait it out.
			zerolog.Ctx(ctx).Debug().Msg("Hit Chatwork's per-room posting limit, retrying in 10 seconds")
			if err = c.sleep(ctx, roomPostRetryDelay); err != nil {
				return resp, err
			}
		}
		// For the account limit, updateRateLimit emptied the window, so the
		// next attempt waits for it to reset.
	}
	return nil, lastErr
}

func (c *Client) doOnce(ctx context.Context, req request) (*http.Response, []byte, error) {
	if err := c.waitForBudget(ctx); err != nil {
		return nil, nil, err
	}
	u := strings.TrimRight(c.BaseURL, "/") + req.path
	if len(req.query) > 0 {
		u += "?" + req.query.Encode()
	}
	var body io.Reader
	if req.body != nil {
		body = bytes.NewReader(req.body)
	}
	httpReq, err := http.NewRequestWithContext(ctx, req.method, u, body)
	if err != nil {
		return nil, nil, err
	}
	httpReq.Header.Set("x-chatworktoken", c.token)
	httpReq.Header.Set("Accept", "application/json")
	if req.contentType != "" {
		httpReq.Header.Set("Content-Type", req.contentType)
	}
	start := time.Now()
	resp, err := c.HTTP.Do(httpReq)
	if err != nil {
		return nil, nil, fmt.Errorf("chatwork: %s %s: %w", req.method, req.path, redactURLError(err))
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	// The per-room posting limit also answers 429, but leaves the
	// account's window alone.
	accountLimited := resp.StatusCode == http.StatusTooManyRequests &&
		!parseError(resp.StatusCode, data).HasMessage("per room")
	c.updateRateLimit(resp.Header, accountLimited)
	zerolog.Ctx(ctx).Trace().
		Str("method", req.method).
		Str("path", req.path).
		Int("status", resp.StatusCode).
		Dur("duration", time.Since(start)).
		Str("ratelimit_remaining", resp.Header.Get("x-ratelimit-remaining")).
		Msg("Chatwork API request")
	if err != nil {
		return nil, nil, fmt.Errorf("chatwork: failed to read %s %s response: %w", req.method, req.path, err)
	}
	return resp, data, nil
}

// redactURLError drops the query string from URL errors. Requests never put
// the token in the URL, but query values may still be private.
func redactURLError(err error) error {
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		if parsed, perr := url.Parse(urlErr.URL); perr == nil {
			parsed.RawQuery = ""
			urlErr.URL = parsed.String()
		}
	}
	return err
}

func parseError(status int, data []byte) *Error {
	apiErr := &Error{StatusCode: status}
	var body struct {
		Errors []string `json:"errors"`
	}
	if json.Unmarshal(data, &body) == nil {
		apiErr.Messages = body.Errors
	}
	return apiErr
}

func form(values url.Values) request {
	return request{body: []byte(values.Encode()), contentType: "application/x-www-form-urlencoded"}
}

func roomPath(roomID int64, rest string) string {
	return "/rooms/" + FormatID(roomID) + rest
}

// Me returns the account the token belongs to.
func (c *Client) Me(ctx context.Context) (*Me, error) {
	var me Me
	if _, err := c.do(ctx, request{method: http.MethodGet, path: "/me"}, &me); err != nil {
		return nil, err
	}
	return &me, nil
}

// Rooms returns every room the account is in.
func (c *Client) Rooms(ctx context.Context) ([]*Room, error) {
	var rooms []*Room
	if _, err := c.do(ctx, request{method: http.MethodGet, path: "/rooms"}, &rooms); err != nil {
		return nil, err
	}
	return rooms, nil
}

// Room returns one room, including its description.
func (c *Client) Room(ctx context.Context, roomID int64) (*Room, error) {
	var room Room
	if _, err := c.do(ctx, request{method: http.MethodGet, path: roomPath(roomID, "")}, &room); err != nil {
		return nil, err
	}
	return &room, nil
}

// Members returns the members of a room.
func (c *Client) Members(ctx context.Context, roomID int64) ([]*Member, error) {
	var members []*Member
	if _, err := c.do(ctx, request{method: http.MethodGet, path: roomPath(roomID, "/members")}, &members); err != nil {
		return nil, err
	}
	return members, nil
}

// Contacts returns the account's contacts.
func (c *Client) Contacts(ctx context.Context) ([]*Contact, error) {
	var contacts []*Contact
	if _, err := c.do(ctx, request{method: http.MethodGet, path: "/contacts"}, &contacts); err != nil {
		return nil, err
	}
	return contacts, nil
}

// MessageList is a page of messages, oldest first.
type MessageList struct {
	Messages []*Message
	// Limited is set when the free plan's viewing limit hides some messages.
	Limited       bool
	LimitedReason string
}

// Messages returns messages of a room, oldest first. With force, it returns
// the latest 100; without, only those new since the last call with this
// token, which the server tracks.
func (c *Client) Messages(ctx context.Context, roomID int64, force bool) (*MessageList, error) {
	query := url.Values{"force": {"0"}}
	if force {
		query.Set("force", "1")
	}
	list := &MessageList{}
	resp, err := c.do(ctx, request{method: http.MethodGet, path: roomPath(roomID, "/messages"), query: query}, &list.Messages)
	if err != nil {
		return nil, err
	}
	list.Limited, _ = strconv.ParseBool(resp.Header.Get("chatwork-message-limitation"))
	list.LimitedReason = resp.Header.Get("chatwork-message-limitation-summary")
	return list, nil
}

// Message returns one message.
func (c *Client) Message(ctx context.Context, roomID int64, messageID string) (*Message, error) {
	var msg Message
	path := roomPath(roomID, "/messages/"+url.PathEscape(messageID))
	if _, err := c.do(ctx, request{method: http.MethodGet, path: path}, &msg); err != nil {
		return nil, err
	}
	return &msg, nil
}

// PostMessage sends a message and returns its ID. With selfUnread, the
// room stays unread for the sender.
func (c *Client) PostMessage(ctx context.Context, roomID int64, body string, selfUnread bool) (string, error) {
	values := url.Values{"body": {body}, "self_unread": {"0"}}
	if selfUnread {
		values.Set("self_unread", "1")
	}
	req := form(values)
	req.method, req.path = http.MethodPost, roomPath(roomID, "/messages")
	var resp postMessageResponse
	if _, err := c.do(ctx, req, &resp); err != nil {
		return "", err
	}
	if resp.MessageID == "" {
		return "", fmt.Errorf("chatwork: no message ID in the response")
	}
	return resp.MessageID.String(), nil
}

// EditMessage replaces the body of one of the account's own messages.
func (c *Client) EditMessage(ctx context.Context, roomID int64, messageID, body string) error {
	req := form(url.Values{"body": {body}})
	req.method, req.path = http.MethodPut, roomPath(roomID, "/messages/"+url.PathEscape(messageID))
	_, err := c.do(ctx, req, nil)
	return err
}

// DeleteMessage deletes one of the account's own messages.
func (c *Client) DeleteMessage(ctx context.Context, roomID int64, messageID string) error {
	path := roomPath(roomID, "/messages/"+url.PathEscape(messageID))
	_, err := c.do(ctx, request{method: http.MethodDelete, path: path}, nil)
	return err
}

// MarkRead marks a room read up to a message, or entirely when messageID is
// empty.
func (c *Client) MarkRead(ctx context.Context, roomID int64, messageID string) (*UnreadStatus, error) {
	values := url.Values{}
	if messageID != "" {
		values.Set("message_id", messageID)
	}
	req := form(values)
	req.method, req.path = http.MethodPut, roomPath(roomID, "/messages/read")
	var status UnreadStatus
	if _, err := c.do(ctx, req, &status); err != nil {
		return nil, err
	}
	return &status, nil
}

// MarkUnread marks a room unread from a message on.
func (c *Client) MarkUnread(ctx context.Context, roomID int64, messageID string) (*UnreadStatus, error) {
	req := form(url.Values{"message_id": {messageID}})
	req.method, req.path = http.MethodPut, roomPath(roomID, "/messages/unread")
	var status UnreadStatus
	if _, err := c.do(ctx, req, &status); err != nil {
		return nil, err
	}
	return &status, nil
}

var quoteEscaper = strings.NewReplacer("\\", "\\\\", `"`, "\\\"")

// UploadFile uploads a file to a room, with message as its caption, and
// returns the file ID. The upload response has no message ID; File has it.
func (c *Client) UploadFile(ctx context.Context, roomID int64, fileName, contentType string, data []byte, message string) (int64, error) {
	if len(data) > MaxUploadSize {
		return 0, ErrFileTooLarge
	}
	if fileName == "" {
		fileName = "file"
	}
	if contentType == "" {
		contentType = "application/octet-stream"
	}
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	header := make(textproto.MIMEHeader)
	header.Set("Content-Disposition", fmt.Sprintf(`form-data; name="file"; filename="%s"`, quoteEscaper.Replace(fileName)))
	header.Set("Content-Type", contentType)
	part, err := mw.CreatePart(header)
	if err != nil {
		return 0, err
	}
	if _, err = part.Write(data); err != nil {
		return 0, err
	}
	if message != "" {
		if err = mw.WriteField("message", message); err != nil {
			return 0, err
		}
	}
	if err = mw.Close(); err != nil {
		return 0, err
	}
	req := request{
		method:      http.MethodPost,
		path:        roomPath(roomID, "/files"),
		body:        buf.Bytes(),
		contentType: mw.FormDataContentType(),
	}
	var resp uploadFileResponse
	if _, err = c.do(ctx, req, &resp); err != nil {
		return 0, err
	}
	if resp.FileID == 0 {
		return 0, fmt.Errorf("chatwork: no file ID in the upload response")
	}
	return resp.FileID, nil
}

// File returns a file's details. With createDownloadURL, DownloadURL is set
// and is valid for 30 seconds.
func (c *Client) File(ctx context.Context, roomID, fileID int64, createDownloadURL bool) (*File, error) {
	var query url.Values
	if createDownloadURL {
		query = url.Values{"create_download_url": {"1"}}
	}
	var file File
	path := roomPath(roomID, "/files/"+FormatID(fileID))
	if _, err := c.do(ctx, request{method: http.MethodGet, path: path, query: query}, &file); err != nil {
		return nil, err
	}
	return &file, nil
}

// Download fetches a file from a download URL or an avatar URL. Those are
// served from other hosts, so the token isn't sent. Files larger than
// maxSize (when positive) fail with a *TooLargeError.
func (c *Client) Download(ctx context.Context, downloadURL string, maxSize int64) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, downloadURL, nil)
	if err != nil {
		return nil, err
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return nil, fmt.Errorf("chatwork: download failed: %w", redactURLError(err))
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("chatwork: download failed: HTTP %d", resp.StatusCode)
	}
	if maxSize > 0 && resp.ContentLength > maxSize {
		return nil, &TooLargeError{Size: resp.ContentLength, Max: maxSize}
	}
	reader := io.Reader(resp.Body)
	if maxSize > 0 {
		reader = io.LimitReader(resp.Body, maxSize+1)
	}
	data, err := io.ReadAll(reader)
	if err != nil {
		return nil, fmt.Errorf("chatwork: download failed: %w", err)
	}
	if maxSize > 0 && int64(len(data)) > maxSize {
		return nil, &TooLargeError{Size: int64(len(data)), Max: maxSize}
	}
	return data, nil
}

// TooLargeError is returned by Download for files over the size limit.
type TooLargeError struct {
	Size, Max int64
}

func (e *TooLargeError) Error() string {
	return fmt.Sprintf("chatwork: file is %d bytes, more than the %d byte limit", e.Size, e.Max)
}
