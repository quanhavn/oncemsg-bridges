// SPDX-License-Identifier: AGPL-3.0-or-later

package chatworkconnector

import (
	"context"
	"sync"
	"time"

	"github.com/rs/zerolog"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/bridgev2/status"

	"oncemsg/bridges/chatworkapi"
)

const (
	ChatworkNotLoggedIn   status.BridgeStateErrorCode = "chatwork-not-logged-in"
	ChatworkLoggedOut     status.BridgeStateErrorCode = "chatwork-logged-out"
	ChatworkPageChanged   status.BridgeStateErrorCode = "chatwork-page-changed"
	ChatworkInvalidToken  status.BridgeStateErrorCode = "chatwork-invalid-token"
	ChatworkAPINotAllowed status.BridgeStateErrorCode = "chatwork-api-not-allowed"
	ChatworkConnectError  status.BridgeStateErrorCode = "chatwork-connect-error"
	ChatworkPollError     status.BridgeStateErrorCode = "chatwork-poll-error"
)

func init() {
	status.BridgeStateHumanErrors.Update(status.BridgeStateErrorMap{
		ChatworkNotLoggedIn:   "You're not logged into Chatwork",
		ChatworkLoggedOut:     "Chatwork ended the session. Sign in on chatwork.com again",
		ChatworkPageChanged:   "Chatwork's web client has changed, so the bridge can't connect until it's updated",
		ChatworkInvalidToken:  "Chatwork no longer accepts your API token. Log in again with a new one",
		ChatworkAPINotAllowed: "Chatwork refused API access. On Business and Enterprise plans an organization admin has to approve API use",
		ChatworkConnectError:  "Failed to connect to Chatwork",
		ChatworkPollError:     "Failed to check Chatwork for new messages",
	})
}

type ChatworkClient struct {
	Main      *ChatworkConnector
	UserLogin *bridgev2.UserLogin
	Meta      *UserLoginMetadata

	// be is nil while logged out.
	be backend

	loopLock sync.Mutex
	stopLoop context.CancelFunc
	loopDone chan struct{}

	users *userCache
}

var (
	_ bridgev2.NetworkAPI                     = (*ChatworkClient)(nil)
	_ bridgev2.BackfillingNetworkAPI          = (*ChatworkClient)(nil)
	_ bridgev2.EditHandlingNetworkAPI         = (*ChatworkClient)(nil)
	_ bridgev2.RedactionHandlingNetworkAPI    = (*ChatworkClient)(nil)
	_ bridgev2.ReactionHandlingNetworkAPI     = (*ChatworkClient)(nil)
	_ bridgev2.ReadReceiptHandlingNetworkAPI  = (*ChatworkClient)(nil)
	_ bridgev2.MarkedUnreadHandlingNetworkAPI = (*ChatworkClient)(nil)
)

func (cc *ChatworkConnector) LoadUserLogin(ctx context.Context, login *bridgev2.UserLogin) error {
	meta := login.Metadata.(*UserLoginMetadata)
	client := &ChatworkClient{
		Main:      cc,
		UserLogin: login,
		Meta:      meta,
		users:     newUserCache(),
	}
	switch {
	case len(meta.Cookies) > 0:
		client.be = newWebBackend(client, cc.newWebClient(meta.Cookies))
	case meta.Token != "":
		client.be = newAPIBackend(client, cc.newAPIClient(meta.Token))
	}
	login.Client = client
	return nil
}

// Connect starts the sync loop: it syncs the rooms and then listens for
// changes until Disconnect.
func (cc *ChatworkClient) Connect(ctx context.Context) {
	cc.loopLock.Lock()
	defer cc.loopLock.Unlock()
	cc.stopLoopLocked()
	be := cc.be
	if be == nil {
		cc.UserLogin.BridgeState.Send(status.BridgeState{
			StateEvent: status.StateBadCredentials,
			Error:      ChatworkNotLoggedIn,
		})
		return
	}
	cc.UserLogin.BridgeState.Send(status.BridgeState{StateEvent: status.StateConnecting})
	loopCtx, cancel := context.WithCancel(cc.UserLogin.Log.WithContext(cc.Main.Bridge.BackgroundCtx))
	done := make(chan struct{})
	cc.stopLoop = cancel
	cc.loopDone = done
	go func() {
		defer close(done)
		be.run(loopCtx)
	}()
}

func (cc *ChatworkClient) stopLoopLocked() {
	if cc.stopLoop != nil {
		cc.stopLoop()
		<-cc.loopDone
		cc.stopLoop = nil
		cc.loopDone = nil
	}
}

func (cc *ChatworkClient) Disconnect() {
	cc.loopLock.Lock()
	defer cc.loopLock.Unlock()
	cc.stopLoopLocked()
}

func (cc *ChatworkClient) IsLoggedIn() bool {
	return cc.be != nil
}

// LogoutRemote forgets the login. API tokens can't be revoked through the
// API, and signing the web session out would also sign out the browser it
// may have come from.
func (cc *ChatworkClient) LogoutRemote(ctx context.Context) {
	cc.Disconnect()
	cc.be = nil
	cc.Meta.Token = ""
	cc.Meta.Cookies = nil
}

func (cc *ChatworkClient) IsThisUser(ctx context.Context, userID networkid.UserID) bool {
	return networkid.UserLoginID(userID) == cc.UserLogin.ID
}

func (cc *ChatworkClient) getBackend() (backend, error) {
	if be := cc.be; be != nil {
		return be, nil
	}
	return nil, bridgev2.ErrNotLoggedIn
}

// noteActivity tells the backend the user did something in a chat.
func (cc *ChatworkClient) noteActivity() {
	if be := cc.be; be != nil {
		be.noteActivity()
	}
}

func (cc *ChatworkClient) updateProfile(ctx context.Context, me *chatworkapi.Me) {
	changed := false
	if me.Name != "" && cc.UserLogin.RemoteName != me.Name {
		cc.UserLogin.RemoteName = me.Name
		changed = true
	}
	profile := remoteProfile(me)
	if cc.UserLogin.RemoteProfile.Name != profile.Name || cc.UserLogin.RemoteProfile.Username != profile.Username {
		cc.UserLogin.RemoteProfile.Name = profile.Name
		cc.UserLogin.RemoteProfile.Username = profile.Username
		changed = true
	}
	if cc.Meta.ChatworkID != me.ChatworkID || (me.RoomID != 0 && cc.Meta.MyRoomID != me.RoomID) {
		cc.Meta.ChatworkID = me.ChatworkID
		if me.RoomID != 0 {
			cc.Meta.MyRoomID = me.RoomID
		}
		changed = true
	}
	cc.users.put(me.AccountID, cachedUser{
		Name: me.Name, ChatworkID: me.ChatworkID, Organization: me.OrganizationName, AvatarURL: me.AvatarImageURL,
	})
	if changed {
		if err := cc.UserLogin.Save(ctx); err != nil {
			zerolog.Ctx(ctx).Err(err).Msg("Failed to save updated profile")
		}
	}
}

func sleepCtx(ctx context.Context, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		return true
	case <-ctx.Done():
		return false
	}
}
