// SPDX-License-Identifier: AGPL-3.0-or-later

package threadsconnector

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/rs/zerolog"
	"go.mau.fi/util/jsontime"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/bridgev2/simplevent"
	"maunium.net/go/mautrix/bridgev2/status"

	"go.mau.fi/mautrix-meta/pkg/messagix/httpclient"

	"oncemsg/bridges/threadsmeow"
)

const (
	ThreadsNotLoggedIn      status.BridgeStateErrorCode = "threads-not-logged-in"
	ThreadsCookieRemoved    status.BridgeStateErrorCode = "threads-cookie-removed"
	ThreadsChallenge        status.BridgeStateErrorCode = "threads-challenge-required"
	ThreadsCheckpoint       status.BridgeStateErrorCode = "threads-checkpoint-required"
	ThreadsConsent          status.BridgeStateErrorCode = "threads-consent-required"
	ThreadsAccountSuspended status.BridgeStateErrorCode = "threads-account-suspended"
	ThreadsConnectError     status.BridgeStateErrorCode = "threads-connect-error"
	ThreadsProxyUpdateFail  status.BridgeStateErrorCode = "threads-proxy-update-fail"
	ThreadsDisconnected     status.BridgeStateErrorCode = "threads-disconnected"
)

func init() {
	status.BridgeStateHumanErrors.Update(status.BridgeStateErrorMap{
		ThreadsNotLoggedIn:      "You're not logged into Threads",
		ThreadsCookieRemoved:    "You were logged out of Threads",
		ThreadsChallenge:        "Threads wants you to verify your account. Open threads.com, finish it there, then reconnect",
		ThreadsCheckpoint:       "Threads put a checkpoint on your account. Open threads.com, finish it there, then reconnect",
		ThreadsConsent:          "Threads needs you to accept a prompt. Open threads.com, accept it there, then reconnect",
		ThreadsAccountSuspended: "Your Threads account is suspended",
		ThreadsConnectError:     "Failed to connect to Threads",
		ThreadsProxyUpdateFail:  "Failed to set the proxy for Threads",
		ThreadsDisconnected:     "Disconnected from Threads",
	})
}

// MaxConnectRetries bounds how often a failing page load is retried before
// the login is left in an error state.
const MaxConnectRetries = 10

// inboxPageSize is how many chats a thread list page asks for.
const inboxPageSize = 20

type ThreadsClient struct {
	Main      *ThreadsConnector
	UserLogin *bridgev2.UserLogin
	Meta      *UserLoginMetadata
	Client    *threadsmeow.Client

	connectLock      sync.Mutex
	stopConnect      atomic.Pointer[context.CancelFunc]
	permanentErrored atomic.Bool

	userCache     map[string]*threadsmeow.User
	userCacheLock sync.RWMutex

	lastSeqSave time.Time
	seqSaveLock sync.Mutex
}

var (
	_ bridgev2.NetworkAPI                    = (*ThreadsClient)(nil)
	_ bridgev2.BackfillingNetworkAPI         = (*ThreadsClient)(nil)
	_ bridgev2.EditHandlingNetworkAPI        = (*ThreadsClient)(nil)
	_ bridgev2.ReactionHandlingNetworkAPI    = (*ThreadsClient)(nil)
	_ bridgev2.RedactionHandlingNetworkAPI   = (*ThreadsClient)(nil)
	_ bridgev2.ReadReceiptHandlingNetworkAPI = (*ThreadsClient)(nil)
	_ bridgev2.TypingHandlingNetworkAPI      = (*ThreadsClient)(nil)
)

func (tc *ThreadsConnector) LoadUserLogin(ctx context.Context, login *bridgev2.UserLogin) error {
	meta := login.Metadata.(*UserLoginMetadata)
	c := &ThreadsClient{
		Main:      tc,
		UserLogin: login,
		Meta:      meta,
		userCache: make(map[string]*threadsmeow.User),
	}
	if meta.Cookies != nil {
		log := login.Log.With().Str("component", "threadsmeow").Logger()
		client, err := tc.newClient(ctx, log, meta.Cookies, meta.SeqID, meta.SeqIDTS.Time, c.handleEvent)
		if err != nil {
			return err
		}
		c.Client = client
	}
	login.Client = c
	return nil
}

func (tc *ThreadsClient) Connect(ctx context.Context) {
	if !tc.connectLock.TryLock() {
		zerolog.Ctx(ctx).Warn().Msg("Connect called multiple times in parallel")
		return
	}
	defer tc.connectLock.Unlock()
	tc.UserLogin.BridgeState.Send(status.BridgeState{StateEvent: status.StateConnecting})
	retryCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	if oldCancel := tc.stopConnect.Swap(&cancel); oldCancel != nil {
		(*oldCancel)()
	}
	tc.connectWithRetry(retryCtx, ctx, 0)
}

// connectAfterLogin connects a client that already loaded the messages page
// during login.
func (tc *ThreadsClient) connectAfterLogin(ctx context.Context) {
	tc.Connect(ctx)
}

func (tc *ThreadsClient) connectWithRetry(retryCtx, ctx context.Context, attempts int) {
	log := zerolog.Ctx(ctx)
	cli := tc.Client
	if cli == nil {
		tc.UserLogin.BridgeState.Send(status.BridgeState{
			StateEvent: status.StateBadCredentials,
			Error:      ThreadsNotLoggedIn,
		})
		return
	}
	if attempts > 0 {
		retryIn := time.Duration(1<<min(attempts, 6)) * time.Second
		log.Debug().Stringer("retry_in", retryIn).Msg("Sleeping before retrying connection")
		select {
		case <-time.After(retryIn):
		case <-retryCtx.Done():
			log.Debug().Msg("Connection cancelled during sleep")
			return
		}
	}
	tc.permanentErrored.Store(false)
	viewer, err := cli.LoadIndex(ctx)
	if err == nil && !cli.HasSeqID() {
		err = cli.FetchSeqID(ctx)
		if err == nil {
			tc.saveSeqID(ctx, true)
		}
	}
	if err != nil {
		log.Err(err).Msg("Failed to connect to Threads")
		if state, permanent := tc.errorToBridgeState(ctx, err); permanent {
			tc.UserLogin.BridgeState.Send(state)
		} else if attempts < MaxConnectRetries {
			state.StateEvent = status.StateTransientDisconnect
			tc.UserLogin.BridgeState.Send(state)
			tc.connectWithRetry(retryCtx, ctx, attempts+1)
		} else {
			tc.UserLogin.BridgeState.Send(state)
		}
		return
	}
	if retryCtx.Err() != nil {
		return
	}
	tc.updateProfile(ctx, viewer)
	go cli.Connect(tc.Main.Bridge.BackgroundCtx)
	tc.syncInbox(ctx)
}

// errorToBridgeState maps a connection error to a bridge state. Permanent
// errors need the user to act before reconnecting makes sense.
func (tc *ThreadsClient) errorToBridgeState(ctx context.Context, err error) (status.BridgeState, bool) {
	openURL := map[string]any{"open_url": httpclient.GetErrorRedirectURL(err)}
	switch {
	case errors.Is(err, httpclient.ErrTokenInvalidated), errors.Is(err, threadsmeow.ErrNotLoggedIn):
		tc.permanentErrored.Store(true)
		tc.clearCookies(ctx)
		return status.BridgeState{StateEvent: status.StateBadCredentials, Error: ThreadsCookieRemoved}, true
	case errors.Is(err, httpclient.ErrChallengeRequired):
		tc.permanentErrored.Store(true)
		return status.BridgeState{
			StateEvent: status.StateBadCredentials, Error: ThreadsChallenge,
			UserAction: status.UserActionRestart, Info: openURL,
		}, true
	case errors.Is(err, httpclient.ErrCheckpointRequired):
		tc.permanentErrored.Store(true)
		return status.BridgeState{
			StateEvent: status.StateBadCredentials, Error: ThreadsCheckpoint,
			UserAction: status.UserActionRestart, Info: openURL,
		}, true
	case errors.Is(err, httpclient.ErrConsentRequired):
		tc.permanentErrored.Store(true)
		return status.BridgeState{
			StateEvent: status.StateBadCredentials, Error: ThreadsConsent,
			UserAction: status.UserActionRestart, Info: openURL,
		}, true
	case errors.Is(err, httpclient.ErrAccountSuspended):
		tc.permanentErrored.Store(true)
		return status.BridgeState{
			StateEvent: status.StateBadCredentials, Error: ThreadsAccountSuspended,
			UserAction: status.UserActionRestart, Info: openURL,
		}, true
	default:
		return status.BridgeState{
			StateEvent: status.StateUnknownError,
			Error:      ThreadsConnectError,
			Info:       map[string]any{"go_error": err.Error()},
		}, false
	}
}

func (tc *ThreadsClient) clearCookies(ctx context.Context) {
	if cli := tc.Client; cli != nil {
		cli.Disconnect()
	}
	tc.Client = nil
	tc.Meta.Cookies = nil
	if err := tc.UserLogin.Save(ctx); err != nil {
		zerolog.Ctx(ctx).Err(err).Msg("Failed to save user login after clearing cookies")
	}
}

func (tc *ThreadsClient) updateProfile(ctx context.Context, viewer *threadsmeow.Viewer) {
	if viewer == nil {
		return
	}
	changed := false
	if name := remoteName(viewer); name != "" && tc.UserLogin.RemoteName != name {
		tc.UserLogin.RemoteName = name
		changed = true
	}
	profile := status.RemoteProfile{Name: viewer.DisplayName(), Username: viewer.Username}
	if tc.UserLogin.RemoteProfile.Name != profile.Name || tc.UserLogin.RemoteProfile.Username != profile.Username {
		tc.UserLogin.RemoteProfile.Name = profile.Name
		tc.UserLogin.RemoteProfile.Username = profile.Username
		changed = true
	}
	if fbid := viewer.FBID.String(); fbid != "" && tc.Meta.FBID != fbid {
		tc.Meta.FBID = fbid
		changed = true
	}
	if viewer.Username != "" && tc.Meta.Username != viewer.Username {
		tc.Meta.Username = viewer.Username
		changed = true
	}
	if changed {
		if err := tc.UserLogin.Save(ctx); err != nil {
			zerolog.Ctx(ctx).Err(err).Msg("Failed to save updated profile")
		}
	}
}

// syncInbox queues a resync of the newest chats. Rooms are created for them
// and their history is backfilled when needed.
func (tc *ThreadsClient) syncInbox(ctx context.Context) {
	log := zerolog.Ctx(ctx)
	folders := []threadsmeow.Folder{threadsmeow.FolderInbox}
	if tc.Main.Config.SyncMessageRequests {
		folders = append(folders, threadsmeow.FolderPending)
	}
	pages := max(tc.Main.Config.InboxPages, 1)
	for _, folder := range folders {
		cli := tc.Client
		if cli == nil {
			return
		}
		mailbox, err := cli.GetThreadList(ctx, folder)
		if err != nil {
			log.Err(err).Str("folder", string(folder)).Msg("Failed to fetch thread list")
			continue
		}
		for page := 1; ; page++ {
			conn := mailbox.ThreadsByFolder
			if conn == nil {
				break
			}
			for _, edge := range conn.Edges {
				if edge != nil && edge.Node != nil {
					tc.queueThreadResync(edge.Node)
				}
			}
			if page >= pages || !conn.PageInfo.HasNextPage || conn.PageInfo.EndCursor == nil {
				break
			}
			next, err := cli.PaginateThreadList(ctx, mailbox.ID.String(), folder, *conn.PageInfo.EndCursor, inboxPageSize)
			if err != nil {
				log.Err(err).Str("folder", string(folder)).Int("page", page+1).Msg("Failed to fetch thread list page")
				break
			}
			mailbox = next
		}
	}
}

func (tc *ThreadsClient) queueThreadResync(thread *threadsmeow.Thread) {
	threadID := thread.ThreadFBID()
	if threadID == "" {
		return
	}
	tc.cacheThreadMembers(thread)
	var latest time.Time
	if thread.Info != nil {
		latest = thread.Info.TimestampMS.Time()
	}
	tc.UserLogin.QueueRemoteEvent(&simplevent.ChatResync{
		EventMeta: simplevent.EventMeta{
			Type: bridgev2.RemoteEventChatResync,
			LogContext: func(c zerolog.Context) zerolog.Context {
				return c.Str("thread_id", threadID)
			},
			PortalKey:    tc.makePortalKey(threadID),
			CreatePortal: true,
		},
		ChatInfo:            tc.wrapChatInfo(thread),
		LatestMessageTS:     latest,
		BundledBackfillData: thread,
	})
}

// saveSeqID stores the sync position, at most once per 30 seconds unless forced.
func (tc *ThreadsClient) saveSeqID(ctx context.Context, force bool) {
	cli := tc.Client
	if cli == nil {
		return
	}
	tc.seqSaveLock.Lock()
	defer tc.seqSaveLock.Unlock()
	seqID, ts := cli.GetSeqID()
	if seqID == tc.Meta.SeqID {
		return
	}
	tc.Meta.SeqID = seqID
	tc.Meta.SeqIDTS = jsontime.UM(ts)
	if !force && time.Since(tc.lastSeqSave) < 30*time.Second {
		return
	}
	tc.lastSeqSave = time.Now()
	if err := tc.UserLogin.Save(ctx); err != nil {
		zerolog.Ctx(ctx).Err(err).Msg("Failed to save sync position")
	}
}

func (tc *ThreadsClient) Disconnect() {
	if stop := tc.stopConnect.Swap(nil); stop != nil {
		(*stop)()
	}
	if cli := tc.Client; cli != nil {
		cli.Disconnect()
		tc.saveSeqID(context.Background(), true)
	}
}

func (tc *ThreadsClient) IsLoggedIn() bool {
	return tc.Meta.Cookies != nil && !tc.permanentErrored.Load()
}

func (tc *ThreadsClient) LogoutRemote(ctx context.Context) {
	tc.Disconnect()
	tc.Client = nil
	tc.Meta.Cookies = nil
}

func (tc *ThreadsClient) IsThisUser(ctx context.Context, userID networkid.UserID) bool {
	return networkid.UserLoginID(userID) == tc.UserLogin.ID
}

func (tc *ThreadsClient) handleEvent(ctx context.Context, evt threadsmeow.Event) error {
	switch e := evt.(type) {
	case *threadsmeow.Connected:
		tc.UserLogin.BridgeState.Send(status.BridgeState{StateEvent: status.StateConnected})
	case *threadsmeow.Disconnected:
		state := status.BridgeState{StateEvent: status.StateTransientDisconnect, Error: ThreadsDisconnected}
		if e.Error != nil {
			state.Info = map[string]any{"go_error": e.Error.Error()}
		}
		tc.UserLogin.BridgeState.Send(state)
	case *threadsmeow.ResnapshotRequired:
		tc.handleResnapshot(ctx)
	case *threadsmeow.SeqIDUpdate:
		tc.saveSeqID(ctx, false)
	case *threadsmeow.AuthError:
		state, _ := tc.errorToBridgeState(ctx, e.Error)
		tc.UserLogin.BridgeState.Send(state)
	case *threadsmeow.Delta:
		return tc.handleDelta(ctx, e)
	default:
		zerolog.Ctx(ctx).Debug().Type("event_type", evt).Msg("Unhandled threadsmeow event")
	}
	return nil
}

// handleResnapshot starts over from a fresh sync position after the server
// dropped the old one, resyncing the inbox to catch what was missed.
func (tc *ThreadsClient) handleResnapshot(ctx context.Context) {
	log := zerolog.Ctx(ctx)
	log.Warn().Msg("Threads asked for a resnapshot, refetching sync position")
	cli := tc.Client
	if cli == nil {
		return
	}
	cli.SetSeqID(0, time.Time{})
	tc.Meta.SeqID = 0
	tc.Meta.SeqIDTS = jsontime.UnixMilli{}
	go tc.Connect(tc.UserLogin.Log.WithContext(tc.Main.Bridge.BackgroundCtx))
}

func (tc *ThreadsClient) wrapError(ctx context.Context, err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, httpclient.ErrTokenInvalidated) ||
		errors.Is(err, httpclient.ErrChallengeRequired) ||
		errors.Is(err, httpclient.ErrCheckpointRequired) ||
		errors.Is(err, httpclient.ErrConsentRequired) ||
		errors.Is(err, httpclient.ErrAccountSuspended) {
		return fmt.Errorf("%w: %w", bridgev2.ErrNotLoggedIn, err)
	}
	return err
}

func (tc *ThreadsClient) getClient() (*threadsmeow.Client, error) {
	if cli := tc.Client; cli != nil {
		return cli, nil
	}
	return nil, bridgev2.ErrNotLoggedIn
}
