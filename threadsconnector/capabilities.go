// SPDX-License-Identifier: AGPL-3.0-or-later

package threadsconnector

import (
	"context"
	"time"

	"go.mau.fi/util/jsontime"
	"go.mau.fi/util/ptr"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/event"
)

var threadsGeneralCaps = &bridgev2.NetworkGeneralCapabilities{
	ImplicitReadReceipts: true,
}

func (tc *ThreadsConnector) GetCapabilities() *bridgev2.NetworkGeneralCapabilities {
	return threadsGeneralCaps
}

const (
	MaxTextLength = 1000
	MaxImageSize  = 8 * 1000 * 1000
	MaxVideoSize  = 25 * 1000 * 1000
	// EditMaxAge is how long Threads lets a message be edited.
	EditMaxAge = 15 * time.Minute
)

// Threads' web client sends text, photos, videos and GIFs. Files and voice
// messages aren't offered there, so they're rejected rather than guessed at.
var threadsCaps = &event.RoomFeatures{
	ID: "vn.oncemsg.threads.capabilities.2026_12_03",
	File: event.FileFeatureMap{
		event.MsgImage: {
			MimeTypes: map[string]event.CapabilitySupportLevel{
				"image/jpeg": event.CapLevelFullySupported,
				"image/png":  event.CapLevelFullySupported,
				"image/gif":  event.CapLevelFullySupported,
				"image/webp": event.CapLevelFullySupported,
			},
			Caption:          event.CapLevelPartialSupport,
			MaxCaptionLength: MaxTextLength,
			MaxSize:          MaxImageSize,
		},
		event.MsgVideo: {
			MimeTypes: map[string]event.CapabilitySupportLevel{
				"video/mp4":       event.CapLevelFullySupported,
				"video/quicktime": event.CapLevelFullySupported,
			},
			Caption:          event.CapLevelPartialSupport,
			MaxCaptionLength: MaxTextLength,
			MaxSize:          MaxVideoSize,
		},
		event.CapMsgGIF: {
			MimeTypes: map[string]event.CapabilitySupportLevel{
				"image/gif": event.CapLevelFullySupported,
			},
			Caption: event.CapLevelDropped,
			MaxSize: MaxImageSize,
		},
		event.CapMsgSticker: {
			MimeTypes: map[string]event.CapabilitySupportLevel{
				"image/png":  event.CapLevelPartialSupport,
				"image/webp": event.CapLevelPartialSupport,
			},
			Caption: event.CapLevelDropped,
			MaxSize: MaxImageSize,
		},
	},
	MaxTextLength:       MaxTextLength,
	Reply:               event.CapLevelFullySupported,
	Edit:                event.CapLevelFullySupported,
	EditMaxCount:        5,
	EditMaxAge:          ptr.Ptr(jsontime.S(EditMaxAge)),
	Delete:              event.CapLevelFullySupported,
	DeleteMaxAge:        nil,
	Reaction:            event.CapLevelFullySupported,
	ReactionCount:       1,
	ReadReceipts:        true,
	TypingNotifications: true,
}

var threadsCapsNoTyping *event.RoomFeatures

func init() {
	threadsCapsNoTyping = threadsCaps.Clone()
	threadsCapsNoTyping.ID += "+notyping"
	threadsCapsNoTyping.TypingNotifications = false
}

func (tc *ThreadsClient) GetCapabilities(ctx context.Context, portal *bridgev2.Portal) *event.RoomFeatures {
	if tc.Main.Config.DisableTyping {
		return threadsCapsNoTyping
	}
	return threadsCaps
}
