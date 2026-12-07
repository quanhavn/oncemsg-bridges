// SPDX-License-Identifier: AGPL-3.0-or-later

package chatworkconnector

import (
	"crypto/sha256"
	"encoding/base64"
	"strings"

	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/networkid"

	"oncemsg/bridges/chatworkapi"
)

// User and login IDs are Chatwork account IDs, and portal IDs are room IDs.
// Message IDs are "{room_id}-{message_id}", the form the reply notation
// uses, because Chatwork only promises message IDs are unique in a room.

func makeUserID(accountID int64) networkid.UserID {
	return networkid.UserID(chatworkapi.FormatID(accountID))
}

func makeUserLoginID(accountID int64) networkid.UserLoginID {
	return networkid.UserLoginID(chatworkapi.FormatID(accountID))
}

func parseUserID(userID networkid.UserID) (int64, bool) {
	id, err := chatworkapi.ParseID(string(userID))
	return id, err == nil && id > 0
}

func makePortalID(roomID int64) networkid.PortalID {
	return networkid.PortalID(chatworkapi.FormatID(roomID))
}

func parsePortalID(portalID networkid.PortalID) (int64, bool) {
	id, err := chatworkapi.ParseID(string(portalID))
	return id, err == nil && id > 0
}

func makeMessageID(roomID int64, messageID string) networkid.MessageID {
	return networkid.MessageID(chatworkapi.FormatID(roomID) + "-" + messageID)
}

// parseMessageID splits a message ID into the room and Chatwork message ID.
func parseMessageID(msgID networkid.MessageID) (roomID int64, messageID string, ok bool) {
	room, mid, found := strings.Cut(string(msgID), "-")
	if !found || mid == "" {
		return 0, "", false
	}
	roomID, err := chatworkapi.ParseID(room)
	if err != nil {
		return 0, "", false
	}
	return roomID, mid, true
}

func (cc *ChatworkClient) accountID() int64 {
	id, _ := chatworkapi.ParseID(string(cc.UserLogin.ID))
	return id
}

func (cc *ChatworkClient) makePortalKey(roomID int64) networkid.PortalKey {
	return networkid.PortalKey{
		ID:       makePortalID(roomID),
		Receiver: cc.UserLogin.ID,
	}
}

func (cc *ChatworkClient) makeEventSender(accountID int64) bridgev2.EventSender {
	if accountID == 0 {
		return bridgev2.EventSender{}
	}
	return bridgev2.EventSender{
		IsFromMe:    makeUserLoginID(accountID) == cc.UserLogin.ID,
		Sender:      makeUserID(accountID),
		SenderLogin: makeUserLoginID(accountID),
	}
}

func (cc *ChatworkClient) selfEventSender() bridgev2.EventSender {
	return bridgev2.EventSender{
		IsFromMe:    true,
		Sender:      networkid.UserID(cc.UserLogin.ID),
		SenderLogin: cc.UserLogin.ID,
	}
}

// hashBody fingerprints a message body to notice edits.
func hashBody(body string) string {
	sum := sha256.Sum256([]byte(body))
	return base64.RawStdEncoding.EncodeToString(sum[:12])
}
