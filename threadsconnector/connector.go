// SPDX-License-Identifier: AGPL-3.0-or-later

// Package threadsconnector is a bridgev2 network connector for Threads
// (threads.com) direct messages, built on the threadsmeow client.
package threadsconnector

import (
	"context"

	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/status"

	"go.mau.fi/mautrix-meta/pkg/msgconv/mediadl"
)

type ThreadsConnector struct {
	Bridge      *bridgev2.Bridge
	Config      Config
	MaxFileSize int64
}

var (
	_ bridgev2.NetworkConnector        = (*ThreadsConnector)(nil)
	_ bridgev2.MaxFileSizeingNetwork   = (*ThreadsConnector)(nil)
	_ bridgev2.NetworkResettingNetwork = (*ThreadsConnector)(nil)
)

func (tc *ThreadsConnector) Init(bridge *bridgev2.Bridge) {
	tc.Bridge = bridge
}

func (tc *ThreadsConnector) Start(ctx context.Context) error {
	tc.ResetHTTPTransport()
	return nil
}

func (tc *ThreadsConnector) SetMaxFileSize(maxSize int64) {
	tc.MaxFileSize = maxSize
}

func (tc *ThreadsConnector) GetName() bridgev2.BridgeName {
	return bridgev2.BridgeName{
		DisplayName:          "Threads",
		NetworkURL:           "https://www.threads.com",
		NetworkID:            "threads",
		BeeperBridgeType:     "threads",
		DefaultPort:          29344,
		DefaultCommandPrefix: "!threads",
	}
}

func (tc *ThreadsConnector) GetBridgeInfoVersion() (info, caps int) {
	return 1, 1
}

// ResetHTTPTransport applies the bridge's HTTP settings. The media
// downloader is a package global shared with the Instagram and Messenger
// bridges in this process, which set it from the same settings; it's not
// proxied here, so a Threads proxy can't leak into their media downloads.
func (tc *ThreadsConnector) ResetHTTPTransport() {
	cfg := tc.Bridge.GetHTTPClientSettings()
	mediadl.SetHTTP(cfg)
	for _, login := range tc.Bridge.GetAllCachedUserLogins() {
		if client, ok := login.Client.(*ThreadsClient); ok && client.Client != nil {
			client.Client.GetHTTP().SetConfig(cfg)
		}
	}
}

func (tc *ThreadsConnector) ResetNetworkConnections() {
	for _, login := range tc.Bridge.GetAllCachedUserLogins() {
		client, ok := login.Client.(*ThreadsClient)
		if !ok || client.Client == nil {
			continue
		}
		if login.BridgeState.GetPrev().StateEvent == status.StateUnknownError {
			go client.Connect(login.Log.WithContext(tc.Bridge.BackgroundCtx))
		} else {
			client.Client.ForceReconnect()
		}
	}
}
