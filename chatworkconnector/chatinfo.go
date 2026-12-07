// SPDX-License-Identifier: AGPL-3.0-or-later

package chatworkconnector

import (
	"context"
	"fmt"
	"net/url"
	"path"
	"sync"

	"go.mau.fi/util/ptr"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/database"
	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"

	"oncemsg/bridges/chatworkapi"
)

// maxAvatarSize caps avatar and room icon downloads.
const maxAvatarSize = 5 * 1000 * 1000

type cachedUser struct {
	Name         string
	ChatworkID   string
	Organization string
	AvatarURL    string
}

// userCache holds the profiles the API returned this session. Chatwork has
// no lookup of other accounts by ID, so profiles come from contacts, room
// members and message senders.
type userCache struct {
	lock  sync.RWMutex
	users map[int64]cachedUser
}

func newUserCache() *userCache {
	return &userCache{users: make(map[int64]cachedUser)}
}

// put stores a profile. Empty fields keep what was cached, since message
// senders come without a Chatwork ID or organization.
func (uc *userCache) put(accountID int64, user cachedUser) {
	if accountID == 0 {
		return
	}
	uc.lock.Lock()
	defer uc.lock.Unlock()
	prev := uc.users[accountID]
	if user.Name == "" {
		user.Name = prev.Name
	}
	if user.ChatworkID == "" {
		user.ChatworkID = prev.ChatworkID
	}
	if user.Organization == "" {
		user.Organization = prev.Organization
	}
	if user.AvatarURL == "" {
		user.AvatarURL = prev.AvatarURL
	}
	uc.users[accountID] = user
}

func (uc *userCache) get(accountID int64) (cachedUser, bool) {
	uc.lock.RLock()
	defer uc.lock.RUnlock()
	user, ok := uc.users[accountID]
	return user, ok
}

func (cc *ChatworkClient) cacheAccount(account *chatworkapi.Account) {
	cc.users.put(account.AccountID, cachedUser{Name: account.Name, AvatarURL: account.AvatarImageURL})
}

func (cc *ChatworkClient) GetChatInfo(ctx context.Context, portal *bridgev2.Portal) (*bridgev2.ChatInfo, error) {
	roomID, ok := parsePortalID(portal.ID)
	if !ok {
		return nil, fmt.Errorf("invalid portal ID %q", portal.ID)
	}
	return cc.fetchChatInfo(ctx, roomID)
}

// chatInfoFunc returns the chat info of a resync: the full info with the
// member list for new portals, and what the room list has otherwise.
func (cc *ChatworkClient) chatInfoFunc(room *chatworkapi.Room) func(context.Context, *bridgev2.Portal) (*bridgev2.ChatInfo, error) {
	return func(ctx context.Context, portal *bridgev2.Portal) (*bridgev2.ChatInfo, error) {
		if portal.MXID == "" {
			return cc.fetchChatInfo(ctx, room.RoomID)
		}
		return cc.wrapRoomInfo(room, nil), nil
	}
}

func (cc *ChatworkClient) fetchChatInfo(ctx context.Context, roomID int64) (*bridgev2.ChatInfo, error) {
	be, err := cc.getBackend()
	if err != nil {
		return nil, err
	}
	room, members, err := be.chatInfo(ctx, roomID)
	if err != nil {
		return nil, err
	}
	return cc.wrapRoomInfo(room, members), nil
}

// wrapRoomInfo converts a room. Without members, the member list is left
// as it is.
func (cc *ChatworkClient) wrapRoomInfo(room *chatworkapi.Room, members []*chatworkapi.Member) *bridgev2.ChatInfo {
	info := &bridgev2.ChatInfo{
		CanBackfill: true,
		ExtraUpdates: func(ctx context.Context, portal *bridgev2.Portal) bool {
			meta := portal.Metadata.(*PortalMetadata)
			if meta.RoomType == room.Type {
				return false
			}
			meta.RoomType = room.Type
			return true
		},
	}
	isDirect := room.Type == chatworkapi.RoomTypeDirect
	if isDirect {
		info.Type = ptr.Ptr(database.RoomTypeDM)
	} else {
		info.Type = ptr.Ptr(database.RoomTypeDefault)
		name := room.Name
		if name == "" && room.Type == chatworkapi.RoomTypeMy {
			name = "My Chat"
		}
		if name != "" {
			info.Name = &name
		}
		if room.IconPath != "" {
			info.Avatar = cc.wrapAvatar(room.IconPath)
		}
	}
	if room.Description != "" {
		info.Topic = ptr.Ptr(room.Description)
	}
	if members != nil {
		info.Members = cc.wrapMembers(members, isDirect)
	}
	return info
}

func (cc *ChatworkClient) wrapMembers(members []*chatworkapi.Member, isDirect bool) *bridgev2.ChatMemberList {
	list := &bridgev2.ChatMemberList{
		IsFull:    true,
		MemberMap: make(bridgev2.ChatMemberMap, len(members)+1),
	}
	for _, member := range members {
		user := cachedUser{
			Name:         member.Name,
			ChatworkID:   member.ChatworkID,
			Organization: member.OrganizationName,
			AvatarURL:    member.AvatarImageURL,
		}
		cc.users.put(member.AccountID, user)
		sender := cc.makeEventSender(member.AccountID)
		list.MemberMap.Set(bridgev2.ChatMember{
			EventSender: sender,
			Membership:  event.MembershipJoin,
			UserInfo:    cc.wrapUserInfo(user),
		})
		if isDirect && !sender.IsFromMe && list.OtherUserID == "" {
			list.OtherUserID = sender.Sender
		}
	}
	if _, ok := list.MemberMap[networkid.UserID(cc.UserLogin.ID)]; !ok {
		list.MemberMap.Set(bridgev2.ChatMember{
			EventSender: cc.selfEventSender(),
			Membership:  event.MembershipJoin,
		})
	}
	return list
}

func (cc *ChatworkClient) GetUserInfo(ctx context.Context, ghost *bridgev2.Ghost) (*bridgev2.UserInfo, error) {
	accountID, ok := parseUserID(ghost.ID)
	if !ok {
		return nil, nil
	}
	if user, ok := cc.users.get(accountID); ok {
		return cc.wrapUserInfo(user), nil
	}
	return nil, nil
}

func (cc *ChatworkClient) wrapUserInfo(user cachedUser) *bridgev2.UserInfo {
	info := &bridgev2.UserInfo{}
	if user.Name != "" || user.ChatworkID != "" {
		info.Name = ptr.Ptr(cc.Main.Config.FormatDisplayname(DisplaynameParams{
			Name:         user.Name,
			ChatworkID:   user.ChatworkID,
			Organization: user.Organization,
		}))
	}
	if user.ChatworkID != "" {
		chatworkID := user.ChatworkID
		info.Identifiers = []string{"chatwork:" + chatworkID}
		info.ExtraUpdates = func(ctx context.Context, ghost *bridgev2.Ghost) bool {
			meta := ghost.Metadata.(*GhostMetadata)
			if meta.ChatworkID == chatworkID {
				return false
			}
			meta.ChatworkID = chatworkID
			return true
		}
	}
	if user.AvatarURL != "" {
		info.Avatar = cc.wrapAvatar(user.AvatarURL)
	}
	return info
}

func (cc *ChatworkClient) wrapAvatar(avatarURL string) *bridgev2.Avatar {
	parsed, err := url.Parse(avatarURL)
	if err != nil || parsed.Path == "" {
		return nil
	}
	return &bridgev2.Avatar{
		// Avatar URLs change when the picture does; the file name is enough.
		ID: networkid.AvatarID(path.Base(parsed.Path)),
		Get: func(ctx context.Context) ([]byte, error) {
			be, err := cc.getBackend()
			if err != nil {
				return nil, err
			}
			return be.download(ctx, avatarURL, maxAvatarSize)
		},
	}
}

// accountInfo returns the Matrix user and name of a Chatwork account, for
// mentions and quotes.
func (cc *ChatworkClient) accountInfo(ctx context.Context, accountID int64) (id.UserID, string) {
	var mxid id.UserID
	var name string
	if makeUserLoginID(accountID) == cc.UserLogin.ID {
		mxid = cc.UserLogin.UserMXID
		name = cc.UserLogin.RemoteName
	} else {
		mxid = cc.Main.Bridge.Matrix.FormatGhostMXID(makeUserID(accountID))
	}
	if user, ok := cc.users.get(accountID); ok && user.Name != "" {
		name = user.Name
	} else if name == "" {
		ghost, err := cc.Main.Bridge.GetExistingGhostByID(ctx, makeUserID(accountID))
		if err == nil && ghost != nil {
			name = ghost.Name
		}
	}
	return mxid, name
}

// mxidAccount returns the Chatwork account of a Matrix user: a Chatwork
// ghost, or the user of this login.
func (cc *ChatworkClient) mxidAccount(ctx context.Context, mxid id.UserID) (int64, bool) {
	if mxid == cc.UserLogin.UserMXID {
		return cc.accountID(), true
	}
	userID, ok := cc.Main.Bridge.Matrix.ParseGhostMXID(mxid)
	if !ok {
		return 0, false
	}
	return parseUserID(userID)
}
