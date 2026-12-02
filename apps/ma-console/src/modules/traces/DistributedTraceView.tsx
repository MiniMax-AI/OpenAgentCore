import React, { useCallback, useEffect, useMemo, useRef, useState } from 'react';
import type { SessionTrace, TraceSpan, TraceTopologyEdge, TraceTopologyNode } from '../../core/types';
import { useAuth } from '../auth/AuthContext';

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
  client: 'Client',
  'oac-api': 'API Gateway',
  'event-log': 'Event Log',
  'oac-runner': 'Runner',
  'harness-driver': 'Driver',
  'llm-upstream': 'LLM',
  'mcp-server': 'MCP Server',
  'web-fetch': 'Web Fetch',
  'oac-dispatcher': 'Dispatcher',
  'microvm-worker': 'MicroVM',
  subagent: 'Subagents',
};

const LAYER_TITLES = [
  'Entry',
  'Orchestration',
  'Execution',
  'External',
];

const DEFAULT_LAYER_BY_NODE: Record<string, number> = {
  client: 0,
  'oac-api': 0,
  'event-log': 1,
  'oac-runner': 1,
  'oac-dispatcher': 1,
  'harness-driver': 2,
  'microvm-worker': 2,
  subagent: 2,
  'llm-upstream': 3,
  'mcp-server': 3,
  'web-fetch': 3,
};

const LAYER_NAME_TO_COL: Record<string, number> = {
  client: 0,
  control: 0,
  runner: 1,
  driver: 2,
  execution: 2,
  upstream: 3,
};

function resolveColumnIndex(node: TraceTopologyNode): number {
  if (node.id in DEFAULT_LAYER_BY_NODE) {
    return DEFAULT_LAYER_BY_NODE[node.id];
  }
  if (typeof node.layer === 'number' && Number.isFinite(node.layer)) {
    return Math.max(0, Math.min(3, Math.round(node.layer)));
  }
  if (typeof node.layer === 'string') {
    const mapped = LAYER_NAME_TO_COL[node.layer.toLowerCase()];
    if (mapped !== undefined) return mapped;
  }
  return 1;
}

function serviceColor(svc: string): string {
  return SERVICE_COLORS[svc] || 'var(--series-1)';
}

function friendlyNodeLabel(node: TraceTopologyNode): string {
  return FRIENDLY_SERVICE_LABELS[node.id] || node.label;
}

function friendlySpanLabel(span: TraceSpan): string {
  const n = span.name || '';
  if (n === 'turn.main') return 'Main Turn';
  if (n.startsWith('turn.')) return `Turn (${n.slice(5)})`;
  if (n === 'user.message') return 'User prompt';
  if (n.startsWith('llm.')) return n.slice(4);
  if (n.startsWith('tool.')) return n.slice(5);
  if (n.startsWith('work.')) return `Sandbox ${n.slice(5).replace('_', ' ')}`;
  if (n.startsWith('worker.rpc.')) return `RPC: ${n.slice(11)}`;
  return n;
}

function protocolColor(proto: string, errCount: number): string {
  if (errCount > 0) return 'var(--red)';
  const p = (proto || '').toLowerCase();
  if (p.includes('mcp') || p.includes('vm') || p.includes('vsock') || p.includes('rpc')) return 'var(--series-6)';
  if (p.includes('work') || p.includes('queue')) return 'var(--series-3)';
  if (p.includes('llm') || p.includes('sse')) return 'var(--series-4)';
  return 'var(--series-1)';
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

function plural(n: number, singular: string, pluralForm?: string): string {
  return `${n} ${n === 1 ? singular : (pluralForm || `${singular}s`)}`;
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

interface PositionedNode {
  node: TraceTopologyNode;
  x: number;
  y: number;
  w: number;
  h: number;
}

function layoutTopology(nodes: TraceTopologyNode[]): {
  positioned: Record<string, PositionedNode>;
  width: number;
  height: number;
} {
  const width = 960;
  const colX = [20, 272, 524, 776];
  const nodeW = 160;
  const nodeH = 56;
  const topPad = 42;
  const rowGap = 20;

  const layers: TraceTopologyNode[][] = [[], [], [], []];
  for (const n of nodes) {
    layers[resolveColumnIndex(n)].push(n);
  }
  const maxRows = Math.max(1, ...layers.map((l) => l.length));
  const innerH = maxRows * nodeH + Math.max(0, maxRows - 1) * rowGap;
  const height = Math.max(204, topPad + innerH + 18);

  const positioned: Record<string, PositionedNode> = {};
  layers.forEach((col, li) => {
    const colH = col.length * nodeH + Math.max(0, col.length - 1) * rowGap;
    const startY = topPad + Math.max(0, (innerH - colH) / 2);
    col.forEach((n, ri) => {
      positioned[n.id] = {
        node: n,
        x: colX[li],
        y: startY + ri * (nodeH + rowGap),
        w: nodeW,
        h: nodeH,
      };
    });
  });

  return { positioned, width, height };
}

export const DistributedTraceView: React.FC<DistributedTraceViewProps> = ({
  sessionId,
  sessionTitle,
  isRunning = false,
  navigate,
  showOpenSession = false,
}) => {
  const { api, config, workspaceEpoch } = useAuth();
  const [trace, setTrace] = useState<SessionTrace | null>(null);
  const [loading, setLoading] = useState<boolean>(Boolean(sessionId));
  const [error, setError] = useState('');
  const [viewMode, setViewMode] = useState<ViewMode>('split');
  const [livePoll, setLivePoll] = useState<boolean>(isRunning);
  const [selectedTraceId, setSelectedTraceId] = useState<string>('');
  const [copiedKey, setCopiedKey] = useState<string>('');

  const [selectedService, setSelectedService] = useState<string | null>(null);
  const [hoveredNode, setHoveredNode] = useState<TraceTopologyNode | null>(null);
  const [hoveredEdge, setHoveredEdge] = useState<TraceTopologyEdge | null>(null);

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
    setSelectedService(null);
    setHoveredNode(null);
    setHoveredEdge(null);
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
      setError(err instanceof Error ? err.message : 'Failed to load trace');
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

  const traceNodes = trace?.nodes || [];
  const traceEdges = trace?.edges || [];
  const traceSpans = trace?.spans || [];
  const traceIDs = trace?.trace_ids || [];

  const topo = useMemo(() => layoutTopology(traceNodes), [traceNodes]);

  const neighborSet = useMemo(() => {
    if (!selectedService) return null;
    const set = new Set<string>([selectedService]);
    for (const e of traceEdges) {
      if (e.from === selectedService) set.add(e.to);
      if (e.to === selectedService) set.add(e.from);
    }
    return set;
  }, [selectedService, traceEdges]);

  const spanMap = useMemo(() => {
    const m = new Map<string, TraceSpan>();
    for (const s of traceSpans) m.set(s.span_id, s);
    return m;
  }, [traceSpans]);

  const rows = useMemo(() => {
    if (!traceSpans.length) return [];
    const q = searchText.trim().toLowerCase();
    return buildSpanTree(traceSpans, collapsed, (s) => {
      if (selectedService && s.service !== selectedService) return false;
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
  }, [traceSpans, collapsed, selectedService, criticalOnly, kindFilter, searchText]);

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
        <div className="empty-state">Select a session</div>
      </div>
    );
  }

  if (loading && !trace) {
    return (
      <div className="trace-frame">
        <div className="empty-state">Loading trace...</div>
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
        trace.summary.sandbox_calls > 0 ? `${trace.summary.sandbox_calls} vm` : null,
        trace.summary.mcp_calls > 0 ? `${trace.summary.mcp_calls} mcp` : null,
        trace.summary.tool_calls > 0 ? plural(trace.summary.tool_calls, 'tool') : null,
      ]
        .filter(Boolean)
        .join(' · ') || '—'
    : '—';

  const selectedLabel = selectedService
    ? FRIENDLY_SERVICE_LABELS[selectedService] || selectedService
    : null;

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
          <span className={`pill ${pillClass}`}>{trace?.session_status || (isRunning ? 'running' : 'idle')}</span>
          {traceIDs.length > 0 && (
            <>
              {traceIDs.length > 1 ? (
                <select
                  aria-label="Select trace ID"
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
                <span className="trace-id-chip-action">{copiedKey === 'trace' ? 'Copied' : 'Copy'}</span>
              </button>
            </>
          )}
        </div>

        <div className="trace-toolbar-right">
          <div className="trace-segmented" role="group" aria-label="View">
            {(['split', 'topology', 'waterfall'] as ViewMode[]).map((m) => (
              <button
                key={m}
                type="button"
                className={viewMode === m ? 'is-active' : ''}
                onClick={() => setViewMode(m)}
              >
                {m === 'split' ? 'Overview' : m === 'topology' ? 'Topology' : 'Waterfall'}
              </button>
            ))}
          </div>

          <button
            type="button"
            className={`btn btn-sm ${livePoll ? 'trace-btn-active' : 'btn-ghost'}`}
            onClick={() => setLivePoll((v) => !v)}
          >
            {livePoll ? 'Live' : 'Paused'}
          </button>

          <button type="button" className="btn btn-sm btn-ghost" onClick={() => void loadTrace(false)}>
            Refresh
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
              <div className="trace-kpi-label">Duration</div>
              <div className="trace-kpi-value">{formatMs(trace.summary.total_duration_ms)}</div>
              <div className="trace-kpi-sub">
                {plural(trace.summary.turn_count, 'turn')} · {plural(traceSpans.length, 'span')}
              </div>
            </div>

            <div className="trace-kpi-cell">
              <div className="trace-kpi-label">Critical path</div>
              <div className="trace-kpi-value">{formatMs(trace.summary.critical_path_ms)}</div>
              <div className="trace-crit-meter">
                <div className="trace-crit-meter-fill" style={{ width: `${critPct}%` }} />
              </div>
              <div className="trace-kpi-sub">{critPct}%</div>
            </div>

            <div className="trace-kpi-cell">
              <div className="trace-kpi-label">Model calls</div>
              <div className="trace-kpi-value">{trace.summary.llm_calls}</div>
              <div className="trace-kpi-sub">
                {formatNum(trace.summary.input_tokens)} in · {formatNum(trace.summary.output_tokens)} out
              </div>
            </div>

            <div className="trace-kpi-cell">
              <div className="trace-kpi-label">Services</div>
              <div className="trace-kpi-value">{traceNodes.length}</div>
              <div className="trace-kpi-sub">{hopsBreakdown}</div>
            </div>

            <div className={`trace-kpi-cell ${hasErrors ? 'is-error-bg' : ''}`}>
              <div className="trace-kpi-label">Errors</div>
              <div className={`trace-kpi-value ${hasErrors ? 'is-error' : ''}`}>
                {trace.summary.error_count}
              </div>
              <div className="trace-kpi-sub">
                {trace.summary.child_threads > 0 ? plural(trace.summary.child_threads, 'subagent') : '—'}
              </div>
            </div>
          </div>

          {/* Service Mesh Topology Frame */}
          {(viewMode === 'split' || viewMode === 'topology') && (
            <div className="trace-frame">
              <div className="trace-frame-header">
                <div className="trace-frame-title">
                  <span>Topology</span>
                  {selectedLabel && (
                    <button
                      type="button"
                      className="trace-chip is-active"
                      onClick={() => setSelectedService(null)}
                    >
                      Showing: {selectedLabel} ×
                    </button>
                  )}
                  {hoveredNode && (
                    <span className="trace-count-badge">
                      {friendlyNodeLabel(hoveredNode)}: {hoveredNode.count} ops · {formatMs(hoveredNode.total_ms)}
                      {hoveredNode.error_count > 0 ? ` · ${hoveredNode.error_count} err` : ''}
                    </span>
                  )}
                  {!hoveredNode && hoveredEdge && (
                    <span className="trace-count-badge">
                      {FRIENDLY_SERVICE_LABELS[hoveredEdge.from] || hoveredEdge.from} → {FRIENDLY_SERVICE_LABELS[hoveredEdge.to] || hoveredEdge.to}: {hoveredEdge.count}× · {formatMs(hoveredEdge.avg_ms)}
                    </span>
                  )}
                </div>

                <div className="trace-legend">
                  <span className="trace-legend-item">
                    <span className="trace-legend-dot" style={{ background: 'var(--series-1)' }} /> Control
                  </span>
                  <span className="trace-legend-item">
                    <span className="trace-legend-dot" style={{ background: 'var(--series-4)' }} /> LLM
                  </span>
                  <span className="trace-legend-item">
                    <span className="trace-legend-dot" style={{ background: 'var(--series-3)' }} /> Queue
                  </span>
                  <span className="trace-legend-item">
                    <span className="trace-legend-dot" style={{ background: 'var(--series-6)' }} /> MicroVM / MCP
                  </span>
                  <span className="trace-legend-item">
                    <span className="trace-legend-dot" style={{ background: 'var(--red)' }} /> Error
                  </span>
                </div>
              </div>

              {traceNodes.length === 0 ? (
                <div className="empty-state">No topology data</div>
              ) : (
                <div className="trace-topo-canvas-wrap">
                  <svg
                    className="trace-topo-svg"
                    viewBox={`0 0 ${topo.width} ${topo.height}`}
                    role="img"
                    aria-label="Distributed service topology graph"
                  >
                    <defs>
                      <marker id="trace-arrow" viewBox="0 0 10 10" refX="8" refY="5" markerWidth="5" markerHeight="5" orient="auto-start-reverse">
                        <path d="M 0 1 L 10 5 L 0 9 z" fill="context-stroke" />
                      </marker>
                      <filter id="soft-node-shadow" x="-8%" y="-12%" width="116%" height="132%">
                        <feDropShadow dx="0" dy="2" stdDeviation="3" floodColor="#0f172a" floodOpacity="0.06" />
                      </filter>
                    </defs>

                    {[20, 272, 524, 776].map((cx, i) => (
                      <g key={LAYER_TITLES[i]}>
                        {i > 0 && (
                          <line x1={cx - 18} y1={12} x2={cx - 18} y2={topo.height - 12} stroke="var(--line-soft)" strokeDasharray="3 4" />
                        )}
                        <text x={cx} y={24} fill="var(--ink-3)" fontSize="11" fontWeight="500">
                          {LAYER_TITLES[i]}
                        </text>
                      </g>
                    ))}

                    {traceEdges.map((edge, idx) => {
                      const src = topo.positioned[edge.from];
                      const dst = topo.positioned[edge.to];
                      if (!src || !dst) return null;
                      const sameCol = Math.abs(src.x - dst.x) < 10;
                      const sx = sameCol ? src.x + src.w / 2 : src.x + src.w;
                      const sy = sameCol ? (src.y < dst.y ? src.y + src.h : src.y) : src.y + src.h / 2;
                      const dx = sameCol ? dst.x + dst.w / 2 : dst.x;
                      const dy = sameCol ? (src.y < dst.y ? dst.y : dst.y + dst.h) : dst.y + dst.h / 2;
                      const c1x = sameCol ? sx + 42 : sx + (dx - sx) * 0.45;
                      const c1y = sameCol ? (sy + dy) / 2 : sy;
                      const c2x = sameCol ? dx + 42 : dx - (dx - sx) * 0.45;
                      const c2y = sameCol ? (sy + dy) / 2 : dy;
                      const d = `M ${sx} ${sy} C ${c1x} ${c1y}, ${c2x} ${c2y}, ${dx} ${dy}`;
                      const color = protocolColor(edge.protocol, edge.error_count);
                      const dimmed = selectedService !== null && edge.from !== selectedService && edge.to !== selectedService;
                      const corridorSlots = [0.27, 0.52, 0.74, 0.4];
                      const t = sameCol ? 0.5 : corridorSlots[idx % corridorSlots.length];
                      const omt = 1 - t;
                      const midX = sameCol
                        ? sx + 36
                        : omt * omt * omt * sx + 3 * omt * omt * t * c1x + 3 * omt * t * t * c2x + t * t * t * dx;
                      const midY = omt * omt * omt * sy + 3 * omt * omt * t * c1y + 3 * omt * t * t * c2y + t * t * t * dy;

                      return (
                        <g
                          key={`${edge.from}-${edge.to}-${idx}`}
                          style={{ opacity: dimmed ? 0.16 : 1, transition: 'opacity 150ms ease' }}
                          onMouseEnter={() => setHoveredEdge(edge)}
                          onMouseLeave={() => setHoveredEdge(null)}
                        >
                          <path d={d} fill="none" stroke={color} strokeOpacity={0.2} strokeWidth={2.2} />
                          <path
                            d={d}
                            fill="none"
                            stroke={color}
                            strokeWidth={1.5}
                            className="trace-edge-flow"
                            markerEnd="url(#trace-arrow)"
                          />
                          <rect
                            style={{ pointerEvents: 'none' }}
                            x={midX - 31}
                            y={midY - 9}
                            width={62}
                            height={18}
                            rx={9}
                            fill="var(--surface)"
                            stroke="var(--line-soft)"
                            strokeWidth={1}
                          />
                          <text x={midX} y={midY + 3} textAnchor="middle" fill="var(--ink-2)" fontSize="9.5" fontFamily="var(--font-mono)">
                            {edge.count}× {formatMs(edge.avg_ms)}
                          </text>
                        </g>
                      );
                    })}

                    {Object.values(topo.positioned).map(({ node, x, y, w, h }) => {
                      const hasNodeErr = node.error_count > 0;
                      const accent = hasNodeErr ? 'var(--red)' : serviceColor(node.id);
                      const isSelected = selectedService === node.id;
                      const isDimmed = neighborSet !== null && !neighborSet.has(node.id);
                      return (
                        <g
                          key={node.id}
                          className={`trace-node-card ${isDimmed ? 'is-dimmed' : ''}`}
                          onClick={() => setSelectedService((prev) => (prev === node.id ? null : node.id))}
                          onMouseEnter={() => setHoveredNode(node)}
                          onMouseLeave={() => setHoveredNode(null)}
                        >
                          <rect
                            x={x}
                            y={y}
                            width={w}
                            height={h}
                            rx={12}
                            fill="var(--surface)"
                            stroke={isSelected ? 'var(--accent)' : hasNodeErr ? 'var(--red)' : 'var(--line-soft)'}
                            strokeWidth={isSelected ? 2 : 1}
                            filter="url(#soft-node-shadow)"
                          />
                          <rect x={x + 4} y={y + 11} width={3.5} height={h - 22} rx={2} fill={accent} />
                          {hasNodeErr ? (
                            <g>
                              <rect x={x + w - 44} y={y + 9} width={34} height={15} rx={7.5} fill="var(--red-tint)" />
                              <text x={x + w - 27} y={y + 19.5} textAnchor="middle" fill="var(--red)" fontSize="9.5" fontWeight="600">
                                {node.error_count} err
                              </text>
                            </g>
                          ) : (
                            <circle cx={x + w - 13} cy={y + 16} r={3.2} fill={accent} />
                          )}
                          <text x={x + 15} y={y + 23} fill="var(--ink)" fontSize="12.5" fontWeight="600">
                            {friendlyNodeLabel(node)}
                          </text>
                          <text x={x + 15} y={y + 42} fill="var(--ink-2)" fontSize="11" fontFamily="var(--font-mono)">
                            {node.count} ops · {formatMs(node.total_ms)}
                          </text>
                        </g>
                      );
                    })}
                  </svg>
                </div>
              )}
            </div>
          )}

          {/* Execution Waterfall Frame */}
          {(viewMode === 'split' || viewMode === 'waterfall') && (
            <div className="trace-frame">
              <div className="trace-frame-header">
                <div className="trace-frame-title">
                  <span>Waterfall</span>
                  <span className="trace-count-badge">{rows.length} / {traceSpans.length}</span>
                </div>

                <div className="trace-zoom-controls">
                  {isZoomed && (
                    <span className="trace-zoom-badge">
                      {zoomStartPct}%–{zoomStartPct + zoomWidthPct}%
                    </span>
                  )}
                  <button type="button" className="btn btn-sm btn-ghost" title="Zoom in" aria-label="Zoom in" onClick={zoomIn}>
                    +
                  </button>
                  <button type="button" className="btn btn-sm btn-ghost" title="Zoom out" aria-label="Zoom out" disabled={!isZoomed} onClick={zoomOut}>
                    −
                  </button>
                  <button type="button" className="btn btn-sm btn-ghost" title="Zoom to critical path" onClick={fitCriticalPath}>
                    Fit critical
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
                      Reset
                    </button>
                  )}
                </div>
              </div>

              <div className="trace-filters-bar">
                <div className="trace-chip-row">
                  {(['all', 'llm', 'tool', 'sandbox', 'errors'] as KindFilter[]).map((k) => {
                    const isActive = k === 'all'
                      ? kindFilter === 'all' && !criticalOnly && selectedService === null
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
                            setSelectedService(null);
                          } else {
                            setKindFilter(k);
                          }
                        }}
                      >
                        {k === 'all' ? 'All' : k === 'llm' ? 'LLM' : k === 'tool' ? 'Tools' : k.charAt(0).toUpperCase() + k.slice(1)}
                      </button>
                    );
                  })}
                  <button
                    type="button"
                    className={`trace-chip ${criticalOnly ? 'is-active' : ''}`}
                    onClick={() => setCriticalOnly((v) => !v)}
                  >
                    Critical Path
                  </button>
                  {selectedLabel && (
                    <button
                      type="button"
                      className="trace-chip is-active"
                      onClick={() => setSelectedService(null)}
                    >
                      {selectedLabel} ×
                    </button>
                  )}
                </div>

                <div className="trace-chip-row">
                  <input
                    type="search"
                    className="trace-search-input"
                    aria-label="Filter spans"
                    placeholder="Search spans..."
                    value={searchText}
                    onChange={(e) => setSearchText(e.target.value)}
                  />
                  <button type="button" className="btn btn-sm btn-ghost" onClick={toggleCollapseAll}>
                    {hasCollapsed ? 'Expand' : 'Collapse'}
                  </button>
                </div>
              </div>

              <div className="trace-waterfall-table">
                <div className="trace-wf-header">
                  <div>Operation</div>
                  <div className="trace-wf-ruler">
                    <span>+{formatMs(winStartMs - traceStartMs)}</span>
                    <span>+{formatMs(winStartMs - traceStartMs + winDurationMs * 0.25)}</span>
                    <span>+{formatMs(winStartMs - traceStartMs + winDurationMs * 0.5)}</span>
                    <span>+{formatMs(winStartMs - traceStartMs + winDurationMs * 0.75)}</span>
                    <span>+{formatMs(winStartMs - traceStartMs + winDurationMs)}</span>
                  </div>
                  <div style={{ textAlign: 'right' }}>Duration</div>
                </div>

                {rows.length === 0 ? (
                  <div className="empty-state">No spans</div>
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
                      >
                        <div className="trace-wf-name-cell" style={{ paddingLeft: `${depth * 12}px` }}>
                          {hasChildren ? (
                            <button
                              type="button"
                              className="trace-tree-toggle"
                              aria-label={collapsed.has(span.span_id) ? 'Expand children' : 'Collapse children'}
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
            aria-label="Span Inspector"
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
                  {selectedSpan.name}
                </h3>
              </div>
              <button type="button" className="btn btn-sm btn-ghost" onClick={() => setSelectedSpan(null)}>
                Close
              </button>
            </div>

            <div className="trace-chip-row" style={{ marginTop: 12 }}>
              <span className={`pill ${selectedSpan.status === 'error' ? 'pill-terminated' : 'pill-success'}`}>
                {selectedSpan.status}
              </span>
              <span className="trace-count-badge">{formatMs(selectedSpan.duration_ms)}</span>
              {selectedSpan.is_critical_path && (
                <span className="trace-chip is-active" style={{ cursor: 'default' }}>Critical Path</span>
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
                  Open Session ↗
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
                <div className="trace-kv-key">Span</div>
                <div className="trace-kv-val" style={{ display: 'flex', alignItems: 'center', justifyContent: 'space-between', gap: 8 }}>
                  <span>{selectedSpan.span_id}</span>
                  <button
                    type="button"
                    className="btn btn-sm btn-ghost"
                    style={{ height: 22, padding: '0 8px', fontSize: 11.5 }}
                    onClick={() => copyText('span', selectedSpan.span_id)}
                  >
                    {copiedKey === 'span' ? 'Copied' : 'Copy'}
                  </button>
                </div>
                <div className="trace-kv-key">Parent</div>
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
                <div className="trace-kv-key">Trace</div>
                <div className="trace-kv-val">{selectedSpan.trace_id || activeTraceId || '—'}</div>
                <div className="trace-kv-key">Thread</div>
                <div className="trace-kv-val">{selectedSpan.thread_id || 'main'}</div>
                <div className="trace-kv-key">Timing</div>
                <div className="trace-kv-val">
                  +{formatMs((Number.isFinite(selectedSpan.start_ms) ? selectedSpan.start_ms : traceStartMs) - traceStartMs)} → +
                  {formatMs((Number.isFinite(selectedSpan.end_ms) ? selectedSpan.end_ms : traceStartMs) - traceStartMs)}
                </div>
                {selectedSpan.model && (
                  <>
                    <div className="trace-kv-key">Model</div>
                    <div className="trace-kv-val">{selectedSpan.model}</div>
                  </>
                )}
                {(selectedSpan.input_tokens || selectedSpan.output_tokens) ? (
                  <>
                    <div className="trace-kv-key">Tokens</div>
                    <div className="trace-kv-val">
                      {formatNum(selectedSpan.input_tokens || 0)} in / {formatNum(selectedSpan.output_tokens || 0)} out
                    </div>
                  </>
                ) : null}
              </div>
            </div>

            {selectedSpan.input_preview && (
              <div className="trace-drawer-section">
                <div style={{ fontSize: 12, fontWeight: 600, color: 'var(--ink-2)' }}>Input</div>
                <pre className="trace-pre">{selectedSpan.input_preview}</pre>
              </div>
            )}

            {selectedSpan.output_preview && selectedSpan.status !== 'error' && (
              <div className="trace-drawer-section">
                <div style={{ fontSize: 12, fontWeight: 600, color: 'var(--ink-2)' }}>Output</div>
                <pre className="trace-pre">{selectedSpan.output_preview}</pre>
              </div>
            )}

            {selectedSpan.attributes && Object.keys(selectedSpan.attributes).length > 0 && (
              <div className="trace-drawer-section">
                <div style={{ fontSize: 12, fontWeight: 600, color: 'var(--ink-2)', marginBottom: 8 }}>
                  Attributes
                </div>
                <div className="trace-kv-grid">
                  {Object.entries(selectedSpan.attributes)
                    .sort(([a], [b]) => a.localeCompare(b))
                    .map(([k, v]) => (
                      <React.Fragment key={k}>
                        <div className="trace-kv-key">{k}</div>
                        <div className="trace-kv-val">{v}</div>
                      </React.Fragment>
                    ))}
                </div>
              </div>
            )}
          </aside>
        </div>
      )}
    </div>
  );
};
