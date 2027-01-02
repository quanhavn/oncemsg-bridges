// SPDX-License-Identifier: AGPL-3.0-or-later

package chatworkconnector

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"go.mau.fi/util/l10n"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/database"
	"maunium.net/go/mautrix/bridgev2/status"

	"oncemsg/bridges/chatworkapi"
	"oncemsg/bridges/chatworkweb"
)

// The usual login signs in on chatwork.com in a browser window and hands
// the bridge the session cookies, like the web client uses them. Logging in
// with the API token from the account's settings is the other way: the
// public API can only be polled and has no reactions. (Chatwork's OAuth 2.0
// only has the authorization code grant, and refresh tokens are limited to
// confidential clients with https redirects, so a desktop app can't keep an
// OAuth login alive.)

// The desktop app keys its own sign-in steps on the flow and step IDs, and
// words the login errors below itself, matched by their first words
// (apps/desktop/src/components/accounts/networks.ts).
const (
	FlowIDWeb   = "web"
	FlowIDToken = "token"

	LoginStepIDCookies  = "vn.oncemsg.chatwork.cookies"
	LoginStepIDToken    = "vn.oncemsg.chatwork.token"
	LoginStepIDComplete = "vn.oncemsg.chatwork.complete"

	// LoginURL is where the sign-in window starts. Chatwork sends it on to
	// its sign-in service and back to the web client at the root.
	LoginURL = chatworkweb.BaseURL + "/login.php"
	// loggedInURLPattern is the web client, where the sign-in ends. The
	// session cookie exists before signing in too, so the window waits for
	// this page instead of the cookie.
	loggedInURLPattern = `^https://www\.chatwork\.com/(?:$|[?#])`
	// sessionCookie is Chatwork's session cookie.
	sessionCookie = "cwssid"

	LoginFieldToken = "api_token"

	// TokenPageURL is where Chatwork shows the account's API token.
	TokenPageURL = "https://www.chatwork.com/service/packages/chatwork/subpackages/api/token.php"
	// APIRequestURL is where members of Business and Enterprise
	// organizations ask their admin to approve API use.
	APIRequestURL = "https://www.chatwork.com/service/packages/chatwork/subpackages/api/request.php"
)

var (
	ErrLoginNotSignedIn = bridgev2.RespError{
		ErrCode:    "VN.ONCEMSG.CHATWORK.NOT_SIGNED_IN",
		Err:        "Chatwork didn't keep you signed in. Sign in on chatwork.com again.",
		StatusCode: http.StatusUnauthorized,
	}
	ErrLoginPageChanged = bridgev2.RespError{
		ErrCode:    "VN.ONCEMSG.CHATWORK.PAGE_CHANGED",
		Err:        "Chatwork's web client has changed, so the bridge can't sign in to it until it's updated. Logging in with an API token still works.",
		StatusCode: http.StatusBadGateway,
	}
	ErrLoginInvalidToken = bridgev2.RespError{
		ErrCode:    "VN.ONCEMSG.CHATWORK.INVALID_TOKEN",
		Err:        "Chatwork didn't accept this API token. Copy it again from Chatwork's API token page. On Business and Enterprise plans, an organization admin has to approve API use before a token works.",
		StatusCode: http.StatusBadRequest,
	}
	ErrLoginAPINotAllowed = bridgev2.RespError{
		ErrCode:    "VN.ONCEMSG.CHATWORK.API_NOT_ALLOWED",
		Err:        "Chatwork refused API access for this account. On Business and Enterprise plans, an organization admin has to approve API use first.",
		StatusCode: http.StatusForbidden,
	}
	ErrLoginRateLimited = bridgev2.RespError{
		ErrCode:    "VN.ONCEMSG.CHATWORK.RATE_LIMITED",
		Err:        "Chatwork is limiting requests for this account. Wait a few minutes and try again.",
		StatusCode: http.StatusTooManyRequests,
	}
)

var (
	loginFlowWeb = bridgev2.LoginFlow{
		Name:        l10n.Unlocalized("chatwork.com"),
		Description: l10n.Unlocalized("Sign in on chatwork.com in a browser window"),
		ID:          FlowIDWeb,
	}
	loginFlowToken = bridgev2.LoginFlow{
		Name:        l10n.Unlocalized("API token"),
		Description: l10n.Unlocalized("Log in with the API token from your Chatwork settings. Messages arrive by polling, and there are no reactions."),
		ID:          FlowIDToken,
	}
)

func (cc *ChatworkConnector) GetLoginFlows() []bridgev2.LoginFlow {
	return []bridgev2.LoginFlow{loginFlowWeb, loginFlowToken}
}

func (cc *ChatworkConnector) CreateLogin(ctx context.Context, user *bridgev2.User, flowID string) (bridgev2.LoginProcess, error) {
	switch flowID {
	case FlowIDWeb:
		return &WebLogin{User: user, Main: cc}, nil
	case FlowIDToken:
		return &TokenLogin{User: user, Main: cc}, nil
	default:
		return nil, bridgev2.ErrInvalidLoginFlowID
	}
}

// WebLogin signs in on chatwork.com and takes the session cookies.
type WebLogin struct {
	User *bridgev2.User
	Main *ChatworkConnector
}

var _ bridgev2.LoginProcessCookies = (*WebLogin)(nil)

func (l *WebLogin) Start(ctx context.Context) (*bridgev2.LoginStep, error) {
	return &bridgev2.LoginStep{
		Type:         bridgev2.LoginStepTypeCookies,
		StepID:       LoginStepIDCookies,
		Instructions: l10n.Unlocalized("Sign in on chatwork.com, then enter a JSON object with the cookies of www.chatwork.com."),
		CookiesParams: &bridgev2.LoginCookiesParams{
			URL:       LoginURL,
			UserAgent: chatworkweb.UserAgent,
			Fields: []bridgev2.LoginCookieField{{
				ID:       sessionCookie,
				Required: true,
				Sources: []bridgev2.LoginCookieFieldSource{{
					Type:         bridgev2.LoginCookieTypeCookie,
					Name:         sessionCookie,
					CookieDomain: "www.chatwork.com",
				}},
			}},
			WaitForURLPattern: loggedInURLPattern,
		},
	}, nil
}

func (l *WebLogin) Cancel() {}

// SubmitCookies takes every cookie of the site (the app sends the whole
// jar), checks that they sign in, and saves the login.
func (l *WebLogin) SubmitCookies(ctx context.Context, cookies map[string]string) (*bridgev2.LoginStep, error) {
	jar := make(map[string]string, len(cookies))
	for name, value := range cookies {
		if name != "" && value != "" {
			jar[name] = value
		}
	}
	if jar[sessionCookie] == "" {
		return nil, ErrLoginNotSignedIn
	}
	web := l.Main.newWebClient(jar)
	sess, err := web.Bootstrap(ctx)
	if err != nil {
		l.User.Log.Warn().Err(err).Msg("Chatwork didn't accept the web session")
		return nil, webLoginError(err)
	}
	accountID, err := chatworkapi.ParseID(sess.MyID)
	if err != nil || accountID <= 0 {
		return nil, ErrLoginPageChanged
	}
	me, init, err := webMe(ctx, web, accountID)
	if err != nil {
		l.User.Log.Warn().Err(err).Msg("Failed to get the Chatwork account")
		return nil, webLoginError(err)
	}
	ul, err := l.User.NewLogin(ctx, &database.UserLogin{
		ID:            makeUserLoginID(accountID),
		RemoteName:    me.Name,
		RemoteProfile: remoteProfile(me),
		Metadata: &UserLoginMetadata{
			Cookies:    web.Cookies(),
			ChatworkID: me.ChatworkID,
			MyRoomID:   me.RoomID,
		},
	}, &bridgev2.NewLoginParams{DeleteOnConflict: true})
	if err != nil {
		return nil, fmt.Errorf("failed to save new login: %w", err)
	}
	client := ul.Client.(*ChatworkClient)
	wb := newWebBackend(client, web)
	wb.initCache = init
	client.be = wb
	backgroundCtx := ul.Log.WithContext(l.Main.Bridge.BackgroundCtx)
	go client.Connect(backgroundCtx)
	return completeStep(ul, me.Name), nil
}

func completeStep(ul *bridgev2.UserLogin, name string) *bridgev2.LoginStep {
	return &bridgev2.LoginStep{
		Type:         bridgev2.LoginStepTypeComplete,
		StepID:       LoginStepIDComplete,
		Instructions: l10n.Unlocalized("Logged in as " + name),
		CompleteParams: &bridgev2.LoginCompleteParams{
			UserLoginID: ul.ID,
			UserLogin:   ul,
		},
	}
}

func webLoginError(err error) error {
	switch {
	case errors.Is(err, chatworkweb.ErrLoggedOut):
		return ErrLoginNotSignedIn
	case errors.Is(err, chatworkweb.ErrPageChanged):
		return ErrLoginPageChanged
	default:
		return fmt.Errorf("failed to reach Chatwork: %w", err)
	}
}

type TokenLogin struct {
	User *bridgev2.User
	Main *ChatworkConnector
}

var _ bridgev2.LoginProcessUserInput = (*TokenLogin)(nil)

func (l *TokenLogin) Start(ctx context.Context) (*bridgev2.LoginStep, error) {
	return &bridgev2.LoginStep{
		Type:   bridgev2.LoginStepTypeUserInput,
		StepID: LoginStepIDToken,
		Instructions: l10n.Unlocalized("Open Chatwork, go to Settings > API Token (" + TokenPageURL + "), " +
			"enter your password to show the token, and paste it here. " +
			"On Business and Enterprise plans an organization admin has to approve API use first (" + APIRequestURL + ")."),
		UserInputParams: &bridgev2.LoginUserInputParams{
			Fields: []bridgev2.LoginInputDataField{{
				Type:        bridgev2.LoginInputFieldTypeToken,
				ID:          LoginFieldToken,
				Name:        l10n.Unlocalized("API token"),
				Description: l10n.Unlocalized("The API token from Chatwork's settings"),
				Validate:    validateToken,
			}},
		},
	}, nil
}

func validateToken(token string) (string, error) {
	token = strings.TrimSpace(token)
	if token == "" || strings.ContainsAny(token, " \t\r\n") {
		return "", ErrLoginInvalidToken
	}
	return token, nil
}

func (l *TokenLogin) Cancel() {}

func (l *TokenLogin) SubmitUserInput(ctx context.Context, input map[string]string) (*bridgev2.LoginStep, error) {
	token, err := validateToken(input[LoginFieldToken])
	if err != nil {
		return nil, err
	}
	api := l.Main.newAPIClient(token)
	me, err := api.Me(ctx)
	if err != nil {
		l.User.Log.Warn().Err(err).Msg("Chatwork didn't accept the API token")
		return nil, loginError(err)
	}
	if me.AccountID == 0 {
		return nil, fmt.Errorf("chatwork didn't return the account ID")
	}

	ul, err := l.User.NewLogin(ctx, &database.UserLogin{
		ID:            makeUserLoginID(me.AccountID),
		RemoteName:    me.Name,
		RemoteProfile: remoteProfile(me),
		Metadata: &UserLoginMetadata{
			Token:      token,
			ChatworkID: me.ChatworkID,
			MyRoomID:   me.RoomID,
		},
	}, &bridgev2.NewLoginParams{DeleteOnConflict: true})
	if err != nil {
		return nil, fmt.Errorf("failed to save new login: %w", err)
	}

	client := ul.Client.(*ChatworkClient)
	client.be = newAPIBackend(client, api)
	backgroundCtx := ul.Log.WithContext(l.Main.Bridge.BackgroundCtx)
	go client.Connect(backgroundCtx)
	return completeStep(ul, me.Name), nil
}

func remoteProfile(me *chatworkapi.Me) status.RemoteProfile {
	return status.RemoteProfile{
		Name:     me.Name,
		Username: me.ChatworkID,
	}
}

func loginError(err error) error {
	switch {
	case errors.Is(err, chatworkapi.ErrUnauthorized):
		return ErrLoginInvalidToken
	case errors.Is(err, chatworkapi.ErrForbidden):
		return ErrLoginAPINotAllowed
	case errors.Is(err, chatworkapi.ErrRateLimited):
		return ErrLoginRateLimited
	default:
		return fmt.Errorf("failed to reach Chatwork: %w", err)
	}
}

func (cc *ChatworkConnector) newAPIClient(token string) *chatworkapi.Client {
	api := chatworkapi.NewClient(token, cc.getHTTPClient())
	api.Reserve = max(cc.Config.RateLimitReserve, 0)
	return api
}

func (cc *ChatworkConnector) newWebClient(cookies map[string]string) *chatworkweb.Client {
	return chatworkweb.NewClient(cc.getHTTPClient(), cookies)
}
