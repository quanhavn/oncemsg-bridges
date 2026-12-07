// SPDX-License-Identifier: AGPL-3.0-or-later

package chatworkweb

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sync"
	"time"

	"github.com/coder/websocket"
)

// PusherConfig is where the web client listens for updates: a private
// Pusher channel of the account. Its events carry no data the client uses;
// they only say that get_update has something new.
type PusherConfig struct {
	Key     string
	Cluster string
	// Host overrides ws-<cluster>.pusher.com (tests).
	Host    string
	Channel string
	Event   string
}

func (pc PusherConfig) url() string {
	host := pc.Host
	if host == "" {
		cluster := pc.Cluster
		if cluster == "" {
			cluster = "mt1"
		}
		host = "wss://ws-" + cluster + ".pusher.com"
	}
	q := url.Values{
		"protocol": {"7"},
		"client":   {"js"},
		"version":  {"8.4.0"},
		"flash":    {"false"},
	}
	return host + "/app/" + url.PathEscape(pc.Key) + "?" + q.Encode()
}

// PusherAuthFunc signs a subscription to a private channel for a socket.
type PusherAuthFunc func(ctx context.Context, socketID, channel string) (string, error)

// PusherHandlers are called from the connection's read loop.
type PusherHandlers struct {
	// Subscribed runs once the channel subscription succeeds, on every
	// (re)connection. Anything missed while disconnected is fetched then.
	Subscribed func()
	// Event runs for each event named in the config.
	Event func()
}

// PusherError is an error Pusher sent before closing the connection. Codes
// 4000-4099 mean the same connection would fail again (bad key, app
// disabled), 4100-4199 to back off before reconnecting, 4200-4299 to
// reconnect right away.
type PusherError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func (e *PusherError) Error() string {
	return fmt.Sprintf("pusher error %d: %s", e.Code, e.Message)
}

// Fatal reports whether reconnecting with the same settings is pointless.
func (e *PusherError) Fatal() bool {
	return e.Code >= 4000 && e.Code < 4100
}

type pusherMessage struct {
	Event   string          `json:"event"`
	Channel string          `json:"channel,omitempty"`
	Data    json.RawMessage `json:"data,omitempty"`
}

// data decodes the event data, which Pusher sends as a JSON string holding
// JSON, or sometimes as plain JSON.
func (m *pusherMessage) data(into any) error {
	raw := []byte(m.Data)
	var s string
	if len(raw) > 0 && raw[0] == '"' {
		if err := json.Unmarshal(raw, &s); err != nil {
			return err
		}
		raw = []byte(s)
	}
	return json.Unmarshal(raw, into)
}

// How long to wait for any message before pinging, when the server doesn't
// say, and how long a ping may go unanswered.
const (
	defaultActivityTimeout = 120 * time.Second
	pongTimeout            = 30 * time.Second
)

// RunPusher connects to Pusher, subscribes to the channel and delivers its
// events until the context ends or the connection fails. It always returns
// an error; the caller reconnects (a *PusherError says how).
func RunPusher(ctx context.Context, httpClient *http.Client, cfg PusherConfig, auth PusherAuthFunc, h PusherHandlers) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	conn, _, err := websocket.Dial(ctx, cfg.url(), &websocket.DialOptions{
		HTTPClient: httpClient,
		HTTPHeader: http.Header{"Origin": {BaseURL}, "User-Agent": {UserAgent}},
	})
	if err != nil {
		return fmt.Errorf("pusher: connect: %w", err)
	}
	conn.SetReadLimit(1 << 20)
	defer conn.CloseNow()

	var writeLock sync.Mutex
	send := func(ctx context.Context, msg any) error {
		data, err := json.Marshal(msg)
		if err != nil {
			return err
		}
		writeLock.Lock()
		defer writeLock.Unlock()
		writeCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		return conn.Write(writeCtx, websocket.MessageText, data)
	}

	// Reads run in their own goroutine: coder/websocket closes the
	// connection when a read's context ends, so timeouts are kept here.
	incoming := make(chan *pusherMessage)
	readErr := make(chan error, 1)
	go func() {
		for {
			_, data, err := conn.Read(ctx)
			if err != nil {
				readErr <- err
				return
			}
			var msg pusherMessage
			if err = json.Unmarshal(data, &msg); err != nil {
				readErr <- fmt.Errorf("pusher: bad message: %w", err)
				return
			}
			select {
			case incoming <- &msg:
			case <-ctx.Done():
				return
			}
		}
	}()
	errTimeout := errors.New("timeout")
	read := func(timeout time.Duration) (*pusherMessage, error) {
		timer := time.NewTimer(timeout)
		defer timer.Stop()
		select {
		case msg := <-incoming:
			return msg, nil
		case err := <-readErr:
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return nil, err
		case <-timer.C:
			return nil, errTimeout
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}

	msg, err := read(30 * time.Second)
	if err != nil {
		return fmt.Errorf("pusher: handshake: %w", err)
	}
	if msg.Event == "pusher:error" {
		return pusherErr(msg)
	} else if msg.Event != "pusher:connection_established" {
		return fmt.Errorf("pusher: unexpected first event %q", msg.Event)
	}
	var established struct {
		SocketID        string `json:"socket_id"`
		ActivityTimeout int    `json:"activity_timeout"`
	}
	if err = msg.data(&established); err != nil || established.SocketID == "" {
		return fmt.Errorf("pusher: bad connection_established: %v", err)
	}
	activity := defaultActivityTimeout
	if established.ActivityTimeout > 0 {
		activity = time.Duration(established.ActivityTimeout) * time.Second
	}

	signature, err := auth(ctx, established.SocketID, cfg.Channel)
	if err != nil {
		return fmt.Errorf("pusher: auth: %w", err)
	}
	err = send(ctx, map[string]any{
		"event": "pusher:subscribe",
		"data":  map[string]string{"channel": cfg.Channel, "auth": signature},
	})
	if err != nil {
		return fmt.Errorf("pusher: subscribe: %w", err)
	}

	// Ping after a quiet period; give up if the ping goes unanswered.
	pinged := false
	for {
		timeout := activity
		if pinged {
			timeout = pongTimeout
		}
		msg, err = read(timeout)
		if errors.Is(err, errTimeout) {
			if pinged {
				return errors.New("pusher: no answer to ping")
			}
			if err = send(ctx, map[string]any{"event": "pusher:ping", "data": map[string]any{}}); err != nil {
				return fmt.Errorf("pusher: ping: %w", err)
			}
			pinged = true
			continue
		} else if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return fmt.Errorf("pusher: read: %w", err)
		}
		pinged = false
		switch msg.Event {
		case "pusher:ping":
			if err = send(ctx, map[string]any{"event": "pusher:pong", "data": map[string]any{}}); err != nil {
				return fmt.Errorf("pusher: pong: %w", err)
			}
		case "pusher:pong":
		case "pusher:error":
			return pusherErr(msg)
		case "pusher_internal:subscription_succeeded":
			if msg.Channel == cfg.Channel && h.Subscribed != nil {
				h.Subscribed()
			}
		case "pusher:subscription_error":
			return fmt.Errorf("pusher: subscription refused: %s", msg.Data)
		default:
			if msg.Channel == cfg.Channel && msg.Event == cfg.Event && h.Event != nil {
				h.Event()
			}
		}
	}
}

func pusherErr(msg *pusherMessage) error {
	var pe PusherError
	if err := msg.data(&pe); err != nil {
		return fmt.Errorf("pusher: error event: %s", msg.Data)
	}
	return &pe
}
