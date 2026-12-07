// SPDX-License-Identifier: AGPL-3.0-or-later

package chatworkconnector

import (
	"context"
	"errors"
	"math/rand/v2"
	"time"

	"github.com/rs/zerolog"
	"maunium.net/go/mautrix/bridgev2/status"

	"oncemsg/bridges/chatworkweb"
)

// The web client learns about changes from a Pusher channel whose events
// only say "something changed"; it then asks get_update what. The backend
// does the same, and also asks now and then in case an event got lost.

const (
	// updateDebounce gathers a burst of Pusher events into one get_update.
	updateDebounce = time.Second
	// safetyInterval is how often get_update runs without events, like
	// the web client's own timer.
	safetyInterval = 5 * time.Minute
	// pusherDownInterval is how often it runs while Pusher is unreachable.
	pusherDownInterval = 30 * time.Second
	maxWebRetryDelay   = 5 * time.Minute
)

func (wb *webBackend) run(ctx context.Context) {
	log := zerolog.Ctx(ctx)
	delay := 5 * time.Second
	for {
		err := wb.initialSync(ctx)
		if err == nil {
			break
		} else if ctx.Err() != nil || wb.handleFatalError(ctx, err) {
			return
		}
		log.Err(err).Dur("retry_in", delay).Msg("Failed to sync with Chatwork")
		wb.cc.UserLogin.BridgeState.Send(status.BridgeState{
			StateEvent: status.StateTransientDisconnect,
			Error:      ChatworkConnectError,
			Info:       map[string]any{"go_error": err.Error()},
		})
		if !sleepCtx(ctx, delay) {
			return
		}
		delay = min(delay*2, maxWebRetryDelay)
	}
	wb.cc.UserLogin.BridgeState.Send(status.BridgeState{StateEvent: status.StateConnected})

	pusherUp := make(chan bool, 1)
	go wb.runPusher(ctx, pusherUp)
	wb.updateLoop(ctx, pusherUp)
}

// handleFatalError sends the bridge state for errors that retrying won't
// fix, and reports whether the error was one.
func (wb *webBackend) handleFatalError(ctx context.Context, err error) bool {
	switch {
	case errors.Is(err, chatworkweb.ErrLoggedOut):
		zerolog.Ctx(ctx).Warn().Err(err).Msg("Chatwork ended the web session")
		wb.cc.UserLogin.BridgeState.Send(status.BridgeState{
			StateEvent: status.StateBadCredentials,
			Error:      ChatworkLoggedOut,
		})
		return true
	case errors.Is(err, chatworkweb.ErrPageChanged):
		zerolog.Ctx(ctx).Error().Err(err).Msg("Chatwork's web client changed")
		wb.cc.UserLogin.BridgeState.Send(status.BridgeState{
			StateEvent: status.StateUnknownError,
			Error:      ChatworkPageChanged,
		})
		return true
	default:
		return false
	}
}

// updateLoop runs get_update when Pusher says so, and on a timer.
func (wb *webBackend) updateLoop(ctx context.Context, pusherUp <-chan bool) {
	log := zerolog.Ctx(ctx)
	up := false
	failing := false
	delay := 5 * time.Second
	for {
		interval := safetyInterval
		if !up {
			interval = pusherDownInterval
		}
		timer := time.NewTimer(interval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case up = <-pusherUp:
			timer.Stop()
			if !up {
				continue
			}
			// (Re)subscribed: catch up on anything missed meanwhile.
		case <-wb.pokeCh:
			timer.Stop()
			// More events may follow right away; take them all at once.
			if !sleepCtx(ctx, updateDebounce) {
				return
			}
			select {
			case <-wb.pokeCh:
			default:
			}
		case <-timer.C:
		}
		err := wb.syncUpdates(ctx)
		if err != nil {
			if ctx.Err() != nil || wb.handleFatalError(ctx, err) {
				return
			}
			log.Warn().Err(err).Dur("retry_in", delay).Msg("Failed to get updates from Chatwork")
			if !failing {
				failing = true
				wb.cc.UserLogin.BridgeState.Send(status.BridgeState{
					StateEvent: status.StateTransientDisconnect,
					Error:      ChatworkConnectError,
					Info:       map[string]any{"go_error": err.Error()},
				})
			}
			if !sleepCtx(ctx, delay) {
				return
			}
			delay = min(delay*2, maxWebRetryDelay)
			wb.poke()
			continue
		}
		if failing {
			failing = false
			delay = 5 * time.Second
			wb.cc.UserLogin.BridgeState.Send(status.BridgeState{StateEvent: status.StateConnected})
		}
	}
}

// poke asks the update loop to run get_update soon.
func (wb *webBackend) poke() {
	select {
	case wb.pokeCh <- struct{}{}:
	default:
	}
}

// runPusher keeps the Pusher connection up, reporting on up whether it's
// subscribed.
func (wb *webBackend) runPusher(ctx context.Context, up chan bool) {
	log := zerolog.Ctx(ctx).With().Str("component", "pusher").Logger()
	report := func(state bool) {
		select {
		case <-up:
		default:
		}
		select {
		case up <- state:
		case <-ctx.Done():
		}
	}
	delay := time.Second
	for ctx.Err() == nil {
		cfg, err := wb.pusherConfig(ctx)
		if err == nil {
			started := time.Now()
			err = chatworkweb.RunPusher(ctx, wb.web.HTTPClient(), cfg, wb.pusherAuth, chatworkweb.PusherHandlers{
				Subscribed: func() {
					log.Debug().Msg("Subscribed to Chatwork updates")
					report(true)
				},
				Event: wb.poke,
			})
			if time.Since(started) > time.Minute {
				delay = time.Second
			}
		}
		if ctx.Err() != nil {
			return
		}
		report(false)
		var pe *chatworkweb.PusherError
		switch {
		case errors.As(err, &pe) && pe.Code >= 4200:
			// Reconnect right away.
		case errors.As(err, &pe) && pe.Fatal():
			// Settings that won't work again; get_update on the timer
			// keeps things going, and the next try reloads the settings.
			delay = maxWebRetryDelay
		case errors.Is(err, chatworkweb.ErrLoggedOut):
			// The update loop notices this too and stops.
			delay = maxWebRetryDelay
		}
		log.Warn().Err(err).Dur("retry_in", delay).Msg("Chatwork update channel disconnected")
		jitter := time.Duration(rand.Int64N(int64(delay)/4 + 1))
		if !sleepCtx(ctx, delay+jitter) {
			return
		}
		delay = min(delay*2, maxWebRetryDelay)
	}
}
