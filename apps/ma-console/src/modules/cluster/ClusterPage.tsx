import React, { useCallback, useEffect, useMemo, useRef, useState } from 'react';
import type { Agent, ClusterView, Environment, Session, SessionTrace } from '../../core/types';
import { useAuth } from '../auth/AuthContext';
import { ClusterMap } from './ClusterMap';
import {
  GROUP_ABOUT,
  GROUP_TITLES,
  buildClusterModel,
  formatAgo,
  formatDuration,
  liveWires,
  sessionUsage,
  type GroupId,
  type InstanceGroup,
  type MapInstance,
} from './clusterModel';

const REFRESH_MS = 5000;
const TRACED_SESSIONS = 20;

const STATUS_TEXT: Record<string, string> = { up: 'Online', down: 'Unreachable', seen: 'Seen in traces', none: 'Configured' };
const ROLE_TEXT: Record<string, string> = { cp: 'Control plane', runner: 'Runner', disp: 'Dispatcher' };

function parseSessionParam(route: string): string {
  const qIdx = route.indexOf('?');
  return qIdx >= 0 ? new URLSearchParams(route.slice(qIdx)).get('session') || '' : '';
}

function plural(n: number, one: string, many = `${one}s`): string {
  return `${n} ${n === 1 ? one : many}`;
}

const StatusCell: React.FC<{ inst: MapInstance }> = ({ inst }) => (
  <span className="cl-status">
    <span className={`cl-dot is-${inst.status}`} />
    {STATUS_TEXT[inst.status]}
  </span>
);

export const ClusterPage: React.FC<{
  route: string;
  navigate: (subpath: string, replace?: boolean) => void;
}> = ({ route, navigate }) => {
  const { api, workspaceEpoch } = useAuth();
  const [cluster, setCluster] = useState<ClusterView | null>(null);
  const [error, setError] = useState('');
  const [sessions, setSessions] = useState<Session[]>([]);
  const [traces, setTraces] = useState<Record<string, SessionTrace>>({});
  const [agents, setAgents] = useState<Agent[]>([]);
  const [environments, setEnvironments] = useState<Environment[]>([]);
  const [selected, setSelected] = useState<string | null>(null);
  const sessionId = parseSessionParam(route);

  const tracesRef = useRef(traces);
  tracesRef.current = traces;

  const refresh = useCallback(
    async (alive: () => boolean) => {
      try {
        const view = await api.getCluster();
        if (!alive()) return;
        setCluster(view);
        setError('');
      } catch (err) {
        if (!alive()) return;
        setError(err instanceof Error ? err.message : 'Failed to load the cluster map');
      }
      try {
        const list = (await api.listSessions(false, undefined, TRACED_SESSIONS)).data || [];
        if (!alive()) return;
        setSessions(list);
        // Finished sessions are traced once; running ones are re-read on every refresh.
        const wanted = list.filter((s) => s.status === 'running' || !tracesRef.current[s.id]);
        const loaded = await Promise.all(
          wanted.map(async (s) => {
            try {
              return [s.id, await api.getSessionTrace(s.id)] as const;
            } catch {
              return null;
            }
          }),
        );
        if (!alive()) return;
        const fresh = loaded.filter((x): x is readonly [string, SessionTrace] => x !== null);
        if (fresh.length > 0) {
          setTraces((prev) => {
            const next: Record<string, SessionTrace> = {};
            for (const s of list) if (prev[s.id]) next[s.id] = prev[s.id];
            for (const [id, tr] of fresh) next[id] = tr;
            return next;
          });
        }
      } catch {
        // The map still works without traces; instances then come from heartbeats only.
      }
    },
    [api],
  );

  useEffect(() => {
    let on = true;
    const alive = () => on;
    setCluster(null);
    setTraces({});
    setSelected(null);
    void refresh(alive);
    void Promise.all([api.listAgents(false, 100), api.listEnvironments(false, 100)])
      .then(([a, e]) => {
        if (!on) return;
        setAgents(a.data || []);
        setEnvironments(e.data || []);
      })
      .catch(() => undefined);
    const timer = window.setInterval(() => void refresh(alive), REFRESH_MS);
    return () => {
      on = false;
      window.clearInterval(timer);
    };
  }, [api, refresh, workspaceEpoch]);

  const model = useMemo(() => buildClusterModel(cluster, traces, agents, environments), [cluster, traces, agents, environments]);
  const usage = useMemo(() => sessionUsage(sessionId ? traces[sessionId] : null), [sessionId, traces]);
  const live = useMemo(() => liveWires(traces), [traces]);

  const processes = useMemo(() => [...model.groups.cp, ...model.groups.runner, ...model.groups.disp], [model]);
  const registered = processes.filter((x) => x.status === 'up' || x.status === 'down');
  const down = registered.filter((x) => x.status === 'down').length;

  const [selGroup, ...selRest] = selected ? selected.split('/') : [''];
  const selId = selRest.join('/');
  const selInst = selId ? model.groups[selGroup as InstanceGroup]?.find((x) => x.id === selId) || null : null;

  const pickSession = (id: string) => navigate(id ? `/cluster?session=${encodeURIComponent(id)}` : '/cluster', true);
  const highlighted = sessions.find((s) => s.id === sessionId) || null;
  const summary = sessionId ? traces[sessionId]?.summary : undefined;

  const instanceTable = (list: MapInstance[], withRole: boolean) => (
    <div className="cl-table">
      <table data-testid="cluster-instances-table">
        <thead>
          <tr>
            {withRole && <th>Role</th>}
            <th>Instance</th>
            <th>Status</th>
            <th>Address</th>
            <th>Load</th>
            <th>Last heartbeat</th>
            <th>Calls in traces</th>
          </tr>
        </thead>
        <tbody>
          {list.map((inst) => (
            <tr key={inst.key} onClick={() => setSelected(inst.key)}>
              {withRole && <td>{ROLE_TEXT[inst.group] || GROUP_TITLES[inst.group]}</td>}
              <td className="mono">{inst.id}</td>
              <td><StatusCell inst={inst} /></td>
              <td className="mono">{inst.addr || '—'}</td>
              <td>{inst.load ?? '—'}</td>
              <td>{inst.lastHeartbeatMs ? formatAgo(model.nowMs, inst.lastHeartbeatMs) : '—'}</td>
              <td>{inst.calls > 0 ? `${inst.calls}${inst.errors ? `, ${inst.errors} failed` : ''}` : '—'}</td>
            </tr>
          ))}
        </tbody>
      </table>
    </div>
  );

  let detail: React.ReactNode;
  if (selInst) {
    const rows: [string, string, boolean?][] = [
      ['Component', GROUP_TITLES[selInst.group]],
      ['Status', STATUS_TEXT[selInst.status], selInst.status === 'down'],
      ['Address', selInst.addr || ''],
      ['Kind', selInst.kind === 'edge' ? 'Edge dispatcher (self-hosted environments only)' : selInst.kind || ''],
      ['Sandbox', selInst.provider || ''],
      ['Load', selInst.load == null ? '' : selInst.group === 'disp' ? plural(selInst.load, 'active sandbox', 'active sandboxes') : plural(selInst.load, 'active turn')],
      ['Last heartbeat', selInst.lastHeartbeatMs ? formatAgo(model.nowMs, selInst.lastHeartbeatMs) : ''],
      ['Owner', selInst.owner || ''],
      ['State', selInst.state || ''],
      ['Session', selInst.sessionId || ''],
      ['Calls in traces', selInst.calls ? String(selInst.calls) : ''],
      ['Failed', selInst.errors ? String(selInst.errors) : '', true],
      ['Total time', selInst.calls ? formatDuration(selInst.totalMs) : ''],
      ['Sessions', selInst.sessions.size ? String(selInst.sessions.size) : ''],
      ['Last seen', selInst.lastSeenMs ? formatAgo(model.nowMs, selInst.lastSeenMs) : ''],
    ];
    detail = (
      <>
        <h2><span className={`cl-dot is-${selInst.status}`} />{selInst.id}</h2>
        <p className="cl-about">{GROUP_ABOUT[selInst.group]}</p>
        <dl className="cl-kv" data-testid="cluster-instance-detail">
          {rows.filter((r) => r[1]).map(([k, v, bad]) => (
            <React.Fragment key={k}>
              <dt>{k}</dt>
              <dd className={bad ? 'is-bad' : ''}>{v}</dd>
            </React.Fragment>
          ))}
        </dl>
      </>
    );
  } else if (selGroup) {
    const list = model.groups[selGroup as InstanceGroup];
    detail = (
      <>
        <h2>{GROUP_TITLES[selGroup as GroupId]}</h2>
        <p className="cl-about">{GROUP_ABOUT[selGroup as GroupId]}</p>
        {list && list.length > 0 && instanceTable(list, false)}
      </>
    );
  } else {
    detail = (
      <>
        <h2>Processes</h2>
        <p className="cl-about">
          Every control plane, runner and dispatcher reports a heartbeat every few seconds. Click a box or a row on the map for details.
        </p>
        {processes.length > 0 ? instanceTable(processes, true) : <div className="empty-state">No process has registered yet.</div>}
      </>
    );
  }

  return (
    <div data-testid="cluster-page">
      <div className="page-header">
        <div>
          <h1 className="page-title">Cluster</h1>
          <p className="page-subtitle">
            {cluster
              ? plural(registered.length, 'process', 'processes') + (down ? `, ${down} unreachable` : registered.length ? ', all reachable' : '')
              : 'Loading…'}
          </p>
        </div>
        <label className="cl-session-pick">
          Highlight a session
          <select className="select" value={sessionId} onChange={(e) => pickSession(e.target.value)} data-testid="cluster-session-select">
            <option value="">None</option>
            {sessions.map((s) => (
              <option key={s.id} value={s.id}>
                {s.title || s.id}
                {s.status === 'running' ? ' (running)' : ''}
              </option>
            ))}
          </select>
        </label>
      </div>

      {error && <div className="alert alert-error">{error}</div>}

      <section className="cl-panel">
        <div className="cl-panel-head">
          Map
          <span className="cl-spacer" />
          <span className="cl-legend">
            <span><i className="cl-dot is-up" />Online</span>
            <span><i className="cl-dot is-seen" />Seen only in traces</span>
            <span><i className="cl-dot is-down" />Unreachable</span>
          </span>
        </div>
        <ClusterMap model={model} usage={usage} live={live} selected={selected} onSelect={setSelected} />
        {highlighted && (
          <div className="cl-path-note" data-testid="cluster-session-path">
            <b>{highlighted.title || highlighted.id}</b>
            {summary
              ? `: ${formatDuration(summary.total_duration_ms)}, ${plural(summary.llm_calls, 'model call')}, ${plural(summary.sandbox_calls, 'sandbox command')}, ${plural(summary.mcp_calls, 'MCP call')}`
              : ': no trace yet'}
            {summary && summary.error_count > 0 && <span className="is-bad">, {summary.error_count} failed</span>}
            {'. '}
            <button type="button" className="btn btn-sm btn-ghost" onClick={() => navigate(`/traces?session=${encodeURIComponent(highlighted.id)}`)}>
              Open trace
            </button>
          </div>
        )}
      </section>

      <section className="cl-panel">
        <div className="cl-detail">{detail}</div>
      </section>
    </div>
  );
};
