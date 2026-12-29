package automation

import (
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

func TestCronSteppedWildcardsUseORSemantics(t *testing.T) {
	after := time.Date(2026, 12, 17, 0, 0, 0, 0, time.UTC) // Thursday
	wantMonday := time.Date(2026, 12, 21, 0, 0, 0, 0, time.UTC)

	cases := []struct {
		expr string
		want time.Time
	}{
		{"0 0 */1 * 1", wantMonday},
		{"0 0 1 * */1", time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)},
	}
	for _, tc := range cases {
		schedule, err := ParseCron(tc.expr, "UTC")
		if err != nil {
			t.Fatalf("ParseCron(%q): %v", tc.expr, err)
		}
		got, ok := schedule.Next(after)
		if !ok {
			t.Fatalf("ParseCron(%q) returned no next firing", tc.expr)
		}
		if !got.Equal(tc.want) {
			t.Errorf("ParseCron(%q) next firing = %s, want %s", tc.expr, got, tc.want)
		}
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
