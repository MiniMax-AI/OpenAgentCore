import React, { useEffect, useMemo, useRef, useState } from 'react';
import { t } from '../../core/i18n';
import {
  GROUP_TITLES,
  HOPS,
  shortId,
  type ClusterModel,
  type GroupId,
  type InstanceGroup,
  type MapInstance,
  type SessionUsage,
  type WireId,
} from './clusterModel';

// The map is drawn on a fixed stage and only scaled down when the panel is narrower. Boxes
// never move between refreshes: only their rows change.
//   full:    the whole system, sized for the console's content column at a 1440px window.
//   compact: the parts a session's work passes through, sized to sit beside the session list.
export type MapVariant = 'full' | 'compact';
const STAGE_W: Record<MapVariant, number> = { full: 1120, compact: 860 };
const MAP_PADDING = 32;
const HEAD_H = 34;
const ROW_H = 26;
const SUB_H = 23;
const MIN_SCALE = 0.72;

interface Box {
  id: GroupId;
  x: number;
  w: number;
  row: 1 | 2;
  color: string;
}

const BOXES: Record<MapVariant, Box[]> = {
  full: [
    { id: 'app', x: 0, w: 140, row: 1, color: 'var(--ink-3)' },
    { id: 'cp', x: 216, w: 236, row: 1, color: 'var(--ink-3)' },
    { id: 'log', x: 528, w: 200, row: 1, color: 'var(--ink-2)' },
    { id: 'runner', x: 812, w: 308, row: 1, color: 'var(--series-5)' },
    { id: 'obs', x: 0, w: 200, row: 2, color: 'var(--ink-3)' },
    { id: 'disp', x: 216, w: 236, row: 2, color: 'var(--series-6)' },
    { id: 'sandbox', x: 528, w: 200, row: 2, color: 'var(--series-6)' },
    { id: 'model', x: 812, w: 148, row: 2, color: 'var(--series-1)' },
    { id: 'tools', x: 972, w: 148, row: 2, color: 'var(--series-3)' },
  ],
  compact: [
    { id: 'cp', x: 0, w: 236, row: 1, color: 'var(--ink-3)' },
    { id: 'log', x: 312, w: 200, row: 1, color: 'var(--ink-2)' },
    { id: 'runner', x: 596, w: 264, row: 1, color: 'var(--series-5)' },
    { id: 'disp', x: 0, w: 236, row: 2, color: 'var(--series-6)' },
    { id: 'sandbox', x: 312, w: 200, row: 2, color: 'var(--series-6)' },
    { id: 'model', x: 596, w: 126, row: 2, color: 'var(--series-1)' },
    { id: 'tools', x: 734, w: 126, row: 2, color: 'var(--series-3)' },
  ],
};

const WIRE_LABELS: Record<WireId, string> = {
  app: 'HTTP / SSE',
  log: t('Events'),
  runner: t('Lease / bell'),
  model: t('Model call'),
  disp: t('Internal RPC: claim sandbox work'),
  sandbox: t('Create / run'),
  back: t('Worker RPC: tool results'),
  tools: 'MCP',
};
const COMPACT_WIRE_LABELS: Partial<Record<WireId, string>> = { disp: t('Internal RPC'), back: 'Worker RPC' };

type Row =
  | { t: 'inst'; inst: MapInstance }
  | { t: 'plain'; name: string; meta?: string; mono?: boolean; status?: 'up' | 'down' }
  | { t: 'sub'; label: string }
  | { t: 'note'; text: string };

function instanceRows(list: MapInstance[], max: number): Row[] {
  if (list.length === 0) return [{ t: 'note', text: t('None yet') }];
  const shown = list.slice(0, list.length > max ? max - 1 : max);
  const rows: Row[] = shown.map((inst) => ({ t: 'inst', inst }));
  if (list.length > shown.length) rows.push({ t: 'note', text: t('{n} more', { n: list.length - shown.length }) });
  return rows;
}

function buildRows(model: ClusterModel, variant: MapVariant): Record<GroupId, Row[]> {
  const plain = (name: string, meta?: string, mono?: boolean): Row => ({ t: 'plain', name, meta, mono });
  const g = model.groups;
  if (variant === 'compact') {
    return {
      app: [],
      obs: [],
      cp: instanceRows(g.cp, 3),
      log: instanceRows(g.log, 2),
      runner: instanceRows(g.runner, 4),
      model: instanceRows(g.model, 3),
      disp: instanceRows(g.disp, 4),
      sandbox: instanceRows(g.sandbox, 4),
      tools: instanceRows(g.tools, 3),
    };
  }
  return {
    app: [plain('SDK / API'), plain('Console'), plain(t('Webhook Endpoints'))],
    cp: [
      ...instanceRows(g.cp, 3),
      { t: 'sub', label: t('Inside') },
      ...['REST / SSE API', t('Internal RPC'), 'Worker RPC', t('Outbox delivery'), t('Automation engine')].map((n) => plain(n)),
    ],
    log: [
      ...instanceRows(g.log, 2),
      { t: 'sub', label: t('What it stores') },
      plain(t('Event log'), 'events', true),
      plain(t('Run leases'), 'run_leases', true),
      plain(t('Work queue'), 'work', true),
      plain(t('Sandboxes'), 'sandboxes', true),
      plain(t('Outbox'), 'outbox', true),
    ],
    runner: [
      ...instanceRows(g.runner, 4),
      ...(model.harnesses.length > 0
        ? [
            { t: 'sub', label: t('Harnesses') } as Row,
            ...model.harnesses.slice(0, 3).map((h): Row => ({ t: 'plain', name: h.id, meta: h.version, mono: true, status: h.status === 'failed' ? 'down' : 'up' })),
          ]
        : []),
    ],
    model: instanceRows(g.model, 3),
    disp: instanceRows(g.disp, 5),
    sandbox: [
      ...instanceRows(g.sandbox, 5),
      ...(model.environments.length > 0
        ? [
            { t: 'sub', label: t('Environments') } as Row,
            ...model.environments.slice(0, 2).map((e) => plain(e.name, e.kind === 'self_hosted' ? t('Self-hosted') : e.kind === 'cloud' ? t('Cloud') : e.kind)),
          ]
        : []),
    ],
    tools: instanceRows(g.tools, 4),
    obs: [
      { t: 'plain', name: t('Health check'), meta: model.storeUp ? t('OK') : t('Failing'), status: model.storeUp ? 'up' : 'down' },
      plain(t('Prometheus metrics'), model.metricsEnabled ? t('On') : t('Off')),
      plain(t('Tracing'), model.tracedSessions === 1 ? t('{n} session', { n: model.tracedSessions }) : t('{n} sessions', { n: model.tracedSessions })),
    ],
  };
}

function boxHeight(rows: Row[]): number {
  return HEAD_H + rows.reduce((n, r) => n + (r.t === 'sub' ? SUB_H : ROW_H), 0) + 2;
}

function countLabel(list: MapInstance[] | undefined): { text: string; bad: boolean } | null {
  if (!list || list.length === 0) return null;
  const known = list.filter((x) => x.status === 'up' || x.status === 'down');
  if (known.length === 0) return { text: String(list.length), bad: false };
  const up = known.filter((x) => x.status === 'up').length;
  return { text: t('{up}/{total} online', { up, total: known.length }), bad: up < known.length };
}

const STATE_LABELS: Record<string, string> = { queued: t('Queued'), starting: t('Starting'), active: t('Running'), stopped: t('Stopped') };

function instanceMeta(inst: MapInstance, nowMs: number): { text: string; mono: boolean; bad: boolean } {
  if (inst.status === 'down') {
    const silent = inst.lastHeartbeatMs ? Math.max(0, Math.round((nowMs - inst.lastHeartbeatMs) / 1000)) : 0;
    return { text: silent ? t('Silent for {n} s', { n: silent }) : t('Unreachable'), mono: false, bad: true };
  }
  if (inst.kind === 'edge') return { text: t('Edge'), mono: false, bad: false };
  if (inst.addr && inst.addr !== inst.id) return { text: inst.addr, mono: true, bad: false };
  if (inst.state) return { text: STATE_LABELS[inst.state] || inst.state, mono: false, bad: false };
  return { text: '', mono: false, bad: false };
}

type Pt = [number, number];
interface Wire {
  id: WireId;
  pts: Pt[];
  both?: boolean;
  label: Pt;
  side?: boolean;
}

function arrowHead(from: Pt, to: Pt): string {
  const dx = Math.sign(to[0] - from[0]);
  const dy = Math.sign(to[1] - from[1]);
  const bx = to[0] - dx * 7;
  const by = to[1] - dy * 7;
  return `M${to[0]} ${to[1]} L${bx - dy * 4} ${by - dx * 4} L${bx + dy * 4} ${by + dx * 4} z`;
}

export interface ClusterMapProps {
  model: ClusterModel;
  usage: SessionUsage;
  live: Set<WireId>;
  // An instance key (`runner/runner-1`) or a group id (`runner`).
  selected: string | null;
  onSelect: (key: string | null) => void;
  variant?: MapVariant;
  // A component to light up from outside the map, such as the one a hovered span ran on.
  hotGroup?: GroupId | null;
}

export const ClusterMap: React.FC<ClusterMapProps> = ({ model, usage, live, selected, onSelect, variant = 'full', hotGroup: outsideHot = null }) => {
  const stageW = STAGE_W[variant];
  const boxes = BOXES[variant];
  const wrapRef = useRef<HTMLDivElement | null>(null);
  const [scale, setScale] = useState(1);
  const [hover, setHover] = useState<GroupId | null>(null);

  useEffect(() => {
    const el = wrapRef.current;
    if (!el) return;
    const fit = () => setScale(Math.max(MIN_SCALE, Math.min(1, (el.clientWidth - MAP_PADDING) / stageW)));
    fit();
    const ro = new ResizeObserver(fit);
    ro.observe(el);
    return () => ro.disconnect();
  }, [stageW]);

  const rows = useMemo(() => buildRows(model, variant), [model, variant]);

  const layout = useMemo(() => {
    const h = Object.fromEntries(boxes.map((b) => [b.id, boxHeight(rows[b.id])])) as Record<GroupId, number>;
    const cpB = h.cp;
    const back = Math.max(cpB, h.log) + 34;
    const row2 = Math.max(cpB, h.log, h.runner) + 72;
    const height = row2 + Math.max(...boxes.filter((b) => b.row === 2).map((b) => h[b.id])) + 14;
    const mid = (h.runner + row2) / 2;
    const wires: Wire[] =
      variant === 'compact'
        ? [
            { id: 'log', pts: [[236, 47], [312, 47]], both: true, label: [274, 43] },
            { id: 'runner', pts: [[512, 47], [596, 47]], both: true, label: [554, 43] },
            { id: 'disp', pts: [[200, cpB], [200, row2]], label: [192, (cpB + row2) / 2 + 12], side: true },
            { id: 'sandbox', pts: [[236, row2 + 47], [312, row2 + 47]], label: [274, row2 + 43] },
            { id: 'back', pts: [[412, row2], [412, back], [220, back], [220, cpB]], label: [316, back - 3] },
            { id: 'model', pts: [[659, h.runner], [659, row2]], label: [651, mid], side: true },
            { id: 'tools', pts: [[797, h.runner], [797, row2]], label: [789, mid], side: true },
          ]
        : [
            { id: 'app', pts: [[140, 60], [216, 60]], both: true, label: [178, 56] },
            { id: 'log', pts: [[452, 60], [528, 60]], both: true, label: [490, 56] },
            { id: 'runner', pts: [[728, 60], [812, 60]], both: true, label: [770, 56] },
            { id: 'disp', pts: [[286, cpB], [286, row2]], label: [278, (cpB + row2) / 2 + 12], side: true },
            { id: 'sandbox', pts: [[452, row2 + 60], [528, row2 + 60]], label: [490, row2 + 56] },
            { id: 'back', pts: [[628, row2], [628, back], [400, back], [400, cpB]], label: [514, back - 3] },
            { id: 'model', pts: [[886, h.runner], [886, row2]], label: [878, mid], side: true },
            { id: 'tools', pts: [[1046, h.runner], [1046, row2]], label: [1038, mid], side: true },
          ];
    return { h, row2, height, wires };
  }, [rows, boxes, variant]);

  const selectedGroup = (selected ? selected.split('/')[0] : null) as GroupId | null;
  const hotGroup = hover || outsideHot || selectedGroup;
  const hotWires = hotGroup ? HOPS[hotGroup] : [];
  const wireClass = (id: WireId) => (hotWires.includes(id) ? ' is-hot' : usage.wires.has(id) ? ' is-used' : '');

  return (
    <div className="cl-map" ref={wrapRef} data-testid="cluster-map">
      <div className="cl-fit" style={{ height: layout.height * scale, width: stageW * scale }}>
        <div className="cl-stage" style={{ width: stageW, height: layout.height, transform: `scale(${scale})` }}>
          <svg width={stageW} height={layout.height} viewBox={`0 0 ${stageW} ${layout.height}`} aria-hidden="true">
            {layout.wires.map((w) => {
              const d = 'M' + w.pts.map((p) => p.join(' ')).join(' L');
              const cls = wireClass(w.id);
              return (
                <g key={w.id}>
                  <path className={`cl-wire${cls}`} d={d} />
                  <path className={`cl-arrow${cls}`} d={arrowHead(w.pts[w.pts.length - 2], w.pts[w.pts.length - 1])} />
                  {w.both && <path className={`cl-arrow${cls}`} d={arrowHead(w.pts[1], w.pts[0])} />}
                </g>
              );
            })}
          </svg>

          {layout.wires.map((w) => (
            <div
              key={w.id}
              className={`cl-wire-label${w.side ? ' is-side' : ''}${wireClass(w.id)}`}
              style={{ left: w.label[0], top: w.label[1] }}
            >
              {(variant === 'compact' && COMPACT_WIRE_LABELS[w.id]) || WIRE_LABELS[w.id]}
            </div>
          ))}

          {layout.wires
            .filter((w) => live.has(w.id))
            .flatMap((w) => {
              const d = 'M' + w.pts.map((p) => p.join(' ')).join(' L');
              let len = 0;
              for (let i = 1; i < w.pts.length; i++) {
                len += Math.abs(w.pts[i][0] - w.pts[i - 1][0]) + Math.abs(w.pts[i][1] - w.pts[i - 1][1]);
              }
              const dur = Math.max(1.2, len / 110);
              return [0, 1, 2].map((i) => (
                <i
                  key={`${w.id}-${i}`}
                  className="cl-packet"
                  style={{ offsetPath: `path('${d}')`, animationDuration: `${dur.toFixed(2)}s`, animationDelay: `${((-i * dur) / 3).toFixed(2)}s` }}
                />
              ));
            })}

          {boxes.map((b) => {
            const count = countLabel(model.groups[b.id as InstanceGroup]);
            const isOn = selected === b.id;
            return (
              <div
                key={b.id}
                className={`cl-box${hotGroup === b.id ? ' is-hot' : ''}${isOn ? ' is-on' : ''}`}
                style={{ left: b.x, top: b.row === 2 ? layout.row2 : 0, width: b.w, height: layout.h[b.id] }}
                onMouseEnter={() => setHover(b.id)}
                onMouseLeave={() => setHover(null)}
                data-testid={`cluster-group-${b.id}`}
              >
                <button type="button" className="cl-box-head" aria-pressed={isOn} onClick={() => onSelect(isOn ? null : b.id)}>
                  <i style={{ background: b.color }} />
                  {GROUP_TITLES[b.id]}
                  {count && <span className={`cl-count${count.bad ? ' is-bad' : ''}`}>{count.text}</span>}
                </button>
                {rows[b.id].map((row, i) => {
                  if (row.t === 'sub') {
                    return <div key={i} className="cl-sub">{row.label}</div>;
                  }
                  if (row.t === 'note') {
                    return (
                      <div key={i} className="cl-row is-muted">
                        <span className="cl-dot is-none" />
                        <span className="cl-id">{row.text}</span>
                      </div>
                    );
                  }
                  if (row.t === 'plain') {
                    return (
                      <div key={i} className="cl-row">
                        <span className={`cl-dot is-${row.status || 'none'}`} />
                        <span className="cl-id">{row.name}</span>
                        {row.meta && <span className={`cl-meta${row.mono ? ' mono' : ''}${row.status === 'down' ? ' is-bad' : ''}`}>{row.meta}</span>}
                      </div>
                    );
                  }
                  const meta = instanceMeta(row.inst, model.nowMs);
                  const on = selected === row.inst.key;
                  return (
                    <button
                      key={row.inst.key}
                      type="button"
                      className={`cl-row is-inst${usage.instances.has(row.inst.key) ? ' is-used' : ''}${on ? ' is-on' : ''}`}
                      aria-pressed={on}
                      title={row.inst.id}
                      onClick={() => onSelect(on ? null : row.inst.key)}
                    >
                      <span className={`cl-dot is-${row.inst.status}`} />
                      <span className="cl-id">{shortId(row.inst.id)}</span>
                      {meta.text && <span className={`cl-meta${meta.mono ? ' mono' : ''}${meta.bad ? ' is-bad' : ''}`}>{meta.text}</span>}
                    </button>
                  );
                })}
              </div>
            );
          })}
        </div>
      </div>
    </div>
  );
};
