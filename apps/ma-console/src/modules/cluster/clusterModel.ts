import { t } from '../../core/i18n';
import type { Agent, ClusterView, Environment, SessionTrace, TraceSpan } from '../../core/types';

// The boxes on the cluster map, left to right, top row then bottom row.
export type GroupId = 'app' | 'cp' | 'log' | 'runner' | 'model' | 'disp' | 'sandbox' | 'tools' | 'obs';
// The wires between them, named after the box they lead to ('back' returns tool results to the control plane).
export type WireId = 'app' | 'log' | 'runner' | 'model' | 'disp' | 'sandbox' | 'back' | 'tools';
export type InstanceGroup = 'cp' | 'log' | 'runner' | 'model' | 'disp' | 'sandbox' | 'tools';

// up / down come from heartbeats; seen means the instance only shows up in session traces.
export type InstanceStatus = 'up' | 'down' | 'seen' | 'none';

export interface MapInstance {
  key: string;
  group: InstanceGroup;
  id: string;
  status: InstanceStatus;
  addr?: string;
  kind?: string;
  provider?: string;
  load?: number;
  owner?: string;
  state?: string;
  sessionId?: string;
  lastHeartbeatMs?: number;
  calls: number;
  errors: number;
  totalMs: number;
  lastSeenMs: number;
  sessions: Set<string>;
}

export interface ClusterModel {
  groups: Record<InstanceGroup, MapInstance[]>;
  harnesses: { id: string; version: string }[];
  environments: { id: string; name: string; kind: string }[];
  storeUp: boolean;
  metricsEnabled: boolean;
  tracedSessions: number;
  nowMs: number;
}

export const GROUP_TITLES: Record<GroupId, string> = {
  app: t('Clients'),
  cp: t('Control plane'),
  log: t('Event log'),
  runner: t('Runners'),
  model: t('Models'),
  disp: t('Dispatchers'),
  sandbox: t('Sandboxes'),
  tools: t('Tools'),
  obs: t('Observability'),
};

export const GROUP_ABOUT: Record<GroupId, string> = {
  app: t('Your program, the console or a webhook sends messages into the system from here.'),
  cp: t('The entry point. It checks identity, writes each message to the event log and streams results back.'),
  log: t('An append-only event log in MySQL, the single source of truth. Queues and leases live here too.'),
  runner: t('Stateless workers. A runner claims the lease for a session, then drives the harness through the agent loop. Add or remove instances freely.'),
  model: t('The model APIs that runners call.'),
  disp: t('Owns sandbox lifecycle: claims work from the control plane, creates and reclaims sandboxes. It can also run inside a private network as an edge dispatcher.'),
  sandbox: t('One isolated sandbox per session: a Docker container, or a microVM with the microsandbox provider. The agent’s commands run inside and results go back over Worker RPC.'),
  tools: t('Outside services the agent reaches through MCP or custom tools.'),
  obs: t('Health checks, metrics and traces reported by every component.'),
};

// Which wires a component's work travels on.
export const HOPS: Record<GroupId, WireId[]> = {
  app: ['app'],
  cp: ['app'],
  log: ['log'],
  runner: ['runner'],
  model: ['model'],
  tools: ['tools'],
  disp: ['disp'],
  sandbox: ['disp', 'sandbox', 'back'],
  obs: [],
};

export function spanGroup(kind: string): GroupId {
  switch (kind) {
    case 'user_input':
      return 'app';
    case 'http':
    case 'rpc':
      return 'cp';
    case 'llm':
      return 'model';
    case 'sandbox_tool':
      return 'sandbox';
    case 'work':
      return 'disp';
    case 'mcp_tool':
    case 'custom_tool':
      return 'tools';
    default:
      return 'runner';
  }
}

// The instances one span names, as `${group}/${id}` keys.
function spanInstances(span: TraceSpan): { group: InstanceGroup; id: string; extra?: Partial<MapInstance> }[] {
  const at = span.attributes || {};
  switch (span.kind) {
    case 'llm':
      return [{ group: 'model', id: span.model || span.name.replace(/^llm\./, '') }];
    case 'mcp_tool':
      return [{ group: 'tools', id: span.component || 'MCP' }];
    case 'custom_tool':
      return [{ group: 'tools', id: at.tool_name || span.name }];
    case 'work':
      return [
        { group: 'disp', id: at.owner || '' },
        { group: 'sandbox', id: at.work_id || '', extra: { state: at.state, owner: at.owner } },
      ];
    case 'turn':
    case 'subagent':
      return [{ group: 'runner', id: at.owner || '' }];
    default:
      return [];
  }
}

// Whether a span ran on the map selection: an instance key (`runner/runner-1`) or a group id.
export function spanMatchesSelection(span: TraceSpan, selected: string): boolean {
  if (!selected.includes('/')) return spanGroup(span.kind) === selected;
  return spanInstances(span).some((ref) => `${ref.group}/${ref.id}` === selected);
}

function modelId(agent: Agent): string {
  return typeof agent.model === 'string' ? agent.model : agent.model?.id || '';
}

const STATUS_RANK: Record<InstanceStatus, number> = { down: 0, up: 1, seen: 2, none: 3 };

export function buildClusterModel(
  cluster: ClusterView | null,
  traces: Record<string, SessionTrace>,
  agents: Agent[],
  environments: Environment[],
): ClusterModel {
  const groups: Record<InstanceGroup, MapInstance[]> = { cp: [], log: [], runner: [], model: [], disp: [], sandbox: [], tools: [] };
  const index = new Map<string, MapInstance>();
  const add = (group: InstanceGroup, id: string, init: Partial<MapInstance>): MapInstance | null => {
    if (!id) return null;
    const key = `${group}/${id}`;
    let inst = index.get(key);
    if (!inst) {
      inst = { key, group, id, status: 'none', calls: 0, errors: 0, totalMs: 0, lastSeenMs: 0, sessions: new Set(), ...init };
      index.set(key, inst);
      groups[group].push(inst);
    }
    return inst;
  };

  const roleGroup: Record<string, InstanceGroup> = { 'control-plane': 'cp', runner: 'runner', dispatcher: 'disp' };
  for (const in_ of cluster?.instances || []) {
    const group = roleGroup[in_.role];
    if (!group) continue;
    add(group, in_.id, { status: in_.status, addr: in_.addr, kind: in_.kind, provider: in_.provider, load: in_.load, lastHeartbeatMs: in_.last_heartbeat_ms });
  }
  if (cluster) {
    add('log', 'mysql', { status: cluster.store_status === 'up' ? 'up' : 'down' });
  }
  for (const sb of cluster?.sandboxes || []) {
    add('sandbox', sb.sandbox_id || `${sb.session_id}:g${sb.generation}`, {
      status: 'up',
      state: sb.state,
      owner: sb.owner,
      sessionId: sb.session_id,
    });
  }
  for (const agent of agents) {
    add('model', modelId(agent), {});
    for (const srv of agent.mcp_servers || []) add('tools', srv.name, {});
  }

  for (const [sid, trace] of Object.entries(traces)) {
    for (const span of trace.spans || []) {
      for (const ref of spanInstances(span)) {
        const inst = add(ref.group, ref.id, { status: 'seen', ...ref.extra });
        if (!inst) continue;
        if (inst.status === 'none') inst.status = 'seen';
        inst.calls += 1;
        inst.totalMs += Math.max(0, (span.end_ms || span.start_ms) - span.start_ms);
        if (span.status === 'error') inst.errors += 1;
        inst.lastSeenMs = Math.max(inst.lastSeenMs, span.end_ms || span.start_ms);
        inst.sessions.add(sid);
      }
    }
  }

  for (const list of Object.values(groups)) {
    list.sort((a, b) => STATUS_RANK[a.status] - STATUS_RANK[b.status] || a.id.localeCompare(b.id));
  }

  return {
    groups,
    harnesses: cluster?.harnesses || [],
    environments: environments
      .filter((e) => !e.archived_at)
      .map((e) => ({ id: e.id, name: e.name, kind: e.config?.type || e.kind || '' })),
    storeUp: cluster ? cluster.store_status === 'up' : false,
    metricsEnabled: Boolean(cluster?.metrics_enabled),
    tracedSessions: Object.keys(traces).length,
    nowMs: cluster?.now_ms || Date.now(),
  };
}

export interface SessionUsage {
  instances: Set<string>;
  wires: Set<WireId>;
}

// Which instances and wires one session's trace touched.
export function sessionUsage(trace: SessionTrace | null | undefined): SessionUsage {
  const instances = new Set<string>();
  const wires = new Set<WireId>();
  const spans = trace?.spans || [];
  for (const span of spans) {
    for (const wire of HOPS[spanGroup(span.kind)]) wires.add(wire);
    for (const ref of spanInstances(span)) {
      if (ref.id) instances.add(`${ref.group}/${ref.id}`);
    }
  }
  if (spans.length > 0) {
    wires.add('app');
    wires.add('log');
    wires.add('runner');
  }
  return { instances, wires };
}

// Wires that carry work right now: any span still running in any loaded trace.
export function liveWires(traces: Record<string, SessionTrace>): Set<WireId> {
  const wires = new Set<WireId>();
  for (const trace of Object.values(traces)) {
    for (const span of trace.spans || []) {
      if (span.status !== 'running') continue;
      for (const wire of HOPS[spanGroup(span.kind)]) wires.add(wire);
    }
  }
  return wires;
}

export function formatDuration(ms: number): string {
  if (ms < 1000) return `${Math.round(ms)} ms`;
  if (ms < 60_000) return `${(ms / 1000).toFixed(2)} s`;
  const min = Math.floor(ms / 60_000);
  return `${min} min ${Math.round((ms - min * 60_000) / 1000)} s`;
}

export function formatAgo(nowMs: number, thenMs: number): string {
  const s = Math.max(0, Math.round((nowMs - thenMs) / 1000));
  if (s < 60) return t('{n} s ago', { n: s });
  if (s < 3600) return t('{n} min ago', { n: Math.round(s / 60) });
  if (s < 86_400) return t('{n} h ago', { n: Math.round(s / 3600) });
  return t('{n} d ago', { n: Math.round(s / 86_400) });
}

// Session-scoped sandbox work ids are long; keep the part that tells them apart.
export function shortId(id: string): string {
  return id.replace(/^sess_(\w{6})\w+:(g\d+)$/, '$1…:$2');
}
