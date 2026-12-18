package feishu

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strconv"
	"time"

	lark "github.com/larksuite/oapi-sdk-go/v3"
	larkcore "github.com/larksuite/oapi-sdk-go/v3/core"
	larkevent "github.com/larksuite/oapi-sdk-go/v3/event"
	"github.com/larksuite/oapi-sdk-go/v3/event/dispatcher"
	larkim "github.com/larksuite/oapi-sdk-go/v3/service/im/v1"
	larkws "github.com/larksuite/oapi-sdk-go/v3/ws"
)

// larkConnect is the real Feishu: the official SDK does the tenant tokens, the API calls and
// the long connection, so the bot needs no public callback address.
func larkConnect(appID, appSecret, brand string) (Operations, Transport) {
	domain := lark.FeishuBaseUrl
	if brand == "lark" {
		domain = lark.LarkBaseUrl
	}
	client := func(timeout time.Duration) *lark.Client {
		return lark.NewClient(appID, appSecret, lark.WithOpenBaseUrl(domain), lark.WithLogger(quiet{}), lark.WithReqTimeout(timeout))
	}
	// A download may be 100 MB, which does not fit the time an API call gets.
	return larkOps{client(15 * time.Second), client(5 * time.Minute), appID, appSecret}, larkTransport{appID: appID, appSecret: appSecret, domain: domain}
}

// quiet drops the SDK's log lines: they can carry connection URLs with tickets in them, and
// message bodies.
type quiet struct{}

func (quiet) Debug(context.Context, ...interface{}) {}
func (quiet) Info(context.Context, ...interface{})  {}
func (quiet) Warn(context.Context, ...interface{})  {}
func (quiet) Error(context.Context, ...interface{}) {}

type larkOps struct {
	client, downloads *lark.Client
	appID, appSecret  string
}

func (o larkOps) TenantToken(ctx context.Context) (string, error) {
	resp, err := o.client.GetTenantAccessTokenBySelfBuiltApp(ctx, &larkcore.SelfBuiltTenantAccessTokenReq{AppID: o.appID, AppSecret: o.appSecret})
	if err != nil {
		return "", err
	}
	if resp.Code != 0 || resp.TenantAccessToken == "" {
		return "", fmt.Errorf("code %d: %s", resp.Code, resp.Msg)
	}
	return resp.TenantAccessToken, nil
}

func (o larkOps) BotInfo(ctx context.Context) (string, string, error) {
	resp, err := o.client.Get(ctx, "/open-apis/bot/v3/info", nil, larkcore.AccessTokenTypeTenant)
	if err != nil {
		return "", "", err
	}
	var out struct {
		Code int    `json:"code"`
		Msg  string `json:"msg"`
		Bot  struct {
			Name   string `json:"app_name"`
			OpenID string `json:"open_id"`
		} `json:"bot"`
	}
	if err := json.Unmarshal(resp.RawBody, &out); err != nil || out.Code != 0 || out.Bot.OpenID == "" {
		return "", "", fmt.Errorf("Feishu did not say who the bot is (code %d: %s)", out.Code, out.Msg)
	}
	return out.Bot.Name, out.Bot.OpenID, nil
}

func (o larkOps) ReplyCard(ctx context.Context, messageID string, inThread bool, card, uuid string) (string, string, error) {
	return o.reply(ctx, messageID, inThread, "interactive", card, uuid)
}

func (o larkOps) ReplyText(ctx context.Context, root, text, uuid string) (string, error) {
	id, _, err := o.reply(ctx, root, true, "text", toJSON(map[string]string{"text": text}), uuid)
	return id, err
}

func (o larkOps) reply(ctx context.Context, messageID string, inThread bool, kind, content, uuid string) (string, string, error) {
	resp, err := o.client.Im.V1.Message.Reply(ctx, larkim.NewReplyMessageReqBuilder().MessageId(messageID).
		Body(larkim.NewReplyMessageReqBodyBuilder().MsgType(kind).Content(content).ReplyInThread(inThread).Uuid(uuid).Build()).Build())
	if err != nil {
		return "", "", err
	}
	if !resp.Success() || resp.Data == nil || resp.Data.MessageId == nil {
		return "", "", larkError("send the reply", resp.ApiResp, resp.CodeError)
	}
	return *resp.Data.MessageId, deref(resp.Data.ThreadId), nil
}

func (o larkOps) UpdateCard(ctx context.Context, messageID, card string) error {
	resp, err := o.client.Im.V1.Message.Patch(ctx, larkim.NewPatchMessageReqBuilder().MessageId(messageID).
		Body(larkim.NewPatchMessageReqBodyBuilder().Content(card).Build()).Build())
	if err != nil {
		return err
	}
	if !resp.Success() {
		return larkError("update the card", resp.ApiResp, resp.CodeError)
	}
	return nil
}

func (o larkOps) Fetch(ctx context.Context, messageID string) (Message, error) {
	resp, err := o.client.Im.V1.Message.Get(ctx, larkim.NewGetMessageReqBuilder().MessageId(messageID).Build())
	if err != nil {
		return Message{}, err
	}
	if !resp.Success() || resp.Data == nil || len(resp.Data.Items) == 0 || resp.Data.Items[0] == nil {
		return Message{}, larkError("return the message", resp.ApiResp, resp.CodeError)
	}
	// A merged forward comes with the messages inside it; the first item is the message itself.
	item := resp.Data.Items[0]
	if item.Deleted != nil && *item.Deleted {
		return Message{}, fmt.Errorf("%w: the message was recalled", ErrRefused)
	}
	m := Message{MessageID: messageID, ParentID: deref(item.ParentId), Kind: deref(item.MsgType)}
	if item.Body != nil {
		m.Content = deref(item.Body.Content)
	}
	if item.Sender != nil {
		m.SenderID, m.SenderType = deref(item.Sender.Id), deref(item.Sender.SenderType)
	}
	for _, mention := range item.Mentions {
		if mention != nil {
			m.Mentions = append(m.Mentions, Mention{Key: deref(mention.Key), OpenID: deref(mention.Id), Name: deref(mention.Name)})
		}
	}
	return m, nil
}

func (o larkOps) Resource(ctx context.Context, messageID, key, kind string) ([]byte, error) {
	resp, err := o.downloads.Im.V1.MessageResource.Get(ctx, larkim.NewGetMessageResourceReqBuilder().MessageId(messageID).FileKey(key).Type(kind).Build())
	if err != nil {
		return nil, err
	}
	if !resp.Success() || resp.File == nil {
		return nil, larkError("hand over the "+kind, resp.ApiResp, resp.CodeError)
	}
	return io.ReadAll(resp.File)
}

// larkError tells Feishu's "no" from Feishu being busy. A server error or a rate limit
// (99991400 for the app, 230020 for one message) passes; every other code is an answer about
// this message or this card, and asking again gets the same one. Two of them have a name:
// 234037 is a file of 100 MB or more, 99991672 and 230027 are a scope the app does not have.
func larkError(what string, resp *larkcore.ApiResp, code larkcore.CodeError) error {
	err := fmt.Errorf("Feishu did not %s (code %d: %s)", what, code.Code, code.Msg)
	switch {
	case (resp != nil && resp.StatusCode >= 500) || code.Code == 99991400 || code.Code == 230020:
		return err
	case code.Code == 234037:
		return fmt.Errorf("%w: %w", ErrTooLarge, err)
	case code.Code == 99991672 || code.Code == 230027:
		return fmt.Errorf("%w: %w", ErrNoPermission, err)
	}
	return fmt.Errorf("%w: %w", ErrRefused, err)
}

type larkTransport struct{ appID, appSecret, domain string }

func (t larkTransport) Run(ctx context.Context, handle func(context.Context, Message) error, state func(bool, error)) error {
	events := dispatcher.NewEventDispatcher("", "")
	events.InitConfig(larkevent.WithLogger(quiet{}))
	// The SDK answers Feishu only after this returns, and with a failure when it returns an
	// error, which makes Feishu send the event again.
	events.OnP2MessageReceiveV1(func(ctx context.Context, e *larkim.P2MessageReceiveV1) error {
		if e.Event == nil || e.Event.Message == nil || e.Event.Sender == nil {
			return nil
		}
		msg, sender := e.Event.Message, e.Event.Sender
		sentAt, _ := strconv.ParseInt(deref(msg.CreateTime), 10, 64)
		m := Message{
			TenantKey:    e.TenantKey(),
			SenderType:   deref(sender.SenderType),
			SenderTenant: deref(sender.TenantKey),
			MessageID:    deref(msg.MessageId),
			SentAt:       sentAt,
			RootID:       deref(msg.RootId),
			ThreadID:     deref(msg.ThreadId),
			ParentID:     deref(msg.ParentId),
			ChatID:       deref(msg.ChatId),
			ChatType:     deref(msg.ChatType),
			Kind:         deref(msg.MessageType),
			Content:      deref(msg.Content),
		}
		if sender.SenderId != nil {
			m.SenderID = deref(sender.SenderId.OpenId)
		}
		for _, mention := range msg.Mentions {
			if mention == nil {
				continue
			}
			one := Mention{Key: deref(mention.Key), Name: deref(mention.Name)}
			if mention.Id != nil {
				one.OpenID = deref(mention.Id.OpenId)
			}
			m.Mentions = append(m.Mentions, one)
		}
		return handle(ctx, m)
	})
	client := larkws.NewClient(t.appID, t.appSecret,
		larkws.WithEventHandler(events), larkws.WithDomain(t.domain), larkws.WithLogger(quiet{}),
		larkws.WithOnReady(func() { state(true, nil) }),
		larkws.WithOnReconnected(func() { state(true, nil) }),
		larkws.WithOnReconnecting(func() { state(false, nil) }),
		larkws.WithOnError(func(err error) { state(false, err) }))
	return client.Start(ctx)
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}
