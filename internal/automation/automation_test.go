package automation

import (
	"net/http"
	"testing"
	"time"
)

func TestCronScheduleParsingAndTimezones(t *testing.T) {
	// Standard cron + named months/days + IANA timezone
	cs, err := ParseCron("30 9 * * mon-fri", "America/New_York")
	if err != nil {
		t.Fatalf("ParseCron: %v", err)
	}
	// Friday 2026-01-02 14:30 UTC == 09:30 EST -> next must be Monday 2026-01-05 14:30 UTC
	after := time.Date(2026, 1, 2, 14, 30, 0, 0, time.UTC)
	next3 := cs.NextN(after, 3)
	if len(next3) != 3 {
		t.Fatalf("expected 3 next times, got %d", len(next3))
	}
	if next3[0] != time.Date(2026, 1, 5, 14, 30, 0, 0, time.UTC) {
		t.Fatalf("unexpected first weekday firing: %v", next3[0])
	}

	// Impossible calendar date must fail validation (Feb 30)
	if _, err := ParseCron("0 0 30 2 *", "UTC"); err == nil {
		t.Fatal("expected error for Feb 30 impossible schedule")
	}

	// Alias + MinIntervalSeconds
	hourly, err := ParseCron("@hourly", "UTC")
	if err != nil {
		t.Fatal(err)
	}
	if minSec := hourly.MinIntervalSeconds(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)); minSec != 3600 {
		t.Fatalf("expected hourly MinIntervalSeconds=3600, got %d", minSec)
	}

	// Every minute interval check
	everyMin, err := ParseCron("* * * * *", "UTC")
	if err != nil {
		t.Fatal(err)
	}
	if minSec := everyMin.MinIntervalSeconds(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)); minSec != 60 {
		t.Fatalf("expected * * * * * MinIntervalSeconds=60, got %d", minSec)
	}
}

func TestTriggerHMACAndJitterBounds(t *testing.T) {
	secret := "whsec_trig_test_0123456789"
	now := time.Unix(1700000000, 0).UTC()
	ts := "1700000000"
	body := []byte(`{"event_id":"ev_1","text":"run report"}`)
	sig := ComputeTriggerHMAC(secret, ts, body)

	if !VerifyTriggerHMAC(secret, ts, body, sig, now) {
		t.Fatal("expected valid HMAC verification")
	}
	if VerifyTriggerHMAC(secret, ts, []byte(`{"event_id":"ev_1","text":"tampered"}`), sig, now) {
		t.Fatal("expected tampered body to fail HMAC")
	}
	// Stale timestamp (>5m old) rejected
	if VerifyTriggerHMAC(secret, ts, body, sig, now.Add(6*time.Minute)) {
		t.Fatal("expected stale timestamp to fail verification")
	}

	// Deterministic non-negative jitter within [0, 30s)
	j1 := deterministicJitterMs("auto_abc", 1700000000000, 3600)
	j2 := deterministicJitterMs("auto_abc", 1700000000000, 3600)
	if j1 != j2 || j1 < 0 || j1 >= 30_000 {
		t.Fatalf("invalid deterministic jitter: j1=%d j2=%d", j1, j2)
	}
}

func TestFeishuAndWebhookChannelAdapterParsing(t *testing.T) {
	now := time.Unix(1700000000, 0).UTC()
	secret := "chsec_feishu_abc"

	feishuAdapter := NewFeishuChannelAdapter(false)
	feishuBody := []byte(`{
		"header": {"event_id": "evt_fs_1", "event_type": "im.message.receive_v1"},
		"event": {
			"message": {
				"message_id": "om_123",
				"root_id": "om_root_1",
				"chat_id": "oc_chat_1",
				"content": "{\"text\":\"summarize yesterday sales\"}"
			}
		}
	}`)
	hdr := make(http.Header)
	hdr.Set("X-OAC-Timestamp", "1700000000")
	hdr.Set("X-OAC-Signature", ComputeTriggerHMAC(secret, "1700000000", feishuBody))
	ev, err := feishuAdapter.VerifyAndParse(hdr, feishuBody, secret, now)
	if err != nil {
		t.Fatalf("Feishu VerifyAndParse: %v", err)
	}
	if ev.ChatID != "oc_chat_1" || ev.ThreadID != "om_root_1" || ev.CorrelationKey != "oc_chat_1|om_root_1" || ev.Text != "summarize yesterday sales" {
		t.Fatalf("unexpected feishu parsed event: %+v", ev)
	}
}
