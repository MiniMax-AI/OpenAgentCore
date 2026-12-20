import React, { useCallback, useEffect, useMemo, useRef, useState } from 'react';
import { t } from '../../core/i18n';
import type { ClusterView, SessionTrace, TraceSpan } from '../../core/types';
import { useAuth } from '../auth/AuthContext';
import { ClusterMap } from '../cluster/ClusterMap';
import {
  GROUP_TITLES,
  buildClusterModel,
  liveWires,
  sessionUsage,
  spanGroup,
  spanMatchesSelection,
  type GroupId,
} from '../cluster/clusterModel';

export interface DistributedTraceViewProps {
  sessionId: string;
  sessionTitle?: string;
  isRunning?: boolean;
  navigate?: (subpath: string) => void;
  showOpenSession?: boolean;
}

type ViewMode = 'split' | 'topology' | 'waterfall';
type KindFilter = 'all' | 'llm' | 'tool' | 'sandbox' | 'errors';

const SERVICE_COLORS: Record<string, string> = {
  client: 'var(--ink-3)',
  'oac-api': 'var(--series-1)',
  'event-log': 'var(--series-2)',
  'oac-runner': 'var(--series-1)',
  'harness-driver': 'var(--series-5)',
  'llm-upstream': 'var(--series-4)',
  'mcp-server': 'var(--series-6)',
  'web-fetch': 'var(--series-2)',
  'oac-dispatcher': 'var(--series-3)',
  'microvm-worker': 'var(--series-6)',
  subagent: 'var(--series-5)',
};

const FRIENDLY_SERVICE_LABELS: Record<string, string> = {
  client: t('Client'),
  'oac-api': t('API Gateway'),
  'event-log': t('Event Log'),
  'oac-runner': t('Runner'),
  'harness-driver': t('Driver'),
  'llm-upstream': 'LLM',
  'mcp-server': t('MCP Server'),
  'web-fetch': t('Web Fetch'),
  'oac-dispatcher': t('Dispatcher'),
  'microvm-worker': t('Sandbox'),
  subagent: t('Subagents'),
};

const SESSION_STATUS_LABEL: Record<string, string> = {
  running: t('running'),
  idle: t('idle'),
  rescheduling: t('rescheduling'),
  terminated: t('terminated'),
};

const SPAN_STATUS_LABEL: Record<string, string> = { ok: t('ok'), running: t('running'), error: t('error') };
const MODEL_FIELDS: Record<string, string> = {
  model_alias: t('Model alias'),
  primary_retries: t('Primary retries'),
  switch_delay_ms: t('Switch delay'),
  fallback_model: t('Fallback model'),
  fallback_result: t('Fallback result'),
  model_request_id: t('Model request ID'),
  fallback_request_id: t('Fallback request ID'),
  stop_reason: t('Stop reason'),
};
const MODEL_KEYS = Object.keys(MODEL_FIELDS);

function serviceColor(svc: string): string {
  return SERVICE_COLORS[svc] || 'var(--series-1)';
}

function friendlySpanLabel(span: TraceSpan): string {
  const n = span.name || '';
  if (n === 'turn.main') return t('Main Turn');
  if (n.startsWith('turn.')) return t('Turn ({name})', { name: n.slice(5) });
  if (n === 'user.message') return t('User prompt');
  if (n.startsWith('llm.')) {
    const a = span.attributes;
    return a?.fallback_model ? `${a.model_alias || n.slice(4)} → ${a.fallback_model}` : n.slice(4);
  }
  if (n.startsWith('tool.')) return n.slice(5);
  if (n.startsWith('work.')) return t('Sandbox {name}', { name: n.slice(5).replace('_', ' ') });
  if (n.startsWith('worker.rpc.')) return t('RPC: {name}', { name: n.slice(11) });
  return n;
}

function formatMs(ms: number): string {
  if (!Number.isFinite(ms) || ms <= 0) return '0 ms';
  if (ms < 1000) return `${Math.round(ms)} ms`;
  if (ms < 60_000) return `${(ms / 1000).toFixed(2)} s`;
  return `${(ms / 60_000).toFixed(1)} m`;
}

function formatNum(n: number): string {
  if (!Number.isFinite(n)) return '0';
  if (n >= 1_000_000) return `${(n / 1_000_000).toFixed(2)}M`;
  if (n >= 10_000) return `${(n / 1_000).toFixed(1)}k`;
  return n.toLocaleString();
}

function compactId(id: string): string {
  if (id.length <= 16) return id;
  return `${id.slice(0, 8)}…${id.slice(-4)}`;
}

function unwrapPreviewText(raw: string): string {
  const s = (raw || '').trim();
  if (!s.startsWith('[') && !s.startsWith('{')) return s;
  try {
    const parsed = JSON.parse(s);
    if (Array.isArray(parsed)) {
      const texts = parsed
        .filter((item) => item && typeof item === 'object' && typeof item.text === 'string')
        .map((item) => item.text.trim())
        .filter(Boolean);
      if (texts.length > 0) return texts.join('\n');
    } else if (parsed && typeof parsed === 'object' && typeof parsed.message === 'string') {
      return parsed.message;
    }
  } catch {
    // keep raw preview
  }
  return s;
}

function buildSafeExternalTraceUrl(template: string | undefined, traceId: string, sessionId: string): string | null {
  const raw = (template || '').trim();
  if (!raw) return null;
  if (raw.includes('{trace_id}') && !traceId) {
    return null;
  }
  const tid = encodeURIComponent(traceId || '');
  const sid = encodeURIComponent(sessionId || '');
  const candidate = raw
    .replace(/\{trace_id\}/g, tid)
    .replace(/\{session_id\}/g, sid);
  try {
    const parsed = new URL(candidate, window.location.origin);
    if (parsed.protocol !== 'http:' && parsed.protocol !== 'https:') {
      return null;
    }
    return parsed.toString();
  } catch {
    return null;
  }
}

function kindMatchesFilter(span: TraceSpan, filter: KindFilter): boolean {
  if (filter === 'all') return true;
  if (filter === 'errors') return span.status === 'error';
  const k = (span.kind || '').toLowerCase();
  const s = (span.service || '').toLowerCase();
  if (filter === 'llm') {
    return k === 'llm' || s === 'llm-upstream';
  }
  if (filter === 'sandbox') {
    return k === 'sandbox_tool' || k === 'sandbox' || k === 'work' || k === 'rpc' || s === 'oac-dispatcher' || s === 'microvm-worker';
  }
  if (filter === 'tool') {
    return k.includes('tool') || s === 'harness-driver' || s === 'mcp-server' || s === 'web-fetch';
  }
  return true;
}

interface TreeRow {
  span: TraceSpan;
  depth: number;
  hasChildren: boolean;
}

function buildSpanTree(
  rawSpans: TraceSpan[],
  collapsed: Set<string>,
  filterFn: (s: TraceSpan) => boolean,
): TreeRow[] {
  const byId = new Map<string, TraceSpan>();
  const sorted = [...rawSpans]
    .filter((s) => Boolean(s && s.span_id))
    .sort((a, b) => (Number(a.start_ms) || 0) - (Number(b.start_ms) || 0) || (Number(b.duration_ms) || 0) - (Number(a.duration_ms) || 0));

  const deduped: TraceSpan[] = [];
  for (const s of sorted) {
    if (!byId.has(s.span_id)) {
      byId.set(s.span_id, s);
      deduped.push(s);
    }
  }

  const childrenMap = new Map<string, TraceSpan[]>();
  const roots: TraceSpan[] = [];
  for (const s of deduped) {
    if (s.parent_span_id && byId.has(s.parent_span_id) && s.parent_span_id !== s.span_id) {
      const list = childrenMap.get(s.parent_span_id) || [];
      list.push(s);
      childrenMap.set(s.parent_span_id, list);
    } else {
      roots.push(s);
    }
  }

  const matchCache = new Map<string, boolean>();
  const visiting = new Set<string>();
  const hasMatchInSubtree = (span: TraceSpan): boolean => {
    const cached = matchCache.get(span.span_id);
    if (cached !== undefined) return cached;
    if (visiting.has(span.span_id)) return false;
    visiting.add(span.span_id);
    let ok = filterFn(span);
    const kids = childrenMap.get(span.span_id) || [];
    for (const k of kids) {
      if (hasMatchInSubtree(k)) ok = true;
    }
    visiting.delete(span.span_id);
    matchCache.set(span.span_id, ok);
    return ok;
  };

  const out: TreeRow[] = [];
  const visited = new Set<string>();
  const walk = (span: TraceSpan, depth: number) => {
    if (visited.has(span.span_id)) return;
    if (!hasMatchInSubtree(span)) return;
    visited.add(span.span_id);
    const kids = (childrenMap.get(span.span_id) || []).filter((k) => !visited.has(k.span_id) && hasMatchInSubtree(k));
    out.push({ span, depth, hasChildren: kids.length > 0 });
    if (!collapsed.has(span.span_id)) {
      for (const k of kids) {
        walk(k, depth + 1);
      }
    }
  };

  for (const r of roots) {
    walk(r, 0);
  }
  for (const s of deduped) {
    if (!visited.has(s.span_id)) {
      walk(s, 0);
    }
  }
  return out;
}

export const DistributedTraceView: React.FC<DistributedTraceViewProps> = ({
  sessionId,
  sessionTitle,
  isRunning = false,
  navigate,
  showOpenSession = false,
}) => {
  const { api, config, isAdmin, workspaceEpoch } = useAuth();
  const [trace, setTrace] = useState<SessionTrace | null>(null);
  const [loading, setLoading] = useState<boolean>(Boolean(sessionId));
  const [error, setError] = useState('');
  const [viewMode, setViewMode] = useState<ViewMode>('split');
  const [livePoll, setLivePoll] = useState<boolean>(isRunning);
  const [selectedTraceId, setSelectedTraceId] = useState<string>('');
  const [copiedKey, setCopiedKey] = useState<string>('');

  // What is picked on the map (a component or one instance) filters the waterfall; the
  // component of the hovered waterfall row lights up on the map.
  const [mapSelection, setMapSelection] = useState<string | null>(null);
  const [hoverGroup, setHoverGroup] = useState<GroupId | null>(null);
  const [cluster, setCluster] = useState<ClusterView | null>(null);

  const [kindFilter, setKindFilter] = useState<KindFilter>('all');
  const [criticalOnly, setCriticalOnly] = useState(false);
  const [searchText, setSearchText] = useState('');
  const [collapsed, setCollapsed] = useState<Set<string>>(() => new Set());
  const [zoomStartPct, setZoomStartPct] = useState(0);
  const [zoomWidthPct, setZoomWidthPct] = useState(100);
  const [selectedSpan, setSelectedSpan] = useState<TraceSpan | null>(null);

  const reqSeqRef = useRef(0);
  const copyTimerRef = useRef<number | null>(null);
  const mountedRef = useRef(true);

  useEffect(() => {
    mountedRef.current = true;
    return () => {
      mountedRef.current = false;
      if (copyTimerRef.current !== null) {
        window.clearTimeout(copyTimerRef.current);
      }
    };
  }, []);

  useEffect(() => {
    setLivePoll(isRunning);
  }, [isRunning, sessionId]);

  useEffect(() => {
    setTrace(null);
    setError('');
    setLoading(Boolean(sessionId));
    setSelectedTraceId('');
    setMapSelection(null);
    setHoverGroup(null);
    setSelectedSpan(null);
    setCollapsed(new Set());
    setZoomStartPct(0);
    setZoomWidthPct(100);
  }, [sessionId, workspaceEpoch]);

  const loadTrace = useCallback(async (silent = false) => {
    if (!sessionId) {
      setLoading(false);
      return;
    }
    const seq = ++reqSeqRef.current;
    if (!silent) setLoading(true);
    try {
      const raw = await api.getSessionTrace(sessionId);
      if (!mountedRef.current || seq !== reqSeqRef.current) return;
      const normalized: SessionTrace = {
        ...raw,
        trace_ids: Array.isArray(raw.trace_ids) ? raw.trace_ids : [],
        nodes: Array.isArray(raw.nodes) ? raw.nodes : [],
        edges: Array.isArray(raw.edges) ? raw.edges : [],
        spans: Array.isArray(raw.spans) ? raw.spans : [],
      };
      setTrace(normalized);
      setError('');
      setSelectedTraceId((prev) => {
        if (prev && normalized.trace_ids.includes(prev)) return prev;
        return normalized.trace_ids[0] || '';
      });
      setSelectedSpan((prev) => {
        if (!prev) return null;
        return normalized.spans.find((s) => s.span_id === prev.span_id) || null;
      });
    } catch (err) {
      if (!mountedRef.current || seq !== reqSeqRef.current) return;
      setError(err instanceof Error ? err.message : t('Failed to load trace'));
    } finally {
      if (mountedRef.current && seq === reqSeqRef.current) {
        setLoading(false);
      }
    }
  }, [api, sessionId]);

  useEffect(() => {
    void loadTrace(false);
  }, [loadTrace, workspaceEpoch]);

  useEffect(() => {
    if (!livePoll || !sessionId) return;
    const id = window.setInterval(() => {
      void loadTrace(true);
    }, 2000);
    return () => window.clearInterval(id);
  }, [livePoll, loadTrace, sessionId]);

  // Heartbeat state for the map. The cluster is the administrator's to see; for a user the
  // map shows only what this session's trace names.
  useEffect(() => {
    if (!sessionId || !isAdmin) return;
    let on = true;
    const load = () => {
      api.getCluster().then(
        (view) => on && setCluster(view),
        () => on && setCluster(null),
      );
    };
    load();
    const id = livePoll ? window.setInterval(load, 5000) : null;
    return () => {
      on = false;
      if (id !== null) window.clearInterval(id);
    };
  }, [api, sessionId, isAdmin, livePoll, workspaceEpoch]);

  useEffect(() => {
    if (!selectedSpan) return;
    const onKey = (e: KeyboardEvent) => {
      if (e.key === 'Escape') setSelectedSpan(null);
    };
    window.addEventListener('keydown', onKey);
    return () => window.removeEventListener('keydown', onKey);
  }, [selectedSpan]);

  const copyText = (key: string, val: string) => {
    if (!val) return;
    const markCopied = () => {
      if (!mountedRef.current) return;
      setCopiedKey(key);
      if (copyTimerRef.current !== null) window.clearTimeout(copyTimerRef.current);
      copyTimerRef.current = window.setTimeout(() => {
        if (mountedRef.current) setCopiedKey('');
      }, 1600);
    };
    if (navigator.clipboard?.writeText) {
      void navigator.clipboard.writeText(val).then(markCopied).catch(() => {});
      return;
    }
    try {
      const ta = document.createElement('textarea');
      ta.value = val;
      ta.style.position = 'fixed';
      ta.style.opacity = '0';
      document.body.appendChild(ta);
      ta.select();
      if (document.execCommand('copy')) {
        markCopied();
      }
      document.body.removeChild(ta);
    } catch {
      // Ignore clipboard failure.
    }
  };

  const traceSpans = trace?.spans || [];
  const traceIDs = trace?.trace_ids || [];

  const ownTrace = useMemo(() => (trace ? { [sessionId]: trace } : {}), [trace, sessionId]);
  const clusterModel = useMemo(() => buildClusterModel(cluster, ownTrace, [], [], []), [cluster, ownTrace]);
  const usage = useMemo(() => sessionUsage(trace), [trace]);
  const live = useMemo(() => liveWires(ownTrace), [ownTrace]);

  const spanMap = useMemo(() => {
    const m = new Map<string, TraceSpan>();
    for (const s of traceSpans) m.set(s.span_id, s);
    return m;
  }, [traceSpans]);

  const rows = useMemo(() => {
    if (!traceSpans.length) return [];
    const q = searchText.trim().toLowerCase();
    return buildSpanTree(traceSpans, collapsed, (s) => {
      if (mapSelection && !spanMatchesSelection(s, mapSelection)) return false;
      if (criticalOnly && !s.is_critical_path) return false;
      if (!kindMatchesFilter(s, kindFilter)) return false;
      if (q) {
        const attrHit = s.attributes
          ? Object.entries(s.attributes).some(([k, v]) => k.toLowerCase().includes(q) || v.toLowerCase().includes(q))
          : false;
        const hit =
          (s.name || '').toLowerCase().includes(q) ||
          friendlySpanLabel(s).toLowerCase().includes(q) ||
          (s.service || '').toLowerCase().includes(q) ||
          (s.span_id || '').toLowerCase().includes(q) ||
          (s.thread_id || '').toLowerCase().includes(q) ||
          (s.model || '').toLowerCase().includes(q) ||
          attrHit;
        if (!hit) return false;
      }
      return true;
    });
  }, [traceSpans, collapsed, mapSelection, criticalOnly, kindFilter, searchText]);

  const activeTraceId = selectedTraceId || traceIDs[0] || '';
  const externalUrl = useMemo(
    () => buildSafeExternalTraceUrl(trace?.trace_ui_url_template || config.trace_ui_url, activeTraceId, sessionId),
    [trace?.trace_ui_url_template, config.trace_ui_url, activeTraceId, sessionId],
  );

  const hasCollapsed = collapsed.size > 0;
  const isZoomed = zoomStartPct > 0 || zoomWidthPct < 100;

  const toggleCollapse = (spanId: string, e: React.MouseEvent) => {
    e.stopPropagation();
    setCollapsed((prev) => {
      const next = new Set(prev);
      if (next.has(spanId)) next.delete(spanId);
      else next.add(spanId);
      return next;
    });
  };

  const toggleCollapseAll = () => {
    if (hasCollapsed) {
      setCollapsed(new Set());
      return;
    }
    const parents = new Set<string>();
    for (const s of traceSpans) {
      if (s.parent_span_id) parents.add(s.parent_span_id);
    }
    setCollapsed(parents);
  };

  const zoomIn = () => {
    const nextW = Math.max(20, Math.round(zoomWidthPct * 0.65));
    const center = zoomStartPct + zoomWidthPct / 2;
    const nextS = Math.max(0, Math.min(100 - nextW, Math.round(center - nextW / 2)));
    setZoomStartPct(nextS);
    setZoomWidthPct(nextW);
  };

  const zoomOut = () => {
    const nextW = Math.min(100, Math.round(zoomWidthPct * 1.45));
    const center = zoomStartPct + zoomWidthPct / 2;
    const nextS = Math.max(0, Math.min(100 - nextW, Math.round(center - nextW / 2)));
    setZoomStartPct(nextS);
    setZoomWidthPct(nextW);
  };

  const fitCriticalPath = () => {
    if (!trace || !Number.isFinite(trace.start_ms) || !Number.isFinite(trace.end_ms) || trace.end_ms <= trace.start_ms) {
      return;
    }
    const crit = traceSpans.filter((s) => s.is_critical_path && Number.isFinite(s.start_ms) && Number.isFinite(s.end_ms));
    if (!crit.length) return;
    const total = trace.end_ms - trace.start_ms;
    const minS = Math.min(...crit.map((c) => c.start_ms));
    const maxE = Math.max(...crit.map((c) => c.end_ms));
    const startPct = Math.max(0, Math.min(90, Math.floor(((minS - trace.start_ms) / total) * 100)));
    const widthPct = Math.max(10, Math.min(100 - startPct, Math.ceil(((maxE - minS) / total) * 100)));
    setZoomStartPct(startPct);
    setZoomWidthPct(widthPct);
  };

  if (!sessionId) {
    return (
      <div className="trace-frame">
        <div className="empty-state">{t('Select a session')}</div>
      </div>
    );
  }

  if (loading && !trace) {
    return (
      <div className="trace-frame">
        <div className="empty-state">{t('Loading...')}</div>
      </div>
    );
  }

  const traceStartMs = Number.isFinite(trace?.start_ms) ? Number(trace?.start_ms) : 0;
  const traceEndMs = Number.isFinite(trace?.end_ms) ? Number(trace?.end_ms) : traceStartMs;
  const totalSpanMs = Math.max(1, traceEndMs - traceStartMs);
  const winStartMs = traceStartMs + (totalSpanMs * zoomStartPct) / 100;
  const winDurationMs = Math.max(1, (totalSpanMs * zoomWidthPct) / 100);
  const critPct = trace?.summary.total_duration_ms
    ? Math.min(100, Math.round((trace.summary.critical_path_ms / trace.summary.total_duration_ms) * 100))
    : 0;
  const statusIsRunning = (trace?.session_status || '') === 'running' || isRunning;
  const hasErrors = (trace?.summary.error_count || 0) > 0;
  const pillClass = hasErrors ? 'pill-terminated' : statusIsRunning ? 'pill-running' : 'pill-idle';

  const hopsBreakdown = trace
    ? [
        trace.summary.sandbox_calls > 0 ? t('{n} sandbox', { n: trace.summary.sandbox_calls }) : null,
        trace.summary.mcp_calls > 0 ? t('{n} mcp', { n: trace.summary.mcp_calls }) : null,
        trace.summary.tool_calls > 0
          ? trace.summary.tool_calls === 1 ? t('{n} tool', { n: trace.summary.tool_calls }) : t('{n} tools', { n: trace.summary.tool_calls })
          : null,
      ]
        .filter(Boolean)
        .join(' · ') || '—'
    : '—';

  const selectedLabel = !mapSelection
    ? null
    : mapSelection.includes('/')
      ? mapSelection.slice(mapSelection.indexOf('/') + 1)
      : GROUP_TITLES[mapSelection as GroupId];

  return (
    <div className="trace-workbench" data-testid="distributed-trace-view">
      {/* Calm Workbench Bar */}
      <div className="trace-toolbar">
        <div className="trace-toolbar-left">
          {showOpenSession && (
            <span className="trace-session-heading" title={sessionTitle || sessionId}>
              {sessionTitle || compactId(sessionId)}
            </span>
          )}
          <span className={`pill ${pillClass}`}>{trace?.session_status ? SESSION_STATUS_LABEL[trace.session_status] || trace.session_status : isRunning ? t('running') : t('idle')}</span>
          {traceIDs.length > 0 && (
            <>
              {traceIDs.length > 1 ? (
                <select
                  aria-label={t('Select trace ID')}
                  className="trace-id-chip"
                  value={activeTraceId}
                  onChange={(e) => setSelectedTraceId(e.target.value)}
                >
                  {traceIDs.map((tid) => (
                    <option key={tid} value={tid}>
                      {compactId(tid)}
                    </option>
                  ))}
                </select>
              ) : null}
              <button
                type="button"
                className="trace-id-chip trace-id-chip-btn"
                title={activeTraceId}
                onClick={() => copyText('trace', activeTraceId)}
              >
                <span>{compactId(activeTraceId)}</span>
                <span className="trace-id-chip-action">{copiedKey === 'trace' ? t('Copied') : t('Copy')}</span>
              </button>
            </>
          )}
        </div>

        <div className="trace-toolbar-right">
          <div className="trace-segmented" role="group" aria-label={t('View')}>
            {(['split', 'topology', 'waterfall'] as ViewMode[]).map((m) => (
              <button
                key={m}
                type="button"
                className={viewMode === m ? 'is-active' : ''}
                onClick={() => setViewMode(m)}
              >
                {m === 'split' ? t('Overview') : m === 'topology' ? t('Map') : t('Waterfall')}
              </button>
            ))}
          </div>

          <button
            type="button"
            className={`btn btn-sm ${livePoll ? 'trace-btn-active' : 'btn-ghost'}`}
            onClick={() => setLivePoll((v) => !v)}
          >
            {livePoll ? t('Live') : t('Paused')}
          </button>

          <button type="button" className="btn btn-sm btn-ghost" onClick={() => void loadTrace(false)}>
            {t('Refresh')}
          </button>

          {externalUrl && (
            <a
              href={externalUrl}
              target="_blank"
              rel="noopener noreferrer"
              className="btn btn-sm btn-ghost"
            >
              Jaeger ↗
            </a>
          )}
        </div>
      </div>

      {error && <div className="alert alert-error">{error}</div>}

      {trace && (
        <>
          {/* Soft KPI Strip */}
          <div className="trace-kpi-strip">
            <div className="trace-kpi-cell">
              <div className="trace-kpi-label">{t('Duration')}</div>
              <div className="trace-kpi-value">{formatMs(trace.summary.total_duration_ms)}</div>
              <div className="trace-kpi-sub">
                {trace.summary.turn_count === 1 ? t('{n} turn', { n: trace.summary.turn_count }) : t('{n} turns', { n: trace.summary.turn_count })} · {traceSpans.length === 1 ? t('{n} span', { n: traceSpans.length }) : t('{n} spans', { n: traceSpans.length })}
              </div>
            </div>

            <div className="trace-kpi-cell">
              <div className="trace-kpi-label">{t('Critical path')}</div>
              <div className="trace-kpi-value">{formatMs(trace.summary.critical_path_ms)}</div>
              <div className="trace-crit-meter">
                <div className="trace-crit-meter-fill" style={{ width: `${critPct}%` }} />
              </div>
              <div className="trace-kpi-sub">{critPct}%</div>
            </div>

            <div className="trace-kpi-cell">
              <div className="trace-kpi-label">{t('Model calls')}</div>
              <div className="trace-kpi-value">{trace.summary.llm_calls}</div>
              <div className="trace-kpi-sub">
                {t('{input} in · {output} out', { input: formatNum(trace.summary.input_tokens), output: formatNum(trace.summary.output_tokens) })}
              </div>
            </div>

            <div className="trace-kpi-cell">
              <div className="trace-kpi-label">{t('Services')}</div>
              <div className="trace-kpi-value">{(trace.nodes || []).length}</div>
              <div className="trace-kpi-sub">{hopsBreakdown}</div>
            </div>

            <div className={`trace-kpi-cell ${hasErrors ? 'is-error-bg' : ''}`}>
              <div className="trace-kpi-label">{t('Errors')}</div>
              <div className={`trace-kpi-value ${hasErrors ? 'is-error' : ''}`}>
                {trace.summary.error_count}
              </div>
              <div className="trace-kpi-sub">
                {trace.summary.child_threads > 0
                  ? trace.summary.child_threads === 1 ? t('{n} subagent', { n: trace.summary.child_threads }) : t('{n} subagents', { n: trace.summary.child_threads })
                  : '—'}
              </div>
            </div>
          </div>

          {/* Cluster map: which instances this session's work ran on */}
          {(viewMode === 'split' || viewMode === 'topology') && (
            <div className="trace-frame">
              <div className="trace-frame-header">
                <div className="trace-frame-title">
                  <span>{t('Map')}</span>
                  {selectedLabel && (
                    <button type="button" className="trace-chip is-active" onClick={() => setMapSelection(null)}>
                      {t('Showing: {name} ×', { name: selectedLabel })}
                    </button>
                  )}
                </div>
                <div className="cl-legend">
                  <span><i className="cl-dot is-up" />{t('Online')}</span>
                  <span><i className="cl-dot is-seen" />{t('Seen only in traces')}</span>
                  <span><i className="cl-dot is-down" />{t('Unreachable')}</span>
                </div>
              </div>
              <ClusterMap
                variant="compact"
                model={clusterModel}
                usage={usage}
                live={live}
                selected={mapSelection}
                onSelect={setMapSelection}
                hotGroup={hoverGroup}
              />
            </div>
          )}

          {/* Execution Waterfall Frame */}
          {(viewMode === 'split' || viewMode === 'waterfall') && (
            <div className="trace-frame">
              <div className="trace-frame-header">
                <div className="trace-frame-title">
                  <span>{t('Waterfall')}</span>
                  <span className="trace-count-badge">{rows.length} / {traceSpans.length}</span>
                </div>

                <div className="trace-zoom-controls">
                  {isZoomed && (
                    <span className="trace-zoom-badge">
                      {zoomStartPct}%–{zoomStartPct + zoomWidthPct}%
                    </span>
                  )}
                  <button type="button" className="btn btn-sm btn-ghost" title={t('Zoom in')} aria-label={t('Zoom in')} onClick={zoomIn}>
                    +
                  </button>
                  <button type="button" className="btn btn-sm btn-ghost" title={t('Zoom out')} aria-label={t('Zoom out')} disabled={!isZoomed} onClick={zoomOut}>
                    −
                  </button>
                  <button type="button" className="btn btn-sm btn-ghost" title={t('Zoom to critical path')} onClick={fitCriticalPath}>
                    {t('Fit critical')}
                  </button>
                  {isZoomed && (
                    <button
                      type="button"
                      className="btn btn-sm btn-ghost"
                      onClick={() => {
                        setZoomStartPct(0);
                        setZoomWidthPct(100);
                      }}
                    >
                      {t('Reset')}
                    </button>
                  )}
                </div>
              </div>

              <div className="trace-filters-bar">
                <div className="trace-chip-row">
                  {(['all', 'llm', 'tool', 'sandbox', 'errors'] as KindFilter[]).map((k) => {
                    const isActive = k === 'all'
                      ? kindFilter === 'all' && !criticalOnly && mapSelection === null
                      : kindFilter === k;
                    return (
                      <button
                        key={k}
                        type="button"
                        className={`trace-chip ${isActive ? 'is-active' : ''}`}
                        onClick={() => {
                          if (k === 'all') {
                            setKindFilter('all');
                            setCriticalOnly(false);
                            setMapSelection(null);
                          } else {
                            setKindFilter(k);
                          }
                        }}
                      >
                        {k === 'all' ? t('All') : k === 'llm' ? 'LLM' : k === 'tool' ? t('Tools') : k === 'sandbox' ? t('Sandbox') : t('Errors')}
                      </button>
                    );
                  })}
                  <button
                    type="button"
                    className={`trace-chip ${criticalOnly ? 'is-active' : ''}`}
                    onClick={() => setCriticalOnly((v) => !v)}
                  >
                    {t('Critical Path')}
                  </button>
                  {selectedLabel && (
                    <button
                      type="button"
                      className="trace-chip is-active"
                      onClick={() => setMapSelection(null)}
                    >
                      {selectedLabel} ×
                    </button>
                  )}
                </div>

                <div className="trace-chip-row">
                  <input
                    type="search"
                    className="trace-search-input"
                    aria-label={t('Filter spans')}
                    placeholder={t('Search spans...')}
                    value={searchText}
                    onChange={(e) => setSearchText(e.target.value)}
                  />
                  <button type="button" className="btn btn-sm btn-ghost" onClick={toggleCollapseAll}>
                    {hasCollapsed ? t('Expand') : t('Collapse')}
                  </button>
                </div>
              </div>

              <div className="trace-waterfall-table">
                <div className="trace-wf-header">
                  <div>{t('Operation##span')}</div>
                  <div className="trace-wf-ruler">
                    <span>+{formatMs(winStartMs - traceStartMs)}</span>
                    <span>+{formatMs(winStartMs - traceStartMs + winDurationMs * 0.25)}</span>
                    <span>+{formatMs(winStartMs - traceStartMs + winDurationMs * 0.5)}</span>
                    <span>+{formatMs(winStartMs - traceStartMs + winDurationMs * 0.75)}</span>
                    <span>+{formatMs(winStartMs - traceStartMs + winDurationMs)}</span>
                  </div>
                  <div style={{ textAlign: 'right' }}>{t('Duration')}</div>
                </div>

                {rows.length === 0 ? (
                  <div className="empty-state">{t('No spans')}</div>
                ) : (
                  rows.map(({ span, depth, hasChildren }) => {
                    const spanStart = Number.isFinite(span.start_ms) ? span.start_ms : traceStartMs;
                    const spanEnd = Number.isFinite(span.end_ms) ? span.end_ms : spanStart;
                    const leftPct = ((spanStart - winStartMs) / winDurationMs) * 100;
                    const rightPct = ((spanEnd - winStartMs) / winDurationMs) * 100;
                    const clampedLeft = Math.max(0, Math.min(99.5, leftPct));
                    const clampedRight = Math.max(clampedLeft + 0.5, Math.min(100, rightPct));
                    const widthPct = Math.max(0.8, clampedRight - clampedLeft);
                    const hiddenOutOfWindow = !Number.isFinite(leftPct) || !Number.isFinite(rightPct) || rightPct < 0 || leftPct > 100;
                    const barColor = span.status === 'error' ? 'var(--red)' : serviceColor(span.service);
                    const label = friendlySpanLabel(span);

                    return (
                      <div
                        key={span.span_id}
                        data-testid={`trace-span-row-${span.span_id}`}
                        className={`trace-wf-row ${selectedSpan?.span_id === span.span_id ? 'is-selected' : ''} ${span.status === 'error' ? 'is-error' : ''}`}
                        onClick={() => setSelectedSpan(span)}
                        onMouseEnter={() => setHoverGroup(spanGroup(span.kind))}
                        onMouseLeave={() => setHoverGroup(null)}
                      >
                        <div className="trace-wf-name-cell" style={{ paddingLeft: `${depth * 12}px` }}>
                          {hasChildren ? (
                            <button
                              type="button"
                              className="trace-tree-toggle"
                              aria-label={collapsed.has(span.span_id) ? t('Expand children') : t('Collapse children')}
                              onClick={(e) => toggleCollapse(span.span_id, e)}
                            >
                              {collapsed.has(span.span_id) ? '▶' : '▼'}
                            </button>
                          ) : (
                            <span style={{ width: 18, flexShrink: 0 }} />
                          )}
                          <span className="trace-svc-dot" style={{ background: barColor }} />
                          <span className="trace-wf-title" title={`${span.service} · ${span.name}`}>
                            {label}
                          </span>
                          {span.thread_id && span.thread_id !== 'main' && (
                            <span className="trace-wf-tag">{span.thread_id}</span>
                          )}
                        </div>

                        <div className="trace-wf-track">
                          {!hiddenOutOfWindow && (
                            <div
                              className={`trace-wf-bar ${span.is_critical_path ? 'is-critical' : ''} ${span.status === 'error' ? 'is-error' : ''}`}
                              style={{
                                left: `${clampedLeft}%`,
                                width: `${widthPct}%`,
                                background: barColor,
                              }}
                            />
                          )}
                        </div>

                        <div className="trace-wf-dur-col">{formatMs(span.duration_ms)}</div>
                      </div>
                    );
                  })
                )}
              </div>
            </div>
          )}
        </>
      )}

      {/* Floating Rounded Span Inspector Drawer */}
      {selectedSpan && (
        <div
          className="trace-drawer-backdrop"
          role="presentation"
          onClick={() => setSelectedSpan(null)}
        >
          <aside
            className="trace-drawer"
            role="dialog"
            aria-label={t('Span Inspector')}
            onClick={(e) => e.stopPropagation()}
          >
            <div style={{ display: 'flex', justifyContent: 'space-between', alignItems: 'flex-start', gap: 10 }}>
              <div style={{ minWidth: 0 }}>
                <div style={{ display: 'flex', alignItems: 'center', gap: 7, marginBottom: 4 }}>
                  <span className="trace-svc-dot" style={{ background: serviceColor(selectedSpan.service) }} />
                  <span style={{ fontSize: 12.5, color: 'var(--ink-2)', fontWeight: 500 }}>
                    {FRIENDLY_SERVICE_LABELS[selectedSpan.service] || selectedSpan.service} · {selectedSpan.component}
                  </span>
                </div>
                <h3 style={{ margin: 0, fontSize: 16, fontWeight: 600, color: 'var(--ink)' }}>
                  {selectedSpan.attributes?.fallback_model ? friendlySpanLabel(selectedSpan) : selectedSpan.name}
                </h3>
              </div>
              <button type="button" className="btn btn-sm btn-ghost" onClick={() => setSelectedSpan(null)}>
                {t('Close')}
              </button>
            </div>

            <div className="trace-chip-row" style={{ marginTop: 12 }}>
              <span className={`pill ${selectedSpan.status === 'error' ? 'pill-terminated' : 'pill-success'}`}>
                {SPAN_STATUS_LABEL[selectedSpan.status] || selectedSpan.status}
              </span>
              <span className="trace-count-badge">{formatMs(selectedSpan.duration_ms)}</span>
              {selectedSpan.is_critical_path && (
                <span className="trace-chip is-active" style={{ cursor: 'default' }}>{t('Critical Path')}</span>
              )}
              {showOpenSession && navigate && (
                <button
                  type="button"
                  className="btn btn-sm"
                  onClick={() => {
                    setSelectedSpan(null);
                    navigate(`/sessions/${encodeURIComponent(sessionId)}`);
                  }}
                >
                  {t('Open Session ↗')}
                </button>
              )}
            </div>

            {selectedSpan.status === 'error' && selectedSpan.output_preview && (
              <div className="trace-drawer-error-box">
                {unwrapPreviewText(selectedSpan.output_preview)}
              </div>
            )}

            <div className="trace-drawer-section">
              <div className="trace-kv-grid">
                <div className="trace-kv-key">{t('Span')}</div>
                <div className="trace-kv-val" style={{ display: 'flex', alignItems: 'center', justifyContent: 'space-between', gap: 8 }}>
                  <span>{selectedSpan.span_id}</span>
                  <button
                    type="button"
                    className="btn btn-sm btn-ghost"
                    style={{ height: 22, padding: '0 8px', fontSize: 11.5 }}
                    onClick={() => copyText('span', selectedSpan.span_id)}
                  >
                    {copiedKey === 'span' ? t('Copied') : t('Copy')}
                  </button>
                </div>
                <div className="trace-kv-key">{t('Parent##span')}</div>
                <div className="trace-kv-val">
                  {selectedSpan.parent_span_id ? (
                    spanMap.has(selectedSpan.parent_span_id) ? (
                      <button
                        type="button"
                        className="trace-chip is-soft-outline"
                        onClick={() => setSelectedSpan(spanMap.get(selectedSpan.parent_span_id!) || null)}
                      >
                        {compactId(selectedSpan.parent_span_id)}
                      </button>
                    ) : (
                      selectedSpan.parent_span_id
                    )
                  ) : (
                    '—'
                  )}
                </div>
                <div className="trace-kv-key">{t('Trace')}</div>
                <div className="trace-kv-val">{selectedSpan.trace_id || activeTraceId || '—'}</div>
                <div className="trace-kv-key">{t('Thread')}</div>
                <div className="trace-kv-val">{selectedSpan.thread_id || 'main'}</div>
                <div className="trace-kv-key">{t('Timing')}</div>
                <div className="trace-kv-val">
                  +{formatMs((Number.isFinite(selectedSpan.start_ms) ? selectedSpan.start_ms : traceStartMs) - traceStartMs)} → +
                  {formatMs((Number.isFinite(selectedSpan.end_ms) ? selectedSpan.end_ms : traceStartMs) - traceStartMs)}
                </div>
                {selectedSpan.model && (
                  <>
                    <div className="trace-kv-key">{t('Model')}</div>
                    <div className="trace-kv-val">{selectedSpan.model}</div>
                  </>
                )}
                {(selectedSpan.input_tokens || selectedSpan.output_tokens) ? (
                  <>
                    <div className="trace-kv-key">{t('Tokens')}</div>
                    <div className="trace-kv-val">
                      {t('{input} in / {output} out', { input: formatNum(selectedSpan.input_tokens || 0), output: formatNum(selectedSpan.output_tokens || 0) })}
                    </div>
                  </>
                ) : null}
              </div>
            </div>

            {selectedSpan.input_preview && (
              <div className="trace-drawer-section">
                <div style={{ fontSize: 12, fontWeight: 600, color: 'var(--ink-2)' }}>{t('Input')}</div>
                <pre className="trace-pre">{selectedSpan.input_preview}</pre>
              </div>
            )}

            {selectedSpan.output_preview && selectedSpan.status !== 'error' && (
              <div className="trace-drawer-section">
                <div style={{ fontSize: 12, fontWeight: 600, color: 'var(--ink-2)' }}>{t('Output')}</div>
                <pre className="trace-pre">{selectedSpan.output_preview}</pre>
              </div>
            )}

            {selectedSpan.attributes && Object.keys(selectedSpan.attributes).length > 0 && (
              <div className="trace-drawer-section">
                <div style={{ fontSize: 12, fontWeight: 600, color: 'var(--ink-2)', marginBottom: 8 }}>
                  {t('Attributes')}
                </div>
                <div className="trace-kv-grid">
                  {Object.entries(selectedSpan.attributes)
                    .sort(([a], [b]) => selectedSpan.kind === 'llm'
                      ? MODEL_KEYS.indexOf(a) - MODEL_KEYS.indexOf(b)
                      : a.localeCompare(b))
                    .map(([k, v]) => {
                      const model = selectedSpan.kind === 'llm';
                      let value = v;
                      if (model && k === 'switch_delay_ms') value = formatMs(Number(v));
                      if (model && k === 'fallback_result') value = SPAN_STATUS_LABEL[v] ?? t('No recorded result');
                      if (model && k === 'stop_reason' && v === 'error') value = t('error');
                      return (
                        <React.Fragment key={k}>
                          <div className="trace-kv-key">{model ? MODEL_FIELDS[k] ?? k : k}</div>
                          <div className="trace-kv-val">{value}</div>
                        </React.Fragment>
                      );
                    })}
                </div>
              </div>
            )}
          </aside>
        </div>
      )}
    </div>
  );
};
