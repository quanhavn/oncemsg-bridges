// SPDX-License-Identifier: AGPL-3.0-or-later

package threadsconnector

import (
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/networkid"
)

// User and login IDs are the messaging fbids Threads puts in sender_fbid and
// member IDs; portal IDs are thread fbids; message IDs are the mid.$… IDs.

func makeUserID(id string) networkid.UserID {
	return networkid.UserID(id)
}

func makeUserLoginID(id string) networkid.UserLoginID {
	return networkid.UserLoginID(id)
}

func makeMessageID(mid string) networkid.MessageID {
	return networkid.MessageID(mid)
}

func (tc *ThreadsClient) makePortalKey(threadFBID string) networkid.PortalKey {
	return networkid.PortalKey{
		ID:       networkid.PortalID(threadFBID),
		Receiver: tc.UserLogin.ID,
	}
}

func (tc *ThreadsClient) makeEventSender(id string) bridgev2.EventSender {
	if id == "" {
		return bridgev2.EventSender{}
	}
	return bridgev2.EventSender{
		IsFromMe:    makeUserLoginID(id) == tc.UserLogin.ID,
		Sender:      makeUserID(id),
		SenderLogin: makeUserLoginID(id),
	}
}

func (tc *ThreadsClient) selfEventSender() bridgev2.EventSender {
	return bridgev2.EventSender{
		IsFromMe:    true,
		Sender:      networkid.UserID(tc.UserLogin.ID),
		SenderLogin: tc.UserLogin.ID,
	}
}
