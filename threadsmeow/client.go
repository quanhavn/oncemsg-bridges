// SPDX-License-Identifier: AGPL-3.0-or-later

// Package threadsmeow is a client for Threads (threads.com) direct messages.
//
// Threads DMs run on the same "Slide" messaging stack as Instagram's web DMs:
// a DGW websocket for real-time deltas and Relay GraphQL for everything else.
// The transport pieces of mautrix-meta's messagix are reused as is; only the
// host, app ID, GraphQL operations and payload shapes are Threads-specific.
package threadsmeow

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/rs/zerolog"
	"go.mau.fi/util/exhttp"
	"go.mau.fi/util/exsync"

	"go.mau.fi/mautrix-meta/pkg/messagix/cookies"
	"go.mau.fi/mautrix-meta/pkg/messagix/dgw"
	"go.mau.fi/mautrix-meta/pkg/messagix/httpclient"
	"go.mau.fi/mautrix-meta/pkg/messagix/types"
)

const (
	BaseURL = "https://www.threads.com"
	// WebAppID is the threads.com web app ID; the page's DGWWebConfig wins when present.
	WebAppID = "238260118697367"
	// cometReq is the __comet_req value threads.com sends with GraphQL calls.
	cometReq = "29"
	// routeName is the __crn value of the messages column.
	routeName = "comet.threads.BarcelonaMessagesColumnRoute"
)

// Endpoints are the URLs the client and the shared messagix code read through
// GetEndpoint. It's a separate map so the Instagram bridge in the same
// process is unaffected.
var Endpoints = map[string]string{
	"base_url":       BaseURL,
	"messages":       BaseURL + "/messages/",
	"thread":         BaseURL + "/messages/t/",
	"graphql":        BaseURL + "/api/graphql",
	"media_upload":   BaseURL + "/ajax/mercury/upload.php?",
	"dgw_lightspeed": "wss://gateway.threads.com/ws/lightspeed",
	"login":          BaseURL + "/login",
}

var (
	ErrClientIsNil      = errors.New("client is nil")
	ErrNotLoggedIn      = errors.New("threads page didn't include the signed-in account")
	ErrMailboxMissing   = errors.New("mailbox missing from response")
	ErrMainStreamClosed = errors.New("main stream closed")
)

type EventHandler func(context.Context, Event) error

type Client struct {
	http    *httpclient.HTTPClient
	configs *httpclient.Configs
	cookies *cookies.Cookies
	log     *zerolog.Logger

	viewer   atomic.Pointer[Viewer]
	deviceID string

	socket        atomic.Pointer[dgw.Socket]
	cancelSocket  atomic.Pointer[context.CancelFunc]
	socketStopped *exsync.Event
	connected     *exsync.Event
	socketRetries int

	loadIndexLock sync.Mutex
	lastReload    time.Time

	eventHandler EventHandler

	seqID   int64
	seqIDTS time.Time

	failedDeltaSeqID int64
	failedDeltaCount int
}

var _ httpclient.Client = (*Client)(nil)

type ClientParams struct {
	Cookies      *cookies.Cookies
	Log          zerolog.Logger
	Settings     exhttp.ClientSettings
	SeqID        int64
	SeqIDTS      time.Time
	EventHandler EventHandler
}

func NewClient(params ClientParams) *Client {
	c := &Client{
		cookies:       params.Cookies,
		log:           &params.Log,
		seqID:         params.SeqID,
		seqIDTS:       params.SeqIDTS,
		socketStopped: exsync.NewEvent(),
		connected:     exsync.NewEvent(),
	}
	c.SetEventHandler(params.EventHandler)
	c.configs = httpclient.NewConfigs(c)
	c.http = httpclient.NewHTTPClient(c, c.configs, params.Settings)
	c.socketStopped.Set()
	return c
}

func (c *Client) SetEventHandler(handler EventHandler) {
	if handler == nil {
		handler = func(context.Context, Event) error {
			return fmt.Errorf("event handler disabled")
		}
	}
	c.eventHandler = handler
}

func (c *Client) SetLogger(logger zerolog.Logger) {
	c.log = &logger
}

func (c *Client) GetHTTP() *httpclient.HTTPClient {
	if c == nil {
		return nil
	}
	return c.http
}

func (c *Client) GetCookies() *cookies.Cookies {
	if c == nil {
		return nil
	}
	return c.cookies
}

func (c *Client) GetEndpoint(name string) string {
	return Endpoints[name]
}

// GetPlatform reports Instagram: Threads uses Instagram's cookies and request
// headers, which messagix switches on the platform.
func (c *Client) GetPlatform() types.Platform {
	return types.Instagram
}

func (c *Client) GetLogger() *zerolog.Logger {
	return c.log
}

func (c *Client) IsAuthenticated() bool {
	return c != nil && c.cookies.IsLoggedIn() && c.viewer.Load().MessagingID() != ""
}

// Viewer returns the signed-in account, or nil before the page is loaded.
func (c *Client) Viewer() *Viewer {
	if c == nil {
		return nil
	}
	return c.viewer.Load()
}

func (c *Client) appID() string {
	if c.configs != nil && c.configs.BrowserConfigTable != nil {
		if id := c.configs.BrowserConfigTable.DGWWebConfig.AppID; id != "" {
			return id
		}
		if id := c.configs.BrowserConfigTable.CurrentUserInitialData.AppID; id != "" {
			return id
		}
	}
	return WebAppID
}

func (c *Client) getDeviceID() string {
	if c.configs != nil && c.configs.BrowserConfigTable != nil {
		if id := c.configs.BrowserConfigTable.MqttWebDeviceID.ClientID; id != "" {
			return id
		}
	}
	return c.deviceID
}

func (c *Client) loadIndex(ctx context.Context) error {
	prevConfigs := c.configs
	prevViewer := c.viewer.Load()
	c.configs = httpclient.NewConfigs(c)
	c.http.SetConfigs(c.configs)
	parser := httpclient.NewModuleParser(c, c.http, c.configs)
	parser.LS = nil
	parser.InspectPage = func(html []byte) error {
		shared, err := ParseBarcelonaSharedData(html)
		if err != nil {
			zerolog.Ctx(ctx).Debug().Err(err).Msg("No BarcelonaSharedData in messages page")
			c.viewer.Store(nil)
			return nil
		}
		c.viewer.Store(shared.Viewer)
		if shared.DeviceID != "" {
			c.deviceID = shared.DeviceID
		}
		return nil
	}
	err := parser.Load(ctx, c.GetEndpoint("messages"))
	if err != nil {
		if prevConfigs != nil {
			c.configs = prevConfigs
			c.http.SetConfigs(prevConfigs)
			c.viewer.Store(prevViewer)
		}
		return fmt.Errorf("failed to load messages page: %w", err)
	}
	authenticated := c.IsAuthenticated()
	c.configs.Setup(authenticated)
	if c.configs.CometReq == "" {
		c.configs.CometReq = cometReq
	}
	c.lastReload = time.Now()
	if !authenticated {
		return httpclient.ErrTokenInvalidated
	}
	return nil
}

// ReloadIndex reloads the messages page unless that happened in the last 15 minutes.
func (c *Client) ReloadIndex(ctx context.Context) (bool, error) {
	if c == nil {
		return false, ErrClientIsNil
	}
	c.loadIndexLock.Lock()
	defer c.loadIndexLock.Unlock()
	if time.Since(c.lastReload) < 15*time.Minute {
		zerolog.Ctx(ctx).Debug().Time("last_reload", c.lastReload).
			Msg("Not reloading again as last reload was recent")
		return false, nil
	}
	if err := c.loadIndex(ctx); err != nil {
		return false, err
	}
	c.makeNewSocket()
	return true, nil
}

// LoadIndex loads the messages page and returns the signed-in account.
func (c *Client) LoadIndex(ctx context.Context) (*Viewer, error) {
	if c == nil {
		return nil, ErrClientIsNil
	}
	c.loadIndexLock.Lock()
	defer c.loadIndexLock.Unlock()
	if !c.cookies.IsLoggedIn() {
		return nil, httpclient.ErrTokenInvalidated
	}
	if time.Since(c.lastReload) > 5*time.Minute || c.viewer.Load() == nil {
		if err := c.loadIndex(ctx); err != nil {
			return nil, err
		}
	}
	c.makeNewSocket()
	return c.viewer.Load(), nil
}

// FetchSeqID asks for a fresh sync position. The thread list should be
// fetched after this, so nothing between the two is missed.
func (c *Client) FetchSeqID(ctx context.Context) error {
	resp, err := c.GetSeqIDMailbox(ctx)
	if err != nil {
		return err
	}
	if resp == nil || resp.Mailbox == nil {
		return ErrMailboxMissing
	}
	c.seqID = int64(resp.Mailbox.IrisSeqID)
	c.seqIDTS = time.Now()
	return nil
}

func (c *Client) SetSeqID(seqID int64, ts time.Time) {
	if c != nil {
		c.seqID = seqID
		c.seqIDTS = ts
	}
}

func (c *Client) HasSeqID() bool {
	return c != nil && c.seqID != 0
}

func (c *Client) GetSeqID() (int64, time.Time) {
	return c.seqID, c.seqIDTS
}

func (c *Client) checkResponseError(err error) {
	if errors.Is(err, httpclient.ErrChallengeRequired) ||
		errors.Is(err, httpclient.ErrCheckpointRequired) ||
		errors.Is(err, httpclient.ErrAccountSuspended) ||
		errors.Is(err, httpclient.ErrConsentRequired) ||
		errors.Is(err, httpclient.ErrTokenInvalidated) {
		_ = c.eventHandler(context.TODO(), &AuthError{Error: err})
	}
}

var sharedDataPrefix = []byte(`["BarcelonaSharedData",[],`)

// ParseBarcelonaSharedData finds the BarcelonaSharedData define in a page.
func ParseBarcelonaSharedData(html []byte) (*barcelonaSharedData, error) {
	idx := bytes.Index(html, sharedDataPrefix)
	if idx < 0 {
		return nil, errors.New("BarcelonaSharedData not found")
	}
	dec := json.NewDecoder(bytes.NewReader(html[idx+len(sharedDataPrefix):]))
	var data barcelonaSharedData
	if err := dec.Decode(&data); err != nil {
		return nil, fmt.Errorf("failed to parse BarcelonaSharedData: %w", err)
	}
	if data.Viewer == nil {
		return &data, errors.New("BarcelonaSharedData has no viewer")
	}
	return &data, nil
}
