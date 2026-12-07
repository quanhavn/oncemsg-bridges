// SPDX-License-Identifier: AGPL-3.0-or-later

package chatworkweb

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
)

// fakePusher plays Pusher's side of one connection with the given script.
func fakePusher(t *testing.T, script func(ctx context.Context, conn *websocket.Conn)) (PusherConfig, func()) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/app/test-key" || r.URL.Query().Get("protocol") != "7" {
			t.Errorf("unexpected pusher URL %s", r.URL)
		}
		conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			t.Errorf("accept: %v", err)
			return
		}
		defer conn.CloseNow()
		script(r.Context(), conn)
	}))
	cfg := PusherConfig{
		Key:     "test-key",
		Host:    "ws" + strings.TrimPrefix(srv.URL, "http"),
		Channel: "private-channel-42",
		Event:   "_update",
	}
	return cfg, srv.Close
}

func writeEvent(ctx context.Context, conn *websocket.Conn, event, channel string, data any) error {
	raw, _ := json.Marshal(data)
	msg := map[string]any{"event": event, "data": string(raw)}
	if channel != "" {
		msg["channel"] = channel
	}
	out, _ := json.Marshal(msg)
	return conn.Write(ctx, websocket.MessageText, out)
}

func readEvent(ctx context.Context, conn *websocket.Conn) (map[string]any, error) {
	_, data, err := conn.Read(ctx)
	if err != nil {
		return nil, err
	}
	var msg map[string]any
	return msg, json.Unmarshal(data, &msg)
}

func TestPusherSubscribesAndDeliversEvents(t *testing.T) {
	subscribed := make(chan struct{}, 1)
	cfg, stop := fakePusher(t, func(ctx context.Context, conn *websocket.Conn) {
		_ = writeEvent(ctx, conn, "pusher:connection_established", "", map[string]any{"socket_id": "123.456", "activity_timeout": 120})
		sub, err := readEvent(ctx, conn)
		if err != nil {
			t.Errorf("read subscribe: %v", err)
			return
		}
		data, _ := sub["data"].(map[string]any)
		if sub["event"] != "pusher:subscribe" || data["channel"] != "private-channel-42" || data["auth"] != "test-key:sig-123.456" {
			t.Errorf("unexpected subscribe %v", sub)
		}
		_ = writeEvent(ctx, conn, "pusher_internal:subscription_succeeded", "private-channel-42", map[string]any{})
		<-subscribed
		// Pings get pongs; only the configured event on our channel counts.
		_ = writeEvent(ctx, conn, "pusher:ping", "", map[string]any{})
		if pong, err := readEvent(ctx, conn); err != nil || pong["event"] != "pusher:pong" {
			t.Errorf("expected pong, got %v %v", pong, err)
		}
		_ = writeEvent(ctx, conn, "other", "private-channel-42", map[string]any{})
		_ = writeEvent(ctx, conn, "_update", "private-channel-other", map[string]any{})
		_ = writeEvent(ctx, conn, "_update", "private-channel-42", map[string]any{"ignored": true})
		_ = writeEvent(ctx, conn, "_update", "private-channel-42", map[string]any{})
		_ = writeEvent(ctx, conn, "pusher:error", "", map[string]any{"code": 4201, "message": "Pong reply not received"})
		_, _, _ = conn.Read(ctx)
	})
	defer stop()

	var events atomic.Int32
	auth := func(ctx context.Context, socketID, channel string) (string, error) {
		return "test-key:sig-" + socketID, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	err := RunPusher(ctx, http.DefaultClient, cfg, auth, PusherHandlers{
		Subscribed: func() { subscribed <- struct{}{} },
		Event:      func() { events.Add(1) },
	})
	var pe *PusherError
	if !errors.As(err, &pe) || pe.Code != 4201 || pe.Fatal() {
		t.Fatalf("expected a retryable pusher error, got %v", err)
	}
	if n := events.Load(); n != 2 {
		t.Errorf("expected 2 update events, got %d", n)
	}
}

func TestPusherFatalErrorAndAuthFailure(t *testing.T) {
	cfg, stop := fakePusher(t, func(ctx context.Context, conn *websocket.Conn) {
		_ = writeEvent(ctx, conn, "pusher:error", "", map[string]any{"code": 4001, "message": "App key not in this cluster"})
		_, _, _ = conn.Read(ctx)
	})
	defer stop()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	noAuth := func(context.Context, string, string) (string, error) { return "", errors.New("unused") }
	err := RunPusher(ctx, http.DefaultClient, cfg, noAuth, PusherHandlers{})
	var pe *PusherError
	if !errors.As(err, &pe) || !pe.Fatal() {
		t.Fatalf("expected a fatal pusher error, got %v", err)
	}

	cfg2, stop2 := fakePusher(t, func(ctx context.Context, conn *websocket.Conn) {
		_ = writeEvent(ctx, conn, "pusher:connection_established", "", map[string]any{"socket_id": "1.2"})
		_, _, _ = conn.Read(ctx)
	})
	defer stop2()
	failAuth := func(context.Context, string, string) (string, error) { return "", ErrLoggedOut }
	err = RunPusher(ctx, http.DefaultClient, cfg2, failAuth, PusherHandlers{})
	if !errors.Is(err, ErrLoggedOut) {
		t.Fatalf("expected the auth error to come through, got %v", err)
	}
}

func TestPusherPingsWhenQuiet(t *testing.T) {
	cfg, stop := fakePusher(t, func(ctx context.Context, conn *websocket.Conn) {
		_ = writeEvent(ctx, conn, "pusher:connection_established", "", map[string]any{"socket_id": "1.2", "activity_timeout": 1})
		if _, err := readEvent(ctx, conn); err != nil { // subscribe
			return
		}
		ping, err := readEvent(ctx, conn)
		if err != nil || ping["event"] != "pusher:ping" {
			t.Errorf("expected a ping after a quiet second, got %v %v", ping, err)
		}
		// No pong: the client gives up after pongTimeout, which is too long
		// for a test, so end the connection instead.
		_ = conn.Close(websocket.StatusGoingAway, "bye")
	})
	defer stop()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	auth := func(context.Context, string, string) (string, error) { return "k:s", nil }
	if err := RunPusher(ctx, http.DefaultClient, cfg, auth, PusherHandlers{}); err == nil || ctx.Err() != nil {
		t.Fatalf("expected the closed connection to end the run, got %v (ctx %v)", err, ctx.Err())
	}
}
