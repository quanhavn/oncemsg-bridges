// SPDX-License-Identifier: AGPL-3.0-or-later

package chatworkconnector

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/database"
	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/event"
)

var (
	errReactionsUnsupported = bridgev2.WrapErrorInStatus(errors.New("Chatwork's API has no reactions; sign in on chatwork.com to use them")).WithErrorAsMessage().WithIsCertain(true).WithSendNotice(false).WithErrorReason(event.MessageStatusUnsupported)
	errUnknownReaction      = bridgev2.WrapErrorInStatus(errors.New("Chatwork only has its own set of reactions")).WithErrorAsMessage().WithIsCertain(true).WithSendNotice(false).WithErrorReason(event.MessageStatusUnsupported)
)

func (cc *ChatworkClient) reactingBackend() (reactingBackend, error) {
	be, err := cc.getBackend()
	if err != nil {
		return nil, err
	}
	rb, ok := be.(reactingBackend)
	if !ok {
		return nil, errReactionsUnsupported
	}
	return rb, nil
}

func (cc *ChatworkClient) PreHandleMatrixReaction(ctx context.Context, msg *bridgev2.MatrixReaction) (bridgev2.MatrixReactionPreResponse, error) {
	if _, err := cc.reactingBackend(); err != nil {
		return bridgev2.MatrixReactionPreResponse{}, err
	}
	reaction, ok := reactionForEmoji(msg.Content.RelatesTo.Key)
	if !ok {
		return bridgev2.MatrixReactionPreResponse{}, errUnknownReaction
	}
	return bridgev2.MatrixReactionPreResponse{
		SenderID: makeUserID(cc.accountID()),
		EmojiID:  networkid.EmojiID(reaction.ID),
		Emoji:    reaction.Emoji,
		// One reaction per person: a new one replaces the old.
		MaxReactions: 1,
	}, nil
}

func (cc *ChatworkClient) HandleMatrixReaction(ctx context.Context, msg *bridgev2.MatrixReaction) (*database.Reaction, error) {
	rb, err := cc.reactingBackend()
	if err != nil {
		return nil, err
	}
	roomID, mid, ok := parseMessageID(msg.TargetMessage.ID)
	if !ok || !isDigits(mid) {
		return nil, fmt.Errorf("can't react to message %q", msg.TargetMessage.ID)
	}
	cc.noteActivity()
	if err = rb.setReaction(ctx, roomID, mid, string(msg.PreHandleResp.EmojiID), true); err != nil {
		return nil, err
	}
	return &database.Reaction{}, nil
}

func (cc *ChatworkClient) HandleMatrixReactionRemove(ctx context.Context, msg *bridgev2.MatrixReactionRemove) error {
	rb, err := cc.reactingBackend()
	if err != nil {
		return err
	}
	roomID, mid, ok := parseMessageID(msg.TargetReaction.MessageID)
	if !ok || !isDigits(mid) {
		return nil
	}
	cc.noteActivity()
	return rb.setReaction(ctx, roomID, mid, string(msg.TargetReaction.EmojiID), false)
}

// Chatwork has its own set of reactions, named, not emoji. Each maps to
// the emoji closest in meaning; the Matrix side may only use those.
type chatworkReaction struct {
	ID    string
	Emoji string
}

var chatworkReactions = []chatworkReaction{
	{"yes", "👍"}, {"roger", "👌"}, {"bow", "🙇"}, {"clap", "👏"}, {"heart", "❤️"},
	{"smile", "🙂"}, {"moreSmile", "😃"}, {"lucky", "😎"}, {"sad", "🙁"}, {"tears", "😢"},
	{"surprise", "😮"}, {"wink", "😉"}, {"sweat", "😅"}, {"mumu", "😑"}, {"kiss", "😘"},
	{"tongueout", "😛"}, {"blush", "😊"}, {"wonder", "🙄"}, {"snooze", "😴"}, {"love", "😍"},
	{"grin", "😏"}, {"talk", "🗣️"}, {"yawn", "🥱"}, {"puke", "🤮"}, {"ikemen", "😌"},
	{"otaku", "🤓"}, {"ninmari", "🤭"}, {"nod", "🙆"}, {"shake", "🙅"}, {"wrySmile", "😬"},
	{"whew", "😮‍💨"}, {"muscle", "💪"}, {"dance", "💃"}, {"komanechi", "🤸"}, {"gogo", "📣"},
	{"think", "🤔"}, {"please", "🙏"}, {"quick", "🏃"}, {"anger", "😠"}, {"devil", "😈"},
	{"lightbulb", "💡"}, {"star", "⭐"}, {"flower", "🌸"}, {"cracker", "🎉"}, {"eat", "😋"},
	{"cake", "🍰"}, {"coffee", "☕"}, {"beer", "🍺"}, {"handshake", "🤝"},
}

var (
	reactionsByID    = make(map[string]chatworkReaction, len(chatworkReactions))
	reactionsByEmoji = make(map[string]chatworkReaction, len(chatworkReactions))
	allowedReactions = make([]string, 0, len(chatworkReactions))
)

func init() {
	for _, reaction := range chatworkReactions {
		reactionsByID[reaction.ID] = reaction
		reactionsByEmoji[normalizeEmoji(reaction.Emoji)] = reaction
		allowedReactions = append(allowedReactions, reaction.Emoji)
	}
}

// normalizeEmoji drops variation selectors and skin tones, which clients
// add or leave out as they like.
func normalizeEmoji(emoji string) string {
	return strings.Map(func(r rune) rune {
		if r == 0xFE0E || r == 0xFE0F || (r >= 0x1F3FB && r <= 0x1F3FF) {
			return -1
		}
		return r
	}, emoji)
}

// reactionForEmoji returns the Chatwork reaction of a Matrix reaction key.
// Keys like ":ec14:" name a reaction the table doesn't have.
func reactionForEmoji(key string) (chatworkReaction, bool) {
	if reaction, ok := reactionsByEmoji[normalizeEmoji(key)]; ok {
		return reaction, true
	}
	if name, ok := strings.CutPrefix(key, ":"); ok {
		if name, ok = strings.CutSuffix(name, ":"); ok && name != "" && !strings.ContainsAny(name, ": ") {
			return chatworkReaction{ID: name, Emoji: key}, true
		}
	}
	return chatworkReaction{}, false
}

// reactionForID returns the emoji of a Chatwork reaction, or ":<name>:"
// for one the table doesn't have.
func reactionForID(reactionType string) chatworkReaction {
	if reaction, ok := reactionsByID[reactionType]; ok {
		return reaction
	}
	return chatworkReaction{ID: reactionType, Emoji: ":" + reactionType + ":"}
}
