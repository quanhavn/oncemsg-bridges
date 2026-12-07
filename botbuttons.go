// SPDX-License-Identifier: AGPL-3.0-or-later

package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"

	"github.com/rs/zerolog"
	"go.mau.fi/util/exhttp"
	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/matrix/mxmain"
	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/id"
)

// botButtonPresser is a network client that can press a bot's button on a
// message: the Telegram connector with sidecars/patches/telegram (its
// PressBotButton). Without the patch nothing has it, and the endpoint says so.
type botButtonPresser interface {
	PressBotButton(ctx context.Context, portal *bridgev2.Portal, messageID networkid.MessageID, data []byte, game bool) (message string, alert bool, url string, err error)
}

type reqBotButton struct {
	RoomID  id.RoomID  `json:"room_id"`
	EventID id.EventID `json:"event_id"`
	// The button's callback data, base64 (as the event carries it).
	Data string `json:"data"`
	Game bool   `json:"game,omitempty"`
}

type respBotButton struct {
	Message string `json:"message,omitempty"`
	Alert   bool   `json:"alert,omitempty"`
	URL     string `json:"url,omitempty"`
}

// registerBotButtons adds POST /_matrix/provision/v3/bot_button: press a
// callback button of a bot's message (the buttons come in the event's
// `vn.oncemsg.buttons`), as tapping it in the network's app does. The bot
// answers with an optional text and link; anything else it does (edit the
// message, send another) arrives as usual.
func registerBotButtons(m *mxmain.BridgeMain) {
	if m.Matrix == nil || m.Matrix.Provisioning == nil || m.Matrix.Provisioning.Router == nil {
		return
	}
	prov := m.Matrix.Provisioning
	defer func() {
		// A newer bridge with its own route of that name: keep theirs.
		if err := recover(); err != nil && m.Log != nil {
			m.Log.Warn().Any("error", err).Msg("Not adding the bot_button endpoint")
		}
	}()
	prov.Router.HandleFunc("POST /v3/bot_button", func(w http.ResponseWriter, r *http.Request) {
		var req reqBotButton
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.RoomID == "" || req.EventID == "" {
			mautrix.MBadJSON.WithMessage("Invalid request body").Write(w)
			return
		}
		data, err := base64.StdEncoding.DecodeString(req.Data)
		if err != nil {
			mautrix.MBadJSON.WithMessage("Button data is not base64").Write(w)
			return
		}
		ctx := r.Context()
		log := zerolog.Ctx(ctx).With().Stringer("room_id", req.RoomID).Stringer("event_id", req.EventID).Logger()
		portal, err := m.Bridge.GetPortalByMXID(ctx, req.RoomID)
		if err != nil {
			log.Err(err).Msg("Failed to get portal for bot button")
			mautrix.MUnknown.WithMessage("Failed to get the chat").Write(w)
			return
		} else if portal == nil {
			mautrix.MNotFound.WithMessage("This chat is not bridged").Write(w)
			return
		}
		part, err := m.Bridge.DB.Message.GetPartByMXID(ctx, req.EventID)
		if err != nil {
			log.Err(err).Msg("Failed to get message for bot button")
			mautrix.MUnknown.WithMessage("Failed to get the message").Write(w)
			return
		} else if part == nil || part.Room != portal.PortalKey {
			mautrix.MNotFound.WithMessage("The bridge does not know this message").Write(w)
			return
		}
		login, _, err := portal.FindPreferredLogin(ctx, prov.GetUser(r), false)
		if err != nil || login == nil {
			mautrix.MForbidden.WithMessage("No account of yours is in this chat").Write(w)
			return
		}
		presser, ok := login.Client.(botButtonPresser)
		if !ok {
			mautrix.MUnrecognized.WithMessage("This network has no bot buttons").Write(w)
			return
		}
		message, alert, url, err := presser.PressBotButton(ctx, portal, part.ID, data, req.Game)
		if err != nil {
			log.Err(err).Msg("Failed to press bot button")
			mautrix.MUnknown.WithMessage(err.Error()).Write(w)
			return
		}
		exhttp.WriteJSONResponse(w, http.StatusOK, &respBotButton{Message: message, Alert: alert, URL: url})
	})
}
