package automation

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/MiniMax-AI/OpenAgentCore/internal/webhooks"
)

// InboundChannelEvent is the normalized representation across webhook/Feishu channel ingress.
type InboundChannelEvent struct {
	EventID        string
	ChatID         string
	ThreadID       string
	CorrelationKey string
	Text           string
	ReplyTarget    map[string]any
}

// OutboundReply represents a reply posted back to the originating channel topic.
type OutboundReply struct {
	ReplyTarget    map[string]any
	SessionID      string
	Text           string
	ConsoleURL     string
	BotAccessToken string
}

// ChannelAdapter normalizes inbound events and sends outbound replies for a channel provider.
type ChannelAdapter interface {
	Provider() string
	VerifyAndParse(headers http.Header, body []byte, secret string, now time.Time) (*InboundChannelEvent, error)
	SendReply(ctx context.Context, config map[string]any, secret string, reply OutboundReply) error
}

// WebhookChannelAdapter handles generic HMAC-SHA256 webhook channels (`provider="webhook"`).
type WebhookChannelAdapter struct {
	client *http.Client
}

func NewWebhookChannelAdapter(allowPrivateIPs bool) *WebhookChannelAdapter {
	return &WebhookChannelAdapter{
		client: webhooks.NewSSRFSafeHTTPClient(allowPrivateIPs, nil, 10*time.Second),
	}
}

func (a *WebhookChannelAdapter) Provider() string { return "webhook" }

func (a *WebhookChannelAdapter) VerifyAndParse(headers http.Header, body []byte, secret string, now time.Time) (*InboundChannelEvent, error) {
	if secret != "" {
		ts := strings.TrimSpace(headers.Get("X-OAC-Timestamp"))
		sig := strings.TrimSpace(headers.Get("X-OAC-Signature"))
		if !VerifyTriggerHMAC(secret, ts, body, sig, now) {
			return nil, fmt.Errorf("invalid webhook channel HMAC signature or timestamp")
		}
	}
	var payload struct {
		EventID  string `json:"event_id"`
		ChatID   string `json:"chat_id"`
		ThreadID string `json:"thread_id"`
		Text     string `json:"text"`
		Message  string `json:"message"`
		ReplyURL string `json:"reply_url"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil, fmt.Errorf("invalid JSON payload: %w", err)
	}
	if strings.TrimSpace(payload.EventID) == "" {
		payload.EventID = strings.TrimSpace(headers.Get("X-OAC-Event-Id"))
	}
	if strings.TrimSpace(payload.EventID) == "" || strings.TrimSpace(payload.ChatID) == "" {
		return nil, fmt.Errorf("webhook channel payload requires event_id and chat_id")
	}
	text := strings.TrimSpace(payload.Text)
	if text == "" {
		text = strings.TrimSpace(payload.Message)
	}
	if text == "" {
		return nil, fmt.Errorf("webhook channel payload requires non-empty text")
	}
	chatID := strings.TrimSpace(payload.ChatID)
	eventID := strings.TrimSpace(payload.EventID)
	if len(chatID) > 128 || len(eventID) > 180 {
		return nil, fmt.Errorf("webhook channel chat_id or event_id exceeds maximum length")
	}
	tid := strings.TrimSpace(payload.ThreadID)
	if tid == "" {
		tid = chatID
	}
	if len(tid) > 120 {
		tid = tid[:120]
	}
	corrKey := chatID + "|" + tid
	if len(corrKey) > 255 {
		corrKey = corrKey[:255]
	}
	target := map[string]any{
		"chat_id":   chatID,
		"thread_id": tid,
	}
	if strings.TrimSpace(payload.ReplyURL) != "" {
		target["reply_url"] = strings.TrimSpace(payload.ReplyURL)
	}
	return &InboundChannelEvent{
		EventID:        eventID,
		ChatID:         chatID,
		ThreadID:       tid,
		CorrelationKey: corrKey,
		Text:           text,
		ReplyTarget:    target,
	}, nil
}

func (a *WebhookChannelAdapter) SendReply(ctx context.Context, config map[string]any, secret string, reply OutboundReply) error {
	targetURL, _ := reply.ReplyTarget["reply_url"].(string)
	if targetURL == "" {
		targetURL, _ = config["reply_url"].(string)
	}
	targetURL = strings.TrimSpace(targetURL)
	if targetURL == "" {
		return nil // No reply callback URL configured; consider delivery complete.
	}
	bodyBytes, err := json.Marshal(map[string]any{
		"session_id":  reply.SessionID,
		"chat_id":     reply.ReplyTarget["chat_id"],
		"thread_id":   reply.ReplyTarget["thread_id"],
		"text":        reply.Text,
		"console_url": reply.ConsoleURL,
	})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, targetURL, bytes.NewReader(bodyBytes))
	if err != nil {
		return err
	}
	ts := strconv.FormatInt(time.Now().Unix(), 10)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-OAC-Timestamp", ts)
	if secret != "" {
		req.Header.Set("X-OAC-Signature", ComputeTriggerHMAC(secret, ts, bodyBytes))
	}
	resp, err := a.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("outbound webhook channel reply returned status %d", resp.StatusCode)
	}
	return nil
}

// FeishuChannelAdapter implements Doc Section 7.9 Feishu bot event normalization and topic replies.
type FeishuChannelAdapter struct {
	client *http.Client
}

func NewFeishuChannelAdapter(allowPrivateIPs bool) *FeishuChannelAdapter {
	return &FeishuChannelAdapter{
		client: webhooks.NewSSRFSafeHTTPClient(allowPrivateIPs, nil, 10*time.Second),
	}
}

func (a *FeishuChannelAdapter) Provider() string { return "feishu" }

func (a *FeishuChannelAdapter) VerifyAndParse(headers http.Header, body []byte, secret string, now time.Time) (*InboundChannelEvent, error) {
	if secret != "" {
		// Support both OAC standard HMAC and Feishu verification headers (`X-Lark-Request-Timestamp` + `X-Lark-Signature` = sha256(ts + nonce + encryptKey + body)).
		if sig := strings.TrimSpace(headers.Get("X-OAC-Signature")); sig != "" {
			if !VerifyTriggerHMAC(secret, strings.TrimSpace(headers.Get("X-OAC-Timestamp")), body, sig, now) {
				return nil, fmt.Errorf("invalid feishu OAC HMAC signature")
			}
		} else {
			ts := strings.TrimSpace(headers.Get("X-Lark-Request-Timestamp"))
			nonce := strings.TrimSpace(headers.Get("X-Lark-Request-Nonce"))
			larkSig := strings.TrimSpace(headers.Get("X-Lark-Signature"))
			if ts == "" || larkSig == "" {
				return nil, fmt.Errorf("missing feishu verification signature headers")
			}
			tsSec, err := strconv.ParseInt(ts, 10, 64)
			if err != nil || absInt64(now.Unix()-tsSec) > 300 {
				return nil, fmt.Errorf("stale or invalid feishu timestamp")
			}
			sum := sha256.Sum256([]byte(ts + nonce + secret + string(body)))
			expected := hex.EncodeToString(sum[:])
			if !hmac.Equal([]byte(strings.ToLower(larkSig)), []byte(expected)) {
				return nil, fmt.Errorf("invalid feishu signature")
			}
		}
	}

	var envelope struct {
		Header struct {
			EventID   string `json:"event_id"`
			EventType string `json:"event_type"`
		} `json:"header"`
		Event struct {
			Message struct {
				MessageID string `json:"message_id"`
				RootID    string `json:"root_id"`
				ParentID  string `json:"parent_id"`
				ChatID    string `json:"chat_id"`
				Content   string `json:"content"`
			} `json:"message"`
		} `json:"event"`
	}
	if err := json.Unmarshal(body, &envelope); err != nil {
		return nil, fmt.Errorf("invalid feishu event JSON: %w", err)
	}
	msg := envelope.Event.Message
	eventID := strings.TrimSpace(envelope.Header.EventID)
	if eventID == "" {
		eventID = strings.TrimSpace(msg.MessageID)
	}
	chatID := strings.TrimSpace(msg.ChatID)
	if eventID == "" || chatID == "" {
		return nil, fmt.Errorf("feishu event requires event_id and chat_id")
	}
	if len(chatID) > 128 || len(eventID) > 180 {
		return nil, fmt.Errorf("feishu chat_id or event_id exceeds maximum length")
	}
	var text string
	var contentObj struct {
		Text string `json:"text"`
	}
	if json.Unmarshal([]byte(msg.Content), &contentObj) == nil && strings.TrimSpace(contentObj.Text) != "" {
		text = strings.TrimSpace(contentObj.Text)
	} else {
		text = strings.TrimSpace(msg.Content)
	}
	if text == "" {
		return nil, fmt.Errorf("feishu message content is empty")
	}
	threadID := strings.TrimSpace(msg.RootID)
	if threadID == "" {
		threadID = strings.TrimSpace(msg.MessageID)
	}
	if threadID == "" {
		threadID = chatID
	}
	if len(threadID) > 120 {
		threadID = threadID[:120]
	}
	corrKey := chatID + "|" + threadID
	if len(corrKey) > 255 {
		corrKey = corrKey[:255]
	}
	return &InboundChannelEvent{
		EventID:        eventID,
		ChatID:         chatID,
		ThreadID:       threadID,
		CorrelationKey: corrKey,
		Text:           text,
		ReplyTarget: map[string]any{
			"chat_id":    chatID,
			"thread_id":  threadID,
			"message_id": strings.TrimSpace(msg.MessageID),
		},
	}, nil
}

func (a *FeishuChannelAdapter) SendReply(ctx context.Context, config map[string]any, _ string, reply OutboundReply) error {
	apiBase, _ := config["api_base_url"].(string)
	apiBase = strings.TrimRight(strings.TrimSpace(apiBase), "/")
	if apiBase == "" {
		return nil
	}
	msgID, _ := reply.ReplyTarget["message_id"].(string)
	chatID, _ := reply.ReplyTarget["chat_id"].(string)

	text := reply.Text
	if reply.ConsoleURL != "" && !strings.Contains(text, reply.ConsoleURL) {
		if text != "" {
			text += "\n"
		}
		text += "Review required in Console: " + reply.ConsoleURL
	}
	contentJSON, _ := json.Marshal(map[string]any{"text": text})

	var targetURL string
	var payload map[string]any
	if strings.TrimSpace(msgID) != "" {
		targetURL = apiBase + "/open-apis/im/v1/messages/" + strings.TrimSpace(msgID) + "/reply"
		payload = map[string]any{
			"msg_type":        "text",
			"content":         string(contentJSON),
			"reply_in_thread": true,
		}
	} else {
		targetURL = apiBase + "/open-apis/im/v1/messages?receive_id_type=chat_id"
		payload = map[string]any{
			"receive_id": chatID,
			"msg_type":   "text",
			"content":    string(contentJSON),
		}
	}
	bodyBytes, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, targetURL, bytes.NewReader(bodyBytes))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if tok := strings.TrimSpace(reply.BotAccessToken); tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	resp, err := a.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("feishu outbound reply returned status %d", resp.StatusCode)
	}
	return nil
}

// ComputeTriggerHMAC computes `v1=<hex>` HMAC-SHA256 over `<timestamp>.<body>`.
func ComputeTriggerHMAC(secret, timestamp string, body []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(timestamp))
	mac.Write([]byte("."))
	mac.Write(body)
	return "v1=" + hex.EncodeToString(mac.Sum(nil))
}

// VerifyTriggerHMAC verifies `X-OAC-Timestamp` (±5 min) and `X-OAC-Signature` (`v1=<hex>`) in constant time.
func VerifyTriggerHMAC(secret, timestamp string, body []byte, sigHeader string, now time.Time) bool {
	if secret == "" || timestamp == "" || sigHeader == "" {
		return false
	}
	tsSec, err := strconv.ParseInt(strings.TrimSpace(timestamp), 10, 64)
	if err != nil || absInt64(now.Unix()-tsSec) > 300 {
		return false
	}
	expected := ComputeTriggerHMAC(secret, strings.TrimSpace(timestamp), body)
	return hmac.Equal([]byte(strings.ToLower(strings.TrimSpace(sigHeader))), []byte(expected))
}

func absInt64(v int64) int64 {
	if v < 0 {
		return -v
	}
	return v
}
