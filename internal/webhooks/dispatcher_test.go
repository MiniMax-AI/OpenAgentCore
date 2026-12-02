package webhooks

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MiniMax-AI/OpenAgentCore/internal/contracts"
	"github.com/MiniMax-AI/OpenAgentCore/internal/store"
)

func openWebhookScratchDB(t *testing.T) *sql.DB {
	t.Helper()
	adminDSN := os.Getenv("OAC_TEST_MYSQL_DSN")
	if adminDSN == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			t.Fatal(err)
		}
		pwBytes, err := os.ReadFile(filepath.Join(home, ".config", "openagentcore", "mysql-test.pw"))
		if err != nil {
			t.Fatalf("read mysql password: %v", err)
		}
		adminDSN = fmt.Sprintf("root:%s@tcp(127.0.0.1:33306)/?parseTime=true&multiStatements=true", strings.TrimSpace(string(pwBytes)))
	}
	adminDB, err := store.OpenMySQL(context.Background(), adminDSN)
	if err != nil {
		t.Fatalf("open mysql admin: %v", err)
	}
	dbName := "oac_wh_" + strings.ToLower(strings.ReplaceAll(strings.ReplaceAll(t.Name(), "/", "_"), "-", "_"))
	if len(dbName) > 48 {
		dbName = dbName[:48]
	}
	ctx := context.Background()
	if _, err := adminDB.ExecContext(ctx, "DROP DATABASE IF EXISTS `"+dbName+"`"); err != nil {
		t.Fatal(err)
	}
	if _, err := adminDB.ExecContext(ctx, "CREATE DATABASE `"+dbName+"` CHARACTER SET utf8mb4 COLLATE utf8mb4_bin"); err != nil {
		t.Fatal(err)
	}
	_ = adminDB.Close()

	base, query, _ := strings.Cut(adminDSN, "?")
	slash := strings.LastIndex(base, "/")
	dbDSN := base[:slash+1] + dbName
	if query != "" {
		dbDSN += "?" + query
	}
	db, err := store.OpenMySQL(context.Background(), dbDSN)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.ApplySchema(ctx, db); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = db.Close()
		if adb, err := store.OpenMySQL(context.Background(), adminDSN); err == nil {
			_, _ = adb.ExecContext(context.Background(), "DROP DATABASE IF EXISTS `"+dbName+"`")
			_ = adb.Close()
		}
	})
	return db
}

func TestDispatcherStandardWebhookSigningRetriesAndCircuitBreaker(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	db := openWebhookScratchDB(t)
	mk := sha256.Sum256([]byte("wh-test-master-key-32-bytes-1234"))
	endpoints, err := store.NewWebhookEndpointStore(db, mk[:])
	if err != nil {
		t.Fatalf("NewWebhookEndpointStore: %v", err)
	}
	outbox := store.NewOutboxStore(db)
	vaults, err := store.NewVaultStore(db, mk[:], nil)
	if err != nil {
		t.Fatalf("NewVaultStore: %v", err)
	}
	vaults.SetOutbox(outbox)

	var mu sync.Mutex
	type delivery struct {
		id, ts, sig string
		body        []byte
	}
	var got []delivery
	var failFirst atomic.Bool
	failFirst.Store(true)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if failFirst.Swap(false) {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		mu.Lock()
		got = append(got, delivery{
			id:   r.Header.Get(contracts.HeaderWebhookID),
			ts:   r.Header.Get(contracts.HeaderWebhookTimestamp),
			sig:  r.Header.Get(contracts.HeaderWebhookSignature),
			body: body,
		})
		mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	var fakeClock atomic.Int64
	fakeClock.Store(1763800000_000)

	disp := NewDispatcher(outbox, endpoints, Config{
		AllowPrivateIPs: true,
		PollInterval:    30 * time.Millisecond,
		Clock:           func() int64 { return fakeClock.Load() },
	})

	ep, plainSecret, err := endpoints.Create(ctx, "grp_1", srv.URL, "primary", []string{"vault.created"}, "")
	if err != nil {
		t.Fatalf("Create endpoint: %v", err)
	}
	keyBytes, err := store.DecodeWebhookSecret(plainSecret)
	if err != nil {
		t.Fatalf("DecodeWebhookSecret: %v", err)
	}

	if _, err := vaults.CreateVault(ctx, "grp_1", "v1", nil); err != nil {
		t.Fatalf("CreateVault: %v", err)
	}

	// Attempt 1 fails (500) -> rescheduled
	n := disp.DrainDueOnce(ctx, contracts.OutboxTopicCMAWebhook, 10)
	if n != 1 {
		t.Fatalf("expected 1 claimed row on attempt 1, got %d", n)
	}
	// Advance clock past backoff & re-drain (fresh timestamp!)
	fakeClock.Add(5000)
	// Update next_retry_at via fake clock inside outbox? OutboxStore uses DB clock in DrainDueOnce unless clock set.
	// Reset next_retry_at to 0 cleanly to simulate timer due deterministically:
	_, _ = db.ExecContext(ctx, `UPDATE outbox SET next_retry_at = 0`)
	n2 := disp.DrainDueOnce(ctx, contracts.OutboxTopicCMAWebhook, 10)
	if n2 != 1 {
		t.Fatalf("expected 1 claimed row on attempt 2, got %d", n2)
	}

	// Row must be deleted on 204 ACK
	var remain int
	_ = db.QueryRowContext(ctx, `SELECT COUNT(*) FROM outbox`).Scan(&remain)
	if remain != 0 {
		t.Fatalf("expected 0 outbox rows after 2xx ACK, got %d", remain)
	}

	mu.Lock()
	if len(got) != 1 {
		mu.Unlock()
		t.Fatalf("expected 1 successful delivery, got %d", len(got))
	}
	d := got[0]
	mu.Unlock()

	var tsInt int64
	if _, err := fmt.Sscanf(d.ts, "%d", &tsInt); err != nil {
		t.Fatalf("parse webhook-timestamp %q: %v", d.ts, err)
	}
	wantSig := SignStandardWebhook(d.id, tsInt, d.body, keyBytes)
	if d.sig != wantSig {
		t.Fatalf("signature mismatch: got %q want %q", d.sig, wantSig)
	}
	if !strings.Contains(string(d.body), `"vault.created"`) {
		t.Fatalf("unexpected webhook body: %s", d.body)
	}

	// 2. Test 3xx redirect auto-disables endpoint with disabled_reason="redirect_3xx"
	redirSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "https://example.com/other", http.StatusFound)
	}))
	defer redirSrv.Close()
	if _, err := endpoints.Update(ctx, "grp_1", ep.EndpointID, &redirSrv.URL, nil, nil, false, nil); err != nil {
		t.Fatalf("Update endpoint: %v", err)
	}
	if _, err := vaults.CreateVault(ctx, "grp_1", "v2", nil); err != nil {
		t.Fatalf("CreateVault 2: %v", err)
	}
	disp.DrainDueOnce(ctx, contracts.OutboxTopicCMAWebhook, 10)
	epAfterRedir, _ := endpoints.Get(ctx, "grp_1", ep.EndpointID)
	if epAfterRedir.Status != contracts.WebhookStatusDisabled || epAfterRedir.DisabledReason != "redirect_3xx" {
		t.Fatalf("expected disabled redirect_3xx, got %+v", epAfterRedir)
	}

	// 3. Test SSRF blocks 127.0.0.1 when AllowPrivateIPs=false & auto-disables with ssrf_blocked
	enabledStr := contracts.WebhookStatusEnabled
	_, _ = endpoints.Update(ctx, "grp_1", ep.EndpointID, &srv.URL, nil, nil, false, &enabledStr)
	strictDisp := NewDispatcher(outbox, endpoints, Config{AllowPrivateIPs: false})
	if _, err := vaults.CreateVault(ctx, "grp_1", "v3", nil); err != nil {
		t.Fatalf("CreateVault 3: %v", err)
	}
	strictDisp.DrainDueOnce(ctx, contracts.OutboxTopicCMAWebhook, 10)
	epAfterSSRF, _ := endpoints.Get(ctx, "grp_1", ep.EndpointID)
	if epAfterSSRF.Status != contracts.WebhookStatusDisabled || epAfterSSRF.DisabledReason != "ssrf_blocked" {
		t.Fatalf("expected disabled ssrf_blocked, got %+v", epAfterSSRF)
	}
}

func TestDispatcherUsageReportDLQ(t *testing.T) {
	ctx := context.Background()
	db := openWebhookScratchDB(t)
	mk := sha256.Sum256([]byte("wh-usage-master-key-32-bytes-123"))
	endpoints, _ := store.NewWebhookEndpointStore(db, mk[:])
	outbox := store.NewOutboxStore(db)
	segs := store.NewUsageSegmentStore(db)
	segs.SetOutbox(outbox)

	var calls atomic.Int32
	disp := NewDispatcher(outbox, endpoints, Config{
		UsageExporter: UsageExporterFunc(func(ctx context.Context, payload store.UsageOutboxPayload) error {
			calls.Add(1)
			return fmt.Errorf("downstream down")
		}),
	})
	if _, err := segs.OpenOrRolloverSegment(ctx, "grp_u", "sess_u", "standard", false, 0); err != nil {
		t.Fatalf("TouchRunningSegment: %v", err)
	}
	if _, err := segs.CloseOpenSegment(ctx, "sess_u", "idle", 0); err != nil {
		t.Fatalf("CloseOpenSegment: %v", err)
	}
	for i := 0; i < defaultUsageMaxAttempts; i++ {
		_, _ = db.ExecContext(ctx, `UPDATE outbox SET next_retry_at = 0`)
		if disp.DrainDueOnce(ctx, contracts.OutboxTopicUsageReport, 10) == 0 {
			t.Fatalf("expected claim on attempt %d", i+1)
		}
	}
	if calls.Load() != int32(defaultUsageMaxAttempts) {
		t.Fatalf("expected %d attempts, got %d", defaultUsageMaxAttempts, calls.Load())
	}
	var status int
	if err := db.QueryRowContext(ctx, `SELECT status FROM outbox WHERE topic = 'usage.report'`).Scan(&status); err != nil || status != 2 {
		t.Fatalf("expected usage.report DLQ status=2, got status=%d err=%v", status, err)
	}
}
