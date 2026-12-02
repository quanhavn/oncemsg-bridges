// SPDX-License-Identifier: AGPL-3.0-or-later

package main

import (
	"encoding/json"
	"net/http"

	"github.com/rs/zerolog"
	"go.mau.fi/util/exhttp"
	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/bridgev2/matrix/mxmain"
	"maunium.net/go/mautrix/id"
)

type reqDeletePortals struct {
	RoomIDs []id.RoomID `json:"room_ids"`
}

type respDeletePortals struct {
	// Rooms the bridge no longer knows, including ones it never bridged.
	Deleted []id.RoomID `json:"deleted"`
	Failed  []id.RoomID `json:"failed"`
}

// registerDeletePortals adds POST /_matrix/provision/v3/delete_portals: forget
// many chats at once, like the delete-portal command but without cleaning up
// their Matrix rooms (the ghosts leaving one by one). OnceMsg purges those
// rooms itself, so for a logout with a few hundred chats this takes well
// under a second instead of minutes. Connecting the account again bridges
// the chats into new rooms. Admins only, as the command.
func registerDeletePortals(m *mxmain.BridgeMain) {
	if m.Matrix == nil || m.Matrix.Provisioning == nil || m.Matrix.Provisioning.Router == nil {
		return
	}
	prov := m.Matrix.Provisioning
	defer func() {
		// A newer bridge with its own route of that name: keep theirs.
		if err := recover(); err != nil && m.Log != nil {
			m.Log.Warn().Any("error", err).Msg("Not adding the delete_portals endpoint")
		}
	}()
	prov.Router.HandleFunc("POST /v3/delete_portals", func(w http.ResponseWriter, r *http.Request) {
		user := prov.GetUser(r)
		if !user.Permissions.Admin {
			mautrix.MForbidden.WithMessage("Only bridge admins can delete portals").Write(w)
			return
		}
		var req reqDeletePortals
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			mautrix.MBadJSON.WithMessage("Invalid request body").Write(w)
			return
		}
		ctx := r.Context()
		log := zerolog.Ctx(ctx)
		resp := respDeletePortals{Deleted: []id.RoomID{}, Failed: []id.RoomID{}}
		for _, roomID := range req.RoomIDs {
			portal, err := m.Bridge.GetPortalByMXID(ctx, roomID)
			if err != nil {
				log.Err(err).Stringer("room_id", roomID).Msg("Failed to get portal to delete")
				resp.Failed = append(resp.Failed, roomID)
				continue
			} else if portal != nil {
				if err = portal.Delete(ctx); err != nil {
					log.Err(err).Stringer("room_id", roomID).Msg("Failed to delete portal")
					resp.Failed = append(resp.Failed, roomID)
					continue
				}
			}
			if m.Matrix.Bot != nil && m.Matrix.Bot.StateStore != nil {
				_ = m.Matrix.Bot.StateStore.ClearCachedMembers(ctx, roomID)
			}
			resp.Deleted = append(resp.Deleted, roomID)
		}
		log.Info().Int("deleted", len(resp.Deleted)).Int("failed", len(resp.Failed)).Msg("Deleted portals")
		exhttp.WriteJSONResponse(w, http.StatusOK, &resp)
	})
}
