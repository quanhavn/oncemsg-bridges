// SPDX-License-Identifier: AGPL-3.0-or-later

package main

import (
	"context"

	"github.com/lib/pq"
	"maunium.net/go/mautrix/bridgev2/matrix/mxmain"
	"maunium.net/go/mautrix/event"

	gmconnector "go.mau.fi/mautrix-gmessages/pkg/connector"
	gvconnector "go.mau.fi/mautrix-gvoice/pkg/connector"
	liconnector "go.mau.fi/mautrix-linkedin/pkg/connector"
	metaconnector "go.mau.fi/mautrix-meta/pkg/connector"
	"go.mau.fi/mautrix-meta/pkg/igconnector"
	slackconnector "go.mau.fi/mautrix-slack/pkg/connector"
	"go.mau.fi/mautrix-slack/pkg/connector/slackdb"
	teamsconnector "go.mau.fi/mautrix-teams/pkg/connector"
	tgconnector "go.mau.fi/mautrix-telegram/pkg/connector"
	twconnector "go.mau.fi/mautrix-twitter/pkg/connector"
	waconnector "go.mau.fi/mautrix-whatsapp/pkg/connector"

	"oncemsg/bridges/chatworkconnector"
	"oncemsg/bridges/threadsconnector"
)

// network describes one bridge that can be hosted. The fields mirror the
// upstream cmd/mautrix-<network>/main.go of each bridge.
type network struct {
	ID          string
	Name        string
	Module      string
	URL         string
	Description string
	DBOwner     string
	// New returns a fresh BridgeMain with a fresh connector; connectors hold
	// state, so every (re)start needs a new one.
	New func() *mxmain.BridgeMain
}

var networks = map[string]*network{}

func register(n *network) { networks[n.ID] = n }

// build creates the BridgeMain and stamps it with the module's version.
func (n *network) build() *mxmain.BridgeMain {
	m := n.New()
	m.Name = n.Name
	m.URL = n.URL
	m.Description = n.Description
	m.DBOwner = n.DBOwner
	v := depVersion(n.Module)
	// Use the module tag as both base version and tag so it reads as a release.
	m.Version = v
	m.SemCalVer = false
	m.InitVersion(v, Commit, BuildTime)
	prevPostInit := m.PostInit
	m.PostInit = func() {
		if prevPostInit != nil {
			prevPostInit()
		}
		registerAccountDataSync(m)
	}
	// The provisioning API exists once the bridge has started.
	prevPostStart := m.PostStart
	m.PostStart = func() {
		if prevPostStart != nil {
			prevPostStart()
		}
		registerDeletePortals(m)
		registerBotButtons(m)
		registerChatTools(m, adaptTools)
	}
	return m
}

// registerAccountDataSync forwards room account data pushed by our patched
// Continuwuity homeserver over MSC2409 ephemeral transactions (m.tag,
// m.marked_unread, com.beeper.mute) into bridgev2's portal queue so Matrix-side
// pin/mute/unread changes propagate to remote networks.
func registerAccountDataSync(m *mxmain.BridgeMain) {
	if m.Matrix == nil || m.Matrix.EventProcessor == nil || m.Bridge == nil {
		return
	}
	for _, name := range []string{
		event.AccountDataRoomTags.Type,
		event.AccountDataMarkedUnread.Type,
		event.AccountDataBeeperMute.Type,
	} {
		ephemType := event.Type{Type: name, Class: event.EphemeralEventType}
		m.Matrix.EventProcessor.On(ephemType, func(ctx context.Context, evt *event.Event) {
			if evt.RoomID == "" || evt.Sender == "" {
				return
			}
			if m.Matrix.Bot != nil && evt.Sender == m.Matrix.Bot.UserID {
				return
			}
			if _, isGhost := m.Matrix.ParseGhostMXID(evt.Sender); isGhost {
				return
			}
			evt.Type.Class = event.AccountDataEventType
			if err := evt.Content.ParseRaw(evt.Type); err != nil {
				if m.Log != nil {
					m.Log.Warn().Err(err).Str("event_type", evt.Type.Type).Msg("Failed to parse forwarded room account data")
				}
				return
			}
			m.Bridge.QueueMatrixEvent(ctx, evt)
		})
	}
}

func init() {
	register(&network{
		ID:          "whatsapp",
		Name:        "mautrix-whatsapp",
		Module:      "go.mau.fi/mautrix-whatsapp",
		URL:         "https://github.com/mautrix/whatsapp",
		Description: "A Matrix-WhatsApp puppeting bridge.",
		New: func() *mxmain.BridgeMain {
			return &mxmain.BridgeMain{Connector: &waconnector.WhatsAppConnector{}}
		},
	})
	register(&network{
		ID:          "facebook",
		Name:        "mautrix-facebook",
		Module:      "go.mau.fi/mautrix-meta",
		URL:         "https://github.com/mautrix/meta",
		Description: "A Matrix-Facebook Messenger puppeting bridge.",
		DBOwner:     "megabridge/mautrix-meta",
		New: func() *mxmain.BridgeMain {
			return &mxmain.BridgeMain{Connector: &metaconnector.MetaConnector{}}
		},
	})
	register(&network{
		ID:          "instagram",
		Name:        "mautrix-instagram",
		Module:      "go.mau.fi/mautrix-meta",
		URL:         "https://github.com/mautrix/meta",
		Description: "A Matrix-Instagram DM puppeting bridge.",
		DBOwner:     "megabridge/mautrix-meta",
		New: func() *mxmain.BridgeMain {
			return &mxmain.BridgeMain{Connector: &igconnector.IGConnector{}}
		},
	})
	// Threads DMs run on Instagram's messaging stack; the connector lives in
	// this module and reuses mautrix-meta's HTTP and socket code.
	register(&network{
		ID:          "threads",
		Name:        "mautrix-threads",
		Module:      "go.mau.fi/mautrix-meta",
		URL:         "https://github.com/mautrix/meta",
		Description: "A Matrix-Threads DM puppeting bridge.",
		DBOwner:     "oncemsg/mautrix-threads",
		New: func() *mxmain.BridgeMain {
			return &mxmain.BridgeMain{Connector: &threadsconnector.ThreadsConnector{}}
		},
	})
	// Chatwork has no upstream bridge either; chatworkconnector speaks the web
	// client's protocol, or the REST API with a token. The version shown is
	// mautrix-go's.
	register(&network{
		ID:          "chatwork",
		Name:        "mautrix-chatwork",
		Module:      "maunium.net/go/mautrix",
		URL:         "https://developer.chatwork.com",
		Description: "A Matrix-Chatwork puppeting bridge.",
		DBOwner:     "oncemsg/mautrix-chatwork",
		New: func() *mxmain.BridgeMain {
			return &mxmain.BridgeMain{Connector: &chatworkconnector.ChatworkConnector{}}
		},
	})
	slackdb.PostgresArrayWrapper = pq.Array
	register(&network{
		ID:          "slack",
		Name:        "mautrix-slack",
		Module:      "go.mau.fi/mautrix-slack",
		URL:         "https://github.com/mautrix/slack",
		Description: "A Matrix-Slack puppeting bridge",
		New: func() *mxmain.BridgeMain {
			return &mxmain.BridgeMain{Connector: &slackconnector.SlackConnector{}}
		},
	})
	// Microsoft Teams: the community bridge github.com/YourSandwich/mautrix-teams.
	// Its module path doesn't resolve through go.mau.fi, so go.mod replaces it
	// with the GitHub repository (go.mod says which commit).
	register(&network{
		ID:          "teams",
		Name:        "mautrix-teams",
		Module:      "go.mau.fi/mautrix-teams",
		URL:         "https://github.com/YourSandwich/mautrix-teams",
		Description: "A Matrix-Microsoft Teams puppeting bridge",
		New: func() *mxmain.BridgeMain {
			return &mxmain.BridgeMain{Connector: &teamsconnector.TeamsConnector{}}
		},
	})
	register(&network{
		ID:          "gmessages",
		Name:        "mautrix-gmessages",
		Module:      "go.mau.fi/mautrix-gmessages",
		URL:         "https://github.com/mautrix/gmessages",
		Description: "A Matrix-Google Messages puppeting bridge",
		New: func() *mxmain.BridgeMain {
			return &mxmain.BridgeMain{Connector: &gmconnector.GMConnector{}}
		},
	})
	register(&network{
		ID:          "gvoice",
		Name:        "mautrix-gvoice",
		Module:      "go.mau.fi/mautrix-gvoice",
		URL:         "https://github.com/mautrix/gvoice",
		Description: "A Matrix-Google Voice puppeting bridge",
		New: func() *mxmain.BridgeMain {
			return &mxmain.BridgeMain{Connector: &gvconnector.GVConnector{}}
		},
	})
	register(&network{
		ID:          "linkedin",
		Name:        "mautrix-linkedin",
		Module:      "go.mau.fi/mautrix-linkedin",
		URL:         "https://github.com/mautrix/linkedin",
		Description: "A Matrix-LinkedIn puppeting bridge.",
		New: func() *mxmain.BridgeMain {
			return &mxmain.BridgeMain{Connector: &liconnector.LinkedInConnector{}}
		},
	})
	register(&network{
		ID:          "twitter",
		Name:        "mautrix-twitter",
		Module:      "go.mau.fi/mautrix-twitter",
		URL:         "https://github.com/mautrix/twitter",
		Description: "A Matrix-Twitter puppeting bridge.",
		New: func() *mxmain.BridgeMain {
			return &mxmain.BridgeMain{Connector: &twconnector.TwitterConnector{}}
		},
	})
	register(&network{
		ID:          "telegram",
		Name:        "mautrix-telegram",
		Module:      "go.mau.fi/mautrix-telegram",
		URL:         "https://github.com/mautrix/telegram",
		Description: "A Matrix-Telegram puppeting bridge.",
		New: func() *mxmain.BridgeMain {
			c := &tgconnector.TelegramConnector{}
			m := &mxmain.BridgeMain{Connector: c}
			version := depVersion("go.mau.fi/mautrix-telegram")
			m.PostInit = func() {
				if c.Config.DeviceInfo.AppVersion == "auto" {
					c.Config.DeviceInfo.AppVersion = version
				}
				if c.Config.DeviceInfo.SystemVersion == "auto" {
					c.Config.DeviceInfo.SystemVersion = ""
				}
				if c.Config.DeviceInfo.DeviceModel == "auto" || c.Config.DeviceInfo.DeviceModel == "" {
					c.Config.DeviceInfo.DeviceModel = "mautrix-telegram"
				}
			}
			return m
		},
	})
}
