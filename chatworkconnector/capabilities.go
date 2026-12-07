// SPDX-License-Identifier: AGPL-3.0-or-later

package chatworkconnector

import (
	"context"

	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/event"
)

var chatworkGeneralCaps = &bridgev2.NetworkGeneralCapabilities{}

func (cc *ChatworkConnector) GetCapabilities() *bridgev2.NetworkGeneralCapabilities {
	return chatworkGeneralCaps
}

// Any file type uploads, with an optional message that the bridge fills
// with the caption.
func fileFeature(maxSize int64) *event.FileFeatures {
	return &event.FileFeatures{
		MimeTypes: map[string]event.CapabilitySupportLevel{
			"*/*": event.CapLevelFullySupported,
		},
		Caption: event.CapLevelFullySupported,
		MaxSize: maxSize,
	}
}

// Chatwork's notation has mentions, quotes and code blocks, but no inline
// styles.
var formattingFeatures = event.FormattingFeatureMap{
	event.FmtUserLink:       event.CapLevelFullySupported,
	event.FmtBlockquote:     event.CapLevelFullySupported,
	event.FmtCodeBlock:      event.CapLevelFullySupported,
	event.FmtHorizontalLine: event.CapLevelFullySupported,
	event.FmtBold:           event.CapLevelDropped,
	event.FmtItalic:         event.CapLevelDropped,
	event.FmtStrikethrough:  event.CapLevelDropped,
	event.FmtInlineCode:     event.CapLevelDropped,
}

func (cc *ChatworkClient) GetCapabilities(ctx context.Context, portal *bridgev2.Portal) *event.RoomFeatures {
	if be := cc.be; be != nil {
		return be.capabilities()
	}
	return apiCaps
}
