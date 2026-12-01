// SPDX-License-Identifier: AGPL-3.0-or-later

//go:build signal

// Signal needs libsignal_ffi (Rust) at link time, so it is only compiled in
// with `-tags signal` (see scripts/build-bridges.sh).
package main

import (
	"fmt"

	"maunium.net/go/mautrix/bridgev2/matrix/mxmain"

	signalconnector "go.mau.fi/mautrix-signal/pkg/connector"
	"go.mau.fi/mautrix-signal/pkg/signalmeow/web"
)

func init() {
	register(&network{
		ID:          "signal",
		Name:        "mautrix-signal",
		Module:      "go.mau.fi/mautrix-signal",
		URL:         "https://github.com/mautrix/signal",
		Description: "A Matrix-Signal puppeting bridge.",
		New: func() *mxmain.BridgeMain {
			web.UserAgent = fmt.Sprintf("mautrix-signal/%s %s", depVersion("go.mau.fi/mautrix-signal"), web.BaseUserAgent)
			return &mxmain.BridgeMain{Connector: &signalconnector.SignalConnector{}}
		},
	})
}
