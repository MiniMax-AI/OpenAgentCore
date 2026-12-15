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

// InboundChannelEvent is the normalized representation of channel ingress.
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
