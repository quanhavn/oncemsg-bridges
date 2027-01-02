// SPDX-License-Identifier: AGPL-3.0-or-later

package threadsmeow

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"go.mau.fi/util/exstrings"
	"go.mau.fi/util/jsontime"
	"go.mau.fi/util/ptr"
	"google.golang.org/protobuf/proto"

	"go.mau.fi/mautrix-meta/pkg/instameow/mdCoreSync"
	"go.mau.fi/mautrix-meta/pkg/messagix/dgw"
	"go.mau.fi/mautrix-meta/pkg/messagix/socket"
)

var MaxConnectionRetryInterval = 60 * time.Second

// MaxDeltaAttempts is how many times one delta may fail before it's skipped;
// the server replays from the saved sequence ID, so a delta that can never be
// handled would block the stream forever.
var MaxDeltaAttempts = 5

// syncDatabase is the lightspeed database the threads.com web client syncs.
const syncDatabase = 231

type deltaHandlingError struct {
	attempts int
	err      error
}

func (e *deltaHandlingError) Error() string {
	return fmt.Sprintf("failed to handle delta: %v", e.err)
}

func (e *deltaHandlingError) Unwrap() error {
	return e.err
}

var errResnapshotRequired = errors.New("resnapshot required")

func (c *Client) makeNewSocket() {
	old := c.socket.Swap(dgw.NewSocket(c.getSocketOptions()))
	if old != nil {
		old.Disconnect()
	}
}

func (c *Client) getSocketOptions() dgw.SocketOptions {
	return dgw.SocketOptions{
		GetCookies: c.cookies.String,
		Origin:     c.GetEndpoint("base_url"),
		WSURL:      c.GetEndpoint("dgw_lightspeed"),
		DialOpts:   *c.http.GetWebsocketDialer(),
		Log:        c.log.With().Str("socket", "main").Logger(),
		Facebook:   false,
		AppID:      c.appID(),
		UserID:     c.viewer.Load().FBID.String(),
		DeviceID:   c.getDeviceID(),
		OnConnect: func(ctx context.Context, sock *dgw.Socket, fatalError func(error)) error {
			payload, err := c.makeStreamInitPayload(c.socketRetries)
			if err != nil {
				return err
			}
			_, err = sock.EstablishStream(ctx, dgw.StreamInit{
				InitPayload:  payload,
				FrameHandler: c.handleDataFrame,
				OnClose: func(dgw.EndOfDataReason) {
					go func() {
						// Let other errors take priority over this one.
						time.Sleep(3 * time.Second)
						fatalError(ErrMainStreamClosed)
					}()
				},
			})
			if err != nil {
				c.log.Err(err).Msg("Failed to establish main stream")
			}
			return err
		},
	}
}

// Connect runs the sync socket until the context is canceled or Disconnect
// is called, reconnecting on errors.
func (c *Client) Connect(ctx context.Context) {
	sock := c.socket.Load()
	if sock == nil {
		c.log.Error().Msg("Connect() called without initializing socket")
		return
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	if oldCancel := c.cancelSocket.Swap(&cancel); oldCancel != nil {
		(*oldCancel)()
		if !c.socketStopped.IsSet() {
			c.log.Warn().Msg("Socket was previously connected, waiting for it to stop")
			if err := c.socketStopped.Wait(ctx); err != nil {
				return
			}
		}
	}
	c.connected.Clear()
	c.socketStopped.Clear()
	defer c.socketStopped.Set()
	c.socketRetries = 0
	sequentialFailures := 0
	ctx = sock.Log.WithContext(ctx)
	for {
		// ReloadIndex may have replaced the socket.
		sock = c.socket.Load()
		err := sock.Connect(ctx)
		wasConnected := c.connected.IsSet()
		c.connected.Clear()
		if err == nil {
			sock.Log.Debug().Msg("Socket closed cleanly")
			return
		} else if ctx.Err() != nil {
			sock.Log.Debug().Err(err).Msg("Context canceled, stopping socket reconnect attempts")
			return
		} else if errors.Is(err, errResnapshotRequired) {
			sock.Log.Debug().Msg("Socket closed due to resnapshot requirement, dispatching event")
			c.seqID = 0
			c.seqIDTS = time.Time{}
			_ = c.eventHandler(ctx, &ResnapshotRequired{})
			return
		}
		if dispatchErr := c.eventHandler(ctx, &Disconnected{Error: err, FailureCount: sequentialFailures}); dispatchErr != nil {
			sock.Log.Err(dispatchErr).Msg("Failed to dispatch disconnected event, not reconnecting")
			return
		}
		c.socketRetries++
		var wait time.Duration
		var deltaErr *deltaHandlingError
		if errors.As(err, &deltaErr) {
			sequentialFailures = 0
			wait = min(time.Duration(1<<deltaErr.attempts)*time.Second, MaxConnectionRetryInterval)
			sock.Log.Warn().Err(err).Int("delta_attempts", deltaErr.attempts).
				Msg("Delta handling failed, reconnecting after backoff")
		} else if !wasConnected {
			sequentialFailures++
			wait = min(time.Duration(1<<min(sequentialFailures, 10))*time.Second, MaxConnectionRetryInterval)
			sock.Log.Warn().Err(err).Int("sequential_failures", sequentialFailures).
				Msg("Connection failed, reconnecting...")
		} else {
			sequentialFailures = 0
			sock.Log.Debug().Err(err).Msg("Socket disconnected, reconnecting immediately")
			continue
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
	}
}

func (c *Client) ForceReconnect() {
	if c == nil {
		return
	}
	if sock := c.socket.Load(); sock != nil {
		sock.ForceReconnect()
	}
}

func (c *Client) IsConnected() bool {
	return c != nil && c.connected.IsSet()
}

func (c *Client) Disconnect() {
	if c == nil {
		return
	}
	if sock := c.socket.Load(); sock != nil {
		sock.Disconnect()
	}
	if cancel := c.cancelSocket.Swap(nil); cancel != nil {
		(*cancel)()
	}
	timeoutCtx, cancelTimeout := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancelTimeout()
	if err := c.socketStopped.Wait(timeoutCtx); err != nil {
		c.log.Warn().Err(err).Msg("Connection loop didn't exit in time")
	}
}

type connectPayload struct {
	AppID     string `json:"app_id"`
	DeviceID  string `json:"device_id"`
	Payload   string `json:"payload"`
	RequestID int    `json:"request_id"`
	Type      int    `json:"type"`
}

type syncParams struct {
	UserAgent                string             `json:"user_agent"`
	IsJSWebClient            bool               `json:"is_js_web_client"`
	SnapshotAtMS             jsontime.UnixMilli `json:"snapshot_at_ms"`
	PrevalidatedGraphQLDocID string             `json:"prevalidated_graphql_doc_id"`
	GraphQLVariables         string             `json:"graphql_variables"`
}

type seqIDCursor struct {
	SeqID int64 `json:"seq_id"`
}

func (c *Client) makeStreamInitPayload(retryCount int) (json.RawMessage, error) {
	gqlVars, err := json.Marshal(map[string]bool{pv("BarcelonaMessagesHasLiveChatQnA"): true})
	if err != nil {
		return nil, err
	}
	params, err := json.Marshal(&syncParams{
		UserAgent:                "WMI Web",
		IsJSWebClient:            true,
		SnapshotAtMS:             jsontime.UM(c.seqIDTS),
		PrevalidatedGraphQLDocID: prevalidatedDeltaDocID,
		GraphQLVariables:         string(gqlVars),
	})
	if err != nil {
		return nil, err
	}
	cursor, err := json.Marshal(seqIDCursor{SeqID: c.seqID})
	if err != nil {
		return nil, err
	}
	query, err := json.Marshal(&socket.DatabaseQuery{
		Database:          syncDatabase,
		LastAppliedCursor: ptr.Ptr(string(cursor)),
		SyncParams:        ptr.Ptr(string(params)),
		EpochID:           0,
		Version:           "-3",
		FailureCount:      retryCount,
	})
	if err != nil {
		return nil, err
	}
	return json.Marshal(&connectPayload{
		AppID:     c.appID(),
		DeviceID:  c.socket.Load().DeviceID,
		Payload:   string(query),
		RequestID: 5 + retryCount,
		Type:      2,
	})
}

type dataFrame struct {
	RequestID *int   `json:"request_id"`
	Payload   []byte `json:"payload"`
}

func (c *Client) handleDataFrame(ctx context.Context, frame []byte) error {
	var df dataFrame
	if err := json.Unmarshal(frame, &df); err != nil {
		return fmt.Errorf("failed to unmarshal response envelope: %w", err)
	}
	var resp mdCoreSync.LSResponse
	if err := proto.Unmarshal(df.Payload, &resp); err != nil {
		return fmt.Errorf("failed to unmarshal protobuf layer: %w", err)
	}
	for _, op := range resp.Operations {
		if err := c.handleOperation(ctx, op); err != nil {
			return err
		}
	}
	return nil
}

func (c *Client) handleOperation(ctx context.Context, rawOp *mdCoreSync.Operation) error {
	switch op := rawOp.Operation.(type) {
	case *mdCoreSync.Operation_Subscribe:
		c.connected.Set()
		c.log.Info().
			Int64("latest_seq_id", op.Subscribe.GetLatestSeqID()).
			Int64("subscribed_seq_id", op.Subscribe.GetSubscribedSeqID()).
			Msg("Subscribed to Threads sync stream")
		if err := c.eventHandler(ctx, &Connected{
			LatestSeqID:     op.Subscribe.GetLatestSeqID(),
			SubscribedSeqID: op.Subscribe.GetSubscribedSeqID(),
		}); err != nil {
			return fmt.Errorf("failed to handle connected event: %w", err)
		}
		return nil
	case *mdCoreSync.Operation_Resnapshot:
		return fmt.Errorf("%w (%d): %s", errResnapshotRequired, op.Resnapshot.GetErrorType(), op.Resnapshot.GetErrorMessage())
	case *mdCoreSync.Operation_Delta:
		deltas, err := ParseDeltaPayload(exstrings.UnsafeBytes(op.Delta.GetDelta()))
		if err != nil {
			return fmt.Errorf("failed to parse delta: %w", err)
		}
		var saveSeqID bool
		for _, delta := range deltas {
			if err = c.eventHandler(ctx, delta); err != nil {
				attempts, skip := c.trackFailedDelta(ctx, delta, err)
				if !skip {
					return &deltaHandlingError{attempts: attempts, err: err}
				}
			}
			if c.seqID < int64(delta.UQSeqID) {
				c.seqID = int64(delta.UQSeqID)
				c.seqIDTS = time.Now()
				saveSeqID = true
			}
		}
		if saveSeqID {
			if err = c.eventHandler(ctx, &SeqIDUpdate{SeqID: c.seqID, Timestamp: c.seqIDTS}); err != nil {
				return fmt.Errorf("failed to save sequence ID: %w", err)
			}
		}
		return nil
	case *mdCoreSync.Operation_Noop:
		return nil
	case *mdCoreSync.Operation_Failure:
		// Returning an error reconnects the socket, which resets the stream.
		return fmt.Errorf("received sync failure for %d: %s", op.Failure.GetGroupID(), op.Failure.GetErrorMessage())
	default:
		return fmt.Errorf("unrecognized operation type: %T", rawOp.Operation)
	}
}

func (c *Client) trackFailedDelta(ctx context.Context, delta *Delta, err error) (attempts int, skip bool) {
	if ctx.Err() != nil || delta.UQSeqID == 0 {
		return 1, false
	}
	if c.failedDeltaSeqID != int64(delta.UQSeqID) {
		c.failedDeltaSeqID = int64(delta.UQSeqID)
		c.failedDeltaCount = 0
	}
	c.failedDeltaCount++
	if c.failedDeltaCount < MaxDeltaAttempts {
		return c.failedDeltaCount, false
	}
	c.log.Err(err).
		Int64("uq_seq_id", int64(delta.UQSeqID)).
		Str("delta_type", delta.Typename).
		Int("attempts", c.failedDeltaCount).
		Msg("Skipping delta that failed repeatedly")
	return c.failedDeltaCount, true
}
