package store

import (
	"slices"
	"context"
	"database/sql"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/MiniMax-AI/OpenAgentCore/internal/contracts"
)

const (
	ClusterRoleControlPlane = "control-plane"
	ClusterRoleRunner       = "runner"
	ClusterRoleDispatcher   = "dispatcher"

	// ClusterKindEdge marks a dispatcher that polls for self-hosted environments only.
	ClusterKindEdge = "edge"

	ClusterHeartbeatInterval       = 5 * time.Second
	ClusterStaleAfterMs      int64 = 20_000
	clusterPruneAfterMs      int64 = 120_000
)

// ClusterInstance is one live or recently seen process of the deployment.
type ClusterInstance struct {
	ID              string `json:"id"`
	Role            string `json:"role"`
	Kind            string `json:"kind,omitempty"`
	Addr            string `json:"addr,omitempty"`
	Provider        string `json:"provider,omitempty"` // a dispatcher's sandbox provider
	Status          string `json:"status"`             // up | down
	Load            int    `json:"load"`   // leases the instance holds right now
	LastHeartbeatMs int64  `json:"last_heartbeat_ms"`
}

// ClusterSandbox is one session's sandbox work that has not stopped.
type ClusterSandbox struct {
	SessionID  string `json:"session_id"`
	Generation int64  `json:"generation"`
	SandboxID  string `json:"sandbox_id,omitempty"`
	State      string `json:"state"`
	Owner      string `json:"owner,omitempty"`
	UpdatedAt  int64  `json:"updated_at_ms"`
}

// ClusterRegistry keeps the cluster_instances table: every control plane, runner and
// dispatcher refreshes its own row while it is alive, and rows that stop refreshing age out.
type ClusterRegistry struct {
	db *sql.DB

	mu   sync.Mutex
	last map[string]time.Time
}

func NewClusterRegistry(db *sql.DB) *ClusterRegistry {
	return &ClusterRegistry{db: db, last: make(map[string]time.Time)}
}

type clusterPeerKey struct{}

// WithClusterPeer records the network address a request came from, so a queue poll made
// on behalf of a remote dispatcher registers that dispatcher's address instead of ours.
func WithClusterPeer(ctx context.Context, addr string) context.Context {
	return context.WithValue(ctx, clusterPeerKey{}, addr)
}

func clusterPeer(ctx context.Context) (string, bool) {
	addr, ok := ctx.Value(clusterPeerKey{}).(string)
	return addr, ok
}

// Touch refreshes one instance row. Calls for the same instance inside the heartbeat
// interval return without touching MySQL, so queue polls can call it on every iteration.
// Registration is best effort: a failed write is retried by the next call.
func (c *ClusterRegistry) Touch(ctx context.Context, role, id, kind, addr string) {
	c.touch(ctx, role, id, kind, addr, "", "")
}

// TouchDispatcher is Touch for a dispatcher, which also says which sandboxes it runs and
// where it keeps their files.
func (c *ClusterRegistry) TouchDispatcher(ctx context.Context, id string, scope contracts.WorkPollScope) {
	kind := ""
	if scope.EnvironmentType == "self_hosted" {
		kind = ClusterKindEdge
	}
	c.touch(ctx, ClusterRoleDispatcher, id, kind, clusterAddr(ctx), strings.TrimSpace(scope.Provider), strings.TrimSpace(scope.Home))
}

func (c *ClusterRegistry) touch(ctx context.Context, role, id, kind, addr, provider, home string) {
	id = strings.TrimSpace(id)
	if c == nil || c.db == nil || id == "" {
		return
	}
	key := role + "/" + id
	now := time.Now()
	c.mu.Lock()
	if t, ok := c.last[key]; ok && now.Sub(t) < ClusterHeartbeatInterval {
		c.mu.Unlock()
		return
	}
	if len(c.last) > 4096 {
		for k, t := range c.last {
			if now.Sub(t) > time.Duration(clusterPruneAfterMs)*time.Millisecond {
				delete(c.last, k)
			}
		}
	}
	c.last[key] = now
	c.mu.Unlock()

	_, err := c.db.ExecContext(ctx,
		`INSERT INTO cluster_instances (role, instance_id, kind, addr, provider, home, last_heartbeat_ms)
		 VALUES (?, ?, ?, ?, ?, ?, `+nowMsSQL+`)
		 ON DUPLICATE KEY UPDATE kind = VALUES(kind), addr = VALUES(addr), provider = VALUES(provider),
		   home = VALUES(home), last_heartbeat_ms = VALUES(last_heartbeat_ms)`,
		role, id, kind, addr, provider, home,
	)
	if err != nil {
		c.mu.Lock()
		delete(c.last, key)
		c.mu.Unlock()
	}
}

// Remove drops an instance row on clean shutdown so it does not linger as unreachable.
func (c *ClusterRegistry) Remove(ctx context.Context, role, id string) {
	if c == nil || c.db == nil || strings.TrimSpace(id) == "" {
		return
	}
	c.mu.Lock()
	delete(c.last, role+"/"+id)
	c.mu.Unlock()
	_, _ = c.db.ExecContext(ctx, `DELETE FROM cluster_instances WHERE role = ? AND instance_id = ?`, role, id)
}

// Run keeps one instance registered until ctx ends. It also clears rows of instances that
// vanished without a clean shutdown.
func (c *ClusterRegistry) Run(ctx context.Context, role, id, kind, addr string) {
	if c == nil || c.db == nil {
		return
	}
	ticker := time.NewTicker(ClusterHeartbeatInterval)
	defer ticker.Stop()
	for {
		c.Touch(ctx, role, id, kind, addr)
		_, _ = c.db.ExecContext(ctx,
			`DELETE FROM cluster_instances WHERE last_heartbeat_ms < `+nowMsSQL+` - ?`, clusterPruneAfterMs)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// List returns every registered instance with its current load. An instance counts as up
// while its heartbeat is fresh or it still holds an unexpired lease: runners and dispatchers
// stop polling the queue when all their slots are busy, and only their leases keep moving.
// SandboxKinds returns the sandbox providers of the dispatchers that are up, each once.
// It is empty when none is up or the list cannot be read.
func (c *ClusterRegistry) SandboxKinds(ctx context.Context) []string {
	instances, _, err := c.List(ctx)
	if err != nil {
		return nil
	}
	var kinds []string
	for _, in := range instances {
		if in.Role == ClusterRoleDispatcher && in.Status == "up" && in.Provider != "" && !slices.Contains(kinds, in.Provider) {
			kinds = append(kinds, in.Provider)
		}
	}
	return kinds
}

func (c *ClusterRegistry) List(ctx context.Context) ([]ClusterInstance, int64, error) {
	var nowMs int64
	if err := c.db.QueryRowContext(ctx, `SELECT `+nowMsSQL).Scan(&nowMs); err != nil {
		return nil, 0, err
	}
	loads := map[string]int{}
	for role, q := range map[string]string{
		ClusterRoleRunner:     `SELECT owner, COUNT(*) FROM run_leases WHERE owner IS NOT NULL AND lease_until > ? GROUP BY owner`,
		ClusterRoleDispatcher: `SELECT owner, COUNT(*) FROM work WHERE owner IS NOT NULL AND state IN ('starting', 'active') AND lease_until > ? GROUP BY owner`,
	} {
		rows, err := c.db.QueryContext(ctx, q, nowMs)
		if err != nil {
			return nil, 0, err
		}
		for rows.Next() {
			var owner string
			var n int
			if err := rows.Scan(&owner, &n); err != nil {
				rows.Close()
				return nil, 0, err
			}
			loads[role+"/"+owner] = n
		}
		if err := rows.Close(); err != nil {
			return nil, 0, err
		}
	}

	rows, err := c.db.QueryContext(ctx,
		`SELECT role, instance_id, kind, addr, provider, last_heartbeat_ms FROM cluster_instances ORDER BY role, instance_id`)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	out := make([]ClusterInstance, 0)
	for rows.Next() {
		var in ClusterInstance
		if err := rows.Scan(&in.Role, &in.ID, &in.Kind, &in.Addr, &in.Provider, &in.LastHeartbeatMs); err != nil {
			return nil, 0, err
		}
		in.Load = loads[in.Role+"/"+in.ID]
		in.Status = "down"
		if nowMs-in.LastHeartbeatMs <= ClusterStaleAfterMs || in.Load > 0 {
			in.Status = "up"
		}
		out = append(out, in)
	}
	return out, nowMs, rows.Err()
}

// Sandboxes lists the sandbox work of groupID that has not stopped, newest first.
func (c *ClusterRegistry) Sandboxes(ctx context.Context, groupID string, limit int) ([]ClusterSandbox, error) {
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	rows, err := c.db.QueryContext(ctx,
		`SELECT w.session_id, w.generation, w.sandbox_id, w.state, COALESCE(w.owner, ''), w.updated_at
		 FROM work w JOIN session_metadata m ON m.session_id = w.session_id
		 WHERE m.group_id = ? AND w.state IN ('queued', 'starting', 'active')
		 ORDER BY w.updated_at DESC LIMIT ?`,
		groupID, limit,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]ClusterSandbox, 0)
	for rows.Next() {
		var sb ClusterSandbox
		if err := rows.Scan(&sb.SessionID, &sb.Generation, &sb.SandboxID, &sb.State, &sb.Owner, &sb.UpdatedAt); err != nil {
			return nil, err
		}
		out = append(out, sb)
	}
	return out, rows.Err()
}

var localHost = sync.OnceValue(func() string {
	h, _ := os.Hostname()
	return h
})

// clusterAddr is the address a queue caller registers under: the remote peer when the
// call arrived over RPC, this host when it was made in process.
func clusterAddr(ctx context.Context) string {
	if addr, ok := clusterPeer(ctx); ok {
		return addr
	}
	return localHost()
}

// LocalHost is the host name instances of this process register under.
func LocalHost() string { return localHost() }
