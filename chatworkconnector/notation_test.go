// SPDX-License-Identifier: AGPL-3.0-or-later

package chatworkconnector

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"testing"

	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"
)

type fakeUsers map[int64]string

func fakeMXID(accountID int64) id.UserID {
	return id.UserID(fmt.Sprintf("@chatwork_%d:example.org", accountID))
}

func (f fakeUsers) accountInfo(_ context.Context, accountID int64) (id.UserID, string) {
	return fakeMXID(accountID), f[accountID]
}

func (f fakeUsers) mxidAccount(_ context.Context, mxid id.UserID) (int64, bool) {
	local, ok := strings.CutPrefix(string(mxid), "@chatwork_")
	if !ok {
		return 0, false
	}
	local, _, _ = strings.Cut(local, ":")
	n, err := strconv.ParseInt(local, 10, 64)
	return n, err == nil
}

var testUsers = fakeUsers{101: "Taro", 102: "Hanako"}

func pillHTML(accountID int64, name string) string {
	return `<a href="https://matrix.to/#/` + string(fakeMXID(accountID)) + `">` + name + `</a>`
}

func TestChatworkToMatrix(t *testing.T) {
	cases := []struct {
		name     string
		body     string
		plain    string
		html     string // empty: no formatted body
		mentions []int64
		room     bool
		replyTo  networkid.MessageID
		files    []int64
	}{{
		name:  "plain text",
		body:  "hello\nworld",
		plain: "hello\nworld",
	}, {
		name:     "mention with honorific",
		body:     "[To:101]Taro さん\nhello",
		plain:    "Taro\nhello",
		html:     pillHTML(101, "Taro") + "<br>hello",
		mentions: []int64{101},
	}, {
		name:     "mentions on one line",
		body:     "[To:101]Taroさん[To:102]Hanako様\nmeeting at 3",
		plain:    "TaroHanako\nmeeting at 3",
		html:     pillHTML(101, "Taro") + pillHTML(102, "Hanako") + "<br>meeting at 3",
		mentions: []int64{101, 102},
	}, {
		name:     "unknown name with honorific",
		body:     "[To:103]Jiro さん\nhi",
		plain:    "Jiro\nhi",
		html:     pillHTML(103, "Jiro") + "<br>hi",
		mentions: []int64{103},
	}, {
		name:     "unknown name without honorific",
		body:     "[To:103] please check",
		plain:    "Chatwork user please check",
		html:     pillHTML(103, "Chatwork user") + " please check",
		mentions: []int64{103},
	}, {
		name:     "case insensitive",
		body:     "[TO:101]Taro hi",
		plain:    "Taro hi",
		html:     pillHTML(101, "Taro") + " hi",
		mentions: []int64{101},
	}, {
		name:  "mention everyone",
		body:  "[toall]\nmeeting",
		plain: "@room\nmeeting",
		room:  true,
	}, {
		name:     "reply in the same room",
		body:     "[rp aid=101 to=55-999]Taro さん\nthanks",
		plain:    "thanks",
		mentions: []int64{101},
		replyTo:  "55-999",
	}, {
		name:     "reply with unknown name",
		body:     "[rp aid=103 to=55-999]Someone\nthanks",
		plain:    "thanks",
		mentions: []int64{103},
		replyTo:  "55-999",
	}, {
		name:     "reply to another room",
		body:     "[rp aid=101 to=56-1]Taro さん\nthanks",
		plain:    "Taro\nthanks",
		html:     pillHTML(101, "Taro") + "<br>thanks",
		mentions: []int64{101},
	}, {
		name:  "quote",
		body:  "see\n[qt][qtmeta aid=101]quoted <text>[/qt]\nok",
		plain: "see\n> Taro\n> quoted <text>\nok",
		html:  "see<blockquote><strong>Taro</strong><br>quoted &lt;text&gt;</blockquote>ok",
	}, {
		name:  "quote without meta",
		body:  "[qt]line 1\nline 2[/qt]",
		plain: "> line 1\n> line 2",
		html:  "<blockquote>line 1<br>line 2</blockquote>",
	}, {
		name:  "unclosed quote",
		body:  "[qt]abc",
		plain: "> abc",
		html:  "<blockquote>abc</blockquote>",
	}, {
		name:  "info box",
		body:  "[info][title]Notice[/title]Server down[/info]",
		plain: "> Notice\n> Server down",
		html:  "<blockquote><strong>Notice</strong><br>Server down</blockquote>",
	}, {
		name:  "code block keeps tags",
		body:  "run:\n[code]a < b\n[To:101][/code]",
		plain: "run:\na < b\n[To:101]",
		html:  "run:<pre><code>a &lt; b\n[To:101]</code></pre>",
	}, {
		name:  "horizontal rule",
		body:  "a\n[hr]\nb",
		plain: "a\n----------\nb",
		html:  "a<hr>b",
	}, {
		name:  "file upload",
		body:  "[info][title][dtext:file_uploaded][/title][download:777]photo.png (12.34 KB)[/download][/info]",
		plain: "",
		files: []int64{777},
	}, {
		name:  "file upload with message",
		body:  "here it is\n[info][title][dtext:file_uploaded][/title][preview id=778 ht=150][download:778]a.png (1 KB)[/download][/info]",
		plain: "here it is",
		files: []int64{778},
	}, {
		name:  "unknown tags stay",
		body:  "[foo]bar [To:abc] [/qt]",
		plain: "[foo]bar [To:abc] [/qt]",
	}, {
		name:  "html is escaped",
		body:  "<b>&</b>",
		plain: "<b>&</b>",
	}, {
		name:  "user name tags",
		body:  "[piconname:101] and [pname:104] joined",
		plain: "Taro and Chatwork user joined",
	}, {
		name:  "task",
		body:  "[task aid=101 st=done lt=0]Write the report[/task]",
		plain: "> Task for Taro (done)\n> Write the report",
		html:  "<blockquote><strong>Task for Taro (done)</strong><br>Write the report</blockquote>",
	}, {
		name:  "system text",
		body:  "[info][dtext:chatroom_chatname_is]Project[dtext:something_new][/info]",
		plain: "> Chat name:ProjectSomething new",
		html:  "<blockquote>Chat name:ProjectSomething new</blockquote>",
	}}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := chatworkToMatrix(context.Background(), testUsers, 55, c.body)
			if got.Content.Body != c.plain {
				t.Errorf("body = %q, want %q", got.Content.Body, c.plain)
			}
			if got.Content.FormattedBody != c.html {
				t.Errorf("formatted body = %q, want %q", got.Content.FormattedBody, c.html)
			}
			if (c.html != "") != (got.Content.Format == event.FormatHTML) {
				t.Errorf("format = %q", got.Content.Format)
			}
			var wantMentions []id.UserID
			for _, accountID := range c.mentions {
				wantMentions = append(wantMentions, fakeMXID(accountID))
			}
			if !slices.Equal(got.Content.Mentions.UserIDs, wantMentions) {
				t.Errorf("mentions = %v, want %v", got.Content.Mentions.UserIDs, wantMentions)
			}
			if got.Content.Mentions.Room != c.room {
				t.Errorf("room mention = %v", got.Content.Mentions.Room)
			}
			var replyTo networkid.MessageID
			if got.ReplyTo != nil {
				replyTo = got.ReplyTo.MessageID
			}
			if replyTo != c.replyTo {
				t.Errorf("reply to = %q, want %q", replyTo, c.replyTo)
			}
			if !slices.Equal(got.Files, c.files) {
				t.Errorf("files = %v, want %v", got.Files, c.files)
			}
		})
	}
}

func TestMatrixToChatwork(t *testing.T) {
	cases := []struct {
		name    string
		content *event.MessageEventContent
		want    string
	}{{
		name:    "plain",
		content: &event.MessageEventContent{MsgType: event.MsgText, Body: "hello [world]"},
		want:    "hello [world]",
	}, {
		name: "mention",
		content: &event.MessageEventContent{
			MsgType:       event.MsgText,
			Body:          "Hi Taro!",
			Format:        event.FormatHTML,
			FormattedBody: `Hi ` + pillHTML(101, "Taro") + `!`,
		},
		want: "Hi [To:101]Taro!",
	}, {
		name: "mention of a Matrix user",
		content: &event.MessageEventContent{
			MsgType:       event.MsgText,
			Body:          "Hi Alice",
			Format:        event.FormatHTML,
			FormattedBody: `Hi <a href="https://matrix.to/#/@alice:example.org">Alice</a>`,
		},
		want: "Hi Alice",
	}, {
		name: "formatting is dropped",
		content: &event.MessageEventContent{
			MsgType:       event.MsgText,
			Body:          "**bold** _it_",
			Format:        event.FormatHTML,
			FormattedBody: `<strong>bold</strong> <em>it</em> <del>gone</del> <code>x</code>`,
		},
		want: "bold it gone x",
	}, {
		name: "quote",
		content: &event.MessageEventContent{
			MsgType:       event.MsgText,
			Body:          "> quoted\n\nreply",
			Format:        event.FormatHTML,
			FormattedBody: `<blockquote><p>quoted</p></blockquote><p>reply</p>`,
		},
		want: "[qt]quoted[/qt]\nreply",
	}, {
		name: "code block",
		content: &event.MessageEventContent{
			MsgType:       event.MsgText,
			Body:          "```\nx := 1\n```",
			Format:        event.FormatHTML,
			FormattedBody: "<pre><code class=\"language-go\">x := 1\n</code></pre>",
		},
		want: "[code]x := 1[/code]",
	}, {
		name: "link",
		content: &event.MessageEventContent{
			MsgType:       event.MsgText,
			Body:          "site",
			Format:        event.FormatHTML,
			FormattedBody: `<a href="https://example.com">site</a> and <a href="https://example.org">https://example.org</a>`,
		},
		want: "site (https://example.com) and https://example.org",
	}, {
		name: "horizontal rule",
		content: &event.MessageEventContent{
			MsgType:       event.MsgText,
			Body:          "a\n---\nb",
			Format:        event.FormatHTML,
			FormattedBody: "a<hr>b",
		},
		want: "a\n[hr]\nb",
	}, {
		name: "room mention",
		content: &event.MessageEventContent{
			MsgType:  event.MsgText,
			Body:     "@room meeting now",
			Mentions: &event.Mentions{Room: true},
		},
		want: "[toall] meeting now",
	}, {
		name: "reply fallback is removed",
		content: &event.MessageEventContent{
			MsgType:       event.MsgText,
			Body:          "> <@alice:example.org> hi\n\nthanks",
			Format:        event.FormatHTML,
			FormattedBody: `<mx-reply><blockquote>hi</blockquote></mx-reply>thanks`,
			RelatesTo:     &event.RelatesTo{InReplyTo: &event.InReplyTo{EventID: "$x"}},
		},
		want: "thanks",
	}}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := matrixToChatwork(context.Background(), testUsers, c.content); got != c.want {
				t.Errorf("got %q, want %q", got, c.want)
			}
		})
	}
}

func TestQuotesToChatwork(t *testing.T) {
	cases := map[string]string{
		"no quote":          "no quote",
		"> a\n> b\nc":       "[qt]a\nb[/qt]\nc",
		"> > a\n> b":        "[qt][qt]a[/qt]\nb[/qt]",
		"x\n> a\n>\n> b\ny": "x\n[qt]a\n\nb[/qt]\ny",
		">not a quote":      ">not a quote",
	}
	for in, want := range cases {
		if got := quotesToChatwork(in); got != want {
			t.Errorf("quotesToChatwork(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestRoundTrip(t *testing.T) {
	// Text from Chatwork, sent back from Matrix, keeps its notation.
	body := "[To:101]Taro\nsee [qt]quoted[/qt]\n[code]a[b][/code]"
	converted := chatworkToMatrix(context.Background(), testUsers, 55, body)
	back := matrixToChatwork(context.Background(), testUsers, converted.Content)
	want := "[To:101]Taro\nsee\n[qt]quoted[/qt]\n[code]a[b][/code]"
	if back != want {
		t.Errorf("round trip = %q, want %q", back, want)
	}
}
