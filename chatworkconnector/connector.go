// SPDX-License-Identifier: AGPL-3.0-or-later

// Package chatworkconnector is a bridgev2 network connector for Chatwork
// (chatwork.com), built on the chatworkapi REST client. Chatwork's API has
// no push channel for personal accounts, so the connector polls the room
// list and fetches messages of rooms that changed.
package chatworkconnector

import (
	"context"
	"net/http"

	"maunium.net/go/mautrix/bridgev2"
)

type ChatworkConnector struct {
	Bridge      *bridgev2.Bridge
	Config      Config
	MaxFileSize int64

	httpClient *http.Client
}

var (
	_ bridgev2.NetworkConnector      = (*ChatworkConnector)(nil)
	_ bridgev2.MaxFileSizeingNetwork = (*ChatworkConnector)(nil)
)

func (cc *ChatworkConnector) Init(bridge *bridgev2.Bridge) {
	cc.Bridge = bridge
}

func (cc *ChatworkConnector) Start(ctx context.Context) error {
	cc.httpClient = cc.Bridge.GetHTTPClientSettings().Compile()
	return nil
}

func (cc *ChatworkConnector) SetMaxFileSize(maxSize int64) {
	cc.MaxFileSize = maxSize
}

func (cc *ChatworkConnector) GetName() bridgev2.BridgeName {
	return bridgev2.BridgeName{
		DisplayName:          "Chatwork",
		NetworkURL:           "https://www.chatwork.com",
		NetworkID:            "chatwork",
		BeeperBridgeType:     "chatwork",
		DefaultPort:          29345,
		DefaultCommandPrefix: "!chatwork",
	}
}

func (cc *ChatworkConnector) GetBridgeInfoVersion() (info, caps int) {
	return 1, 1
}

func (cc *ChatworkConnector) getHTTPClient() *http.Client {
	if cc.httpClient != nil {
		return cc.httpClient
	}
	return http.DefaultClient
}
