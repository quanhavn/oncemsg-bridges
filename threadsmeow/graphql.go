// SPDX-License-Identifier: AGPL-3.0-or-later

package threadsmeow

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"time"

	"github.com/google/go-querystring/query"
	"github.com/rs/zerolog"
	"go.mau.fi/util/random"

	"go.mau.fi/mautrix-meta/pkg/messagix/graphql"
	"go.mau.fi/mautrix-meta/pkg/messagix/httpclient"
	"go.mau.fi/mautrix-meta/pkg/messagix/types"
)

// gqlDoc is a persisted Relay query of threads.com. Doc IDs rotate when
// Threads ships a new web build; re-capture them from the site when calls
// start failing with "invalid doc".
type gqlDoc struct {
	Name      string
	DocID     string
	Providers []string
}

func pv(name string) string {
	return "__relay_internal__pv__" + name + "relayprovider"
}

// Relay provider variables, set as the web app sets them.
var providerValues = map[string]bool{
	"BarcelonaIsMicgThreadOffProxyEnabled":          false,
	"BarcelonaMessagesHasLiveChatMessaging":         true,
	"BarcelonaHasWebFavicons":                       false,
	"BarcelonaHasLiveChatHostlessUI":                true,
	"BarcelonaLiveChatHasHostingTips":               false,
	"BarcelonaLiveChatHasPostChatUpsell":            true,
	"BarcelonaMessagesHasFastFollows":               false,
	"BarcelonaMessagesHasLiveChatQnA":               true,
	"BarcelonaMessagesHasSnippetUnreadMessageCount": false,
	"BarcelonaHasInboxLiveChatCreation":             false,
	"BarcelonaHasLiveChatsInboxTab":                 false,
	"BarcelonaMessagingHasMetaAIBot":                false,
}

var (
	threadListProviders = []string{
		"BarcelonaIsMicgThreadOffProxyEnabled",
		"BarcelonaMessagesHasLiveChatMessaging",
		"BarcelonaHasWebFavicons",
		"BarcelonaHasLiveChatHostlessUI",
		"BarcelonaLiveChatHasHostingTips",
		"BarcelonaLiveChatHasPostChatUpsell",
		"BarcelonaMessagesHasFastFollows",
		"BarcelonaMessagesHasLiveChatQnA",
		"BarcelonaMessagesHasSnippetUnreadMessageCount",
	}
	mailboxProviders = append(append([]string{}, threadListProviders...),
		"BarcelonaHasInboxLiveChatCreation",
		"BarcelonaHasLiveChatsInboxTab",
	)
	messageListProviders = []string{
		"BarcelonaIsMicgThreadOffProxyEnabled",
		"BarcelonaMessagesHasLiveChatMessaging",
		"BarcelonaMessagesHasLiveChatQnA",
		"BarcelonaHasWebFavicons",
		"BarcelonaHasLiveChatHostlessUI",
		"BarcelonaMessagingHasMetaAIBot",
		"BarcelonaMessagesHasFastFollows",
		"BarcelonaLiveChatHasHostingTips",
		"BarcelonaLiveChatHasPostChatUpsell",
	}
	sendProviders = []string{"BarcelonaMessagesHasLiveChatQnA"}
)

var (
	docSetupMailbox       = gqlDoc{"BarcelonaMessagesSetup_MailboxQuery", "29191630043766217", mailboxProviders}
	docThreadListMailbox  = gqlDoc{"BarcelonaMessagesThreadListMailboxQuery", "28768513806160486", mailboxProviders}
	docThreadListPaginate = gqlDoc{"BarcelonaMessagesThreadListPaginationQuery", "29722313227386309", threadListProviders}
	docMessageList        = gqlDoc{"BarcelonaMessageListContainerQuery", "29808195575433455", messageListProviders}
	docMessagePaginate    = gqlDoc{"BarcelonaMessageListPaginationQuery", "29210325355305207", messageListProviders}
	docSendText           = gqlDoc{"WmiSlideTextMessageMutation", "30253349034253235", sendProviders}
	docSendMedia          = gqlDoc{"WmiSlideMediaMessageMutation", "28954611514221460", sendProviders}
	docSetReaction        = gqlDoc{"WmiSlideSetReactionMutation", "30181807461409156", nil}
	docRemoveReaction     = gqlDoc{"WmiSlideRemoveReactionMutation", "39784047317877706", nil}
	docEditMessage        = gqlDoc{"WmiSlideEditMessageMutation", "28882470164713864", nil}
	docUnsendMessage      = gqlDoc{"WmiSlideUnsendForEveryoneMessageMutation", "29219538821013908", nil}
	docMarkRead           = gqlDoc{"WmiSlideThreadMutationsMarkReadMutation", "28922846890740640", nil}
	docTyping             = gqlDoc{"WmiSlidePublishTypingIndicatorMutation", "29129012240068718", nil}
)

// prevalidatedDeltaDocID is the delta query the sync stream runs server-side.
const prevalidatedDeltaDocID = "29304270712600757"

func (c *Client) makeGraphQLRequestRaw(ctx context.Context, doc gqlDoc, variables map[string]any) ([]byte, error) {
	if variables == nil {
		variables = map[string]any{}
	}
	for _, name := range doc.Providers {
		variables[pv(name)] = providerValues[name]
	}
	vBytes, err := json.Marshal(variables)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal variables: %w", err)
	}
	payload := c.http.NewHTTPQuery()
	// threads.com doesn't send the Instagram-only __d and __jssesw fields.
	payload.D = ""
	payload.Jssesw = ""
	if viewer := c.viewer.Load(); viewer != nil {
		payload.Av = viewer.FBID.String()
	}
	payload.Crn = routeName
	payload.FbAPICallerClass = "RelayModern"
	payload.FbAPIReqFriendlyName = doc.Name
	payload.Variables = string(vBytes)
	payload.ServerTimestamps = "true"
	payload.DocID = doc.DocID
	form, err := query.Values(payload)
	if err != nil {
		return nil, err
	}

	headers := c.http.BuildHeaders(true, false)
	headers.Set("x-fb-friendly-name", doc.Name)
	headers.Set("sec-fetch-dest", "empty")
	headers.Set("sec-fetch-mode", "cors")
	headers.Set("sec-fetch-site", "same-origin")
	headers.Set("origin", c.GetEndpoint("base_url"))
	headers.Set("referer", c.GetEndpoint("messages"))

	resp, respData, err := c.http.MakeRequest(ctx, c.GetEndpoint("graphql"), "POST", headers, []byte(form.Encode()), types.FORM)
	if resp != nil {
		c.cookies.UpdateFromResponse(resp)
	}
	if err != nil {
		return nil, err
	}
	return bytes.TrimPrefix(respData, httpclient.AntiJSPrefix), nil
}

func makeGraphQLRequest[T any](ctx context.Context, c *Client, doc gqlDoc, variables map[string]any, allowReload bool) (resp T, err error) {
	if c == nil {
		err = ErrClientIsNil
		return
	}
	respData, err := c.makeGraphQLRequestRaw(ctx, doc, variables)
	if err != nil {
		c.checkResponseError(err)
		return
	}
	var wrapped graphql.Response[T]
	// Only the first JSON value is read; Relay may append incremental payloads.
	if err = json.NewDecoder(bytes.NewReader(respData)).Decode(&wrapped); err != nil {
		err = fmt.Errorf("failed to parse %s response: %w", doc.Name, err)
		return
	}
	if wrapped.AsError() != nil {
		zerolog.Ctx(ctx).Warn().
			Str("graphql_method", doc.Name).
			Int("error_code", wrapped.ErrorCode).
			Str("error_summary", wrapped.ErrorSummary).
			Any("graphql_errors", wrapped.Errors).
			Msg("GraphQL request returned an error")
	}
	if allowReload && wrapped.ErrorCode == types.ErrPleaseReloadPage.ErrorCode {
		didReload, reloadErr := c.ReloadIndex(context.WithoutCancel(ctx))
		if reloadErr != nil {
			zerolog.Ctx(ctx).Err(reloadErr).Msg("Failed to reload page to retry GraphQL request")
			c.checkResponseError(reloadErr)
		} else if didReload {
			return makeGraphQLRequest[T](ctx, c, doc, variables, false)
		}
	}
	return wrapped.Data, wrapped.AsError()
}

// GenerateOTID makes an offline threading ID like the web client does.
func GenerateOTID() string {
	ts := time.Now().UnixMilli()
	r := random.Bytes(4)
	low := int64(r[0])<<14 | int64(r[1])<<6 | int64(r[2]>>2)
	return strconv.FormatInt(ts<<22|(low&0x3fffff), 10)
}

// GetSeqIDMailbox fetches the sync position (the iris sequence ID).
func (c *Client) GetSeqIDMailbox(ctx context.Context) (*mailboxResponse, error) {
	return makeGraphQLRequest[*mailboxResponse](ctx, c, docSetupMailbox, map[string]any{
		"device_id_for_iris_subscription": c.getDeviceID(),
	}, true)
}

// Folder is a thread list folder.
type Folder string

const (
	FolderInbox   Folder = "INBOX"
	FolderPending Folder = "PENDING"
)

// GetThreadList fetches the first page of a folder.
func (c *Client) GetThreadList(ctx context.Context, folder Folder) (*Mailbox, error) {
	resp, err := makeGraphQLRequest[*mailboxResponse](ctx, c, docThreadListMailbox, map[string]any{
		"device_id_for_iris_subscription": c.getDeviceID(),
		"folder":                          string(folder),
		"is_filtered":                     false,
		"is_live_chats":                   false,
		"is_unfiltered":                   true,
		"live_chat_states":                []string{},
		"tags":                            []string{},
	}, true)
	if err != nil {
		return nil, err
	} else if resp == nil || resp.Mailbox == nil {
		return nil, ErrMailboxMissing
	}
	return resp.Mailbox, nil
}

// PaginateThreadList fetches the threads after a cursor.
func (c *Client) PaginateThreadList(ctx context.Context, mailboxID string, folder Folder, after string, count int) (*Mailbox, error) {
	resp, err := makeGraphQLRequest[*mailboxResponse](ctx, c, docThreadListPaginate, map[string]any{
		"after":  after,
		"before": nil,
		"first":  count,
		"folder": string(folder),
		"last":   nil,
		"id":     mailboxID,
	}, true)
	if err != nil {
		return nil, err
	} else if resp == nil || resp.FetchMailbox == nil {
		return nil, ErrMailboxMissing
	}
	return resp.FetchMailbox, nil
}

// GetThread fetches a thread with its info, members and latest messages
// (newest first).
func (c *Client) GetThread(ctx context.Context, threadFBID string) (*Thread, error) {
	resp, err := makeGraphQLRequest[*threadResponse](ctx, c, docMessageList, map[string]any{
		"min_uq_seq_id": 0,
		"thread_fbid":   threadFBID,
	}, true)
	if resp != nil && resp.Thread != nil {
		if err != nil {
			zerolog.Ctx(ctx).Warn().Err(err).Msg("Thread response contained errors, ignoring")
		}
		return resp.Thread, nil
	} else if err != nil {
		return nil, err
	}
	return nil, fmt.Errorf("thread missing from response")
}

// GetOlderMessages fetches messages older than the cursor (newest first).
func (c *Client) GetOlderMessages(ctx context.Context, threadFBID, after string, count int) (*MessageConnection, error) {
	resp, err := makeGraphQLRequest[*threadResponse](ctx, c, docMessagePaginate, map[string]any{
		"after":          after,
		"before":         nil,
		"first":          count,
		"has_live_chats": false,
		"id":             threadFBID,
		"last":           nil,
	}, true)
	if resp != nil && resp.FetchThread != nil && resp.FetchThread.Messages != nil {
		if err != nil {
			zerolog.Ctx(ctx).Warn().Err(err).Msg("Message page contained errors, ignoring")
		}
		return resp.FetchThread.Messages, nil
	} else if err != nil {
		return nil, err
	}
	return nil, fmt.Errorf("messages missing from response")
}

type sendTextResponse struct {
	Message *Message `json:"send_slide_text_message"`
}

type sendMediaResponse struct {
	Message *Message `json:"send_slide_media_message"`
}

type sensitiveString struct {
	Value string `json:"sensitive_string_value"`
}

// SendTextParams are the inputs of a text message.
type SendTextParams struct {
	ThreadFBID         string
	Text               string
	OfflineThreadingID string
	ReplyToMessageID   string
}

// SendText sends a text message and returns the created message, if the
// response contained it.
func (c *Client) SendText(ctx context.Context, params SendTextParams) (*Message, error) {
	var replyTo any
	if params.ReplyToMessageID != "" {
		replyTo = params.ReplyToMessageID
	}
	resp, err := makeGraphQLRequest[*sendTextResponse](ctx, c, docSendText, map[string]any{
		"text_body":             sensitiveString{params.Text},
		"recipient_fbids":       nil,
		"thread_fbid":           params.ThreadFBID,
		"offline_threading_id":  params.OfflineThreadingID,
		"replied_to_message_id": replyTo,
		"forwarded_message_id":  nil,
		"send_silently":         false,
		"mentioned_users":       nil,
		"logging_data":          nil,
	}, true)
	if err != nil {
		return nil, err
	}
	if resp == nil {
		return nil, nil
	}
	return resp.Message, nil
}

// Attachment types of WmiSlideMediaMessageMutation.
const (
	MediaTypeImage    = 2
	MediaTypeAnimated = 3
	MediaTypeVideo    = 4
)

// SendMediaParams are the inputs of a media message.
type SendMediaParams struct {
	ThreadFBID         string
	MediaFBID          string
	AttachmentType     int
	OfflineThreadingID string
	ReplyToMessageID   string
}

// SendMedia sends media that was uploaded with UploadMedia.
func (c *Client) SendMedia(ctx context.Context, params SendMediaParams) (*Message, error) {
	var replyTo any
	if params.ReplyToMessageID != "" {
		replyTo = params.ReplyToMessageID
	}
	resp, err := makeGraphQLRequest[*sendMediaResponse](ctx, c, docSendMedia, map[string]any{
		"logging_data": nil,
		"media": map[string]any{
			"attachment_type": params.AttachmentType,
			"media_fbid":      params.MediaFBID,
		},
		"offline_threading_id":  params.OfflineThreadingID,
		"replied_to_message_id": replyTo,
		"thread_fbid":           params.ThreadFBID,
	}, true)
	if err != nil {
		return nil, err
	}
	if resp == nil {
		return nil, nil
	}
	return resp.Message, nil
}

// SetReaction adds or replaces this account's reaction on a message.
func (c *Client) SetReaction(ctx context.Context, messageID, emoji string) error {
	_, err := makeGraphQLRequest[json.RawMessage](ctx, c, docSetReaction, map[string]any{
		"message_id":           messageID,
		"offline_threading_id": GenerateOTID(),
		"reaction":             emoji,
		"logging_data":         nil,
	}, true)
	return err
}

// RemoveReaction removes this account's reaction from a message.
func (c *Client) RemoveReaction(ctx context.Context, messageID string) error {
	_, err := makeGraphQLRequest[json.RawMessage](ctx, c, docRemoveReaction, map[string]any{
		"message_id":           messageID,
		"offline_threading_id": GenerateOTID(),
		"logging_data":         nil,
	}, true)
	return err
}

// EditMessage replaces the text of one of this account's messages.
func (c *Client) EditMessage(ctx context.Context, messageID, newText string) error {
	_, err := makeGraphQLRequest[json.RawMessage](ctx, c, docEditMessage, map[string]any{
		"logging_data":         nil,
		"message_id":           messageID,
		"new_text_body":        sensitiveString{newText},
		"offline_threading_id": GenerateOTID(),
	}, true)
	return err
}

// UnsendMessage deletes one of this account's messages for everyone.
func (c *Client) UnsendMessage(ctx context.Context, messageID string) error {
	_, err := makeGraphQLRequest[json.RawMessage](ctx, c, docUnsendMessage, map[string]any{
		"message_id":           messageID,
		"offline_threading_id": GenerateOTID(),
	}, true)
	return err
}

// MarkRead marks a thread read up to the given time.
func (c *Client) MarkRead(ctx context.Context, threadFBID string, ts time.Time) error {
	_, err := makeGraphQLRequest[json.RawMessage](ctx, c, docMarkRead, map[string]any{
		"thread_fbid":  threadFBID,
		"timestamp_ms": ts.UnixMilli(),
	}, true)
	return err
}

// SetTyping sends or clears the typing indicator.
func (c *Client) SetTyping(ctx context.Context, threadFBID string, typing bool) error {
	status := 0
	if typing {
		status = 1
	}
	_, err := makeGraphQLRequest[json.RawMessage](ctx, c, docTyping, map[string]any{
		"activity_status": status,
		"thread_id":       threadFBID,
		"ttl":             400,
	}, false)
	return err
}
