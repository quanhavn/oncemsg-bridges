// SPDX-License-Identifier: AGPL-3.0-or-later

package chatworkweb

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"net/url"
	"path"
	"strconv"
	"strings"
)

// TooLargeError is a download bigger than the caller takes.
type TooLargeError struct {
	Size, Max int64
}

func (e *TooLargeError) Error() string {
	return fmt.Sprintf("chatwork: file is %d bytes, more than %d", e.Size, e.Max)
}

// DownloadFile downloads a file sent in a room.
func (c *Client) DownloadFile(ctx context.Context, fileID, maxSize int64) ([]byte, error) {
	u := c.base.String() + "/gateway/download_file.php?" + url.Values{
		"bin":     {"1"},
		"file_id": {strconv.FormatInt(fileID, 10)},
	}.Encode()
	return c.Download(ctx, u, maxSize)
}

// Download downloads a URL: a file, avatar or room icon. Session cookies
// go only to www.chatwork.com, and redirects (to storage) are followed.
func (c *Client) Download(ctx context.Context, u string, maxSize int64) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	setBrowserHeaders(req)
	req.Header.Set("Accept", "*/*")
	if req.URL.Host == c.base.Host {
		req.Header.Set("X-Requested-With", "XMLHttpRequest")
		req.Header.Set("Referer", c.base.String()+"/")
	}
	resp, err := c.files.Do(req)
	if errors.Is(err, ErrLoggedOut) {
		return nil, ErrLoggedOut
	} else if err != nil {
		return nil, fmt.Errorf("chatwork: download: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, &HTTPError{Command: "download", StatusCode: resp.StatusCode}
	}
	if resp.ContentLength > maxSize {
		return nil, &TooLargeError{Size: resp.ContentLength, Max: maxSize}
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxSize+1))
	if err != nil {
		return nil, fmt.Errorf("chatwork: download: %w", err)
	}
	if int64(len(data)) > maxSize {
		return nil, &TooLargeError{Size: int64(len(data)), Max: maxSize}
	}
	return data, nil
}

func isLoginPath(p string) bool {
	base := path.Base(p)
	return base == "login.php" || base == "logout.php" || base == "authentication.php"
}

// uploadSlot is where get_upload_file_info_sig_v4 lets a file go: a
// presigned S3 form, and the gateway command that finishes the upload.
type uploadSlot struct {
	URI         string `json:"uri"`
	ACL         string `json:"acl"`
	Policy      string `json:"policy"`
	Algorithm   string `json:"algorithm"`
	Date        string `json:"date"`
	Credential  string `json:"credential"`
	Signature   string `json:"signature"`
	Disposition string `json:"disposition"`
	AuthToken   string `json:"auth_token"`
	Redirect    string `json:"redirect"`
}

// ErrStorageFull means the account has no space left for files.
var ErrStorageFull = errors.New("chatwork: storage limit reached")

// UploadFile sends a file to a room with an optional message, the way the
// web client does: it asks for an upload slot, posts the file to storage,
// then has the gateway post the message. It returns the file's ID.
func (c *Client) UploadFile(ctx context.Context, roomID int64, name string, data []byte, message string) (int64, error) {
	room := strconv.FormatInt(roomID, 10)
	var slots struct {
		UploadInfo []uploadSlot `json:"upload_info"`
	}
	err := c.Call(ctx, "get_upload_file_info_sig_v4", Form{
		Query: url.Values{"room_id": {room}},
		Body: map[string]any{
			"list":       []map[string]any{{"key": 0, "name": name, "size": len(data), "message": message}},
			"noredirect": true,
			"region":     "tokyo",
		},
	}, &slots)
	if err != nil {
		var gerr *GatewayError
		if errors.As(err, &gerr) && strings.Contains(gerr.Message, "is_storage_limit") {
			return 0, ErrStorageFull
		}
		return 0, err
	}
	if len(slots.UploadInfo) == 0 {
		return 0, fmt.Errorf("chatwork: get_upload_file_info_sig_v4: no upload slot")
	}
	slot := slots.UploadInfo[0]
	if err = c.postToStorage(ctx, &slot, name, data); err != nil {
		return 0, err
	}
	cmd, query, withMessage, err := parseUploadRedirect(slot.Redirect)
	if err != nil {
		return 0, err
	}
	query.Set("filename", name)
	if err = c.Call(ctx, cmd, Form{Query: query, Body: map[string]string{"with_message": withMessage}}, nil); err != nil {
		return 0, err
	}
	fileID, err := strconv.ParseInt(query.Get("file_id"), 10, 64)
	if err != nil {
		return 0, fmt.Errorf("chatwork: upload: no file ID in the redirect")
	}
	return fileID, nil
}

// postToStorage posts the file to S3 with the slot's presigned form. The
// fields go in this order, with the file last.
func (c *Client) postToStorage(ctx context.Context, slot *uploadSlot, name string, data []byte) error {
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	fields := [][2]string{
		{"key", slot.URI},
		{"acl", slot.ACL},
		{"policy", slot.Policy},
		{"x-amz-algorithm", slot.Algorithm},
		{"x-amz-date", slot.Date},
		{"x-amz-credential", slot.Credential},
		{"x-amz-signature", slot.Signature},
		{"Content-Type", "application/octet-stream"},
		{"Content-Disposition", slot.Disposition},
		{"x-amz-server-side-encryption", "AES256"},
	}
	if slot.AuthToken != "" {
		fields = append(fields, [2]string{"x-amz-security-token", slot.AuthToken})
	}
	for _, field := range fields {
		if err := mw.WriteField(field[0], field[1]); err != nil {
			return err
		}
	}
	header := make(textproto.MIMEHeader)
	escape := strings.NewReplacer("\\", "\\\\", `"`, "\\\"", "\r", "", "\n", "")
	header.Set("Content-Disposition", fmt.Sprintf(`form-data; name="file"; filename="%s"`, escape.Replace(name)))
	header.Set("Content-Type", "application/octet-stream")
	part, err := mw.CreatePart(header)
	if err != nil {
		return err
	}
	if _, err = part.Write(data); err != nil {
		return err
	}
	if err = mw.Close(); err != nil {
		return err
	}
	c.lock.RLock()
	target := c.s3Path
	c.lock.RUnlock()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, &buf)
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.Header.Set("User-Agent", UserAgent)
	req.Header.Set("Origin", c.base.String())
	// No cookies: storage is another site.
	resp, err := (&http.Client{Transport: c.files.Transport}).Do(req)
	if err != nil {
		return fmt.Errorf("chatwork: upload to storage: %w", err)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return &HTTPError{Command: "upload to storage", StatusCode: resp.StatusCode}
	}
	return nil
}

// parseUploadRedirect reads the command that finishes an upload from the
// slot's redirect URL: cmd names it, with_message is its body, and the
// rest (but the access token) is its query.
func parseUploadRedirect(redirect string) (cmd string, query url.Values, withMessage string, err error) {
	_, rawQuery, ok := strings.Cut(redirect, "?")
	if !ok {
		return "", nil, "", fmt.Errorf("chatwork: upload redirect has no query")
	}
	query, err = url.ParseQuery(rawQuery)
	if err != nil {
		return "", nil, "", fmt.Errorf("chatwork: bad upload redirect: %w", err)
	}
	cmd = query.Get("cmd")
	withMessage = query.Get("with_message")
	query.Del("cmd")
	query.Del("with_message")
	query.Del("_t")
	for _, common := range []string{"myid", "_v", "_av", "ln"} {
		query.Del(common)
	}
	if cmd == "" || strings.ContainsAny(cmd, "/.?&") {
		return "", nil, "", fmt.Errorf("chatwork: upload redirect has no command")
	}
	return cmd, query, withMessage, nil
}
