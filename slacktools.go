// SPDX-License-Identifier: AGPL-3.0-or-later

package main

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/rs/zerolog"
	"github.com/slack-go/slack"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/networkid"

	slackconnector "go.mau.fi/mautrix-slack/pkg/connector"
	"go.mau.fi/mautrix-slack/pkg/slackid"
)

// adaptTools gives a network client its chat tools. Slack's upstream client
// exposes all they need; the other networks' are in sidecars/patches/.
func adaptTools(client bridgev2.NetworkAPI) any {
	if s, ok := client.(*slackconnector.SlackClient); ok {
		return &slackTools{s}
	}
	return client
}

type slackTools struct {
	s *slackconnector.SlackClient
}

func (t *slackTools) api() (*slack.Client, error) {
	if t.s.Client == nil {
		return nil, bridgev2.ErrNotLoggedIn
	}
	return t.s.Client, nil
}

func (t *slackTools) PinMessage(ctx context.Context, _ *bridgev2.Portal, messageID networkid.MessageID, pinned bool) error {
	api, err := t.api()
	if err != nil {
		return err
	}
	_, channelID, ts, ok := slackid.ParseMessageID(messageID)
	if !ok {
		return errors.New("invalid message ID")
	}
	item := slack.NewRefToMessage(channelID, ts)
	if pinned {
		err = api.AddPinContext(ctx, channelID, item)
	} else {
		err = api.RemovePinContext(ctx, channelID, item)
	}
	// Someone else did it already: that is what was asked for.
	if err != nil && (err.Error() == "already_pinned" || err.Error() == "no_pin") {
		return nil
	}
	return err
}

func (t *slackTools) PinnedMessages(ctx context.Context, portal *bridgev2.Portal) ([]networkid.MessageID, error) {
	api, err := t.api()
	if err != nil {
		return nil, err
	}
	_, channelID := slackid.ParsePortalID(portal.ID)
	if channelID == "" {
		return nil, errors.New("invalid channel ID")
	}
	items, _, err := api.ListPinsContext(ctx, channelID)
	if err != nil {
		return nil, err
	}
	out := make([]networkid.MessageID, 0, len(items))
	for _, item := range items {
		if item.Message != nil && item.Message.Timestamp != "" {
			out = append(out, slackid.MakeMessageID(t.s.TeamID, channelID, item.Message.Timestamp))
		}
	}
	return out, nil
}

func (t *slackTools) UserPresence(ctx context.Context, userID networkid.UserID) (string, time.Time, error) {
	api, err := t.api()
	if err != nil {
		return "", time.Time{}, err
	}
	_, slackUserID := slackid.ParseUserID(userID)
	p, err := api.GetUserPresenceContext(ctx, slackUserID)
	if err != nil {
		return "", time.Time{}, err
	}
	// Slack says active or away, and when someone was last active only about
	// oneself.
	if p.Presence == "active" {
		return "online", time.Time{}, nil
	}
	return p.Presence, time.Time{}, nil
}

func slackTime(ts string) int64 {
	f, _ := strconv.ParseFloat(ts, 64)
	return int64(f * 1000)
}

func (t *slackTools) SearchMessages(ctx context.Context, portal *bridgev2.Portal, query string, limit int) ([]map[string]any, error) {
	api, err := t.api()
	if err != nil {
		return nil, err
	}
	if portal != nil {
		_, channelID := slackid.ParsePortalID(portal.ID)
		if channelID == "" {
			return nil, errors.New("invalid channel ID")
		}
		query = fmt.Sprintf("%s in:<#%s>", query, channelID)
	}
	params := slack.NewSearchParameters()
	params.Sort = "timestamp"
	params.Count = limit
	params.Highlight = false
	found, err := api.SearchMessagesContext(ctx, query, params)
	if err != nil {
		return nil, err
	}
	out := make([]map[string]any, 0, len(found.Matches))
	for _, m := range found.Matches {
		key := t.portalKey(ctx, m.Channel.ID, portal)
		res := map[string]any{
			"portal_id":       string(key.ID),
			"portal_receiver": string(key.Receiver),
			"message_id":      string(slackid.MakeMessageID(t.s.TeamID, m.Channel.ID, m.Timestamp)),
			"sender_name":     m.Username,
			"text":            m.Text,
			"ts":              slackTime(m.Timestamp),
		}
		if m.User != "" {
			res["sender_id"] = string(slackid.MakeUserID(t.s.TeamID, m.User))
		}
		out = append(out, res)
	}
	return out, nil
}

// portalKey is the portal of a Slack channel: DMs, group DMs and split portals
// have this login as their receiver, which only the bridge's records tell.
func (t *slackTools) portalKey(ctx context.Context, channelID string, portal *bridgev2.Portal) networkid.PortalKey {
	if portal != nil {
		return portal.PortalKey
	}
	portalID := slackid.MakePortalID(t.s.TeamID, channelID)
	key, err := t.s.UserLogin.Bridge.FindPortalReceiver(ctx, portalID, t.s.UserLogin.ID)
	if err != nil {
		zerolog.Ctx(ctx).Err(err).Str("channel_id", channelID).Msg("Failed to find the chat of a search result")
	}
	return key
}

func (t *slackTools) CustomEmojis(ctx context.Context, _ *bridgev2.Portal) ([]map[string]any, error) {
	api, err := t.api()
	if err != nil {
		return nil, err
	}
	all, err := api.GetEmojiContext(ctx)
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(all))
	for name, value := range all {
		// An alias is another name for an emoji that is listed itself.
		if !strings.HasPrefix(value, "alias:") {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	out := make([]map[string]any, len(names))
	for i, name := range names {
		out[i] = map[string]any{"id": name, "name": name}
	}
	return out, nil
}

func (t *slackTools) CustomEmojiURIs(ctx context.Context, ids []string) (map[string]string, error) {
	if _, err := t.api(); err != nil {
		return nil, err
	}
	out := make(map[string]string, len(ids))
	for _, name := range ids {
		if uri, isImage := t.s.GetEmoji(ctx, name); isImage {
			out[name] = uri
		}
	}
	return out, nil
}
