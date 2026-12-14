package store

import (
	"context"
	"testing"

	"github.com/MiniMax-AI/OpenAgentCore/internal/contracts"
)

func clusterByID(t *testing.T, reg *ClusterRegistry) map[string]ClusterInstance {
	t.Helper()
	list, _, err := reg.List(context.Background())
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	out := map[string]ClusterInstance{}
	for _, in := range list {
		out[in.Role+"/"+in.ID] = in
	}
	return out
}

func TestClusterRegistryTracksLiveness(t *testing.T) {
	ctx := context.Background()
	db, _ := openScratchMySQL(t)
	reg := NewClusterRegistry(db)

	reg.Touch(ctx, ClusterRoleRunner, "runner-a", "", "host-a")
	if got := clusterByID(t, reg)["runner/runner-a"]; got.Status != "up" || got.Addr != "host-a" || got.Load != 0 {
		t.Fatalf("fresh instance: %+v", got)
	}

	// A heartbeat older than the stale window means unreachable. The second Touch lands inside
	// the heartbeat interval, so it must not reach MySQL and revive the row.
	if _, err := db.ExecContext(ctx, `UPDATE cluster_instances SET last_heartbeat_ms = last_heartbeat_ms - ?`, ClusterStaleAfterMs+5_000); err != nil {
		t.Fatal(err)
	}
	reg.Touch(ctx, ClusterRoleRunner, "runner-a", "", "host-a")
	if got := clusterByID(t, reg)["runner/runner-a"]; got.Status != "down" {
		t.Fatalf("stale instance should be down: %+v", got)
	}

	// A runner with every slot busy stops polling; an unexpired lease still proves it is alive.
	if _, err := db.ExecContext(ctx,
		`INSERT INTO run_leases (session_id, thread_id, epoch, owner, lease_until) VALUES ('sess_x', 'main', 1, 'runner-a', `+nowMsSQL+` + 60000)`); err != nil {
		t.Fatal(err)
	}
	if got := clusterByID(t, reg)["runner/runner-a"]; got.Status != "up" || got.Load != 1 {
		t.Fatalf("instance holding a lease: %+v", got)
	}

	reg.Remove(ctx, ClusterRoleRunner, "runner-a")
	if got := clusterByID(t, reg); len(got) != 0 {
		t.Fatalf("removed instance still listed: %+v", got)
	}
}

func TestQueuesRegisterTheirCallers(t *testing.T) {
	ctx := context.Background()
	db, es := openScratchMySQL(t)
	bell := NewLocalDoorbell()
	reg := NewClusterRegistry(db)
	rq := NewRunQueue(db, es, bell, RunQueueOptions{})
	rq.SetCluster(reg)
	wq := NewWorkQueue(db, es, NewSessionLog(es, SessionLogOptions{Doorbell: bell}), bell, WorkQueueOptions{})
	wq.SetCluster(reg)

	if _, err := rq.Claim(ctx, "runner-x", 60_000, 0); err != nil {
		t.Fatalf("Claim: %v", err)
	}
	if _, err := wq.Poll(ctx, "disp-x", 0, 0, 0); err != nil {
		t.Fatalf("Poll: %v", err)
	}
	remote := WithClusterPeer(ctx, "10.1.2.3")
	if _, err := wq.PollScoped(remote, "edge-x", 0, 0, 0, contracts.WorkPollScope{GroupID: "g1", EnvironmentType: "self_hosted"}); err != nil {
		t.Fatalf("PollScoped: %v", err)
	}

	got := clusterByID(t, reg)
	if in := got["runner/runner-x"]; in.Status != "up" || in.Addr != LocalHost() {
		t.Fatalf("runner not registered: %+v", got)
	}
	if in := got["dispatcher/disp-x"]; in.Status != "up" || in.Kind != "" || in.Addr != LocalHost() {
		t.Fatalf("dispatcher not registered: %+v", got)
	}
	if in := got["dispatcher/edge-x"]; in.Kind != ClusterKindEdge || in.Addr != "10.1.2.3" {
		t.Fatalf("edge dispatcher should carry its kind and peer address: %+v", got)
	}
}
