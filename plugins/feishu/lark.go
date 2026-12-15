package feishu

import (
	"context"
	"encoding/json"
	"fmt"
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
	client := lark.NewClient(appID, appSecret, lark.WithOpenBaseUrl(domain), lark.WithLogger(quiet{}), lark.WithReqTimeout(15*time.Second))
	return larkOps{client}, larkTransport{appID: appID, appSecret: appSecret, domain: domain}
}

// quiet drops the SDK's log lines: they can carry connection URLs with tickets in them, and
// message bodies.
type quiet struct{}

func (quiet) Debug(context.Context, ...interface{}) {}
func (quiet) Info(context.Context, ...interface{})  {}
func (quiet) Warn(context.Context, ...interface{})  {}
func (quiet) Error(context.Context, ...interface{}) {}

type larkOps struct{ client *lark.Client }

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

func (o larkOps) ReplyCard(ctx context.Context, messageID string, inThread bool, card, uuid string) (string, error) {
	resp, err := o.client.Im.V1.Message.Reply(ctx, larkim.NewReplyMessageReqBuilder().MessageId(messageID).
		Body(larkim.NewReplyMessageReqBodyBuilder().MsgType("interactive").Content(card).ReplyInThread(inThread).Uuid(uuid).Build()).Build())
	if err != nil {
		return "", err
	}
	if !resp.Success() || resp.Data == nil || resp.Data.MessageId == nil {
		return "", larkError("send the card", resp.ApiResp, resp.CodeError)
	}
	return *resp.Data.MessageId, nil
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

// larkError tells Feishu's "no" from Feishu being busy. A server error or a rate limit
// (99991400 for the app, 230020 for one message) passes; every other code is an answer about
// this message or this card, and asking again gets the same one.
func larkError(what string, resp *larkcore.ApiResp, code larkcore.CodeError) error {
	err := fmt.Errorf("Feishu did not %s (code %d: %s)", what, code.Code, code.Msg)
	if (resp != nil && resp.StatusCode >= 500) || code.Code == 99991400 || code.Code == 230020 {
		return err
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
		m := Message{
			TenantKey:    e.TenantKey(),
			SenderType:   deref(sender.SenderType),
			SenderTenant: deref(sender.TenantKey),
			MessageID:    deref(msg.MessageId),
			RootID:       deref(msg.RootId),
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
