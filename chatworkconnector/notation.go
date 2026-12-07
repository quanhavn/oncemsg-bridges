// SPDX-License-Identifier: AGPL-3.0-or-later

package chatworkconnector

import (
	"bytes"
	"context"
	"html"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/format"
	"maunium.net/go/mautrix/id"
)

// Chatwork formats messages with its own tag notation:
//
//	[To:123]Name            mention
//	[toall]                 mention everyone
//	[rp aid=123 to=1-2]Name reply to message 2 in room 1
//	[qt][qtmeta aid=123 time=1700000000]text[/qt]   quote
//	[info][title]Title[/title]text[/info]          info box
//	[code]text[/code]       code block
//	[hr]                    horizontal rule
//	[picon:123] [pname:123] [piconname:123]        user icon and name
//	[download:1]a.png (1 KB)[/download] [preview id=1 ht=100]   files
//	[dtext:file_uploaded]   localized system text
//	[task aid=123 st=open lt=0]text[/task]         task
//
// Tags are case-insensitive. Unknown tags are left as text.

// unknownUserName is shown for accounts whose name isn't known. Raw
// Chatwork IDs are never shown.
const unknownUserName = "Chatwork user"

// userLookup resolves accounts for converting mentions.
type userLookup interface {
	// accountInfo returns the Matrix user and name of a Chatwork account.
	// The name is empty if it's unknown.
	accountInfo(ctx context.Context, accountID int64) (id.UserID, string)
	// mxidAccount returns the Chatwork account of a Matrix user.
	mxidAccount(ctx context.Context, mxid id.UserID) (int64, bool)
}

type nodeKind int

const (
	nodeText nodeKind = iota
	nodeTo
	nodeToAll
	nodeReply
	nodeQuote
	nodeQuoteMeta
	nodeInfo
	nodeTitle
	nodeCode
	nodeHR
	nodeName
	nodeDownload
	nodePreview
	nodeDText
	nodeTask
)

type node struct {
	kind     nodeKind
	text     string // text, code, file name or dtext key
	account  int64  // To, reply, quote author, name tags, task assignee
	room     int64  // reply target room
	message  string // reply target message
	time     int64  // quote time, task deadline
	fileID   int64
	status   string // task status
	children []*node
}

var (
	openTagRe  = regexp.MustCompile(`^\[([A-Za-z]+|返信)(?::([A-Za-z0-9_]+))?((?:\s+[A-Za-z]+=[^\s\]]*)*)\s*\]`)
	closeTagRe = regexp.MustCompile(`^\[/([A-Za-z]+)\]`)
	attrRe     = regexp.MustCompile(`([A-Za-z]+)=([^\s\]]*)`)
)

// pairedTags are the tags that have a closing tag with parsed content.
var pairedTags = map[string]nodeKind{
	"qt":    nodeQuote,
	"info":  nodeInfo,
	"title": nodeTitle,
	"task":  nodeTask,
}

type notationParser struct {
	s    string
	open []string
}

func parseNotation(s string) []*node {
	p := &notationParser{s: s}
	nodes, _, _ := p.parse(0, "")
	return nodes
}

// parse parses from pos until the closing tag of until, or the end. It
// returns the position after the closing tag, or of a closing tag that
// belongs to an outer tag.
func (p *notationParser) parse(pos int, until string) (nodes []*node, end int, closed bool) {
	var text strings.Builder
	flush := func() {
		if text.Len() > 0 {
			nodes = append(nodes, &node{kind: nodeText, text: text.String()})
			text.Reset()
		}
	}
	for pos < len(p.s) {
		i := strings.IndexByte(p.s[pos:], '[')
		if i < 0 {
			text.WriteString(p.s[pos:])
			pos = len(p.s)
			break
		}
		text.WriteString(p.s[pos : pos+i])
		pos += i
		rest := p.s[pos:]
		if m := closeTagRe.FindStringSubmatch(rest); m != nil {
			name := strings.ToLower(m[1])
			if name == until {
				flush()
				return nodes, pos + len(m[0]), true
			}
			for _, outer := range p.open {
				if outer == name {
					// Closes an outer tag; this one wasn't closed.
					flush()
					return nodes, pos, false
				}
			}
		} else if m := openTagRe.FindStringSubmatch(rest); m != nil {
			if n, next, ok := p.parseTag(pos, m); ok {
				flush()
				nodes = append(nodes, n)
				pos = next
				continue
			}
		}
		text.WriteByte('[')
		pos++
	}
	flush()
	return nodes, pos, false
}

func (p *notationParser) parseTag(pos int, m []string) (*node, int, bool) {
	name := strings.ToLower(m[1])
	value := m[2]
	attrs := parseAttrs(m[3])
	next := pos + len(m[0])
	switch name {
	case "to":
		if account, ok := parsePositive(value); ok && len(attrs) == 0 {
			return &node{kind: nodeTo, account: account}, next, true
		}
	case "toall":
		if value == "" {
			return &node{kind: nodeToAll}, next, true
		}
	case "rp", "返信":
		account, ok := parsePositive(attrs["aid"])
		room, mid, found := strings.Cut(attrs["to"], "-")
		roomID, roomOK := parsePositive(room)
		if ok && found && roomOK && isDigits(mid) {
			return &node{kind: nodeReply, account: account, room: roomID, message: mid}, next, true
		}
	case "qtmeta":
		if account, ok := parsePositive(attrs["aid"]); ok {
			ts, _ := strconv.ParseInt(attrs["time"], 10, 64)
			return &node{kind: nodeQuoteMeta, account: account, time: ts}, next, true
		}
	case "hr":
		if value == "" {
			return &node{kind: nodeHR}, next, true
		}
	case "picon", "pname", "piconname":
		if account, ok := parsePositive(value); ok {
			return &node{kind: nodeName, account: account}, next, true
		}
	case "dtext":
		if value != "" {
			return &node{kind: nodeDText, text: strings.ToLower(value)}, next, true
		}
	case "preview":
		if fileID, ok := parsePositive(attrs["id"]); ok {
			return &node{kind: nodePreview, fileID: fileID}, next, true
		}
	case "code":
		if value == "" {
			end := indexFold(p.s[next:], "[/code]")
			if end >= 0 {
				return &node{kind: nodeCode, text: p.s[next : next+end]}, next + end + len("[/code]"), true
			}
		}
	case "download":
		if fileID, ok := parsePositive(value); ok {
			end := indexFold(p.s[next:], "[/download]")
			if end >= 0 {
				return &node{kind: nodeDownload, fileID: fileID, text: p.s[next : next+end]}, next + end + len("[/download]"), true
			}
		}
	default:
		kind, ok := pairedTags[name]
		if !ok || value != "" {
			return nil, 0, false
		}
		n := &node{kind: kind}
		if kind == nodeTask {
			n.account, _ = parsePositive(attrs["aid"])
			n.status = strings.ToLower(attrs["st"])
			n.time, _ = strconv.ParseInt(attrs["lt"], 10, 64)
		}
		p.open = append(p.open, name)
		children, end, _ := p.parse(next, name)
		p.open = p.open[:len(p.open)-1]
		n.children = children
		return n, end, true
	}
	return nil, 0, false
}

func parseAttrs(s string) map[string]string {
	if s == "" {
		return nil
	}
	attrs := make(map[string]string)
	for _, m := range attrRe.FindAllStringSubmatch(s, -1) {
		attrs[strings.ToLower(m[1])] = m[2]
	}
	return attrs
}

func parsePositive(s string) (int64, bool) {
	if !isDigits(s) {
		return 0, false
	}
	n, err := strconv.ParseInt(s, 10, 64)
	return n, err == nil && n > 0
}

func isDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// indexFold is strings.Index ignoring ASCII case.
func indexFold(s, substr string) int {
	n := len(substr)
	for i := 0; i+n <= len(s); i++ {
		if strings.EqualFold(s[i:i+n], substr) {
			return i
		}
	}
	return -1
}

// convertedText is a Chatwork body converted for Matrix.
type convertedText struct {
	Content *event.MessageEventContent
	ReplyTo *networkid.MessageOptionalPartID
	// Files are the IDs of files the body links to, in order.
	Files []int64
}

// HasText reports whether there's text left besides the files.
func (ct *convertedText) HasText() bool {
	return strings.TrimSpace(ct.Content.Body) != ""
}

// chatworkToMatrix converts a Chatwork body in a room to Matrix content.
func chatworkToMatrix(ctx context.Context, users userLookup, roomID int64, body string) *convertedText {
	body = strings.ReplaceAll(body, "\r\n", "\n")
	r := &notationRenderer{ctx: ctx, users: users, roomID: roomID, mentioned: make(map[id.UserID]struct{})}
	out := &output{}
	r.renderNodes(parseNotation(body), out)
	formatted, plain := out.finish()
	content := &event.MessageEventContent{
		MsgType:  event.MsgText,
		Body:     plain,
		Mentions: &event.Mentions{UserIDs: r.mentions, Room: r.mentionRoom},
	}
	if r.markup {
		content.Format = event.FormatHTML
		content.FormattedBody = formatted
	}
	return &convertedText{Content: content, ReplyTo: r.replyTo, Files: r.files}
}

type notationRenderer struct {
	ctx    context.Context
	users  userLookup
	roomID int64

	markup      bool
	mentions    []id.UserID
	mentioned   map[id.UserID]struct{}
	mentionRoom bool
	replyTo     *networkid.MessageOptionalPartID
	files       []int64
}

// output collects the HTML and plain text of a body.
type output struct {
	html       bytes.Buffer
	plain      bytes.Buffer
	afterBlock bool
}

func (o *output) text(s string) {
	if s == "" {
		return
	}
	if o.afterBlock {
		o.afterBlock = false
		o.plain.WriteByte('\n')
		// The line break after a block is part of the block in HTML.
		if strings.HasPrefix(s, "\n") {
			s = s[1:]
		}
	}
	o.html.WriteString(strings.ReplaceAll(html.EscapeString(s), "\n", "<br>"))
	o.plain.WriteString(s)
}

func (o *output) inline(htmlText, plainText string) {
	if o.afterBlock {
		o.afterBlock = false
		o.plain.WriteByte('\n')
	}
	o.html.WriteString(htmlText)
	o.plain.WriteString(plainText)
}

func (o *output) block(htmlText, plainText string) {
	// The line break before a block is part of the block in HTML.
	if bytes.HasSuffix(o.html.Bytes(), []byte("<br>")) {
		o.html.Truncate(o.html.Len() - len("<br>"))
	}
	if o.plain.Len() > 0 && !bytes.HasSuffix(o.plain.Bytes(), []byte("\n")) {
		o.plain.WriteByte('\n')
	}
	o.html.WriteString(htmlText)
	o.plain.WriteString(plainText)
	o.afterBlock = true
}

// finish returns the output with trailing line breaks removed.
func (o *output) finish() (string, string) {
	h := strings.TrimSpace(o.html.String())
	for strings.HasSuffix(h, "<br>") {
		h = strings.TrimSuffix(h, "<br>")
	}
	return h, strings.TrimRight(o.plain.String(), " \n")
}

func (r *notationRenderer) mention(mxid id.UserID) {
	if mxid == "" {
		return
	}
	if _, ok := r.mentioned[mxid]; ok {
		return
	}
	r.mentioned[mxid] = struct{}{}
	r.mentions = append(r.mentions, mxid)
}

func (r *notationRenderer) addFile(fileID int64) {
	for _, existing := range r.files {
		if existing == fileID {
			return
		}
	}
	r.files = append(r.files, fileID)
}

func (r *notationRenderer) pill(mxid id.UserID, name string) (string, string) {
	r.markup = true
	return `<a href="` + html.EscapeString(mxid.URI().MatrixToURL()) + `">` + html.EscapeString(name) + `</a>`, name
}

func (r *notationRenderer) renderNodes(nodes []*node, out *output) {
	for i := 0; i < len(nodes); i++ {
		n := nodes[i]
		var following *node
		if i+1 < len(nodes) && nodes[i+1].kind == nodeText {
			following = nodes[i+1]
		}
		switch n.kind {
		case nodeText:
			out.text(n.text)
		case nodeTo:
			mxid, name := r.users.accountInfo(r.ctx, n.account)
			if following != nil {
				if rest, label, ok := takeMentionName(following.text, name, false); ok {
					following.text = rest
					if name == "" {
						name = label
					}
				}
			}
			if name == "" {
				name = unknownUserName
			}
			r.mention(mxid)
			out.inline(r.pill(mxid, name))
		case nodeToAll:
			r.mentionRoom = true
			out.inline("@room", "@room")
		case nodeReply:
			mxid, name := r.users.accountInfo(r.ctx, n.account)
			if following != nil {
				// The reply tag is followed by the name on its own line.
				rest, label, _ := takeMentionName(following.text, name, true)
				following.text = strings.TrimPrefix(rest, "\n")
				if name == "" {
					name = label
				}
			}
			r.mention(mxid)
			if target := replyTarget(r.roomID, n.room, n.message); target != nil && r.replyTo == nil {
				r.replyTo = target
				continue
			}
			if name == "" {
				name = unknownUserName
			}
			out.inline(r.pill(mxid, name))
			if following != nil && following.text != "" && !strings.HasPrefix(following.text, "\n") {
				following.text = "\n" + following.text
			}
		case nodeQuote:
			r.renderQuote(n, out)
		case nodeQuoteMeta:
			// Handled by the quote.
		case nodeInfo:
			r.renderInfo(n, out)
		case nodeTitle:
			h, p := r.renderInner(n.children)
			if p != "" {
				r.markup = true
				out.inline("<strong>"+h+"</strong>", p)
			}
		case nodeCode:
			r.markup = true
			code := strings.Trim(n.text, "\n")
			out.block("<pre><code>"+html.EscapeString(code)+"</code></pre>", code)
		case nodeHR:
			r.markup = true
			out.block("<hr>", "----------")
		case nodeName:
			_, name := r.users.accountInfo(r.ctx, n.account)
			if name == "" {
				name = unknownUserName
			}
			out.inline(html.EscapeString(name), name)
		case nodeDownload:
			r.addFile(n.fileID)
		case nodePreview:
			r.addFile(n.fileID)
		case nodeDText:
			text := dtextLabel(n.text)
			out.inline(html.EscapeString(text), text)
		case nodeTask:
			r.renderTask(n, out)
		}
	}
}

// renderInner renders nodes on their own, sharing mentions and files.
func (r *notationRenderer) renderInner(nodes []*node) (string, string) {
	out := &output{}
	r.renderNodes(nodes, out)
	return out.finish()
}

func (r *notationRenderer) renderQuote(n *node, out *output) {
	var meta *node
	children := make([]*node, 0, len(n.children))
	for _, child := range n.children {
		if child.kind == nodeQuoteMeta && meta == nil {
			meta = child
		} else {
			children = append(children, child)
		}
	}
	innerHTML, innerPlain := r.renderInner(trimLeadingNewline(children))
	var header string
	if meta != nil {
		_, name := r.users.accountInfo(r.ctx, meta.account)
		if name == "" {
			name = unknownUserName
		}
		header = name
		if meta.time > 0 {
			header += " · " + time.Unix(meta.time, 0).Format("2006-01-02 15:04")
		}
	}
	r.writeBox(out, header, innerHTML, innerPlain)
}

func (r *notationRenderer) renderInfo(n *node, out *output) {
	var title []*node
	children := make([]*node, 0, len(n.children))
	fileBox := false
	for _, child := range n.children {
		if child.kind == nodeTitle && title == nil {
			title = child.children
			if len(title) == 1 && title[0].kind == nodeDText && title[0].text == "file_uploaded" {
				fileBox = true
			}
		} else {
			children = append(children, child)
		}
	}
	if fileBox || onlyFiles(children) {
		// A file upload: the files become their own parts.
		for _, child := range children {
			if child.kind == nodeDownload || child.kind == nodePreview {
				r.addFile(child.fileID)
			}
		}
		if hasFiles(children) {
			return
		}
	}
	titleHTML, titlePlain := r.renderInner(title)
	innerHTML, innerPlain := r.renderInner(trimLeadingNewline(children))
	if titlePlain == "" && innerPlain == "" {
		return
	}
	r.writeBoxHTML(out, titleHTML, titlePlain, innerHTML, innerPlain)
}

func (r *notationRenderer) renderTask(n *node, out *output) {
	header := "Task"
	if n.account > 0 {
		_, name := r.users.accountInfo(r.ctx, n.account)
		if name == "" {
			name = unknownUserName
		}
		header += " for " + name
	}
	if n.time > 0 {
		header += " · due " + time.Unix(n.time, 0).Format("2006-01-02")
	}
	if n.status == "done" {
		header += " (done)"
	}
	innerHTML, innerPlain := r.renderInner(trimLeadingNewline(n.children))
	r.writeBox(out, header, innerHTML, innerPlain)
}

func (r *notationRenderer) writeBox(out *output, header, innerHTML, innerPlain string) {
	r.writeBoxHTML(out, html.EscapeString(header), header, innerHTML, innerPlain)
}

// writeBoxHTML writes a quote, info box or task as a blockquote with a
// bold header.
func (r *notationRenderer) writeBoxHTML(out *output, headerHTML, headerPlain, innerHTML, innerPlain string) {
	r.markup = true
	var h strings.Builder
	h.WriteString("<blockquote>")
	if headerPlain != "" {
		h.WriteString("<strong>")
		h.WriteString(headerHTML)
		h.WriteString("</strong>")
		if innerHTML != "" {
			h.WriteString("<br>")
		}
	}
	h.WriteString(innerHTML)
	h.WriteString("</blockquote>")
	text := innerPlain
	if headerPlain != "" {
		if text != "" {
			text = headerPlain + "\n" + text
		} else {
			text = headerPlain
		}
	}
	out.block(h.String(), quoteLines(text))
}

func quoteLines(text string) string {
	lines := strings.Split(text, "\n")
	for i, line := range lines {
		if line == "" {
			lines[i] = ">"
		} else {
			lines[i] = "> " + line
		}
	}
	return strings.Join(lines, "\n")
}

func trimLeadingNewline(nodes []*node) []*node {
	if len(nodes) > 0 && nodes[0].kind == nodeText && strings.HasPrefix(nodes[0].text, "\n") {
		trimmed := *nodes[0]
		trimmed.text = trimmed.text[1:]
		nodes = append([]*node{&trimmed}, nodes[1:]...)
	}
	return nodes
}

func hasFiles(nodes []*node) bool {
	for _, n := range nodes {
		if n.kind == nodeDownload || n.kind == nodePreview {
			return true
		}
	}
	return false
}

// onlyFiles reports whether nodes are file links and whitespace.
func onlyFiles(nodes []*node) bool {
	for _, n := range nodes {
		switch n.kind {
		case nodeDownload, nodePreview:
		case nodeText:
			if strings.TrimSpace(n.text) != "" {
				return false
			}
		default:
			return false
		}
	}
	return hasFiles(nodes)
}

var honorifics = []string{"さん", "さま", "様", "くん", "君", "ちゃん", "殿", "san", "sama"}

// takeMentionName strips the name that follows a mention or reply tag.
// When the name doesn't match, a line ending with an honorific is taken as
// the name, and with wholeLine (replies, whose tag is followed by the name
// on its own line) any short line is.
func takeMentionName(text, name string, wholeLine bool) (rest, label string, ok bool) {
	trimmed := strings.TrimLeft(text, " \u3000")
	if name != "" && strings.HasPrefix(trimmed, name) {
		return stripHonorific(trimmed[len(name):]), name, true
	}
	line, after, hasNewline := strings.Cut(trimmed, "\n")
	line = strings.TrimSpace(line)
	if line == "" || utf8.RuneCountInString(line) > 40 {
		return text, "", false
	}
	bare := stripHonorificSuffix(line)
	hasHonorific := bare != line
	if !(hasHonorific && name == "") && !(wholeLine && (hasNewline || hasHonorific)) {
		return text, "", false
	}
	if hasNewline {
		after = "\n" + after
	}
	if name == "" {
		name = bare
	}
	return after, name, true
}

// stripHonorific strips an honorific at the start of text, like the さん
// that follows a mentioned name.
func stripHonorific(text string) string {
	trimmed := strings.TrimLeft(text, " 　-")
	for _, h := range honorifics {
		if !strings.HasPrefix(trimmed, h) {
			continue
		}
		rest := trimmed[len(h):]
		if r, _ := utf8.DecodeRuneInString(rest); h[0] < utf8.RuneSelf && (unicode.IsLetter(r) || unicode.IsDigit(r)) {
			// "san" in "sandwich" isn't an honorific.
			continue
		}
		return rest
	}
	return text
}

func stripHonorificSuffix(text string) string {
	for _, h := range honorifics {
		if strings.HasSuffix(text, h) {
			return strings.TrimRight(strings.TrimSuffix(text, h), " 　")
		}
	}
	return text
}

var dtextLabels = map[string]string{
	"file_uploaded":              "Uploaded a file",
	"chatroom_groupchat_created": "Created the group chat",
	"chatroom_chatname_is":       "Chat name:",
	"chatroom_description_is":    "Description:",
	"chatroom_member_is":         "Members:",
	"chatroom_added":             "added",
	"chatroom_deleted":           "removed",
	"chatroom_leaved":            "left",
	"chatroom_set":               "set",
	"chatroom_icon_updated":      "Changed the chat icon",
	"task_added":                 "Added a task",
	"task_done":                  "Completed a task",
	"chatroom_chat_edited":       "Edited the chat",
	"chatroom_mychat":            "My Chat",
}

// dtextLabel is the text of a [dtext:key] tag, which Chatwork localizes.
func dtextLabel(key string) string {
	if label, ok := dtextLabels[key]; ok {
		return label
	}
	words := strings.ReplaceAll(strings.TrimPrefix(key, "chatroom_"), "_", " ")
	if words == "" {
		return ""
	}
	return strings.ToUpper(words[:1]) + words[1:]
}

// matrixToChatwork converts Matrix content to a Chatwork body.
func matrixToChatwork(ctx context.Context, users userLookup, content *event.MessageEventContent) string {
	c := *content
	c.RemoveReplyFallback()
	var text string
	if c.Format == event.FormatHTML && c.FormattedBody != "" {
		identity := func(s string, _ format.Context) string { return s }
		parser := &format.HTMLParser{
			TabsToSpaces:   4,
			Newline:        "\n",
			HorizontalLine: "[hr]",
			PillConverter: func(displayname, mxid, eventID string, _ format.Context) string {
				name := strings.TrimPrefix(displayname, "@")
				if eventID == "" && strings.HasPrefix(mxid, "@") {
					if accountID, ok := users.mxidAccount(ctx, id.UserID(mxid)); ok {
						return "[To:" + strconv.FormatInt(accountID, 10) + "]" + name
					}
				}
				return displayname
			},
			BoldConverter:          identity,
			ItalicConverter:        identity,
			StrikethroughConverter: identity,
			UnderlineConverter:     identity,
			MonospaceConverter:     identity,
			SpoilerConverter: func(text, _ string, _ format.Context) string {
				return text
			},
			LinkConverter: func(text, href string, _ format.Context) string {
				if text == href || text == strings.TrimPrefix(href, "mailto:") || text == "" {
					if text == "" {
						return href
					}
					return text
				}
				return text + " (" + href + ")"
			},
			MonospaceBlockConverter: func(code, _ string, _ format.Context) string {
				return "[code]" + strings.TrimSuffix(code, "\n") + "[/code]"
			},
		}
		text = parser.Parse(c.FormattedBody, format.NewContext(ctx))
		text = tidyBlocks(quotesToChatwork(text))
	} else {
		text = c.Body
	}
	if c.Mentions != nil && c.Mentions.Room {
		if strings.Contains(text, "@room") {
			text = strings.Replace(text, "@room", "[toall]", 1)
		} else {
			text = "[toall]\n" + text
		}
	}
	return strings.TrimRight(text, "\n ")
}

// quotesToChatwork turns runs of "> " lines into [qt] tags.
func quotesToChatwork(text string) string {
	lines := strings.Split(text, "\n")
	var out []string
	for i := 0; i < len(lines); {
		if !isQuoteLine(lines[i]) {
			out = append(out, lines[i])
			i++
			continue
		}
		var quoted []string
		for ; i < len(lines) && isQuoteLine(lines[i]); i++ {
			line := strings.TrimPrefix(lines[i], ">")
			quoted = append(quoted, strings.TrimPrefix(line, " "))
		}
		out = append(out, "[qt]"+quotesToChatwork(strings.Join(quoted, "\n"))+"[/qt]")
	}
	return strings.Join(out, "\n")
}

// tidyBlocks removes trailing spaces and the blank lines HTML paragraphs
// leave around quotes, code blocks and rules, which are blocks in Chatwork
// too.
func tidyBlocks(text string) string {
	lines := strings.Split(text, "\n")
	for i, line := range lines {
		lines[i] = strings.TrimRight(line, " \t")
	}
	text = strings.Join(lines, "\n")
	for _, tag := range []string{"[qt]", "[code]", "[hr]"} {
		for strings.Contains(text, "\n\n"+tag) {
			text = strings.ReplaceAll(text, "\n\n"+tag, "\n"+tag)
		}
	}
	for _, tag := range []string{"[/qt]", "[/code]", "[hr]"} {
		for strings.Contains(text, tag+"\n\n") {
			text = strings.ReplaceAll(text, tag+"\n\n", tag+"\n")
		}
	}
	return text
}

func isQuoteLine(line string) bool {
	return line == ">" || strings.HasPrefix(line, "> ")
}
