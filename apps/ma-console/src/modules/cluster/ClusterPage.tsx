import React, { useCallback, useEffect, useMemo, useRef, useState } from 'react';
import { t, tn } from '../../core/i18n';
import type { Agent, ClusterView, Environment, HarnessList, Session, SessionTrace } from '../../core/types';
import { useAuth } from '../auth/AuthContext';
import { PageHead, Toolbar } from '../ui/controls';
import { ClusterMap } from './ClusterMap';
import {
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

const STATUS_TEXT: Record<string, string> = { up: t('Online'), down: t('Unreachable'), seen: t('Seen in traces'), none: t('Configured') };
const ROLE_TEXT: Record<string, string> = { cp: t('Control plane'), runner: t('Runner'), disp: t('Dispatcher') };

function parseSessionParam(route: string): string {
  const qIdx = route.indexOf('?');
  return qIdx >= 0 ? new URLSearchParams(route.slice(qIdx)).get('session') || '' : '';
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
  const [harnesses, setHarnesses] = useState<HarnessList | null>(null);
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
        setError(err instanceof Error ? err.message : t('Failed to load the cluster map'));
      }
      try {
        const list = await api.listHarnesses();
        if (alive()) setHarnesses(list);
      } catch {
        // The map is drawn without them.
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

  const model = useMemo(
    () => buildClusterModel(cluster, traces, agents, environments, harnesses?.data || []),
    [cluster, traces, agents, environments, harnesses],
  );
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
            {withRole && <th>{t('Role')}</th>}
            <th>{t('Instance')}</th>
            <th>{t('Status')}</th>
            <th>{t('Address')}</th>
            <th>{t('Load')}</th>
            <th>{t('Last heartbeat')}</th>
            <th>{t('Calls in traces')}</th>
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
              <td>{inst.calls > 0 ? (inst.errors ? t('{calls}, {errors} failed', { calls: inst.calls, errors: inst.errors }) : `${inst.calls}`) : '—'}</td>
            </tr>
          ))}
        </tbody>
      </table>
    </div>
  );

  let detail: React.ReactNode;
  if (selInst) {
    const rows: [string, string, boolean?][] = [
      [t('Component'), GROUP_TITLES[selInst.group]],
      [t('Status'), STATUS_TEXT[selInst.status], selInst.status === 'down'],
      [t('Address'), selInst.addr || ''],
      [t('Kind'), selInst.kind === 'edge' ? t('Edge dispatcher (self-hosted environments only)') : selInst.kind || ''],
      [t('Sandbox'), selInst.provider || ''],
      [t('Load'), selInst.load == null ? '' : selInst.group === 'disp'
        ? selInst.load === 1 ? t('{n} active sandbox', { n: selInst.load }) : t('{n} active sandboxes', { n: selInst.load })
        : selInst.load === 1 ? t('{n} active turn', { n: selInst.load }) : t('{n} active turns', { n: selInst.load })],
      [t('Last heartbeat'), selInst.lastHeartbeatMs ? formatAgo(model.nowMs, selInst.lastHeartbeatMs) : ''],
      [t('Owner'), selInst.owner || ''],
      [t('State'), selInst.state || ''],
      [t('Session'), selInst.sessionId || ''],
      [t('Calls in traces'), selInst.calls ? String(selInst.calls) : ''],
      [t('Failed'), selInst.errors ? String(selInst.errors) : '', true],
      [t('Total time'), selInst.calls ? formatDuration(selInst.totalMs) : ''],
      [t('Sessions##count'), selInst.sessions.size ? String(selInst.sessions.size) : ''],
      [t('Last seen'), selInst.lastSeenMs ? formatAgo(model.nowMs, selInst.lastSeenMs) : ''],
    ];
    detail = (
      <>
        <h2><span className={`cl-dot is-${selInst.status}`} />{selInst.id}</h2>
        <dl className="cl-kv" data-testid="cluster-instance-detail">
          {rows.filter((r) => r[1]).map(([k, v, bad], i) => (
            <React.Fragment key={i}>
              <dt>{k}</dt>
              <dd className={bad ? 'is-bad' : ''}>{v}</dd>
            </React.Fragment>
          ))}
        </dl>
      </>
    );
  } else if (model.groups[selGroup as InstanceGroup]?.length) {
    detail = (
      <>
        <h2>{GROUP_TITLES[selGroup as GroupId]}</h2>
        {instanceTable(model.groups[selGroup as InstanceGroup], false)}
      </>
    );
  } else {
    detail = (
      <>
        <h2>{t('Processes')}</h2>
        {processes.length > 0 ? instanceTable(processes, true) : <div className="empty-state">{t('No process has registered yet.')}</div>}
      </>
    );
  }

  return (
    <div data-testid="cluster-page">
      <PageHead
        title={t('Cluster')}
        under={
          <span>
            {!cluster
              ? t('Loading...')
              : down
                ? registered.length === 1 ? t('{n} process, {down} unreachable', { n: registered.length, down }) : t('{n} processes, {down} unreachable', { n: registered.length, down })
                : registered.length === 0
                  ? t('{n} processes', { n: registered.length })
                  : registered.length === 1 ? t('{n} process, all reachable', { n: registered.length }) : t('{n} processes, all reachable', { n: registered.length })}
          </span>
        }
      />
      <Toolbar
        left={
          <label className="cl-session-pick">
            {t('Highlight a session')}
            <select className="select" value={sessionId} onChange={(e) => pickSession(e.target.value)} data-testid="cluster-session-select">
              <option value="">{t('None')}</option>
              {sessions.map((s) => (
                <option key={s.id} value={s.id}>
                  {s.status === 'running' ? t('{name} (running)', { name: s.title || s.id }) : s.title || s.id}
                </option>
              ))}
            </select>
          </label>
        }
      />

      {error && <div className="alert alert-error">{error}</div>}

      <section className="cl-panel">
        <div className="cl-panel-head">
          {t('Map')}
          <span className="cl-spacer" />
          <span className="cl-legend">
            <span><i className="cl-dot is-up" />{t('Online')}</span>
            <span><i className="cl-dot is-seen" />{t('Seen only in traces')}</span>
            <span><i className="cl-dot is-down" />{t('Unreachable')}</span>
          </span>
        </div>
        <ClusterMap model={model} usage={usage} live={live} selected={selected} onSelect={setSelected} />
        {highlighted && (
          <div className="cl-path-note" data-testid="cluster-session-path">
            {summary
              ? tn('{name}: {duration}, {models}, {commands}, {mcp}{failed}. ', {
                  name: <b>{highlighted.title || highlighted.id}</b>,
                  duration: formatDuration(summary.total_duration_ms),
                  models: summary.llm_calls === 1 ? t('{n} model call', { n: summary.llm_calls }) : t('{n} model calls', { n: summary.llm_calls }),
                  commands: summary.sandbox_calls === 1 ? t('{n} sandbox command', { n: summary.sandbox_calls }) : t('{n} sandbox commands', { n: summary.sandbox_calls }),
                  mcp: summary.mcp_calls === 1 ? t('{n} MCP call', { n: summary.mcp_calls }) : t('{n} MCP calls', { n: summary.mcp_calls }),
                  failed: summary.error_count > 0 && <span className="is-bad">{t(', {n} failed', { n: summary.error_count })}</span>,
                })
              : tn('{name}: no trace yet. ', { name: <b>{highlighted.title || highlighted.id}</b> })}
            <button type="button" className="btn btn-sm btn-ghost" onClick={() => navigate(`/traces?session=${encodeURIComponent(highlighted.id)}`)}>
              {t('Open trace')}
            </button>
          </div>
        )}
      </section>

      <section className="cl-panel">
        <div className="cl-detail">{detail}</div>
      </section>
      {harnesses && (
        <section className="cl-panel" data-testid="cluster-harnesses">
          <div className="cl-detail">
            <h2>{t('Harnesses')}</h2>
            <dl className="cl-kv">
              <dt>{t('Default')}</dt>
              <dd className={harnesses.default_harness?.status === 'available' ? '' : 'is-bad'}>
                {harnesses.default_harness
                  ? [harnesses.default_harness.id, harnesses.default_harness.version].filter(Boolean).join('@') +
                    (harnesses.default_harness.reason ? ` · ${harnesses.default_harness.reason}` : '')
                  : t('None set')}
              </dd>
              {(harnesses.problems || []).map((p, i) => (
                <React.Fragment key={i}>
                  <dt>{t('Manifest')}</dt>
                  <dd className="is-bad">{p}</dd>
                </React.Fragment>
              ))}
            </dl>
            {harnesses.data.length > 0 ? (
              <div className="cl-table is-static">
                <table data-testid="cluster-harnesses-table">
                  <thead>
                    <tr>
                      <th>{t('Harness')}</th>
                      <th>{t('Version')}</th>
                      <th>{t('Status')}</th>
                      <th>{t('Capabilities')}</th>
                      <th>{t('Model protocols')}</th>
                    </tr>
                  </thead>
                  <tbody>
                    {harnesses.data.map((h) => (
                      <tr key={`${h.id}@${h.version}`}>
                        <td className="mono">{h.id}</td>
                        <td className="mono">{h.default ? t('{version} (default)', { version: h.version }) : h.version}</td>
                        <td>
                          <span className="cl-status">
                            <span className={`cl-dot is-${h.status === 'available' ? 'up' : 'down'}`} />
                            {h.status === 'available' ? t('Available') : t('Not available')}
                          </span>
                          {h.reason && <div className="cl-reason">{h.reason}</div>}
                        </td>
                        <td className="mono">{h.capabilities.join(', ') || '—'}</td>
                        <td className="mono">{h.model_protocols.join(', ')}</td>
                      </tr>
                    ))}
                  </tbody>
                </table>
              </div>
            ) : (
              <div className="empty-state">{t('No harness is installed.')}</div>
            )}
          </div>
        </section>
      )}
    </div>
  );
};
