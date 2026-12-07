// SPDX-License-Identifier: AGPL-3.0-or-later

package threadsconnector

import (
	"context"
	"net/url"
	"path"
	"strings"
	"time"

	"go.mau.fi/util/ptr"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/database"
	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/event"

	"go.mau.fi/mautrix-meta/pkg/msgconv/mediadl"

	"oncemsg/bridges/threadsmeow"
)

const (
	folderPending = "PENDING"
	folderSpam    = "SPAM"
)

func (tc *ThreadsClient) GetChatInfo(ctx context.Context, portal *bridgev2.Portal) (*bridgev2.ChatInfo, error) {
	cli, err := tc.getClient()
	if err != nil {
		return nil, err
	}
	thread, err := cli.GetThread(ctx, string(portal.ID))
	if err != nil {
		return nil, tc.wrapError(ctx, err)
	}
	tc.cacheThreadMembers(thread)
	return tc.wrapChatInfo(thread), nil
}

func (tc *ThreadsClient) GetUserInfo(ctx context.Context, ghost *bridgev2.Ghost) (*bridgev2.UserInfo, error) {
	// Threads has no lookup by messaging ID; profiles come with the chats
	// and messages that mention the user.
	if user := tc.getCachedUser(string(ghost.ID)); user != nil {
		return tc.wrapUserInfo(user), nil
	}
	return nil, nil
}

func (tc *ThreadsClient) wrapChatInfo(thread *threadsmeow.Thread) *bridgev2.ChatInfo {
	users := thread.AllMembers()
	isGroup := thread.IsGroup() || len(users) > 2
	members := &bridgev2.ChatMemberList{
		IsFull:    len(users) > 0,
		MemberMap: make(bridgev2.ChatMemberMap, len(users)+1),
	}
	for _, user := range users {
		sender := tc.makeEventSender(user.ID.String())
		members.MemberMap.Set(bridgev2.ChatMember{
			EventSender: sender,
			Membership:  event.MembershipJoin,
			UserInfo:    tc.wrapUserInfo(user),
		})
		if !isGroup && !sender.IsFromMe && members.OtherUserID == "" {
			members.OtherUserID = sender.Sender
		}
	}
	if _, ok := members.MemberMap[networkid.UserID(tc.UserLogin.ID)]; !ok {
		members.MemberMap.Set(bridgev2.ChatMember{
			EventSender: tc.selfEventSender(),
			Membership:  event.MembershipJoin,
		})
	}

	info := &bridgev2.ChatInfo{
		Members:     members,
		CanBackfill: true,
	}
	if isGroup {
		info.Type = ptr.Ptr(database.RoomTypeDefault)
		if thread.Info != nil {
			if name := groupName(thread.Info); name != "" {
				info.Name = &name
			}
		}
	} else {
		info.Type = ptr.Ptr(database.RoomTypeDM)
	}
	if thread.Info != nil {
		info.UserLocal = &bridgev2.UserLocalPortalInfo{
			MutedUntil: mutedUntil(thread.Info.MuteUntilMS, false),
		}
		info.MessageRequest = ptr.Ptr(isRequestFolder(thread.Info.Folder))
	}
	return info
}

func groupName(info *threadsmeow.ThreadInfo) string {
	if info.ThreadName != "" {
		return info.ThreadName
	}
	return info.Name
}

func isRequestFolder(folder string) bool {
	folder = strings.ToUpper(folder)
	return folder == folderPending || folder == folderSpam
}

// mutedUntil converts a mute_until_ms value. Negative values mean forever.
func mutedUntil(untilMS threadsmeow.FlexInt, mutedNow bool) *time.Time {
	switch {
	case untilMS < 0:
		return &event.MutedForever
	case untilMS > 0 && time.UnixMilli(int64(untilMS)).After(time.Now()):
		return ptr.Ptr(time.UnixMilli(int64(untilMS)))
	case mutedNow:
		return &event.MutedForever
	default:
		return &bridgev2.Unmuted
	}
}

func (tc *ThreadsClient) wrapUserInfo(user *threadsmeow.User) *bridgev2.UserInfo {
	if user == nil {
		return nil
	}
	info := &bridgev2.UserInfo{}
	if user.Name != "" || user.Username != "" {
		info.Name = ptr.Ptr(tc.Main.Config.FormatDisplayname(DisplaynameParams{
			DisplayName: user.Name,
			Username:    user.Username,
			ID:          user.ID.String(),
		}))
	}
	if user.Username != "" {
		info.Identifiers = []string{"threads:" + user.Username}
		username := user.Username
		info.ExtraUpdates = func(ctx context.Context, ghost *bridgev2.Ghost) bool {
			meta := ghost.Metadata.(*GhostMetadata)
			if meta.Username == username {
				return false
			}
			meta.Username = username
			return true
		}
	}
	if user.ProfilePicURI != "" {
		info.Avatar = wrapAvatar(user.ProfilePicURI)
	}
	return info
}

func wrapAvatar(avatarURL string) *bridgev2.Avatar {
	parsed, err := url.Parse(avatarURL)
	if err != nil {
		return nil
	}
	return &bridgev2.Avatar{
		// The CDN signs URLs per request; the file name is the stable part.
		ID: networkid.AvatarID(path.Base(parsed.Path)),
		Get: func(ctx context.Context) ([]byte, error) {
			return mediadl.DownloadAvatar(ctx, avatarURL)
		},
	}
}

func (tc *ThreadsClient) cacheUser(user *threadsmeow.User) {
	if user == nil || user.ID == "" || (user.Name == "" && user.Username == "" && user.ProfilePicURI == "") {
		return
	}
	tc.userCacheLock.Lock()
	tc.userCache[user.ID.String()] = user
	tc.userCacheLock.Unlock()
}

func (tc *ThreadsClient) getCachedUser(id string) *threadsmeow.User {
	tc.userCacheLock.RLock()
	defer tc.userCacheLock.RUnlock()
	return tc.userCache[id]
}

func (tc *ThreadsClient) cacheThreadMembers(thread *threadsmeow.Thread) {
	for _, user := range thread.AllMembers() {
		tc.cacheUser(user)
	}
	if thread.Messages != nil {
		for _, edge := range thread.Messages.Edges {
			if edge != nil {
				if data := edge.Node.Data(); data != nil {
					tc.cacheUser(data.Sender)
				}
			}
		}
	}
}
