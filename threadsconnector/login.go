// SPDX-License-Identifier: AGPL-3.0-or-later

package threadsconnector

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/rs/zerolog"
	"go.mau.fi/util/l10n"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/database"
	"maunium.net/go/mautrix/bridgev2/status"

	"go.mau.fi/mautrix-meta/pkg/messagix/cookies"
	"go.mau.fi/mautrix-meta/pkg/messagix/httpclient"
	"go.mau.fi/mautrix-meta/pkg/messagix/loginerrors"
	"go.mau.fi/mautrix-meta/pkg/messagix/types"

	"oncemsg/bridges/threadsmeow"
)

const (
	FlowIDCookies = "threads"

	LoginStepIDCookies  = "fi.mau.meta.cookies"
	LoginStepIDComplete = "fi.mau.meta.complete"

	// The login page leads to the feed (or the page that was asked for), never
	// back to /login, so any other threads.com page means the cookies are set.
	threadsLoggedInURLPattern = `^https://www\.threads\.com/(?:$|\?|messages(?:/|$)|@)`
)

var loginFlowCookies = bridgev2.LoginFlow{
	Name:        l10n.Unlocalized("Cookies"),
	Description: l10n.Unlocalized("Log in with cookies from threads.com"),
	ID:          FlowIDCookies,
}

func (tc *ThreadsConnector) GetLoginFlows() []bridgev2.LoginFlow {
	return []bridgev2.LoginFlow{loginFlowCookies}
}

func (tc *ThreadsConnector) CreateLogin(ctx context.Context, user *bridgev2.User, flowID string) (bridgev2.LoginProcess, error) {
	if flowID != FlowIDCookies {
		return nil, bridgev2.ErrInvalidLoginFlowID
	}
	return &CookieLogin{User: user, Main: tc}, nil
}

type CookieLogin struct {
	User *bridgev2.User
	Main *ThreadsConnector
}

var _ bridgev2.LoginProcessCookies = (*CookieLogin)(nil)

func cookieListToFields(names []cookies.MetaCookieName, required bool) []bridgev2.LoginCookieField {
	fields := make([]bridgev2.LoginCookieField, len(names))
	for i, name := range names {
		fields[i] = bridgev2.LoginCookieField{
			ID:       string(name),
			Required: required,
			Sources: []bridgev2.LoginCookieFieldSource{{
				Type:         bridgev2.LoginCookieTypeCookie,
				Name:         string(name),
				CookieDomain: "threads.com",
			}},
		}
	}
	return fields
}

func (l *CookieLogin) Start(ctx context.Context) (*bridgev2.LoginStep, error) {
	return &bridgev2.LoginStep{
		Type:         bridgev2.LoginStepTypeCookies,
		StepID:       LoginStepIDCookies,
		Instructions: l10n.Unlocalized("Log in to threads.com, then enter a JSON object with its cookies, or a cURL command copied from browser devtools."),
		CookiesParams: &bridgev2.LoginCookiesParams{
			URL: threadsmeow.Endpoints["login"],
			Fields: append(
				cookieListToFields(cookies.IGRequiredCookies, true),
				cookieListToFields(cookies.IGOptionalCookies, false)...,
			),
			WaitForURLPattern: threadsLoggedInURLPattern,
		},
	}, nil
}

func (l *CookieLogin) Cancel() {}

func (l *CookieLogin) SubmitCookies(ctx context.Context, strCookies map[string]string) (*bridgev2.LoginStep, error) {
	c := &cookies.Cookies{Platform: types.Instagram}
	values := make(map[cookies.MetaCookieName]string, len(strCookies))
	for key, val := range strCookies {
		if val != "" {
			values[cookies.MetaCookieName(key)] = val
		}
	}
	c.UpdateValues(values)
	if missing := c.GetMissingCookieNames(); len(missing) > 0 {
		return nil, loginerrors.MissingCookies.AppendMessage(": %v", missing)
	}

	log := l.User.Log.With().Str("component", "threadsmeow").Logger()
	client, err := l.Main.newClient(ctx, log, c, 0, time.Time{}, nil)
	if err != nil {
		return nil, err
	}
	viewer, err := client.LoadIndex(ctx)
	if err != nil {
		log.Err(err).Msg("Failed to load messages page for login")
		return nil, loginError(err)
	}
	if viewer.MessagingID() == "" {
		return nil, fmt.Errorf("%w: own messaging ID not found", loginerrors.InboxLoadFailed)
	}

	ul, err := l.User.NewLogin(ctx, &database.UserLogin{
		ID:         makeUserLoginID(viewer.MessagingID()),
		RemoteName: remoteName(viewer),
		RemoteProfile: status.RemoteProfile{
			Name:     viewer.DisplayName(),
			Username: viewer.Username,
		},
		Metadata: &UserLoginMetadata{
			Cookies:  c,
			FBID:     viewer.FBID.String(),
			Username: viewer.Username,
		},
	}, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to save new login: %w", err)
	}

	tcl := ul.Client.(*ThreadsClient)
	// Reuse the client: it already loaded the page and built the socket.
	client.SetLogger(ul.Log.With().Str("component", "threadsmeow").Logger())
	client.SetEventHandler(tcl.handleEvent)
	tcl.Client = client

	backgroundCtx := ul.Log.WithContext(l.Main.Bridge.BackgroundCtx)
	ul.BridgeState.Send(status.BridgeState{StateEvent: status.StateConnecting})
	go tcl.connectAfterLogin(backgroundCtx)

	return &bridgev2.LoginStep{
		Type:         bridgev2.LoginStepTypeComplete,
		StepID:       LoginStepIDComplete,
		Instructions: l10n.Unlocalized("Logged in as " + remoteName(viewer)),
		CompleteParams: &bridgev2.LoginCompleteParams{
			UserLoginID: ul.ID,
			UserLogin:   ul,
		},
	}, nil
}

func remoteName(viewer *threadsmeow.Viewer) string {
	if viewer.Username != "" {
		return "@" + viewer.Username
	}
	return viewer.DisplayName()
}

type redirectedLoginError struct {
	bridgev2.RespError
	cause error
}

func (e redirectedLoginError) Unwrap() []error {
	return []error{e.RespError, e.cause}
}

func loginError(err error) error {
	switch {
	case errors.Is(err, httpclient.ErrRateLimited):
		return loginerrors.RateLimited
	case errors.Is(err, httpclient.ErrChallengeRequired):
		return redirectedLoginError{loginerrors.Challenge, err}
	case errors.Is(err, httpclient.ErrCheckpointRequired):
		return redirectedLoginError{loginerrors.Checkpoint, err}
	case errors.Is(err, httpclient.ErrConsentRequired):
		return loginerrors.Consent
	case errors.Is(err, httpclient.ErrAccountSuspended):
		return loginerrors.AccountSuspended
	case errors.Is(err, httpclient.ErrTokenInvalidated):
		return loginerrors.TokenInvalidated
	case errors.Is(err, httpclient.ErrUnexpectedError):
		return fmt.Errorf("%w: %w", loginerrors.InboxLoadFailed, err)
	default:
		return fmt.Errorf("%w: %w", loginerrors.Unknown, err)
	}
}

func (tc *ThreadsConnector) newClient(
	ctx context.Context, log zerolog.Logger, c *cookies.Cookies, seqID int64, seqTS time.Time, handler threadsmeow.EventHandler,
) (*threadsmeow.Client, error) {
	c.Platform = types.Instagram
	client := threadsmeow.NewClient(threadsmeow.ClientParams{
		Cookies:      c,
		Log:          log,
		Settings:     tc.Bridge.GetHTTPClientSettings(),
		SeqID:        seqID,
		SeqIDTS:      seqTS,
		EventHandler: handler,
	})
	if tc.Config.Proxy != "" {
		proxy := tc.Config.Proxy
		client.GetHTTP().GetNewProxy = func(ctx context.Context, reason string) (string, error) {
			return proxy, nil
		}
		if !client.GetHTTP().UpdateProxy(ctx, "init") {
			return nil, fmt.Errorf("failed to set proxy")
		}
	}
	return client, nil
}
