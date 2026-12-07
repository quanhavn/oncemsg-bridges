// SPDX-License-Identifier: AGPL-3.0-or-later

package threadsmeow

import (
	"context"
	"fmt"
	"strconv"

	"go.mau.fi/mautrix-meta/pkg/messagix/httpclient"
)

// UploadMedia uploads a file through threads.com's mercury endpoint and
// returns the media ID that SendMedia takes.
func (c *Client) UploadMedia(ctx context.Context, threadFBID, filename, mimeType string, data []byte) (string, error) {
	if c == nil {
		return "", ErrClientIsNil
	}
	threadID, err := strconv.ParseInt(threadFBID, 10, 64)
	if err != nil {
		return "", fmt.Errorf("invalid thread ID: %w", err)
	}
	resp, err := c.http.SendMercuryUploadRequest(ctx, threadID, &httpclient.MercuryUploadMedia{
		Filename:  filename,
		MimeType:  mimeType,
		MediaData: data,
	})
	if err != nil {
		c.checkResponseError(err)
		return "", err
	}
	if resp.Payload.RealMetadata == nil {
		return "", fmt.Errorf("upload response has no media metadata")
	}
	id := resp.Payload.RealMetadata.GetFbId()
	if id == 0 {
		return "", fmt.Errorf("upload response has no media ID")
	}
	return strconv.FormatInt(id, 10), nil
}
