// SPDX-License-Identifier: AGPL-3.0-or-later

package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"time"

	"github.com/rs/zerolog"
	"go.mau.fi/util/exhttp"
	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/matrix/mxmain"
	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"
)

// What a network client can do beyond bridgev2: things people do in the
// network's own app that Matrix events don't carry. A client has a tool when
// it (or its adapter) implements the interface; the app asks which ones and
// hides the rest, so nothing looks done that the network never heard of.
//
// The interfaces use plain types only: the implementations live in patches to
// the upstream bridges (sidecars/patches/), which can't import this module.
type (
	messagePinner interface {
		PinMessage(ctx context.Context, portal *bridgev2.Portal, messageID networkid.MessageID, pinned bool) error
	}
	// pinLister reads the pinned messages off the network, newest first. A
	// pinner without it (WhatsApp) keeps the room's state up to date itself.
	pinLister interface {
		PinnedMessages(ctx context.Context, portal *bridgev2.Portal) ([]networkid.MessageID, error)
	}
	// presenceReader reports a person's state: online, away, offline, recently,
	// last_week, last_month, or "" when the network doesn't tell. lastSeen is
	// zero when unknown.
	presenceReader interface {
		UserPresence(ctx context.Context, userID networkid.UserID) (state string, lastSeen time.Time, err error)
	}
	// messageSearcher searches on the network's servers, in one chat or (with
	// a nil portal) all of them. Each result has portal_id, portal_receiver,
	// message_id, sender_id, sender_name, text and ts (ms).
	messageSearcher interface {
		SearchMessages(ctx context.Context, portal *bridgev2.Portal, query string, limit int) ([]map[string]any, error)
	}
	// emojiLister lists the custom emoji the account can react with in a chat
	// (id, name, pack), and turns ids into mxc:// URIs that reactions take.
	emojiLister interface {
		CustomEmojis(ctx context.Context, portal *bridgev2.Portal) ([]map[string]any, error)
		CustomEmojiURIs(ctx context.Context, ids []string) (map[string]string, error)
	}
)

type respChatTools struct {
	Pins         bool `json:"pins"`
	Presence     bool `json:"presence"`
	Search       bool `json:"search"`
	CustomEmojis bool `json:"custom_emojis"`
}

type respPins struct {
	EventIDs []id.EventID `json:"event_ids"`
	// Pinned messages that are not in the bridged history.
	Missing int `json:"missing"`
}

type reqPin struct {
	EventID id.EventID `json:"event_id"`
	Pinned  bool       `json:"pinned"`
}

type respPresence struct {
	State    string `json:"state"`
	LastSeen int64  `json:"last_seen,omitempty"`
}

type reqSearch struct {
	Query  string    `json:"query"`
	RoomID id.RoomID `json:"room_id,omitempty"`
	Limit  int       `json:"limit,omitempty"`
}

type searchResult struct {
	RoomID id.RoomID `json:"room_id,omitempty"`
	// Empty when the message is not in the bridged history.
	EventID    id.EventID `json:"event_id,omitempty"`
	Sender     id.UserID  `json:"sender,omitempty"`
	SenderName string     `json:"sender_name,omitempty"`
	Text       string     `json:"text"`
	TS         int64      `json:"ts"`
}

type chatTools struct {
	m *mxmain.BridgeMain
	// adapt returns what implements the tools for a client: the client itself,
	// or a wrapper when the upstream bridge needs no patch for them.
	adapt func(bridgev2.NetworkAPI) any
}

// registerChatTools adds the chat tools to the provisioning API, all under
// /_matrix/provision/v3:
//
//	GET  /chat_tools/{roomID}      which tools the chat's network has
//	GET  /pins/{roomID}            pinned messages, also written to the room's state
//	POST /pins/{roomID}            pin or unpin one on the network
//	GET  /presence/{roomID}        whether the other person of a DM is online
//	POST /search_messages          search on the network's servers
//	GET  /custom_emojis/{roomID}   custom emoji to react with
//	POST /custom_emojis/{roomID}   their images, by id
func registerChatTools(m *mxmain.BridgeMain, adapt func(bridgev2.NetworkAPI) any) {
	if m.Matrix == nil || m.Matrix.Provisioning == nil || m.Matrix.Provisioning.Router == nil {
		return
	}
	defer func() {
		// A newer bridge with its own route of that name: keep theirs.
		if err := recover(); err != nil && m.Log != nil {
			m.Log.Warn().Any("error", err).Msg("Not adding all chat tool endpoints")
		}
	}()
	t := &chatTools{m: m, adapt: adapt}
	router := m.Matrix.Provisioning.Router
	router.HandleFunc("GET /v3/chat_tools/{roomID}", t.getTools)
	router.HandleFunc("GET /v3/pins/{roomID}", t.getPins)
	router.HandleFunc("POST /v3/pins/{roomID}", t.setPin)
	router.HandleFunc("GET /v3/presence/{roomID}", t.getPresence)
	router.HandleFunc("POST /v3/search_messages", t.search)
	router.HandleFunc("GET /v3/custom_emojis/{roomID}", t.listEmojis)
	router.HandleFunc("POST /v3/custom_emojis/{roomID}", t.resolveEmojis)
}

// chat finds the portal of a room and the tools of the account in it. It
// answers the request itself (and returns nil) when there is none.
func (t *chatTools) chat(w http.ResponseWriter, r *http.Request, roomID id.RoomID) (*bridgev2.Portal, any) {
	ctx := r.Context()
	portal, err := t.m.Bridge.GetPortalByMXID(ctx, roomID)
	if err != nil {
		zerolog.Ctx(ctx).Err(err).Stringer("room_id", roomID).Msg("Failed to get portal")
		mautrix.MUnknown.WithMessage("Failed to get the chat").Write(w)
		return nil, nil
	} else if portal == nil {
		mautrix.MNotFound.WithMessage("This chat is not bridged").Write(w)
		return nil, nil
	}
	login, _, err := portal.FindPreferredLogin(ctx, t.m.Matrix.Provisioning.GetUser(r), false)
	if err != nil || login == nil || login.Client == nil {
		mautrix.MForbidden.WithMessage("No account of yours is in this chat").Write(w)
		return nil, nil
	}
	return portal, t.adapt(login.Client)
}

func unsupported(w http.ResponseWriter) {
	mautrix.MUnrecognized.WithMessage("This network can't do that").Write(w)
}

func (t *chatTools) fail(w http.ResponseWriter, r *http.Request, err error, what string) {
	zerolog.Ctx(r.Context()).Err(err).Msg(what)
	if errors.Is(err, bridgev2.ErrNotLoggedIn) {
		mautrix.MForbidden.WithMessage("The account is not connected").Write(w)
		return
	}
	mautrix.MUnknown.WithMessage(err.Error()).Write(w)
}

func (t *chatTools) getTools(w http.ResponseWriter, r *http.Request) {
	portal, tools := t.chat(w, r, id.RoomID(r.PathValue("roomID")))
	if portal == nil {
		return
	}
	_, pins := tools.(messagePinner)
	_, presence := tools.(presenceReader)
	_, search := tools.(messageSearcher)
	_, emojis := tools.(emojiLister)
	exhttp.WriteJSONResponse(w, http.StatusOK, &respChatTools{
		Pins:         pins,
		Presence:     presence && portal.OtherUserID != "",
		Search:       search,
		CustomEmojis: emojis,
	})
}

func (t *chatTools) pinnedState(ctx context.Context, roomID id.RoomID) ([]id.EventID, error) {
	var content event.PinnedEventsEventContent
	err := t.m.Matrix.Bot.StateEvent(ctx, roomID, event.StatePinnedEvents, "", &content)
	if errors.Is(err, mautrix.MNotFound) {
		return []id.EventID{}, nil
	} else if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(content.Pinned, func(e id.EventID) bool { return e == "" }), nil
}

func (t *chatTools) setPinnedState(ctx context.Context, roomID id.RoomID, pinned []id.EventID) error {
	_, err := t.m.Bridge.Bot.SendState(ctx, roomID, event.StatePinnedEvents, "", &event.Content{
		Parsed: &event.PinnedEventsEventContent{Pinned: pinned},
	}, time.Now())
	return err
}

func (t *chatTools) getPins(w http.ResponseWriter, r *http.Request) {
	portal, tools := t.chat(w, r, id.RoomID(r.PathValue("roomID")))
	if portal == nil {
		return
	}
	if _, ok := tools.(messagePinner); !ok {
		unsupported(w)
		return
	}
	ctx := r.Context()
	current, err := t.pinnedState(ctx, portal.MXID)
	if err != nil {
		t.fail(w, r, err, "Failed to get pinned events")
		return
	}
	lister, ok := tools.(pinLister)
	if !ok {
		exhttp.WriteJSONResponse(w, http.StatusOK, &respPins{EventIDs: current})
		return
	}
	remote, err := lister.PinnedMessages(ctx, portal)
	if err != nil {
		t.fail(w, r, err, "Failed to get pinned messages")
		return
	}
	resp := respPins{EventIDs: []id.EventID{}}
	for _, msgID := range remote {
		part, err := t.m.Bridge.DB.Message.GetFirstPartByID(ctx, portal.Receiver, msgID)
		if err != nil {
			t.fail(w, r, err, "Failed to get pinned message from database")
			return
		} else if part == nil || part.Room != portal.PortalKey || part.HasFakeMXID() {
			resp.Missing++
		} else {
			resp.EventIDs = append(resp.EventIDs, part.MXID)
		}
	}
	if !slices.Equal(current, resp.EventIDs) {
		if err = t.setPinnedState(ctx, portal.MXID, resp.EventIDs); err != nil {
			zerolog.Ctx(ctx).Err(err).Msg("Failed to save pinned messages in room")
		}
	}
	exhttp.WriteJSONResponse(w, http.StatusOK, &resp)
}

func (t *chatTools) setPin(w http.ResponseWriter, r *http.Request) {
	var req reqPin
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.EventID == "" {
		mautrix.MBadJSON.WithMessage("Invalid request body").Write(w)
		return
	}
	portal, tools := t.chat(w, r, id.RoomID(r.PathValue("roomID")))
	if portal == nil {
		return
	}
	pinner, ok := tools.(messagePinner)
	if !ok {
		unsupported(w)
		return
	}
	ctx := r.Context()
	part, err := t.m.Bridge.DB.Message.GetPartByMXID(ctx, req.EventID)
	if err != nil {
		t.fail(w, r, err, "Failed to get message to pin")
		return
	} else if part == nil || part.Room != portal.PortalKey {
		mautrix.MNotFound.WithMessage("The bridge does not know this message").Write(w)
		return
	}
	if err = pinner.PinMessage(ctx, portal, part.ID, req.Pinned); err != nil {
		t.fail(w, r, err, "Failed to pin message")
		return
	}
	pinned, err := t.pinnedState(ctx, portal.MXID)
	if err == nil {
		pinned = withPin(pinned, req.EventID, req.Pinned)
		err = t.setPinnedState(ctx, portal.MXID, pinned)
	}
	if err != nil {
		// The network has it; the next look at the pins catches up.
		zerolog.Ctx(ctx).Err(err).Msg("Failed to save pinned messages in room")
	}
	exhttp.WriteJSONResponse(w, http.StatusOK, &respPins{EventIDs: pinned})
}

// withPin adds a message to the front of the pinned ones, or takes it out.
func withPin(pinned []id.EventID, evt id.EventID, add bool) []id.EventID {
	out := make([]id.EventID, 0, len(pinned)+1)
	if add {
		out = append(out, evt)
	}
	for _, e := range pinned {
		if e != evt {
			out = append(out, e)
		}
	}
	return out
}

func (t *chatTools) getPresence(w http.ResponseWriter, r *http.Request) {
	portal, tools := t.chat(w, r, id.RoomID(r.PathValue("roomID")))
	if portal == nil {
		return
	}
	reader, ok := tools.(presenceReader)
	if !ok || portal.OtherUserID == "" {
		unsupported(w)
		return
	}
	state, lastSeen, err := reader.UserPresence(r.Context(), portal.OtherUserID)
	if err != nil {
		t.fail(w, r, err, "Failed to get presence")
		return
	}
	resp := respPresence{State: state}
	if !lastSeen.IsZero() {
		resp.LastSeen = lastSeen.UnixMilli()
	}
	exhttp.WriteJSONResponse(w, http.StatusOK, &resp)
}

func (t *chatTools) search(w http.ResponseWriter, r *http.Request) {
	var req reqSearch
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Query == "" {
		mautrix.MBadJSON.WithMessage("Invalid request body").Write(w)
		return
	}
	if req.Limit <= 0 || req.Limit > 100 {
		req.Limit = 50
	}
	ctx := r.Context()
	results := []searchResult{}
	if req.RoomID != "" {
		portal, tools := t.chat(w, r, req.RoomID)
		if portal == nil {
			return
		}
		searcher, ok := tools.(messageSearcher)
		if !ok {
			unsupported(w)
			return
		}
		found, err := searcher.SearchMessages(ctx, portal, req.Query, req.Limit)
		if err != nil {
			t.fail(w, r, err, "Failed to search messages")
			return
		}
		results = t.searchResults(ctx, portal, found)
	} else {
		able := false
		var firstErr error
		for _, login := range t.m.Matrix.Provisioning.GetUser(r).GetUserLogins() {
			if login.Client == nil || !login.Client.IsLoggedIn() {
				continue
			}
			searcher, ok := t.adapt(login.Client).(messageSearcher)
			if !ok {
				continue
			}
			able = true
			found, err := searcher.SearchMessages(ctx, nil, req.Query, req.Limit)
			if err != nil {
				zerolog.Ctx(ctx).Err(err).Str("login_id", string(login.ID)).Msg("Failed to search messages")
				firstErr = errors.Join(firstErr, err)
				continue
			}
			results = append(results, t.searchResults(ctx, nil, found)...)
		}
		if !able {
			unsupported(w)
			return
		} else if len(results) == 0 && firstErr != nil {
			t.fail(w, r, firstErr, "Failed to search messages")
			return
		}
	}
	exhttp.WriteJSONResponse(w, http.StatusOK, map[string]any{"results": results})
}

func (t *chatTools) searchResults(ctx context.Context, portal *bridgev2.Portal, found []map[string]any) []searchResult {
	out := make([]searchResult, 0, len(found))
	for _, f := range found {
		str := func(key string) string { s, _ := f[key].(string); return s }
		in := portal
		if in == nil {
			key := networkid.PortalKey{ID: networkid.PortalID(str("portal_id")), Receiver: networkid.UserLoginID(str("portal_receiver"))}
			in, _ = t.m.Bridge.GetExistingPortalByKey(ctx, key)
			if in == nil || in.MXID == "" {
				// A chat that is not in OnceMsg: nowhere to open it.
				continue
			}
		}
		ts, _ := f["ts"].(int64)
		res := searchResult{RoomID: in.MXID, SenderName: str("sender_name"), Text: str("text"), TS: ts}
		if sender := str("sender_id"); sender != "" {
			res.Sender = t.m.Matrix.FormatGhostMXID(networkid.UserID(sender))
		}
		part, err := t.m.Bridge.DB.Message.GetFirstPartByID(ctx, in.Receiver, networkid.MessageID(str("message_id")))
		if err == nil && part != nil && part.Room == in.PortalKey && !part.HasFakeMXID() {
			res.EventID = part.MXID
		}
		out = append(out, res)
	}
	return out
}

func (t *chatTools) listEmojis(w http.ResponseWriter, r *http.Request) {
	portal, tools := t.chat(w, r, id.RoomID(r.PathValue("roomID")))
	if portal == nil {
		return
	}
	lister, ok := tools.(emojiLister)
	if !ok {
		unsupported(w)
		return
	}
	emojis, err := lister.CustomEmojis(r.Context(), portal)
	if err != nil {
		t.fail(w, r, err, "Failed to list custom emoji")
		return
	}
	if emojis == nil {
		emojis = []map[string]any{}
	}
	exhttp.WriteJSONResponse(w, http.StatusOK, map[string]any{"emojis": emojis})
}

// maxEmojiURIs caps one request for emoji images: each may be a download.
const maxEmojiURIs = 60

func (t *chatTools) resolveEmojis(w http.ResponseWriter, r *http.Request) {
	var req struct {
		IDs []string `json:"ids"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || len(req.IDs) > maxEmojiURIs {
		mautrix.MBadJSON.WithMessage("Invalid request body").Write(w)
		return
	}
	portal, tools := t.chat(w, r, id.RoomID(r.PathValue("roomID")))
	if portal == nil {
		return
	}
	lister, ok := tools.(emojiLister)
	if !ok {
		unsupported(w)
		return
	}
	uris, err := lister.CustomEmojiURIs(r.Context(), req.IDs)
	if err != nil {
		t.fail(w, r, err, "Failed to get custom emoji images")
		return
	}
	exhttp.WriteJSONResponse(w, http.StatusOK, map[string]any{"uris": uris})
}
