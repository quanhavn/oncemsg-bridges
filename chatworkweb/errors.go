// SPDX-License-Identifier: AGPL-3.0-or-later

// Package chatworkweb speaks the protocol of Chatwork's own web client:
// the gateway endpoints under www.chatwork.com/gateway/ with the browser's
// session cookies, and the Pusher channel that says when something changed.
// It is not a public API and can change whenever Chatwork ships a new web
// client (CLIENT_VER).
package chatworkweb

import (
	"errors"
	"fmt"
	"strings"
)

const (
	BaseURL = "https://www.chatwork.com"
	// UserAgent is what requests send. Chatwork serves the web client only
	// to browsers it supports.
	UserAgent = "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/18.6 Safari/605.1.15"
)

var (
	// ErrLoggedOut means the session cookies no longer sign in: the page
	// sends the browser to the login page, or the gateway refuses the
	// session even with a fresh access token.
	ErrLoggedOut = errors.New("chatwork: the web session has ended")
	// ErrPageChanged means the web client page no longer has the values
	// this package reads from it, probably after a Chatwork update.
	ErrPageChanged = errors.New("chatwork: the web client page has changed")
)

// GatewayError is a gateway response with success false, or a command
// that returned an error code.
type GatewayError struct {
	Command string
	Message string
	// Code is the result's error code, like REACTION_TYPE_DENIED.
	Code string
}

func (e *GatewayError) Error() string {
	detail := e.Message
	if e.Code != "" {
		detail = strings.TrimSpace(detail + " " + e.Code)
	}
	if detail == "" {
		return fmt.Sprintf("chatwork: %s failed", e.Command)
	}
	return fmt.Sprintf("chatwork: %s failed: %s", e.Command, detail)
}

// HTTPError is a gateway request that didn't get a 2xx response.
type HTTPError struct {
	Command    string
	StatusCode int
}

func (e *HTTPError) Error() string {
	return fmt.Sprintf("chatwork: %s: HTTP %d", e.Command, e.StatusCode)
}
