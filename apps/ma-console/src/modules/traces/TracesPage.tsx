import React, { useCallback, useEffect, useMemo, useRef, useState } from 'react';
import { t } from '../../core/i18n';
import type { Session } from '../../core/types';
import { useAuth } from '../auth/AuthContext';
import { DistributedTraceView } from './DistributedTraceView';

const STATUS_LABEL: Record<string, string> = {
  all: t('all'),
  running: t('running'),
  idle: t('idle'),
  rescheduling: t('rescheduling'),
  terminated: t('terminated'),
};

function parseSessionParam(route: string): string {
  const qIdx = route.indexOf('?');
  const searchStr = qIdx >= 0 ? route.slice(qIdx) : window.location.search;
  return new URLSearchParams(searchStr).get('session') || '';
}

function compactSessionId(id: string): string {
  if (id.length <= 16) return id;
  return `${id.slice(0, 8)}…${id.slice(-4)}`;
}

export const TracesPage: React.FC<{
  route: string;
  navigate: (subpath: string, replace?: boolean) => void;
}> = ({ route, navigate }) => {
  const { api, workspaceEpoch } = useAuth();
  const [sessions, setSessions] = useState<Session[]>([]);
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState('');
  const [search, setSearch] = useState('');
  const [statusFilter, setStatusFilter] = useState<'all' | 'running' | 'idle' | 'terminated'>('all');
  const [selectedId, setSelectedId] = useState<string>(() => parseSessionParam(route));

  const reqSeqRef = useRef(0);
  const prevEpochRef = useRef(workspaceEpoch);
  const selectedIdRef = useRef(selectedId);
  selectedIdRef.current = selectedId;

  useEffect(() => {
    const paramId = parseSessionParam(route);
    if (paramId && paramId !== selectedIdRef.current) {
      setSelectedId(paramId);
    }
  }, [route]);

  const loadSessions = useCallback(async (epochChanged: boolean) => {
    const seq = ++reqSeqRef.current;
    setLoading(true);
    try {
      const resp = await api.listSessions(true, undefined, 100);
      if (seq !== reqSeqRef.current) return;
      let list = resp.data || [];
      const currentTarget = epochChanged ? '' : (selectedIdRef.current || parseSessionParam(route));

      if (currentTarget && !list.some((s) => s.id === currentTarget)) {
        try {
          const single = await api.getSession(currentTarget);
          if (seq !== reqSeqRef.current) return;
          list = [single, ...list];
        } catch {
          // Invalid or cross-workspace session ID; fall through.
        }
      }

      setSessions(list);
      setError('');
      const resolved = currentTarget && list.some((s) => s.id === currentTarget)
        ? currentTarget
        : (list[0]?.id || '');
      setSelectedId(resolved);
      if (resolved && resolved !== parseSessionParam(route)) {
        navigate(`/traces?session=${encodeURIComponent(resolved)}`, true);
      } else if (!resolved && parseSessionParam(route)) {
        navigate('/traces', true);
      }
    } catch (err) {
      if (seq !== reqSeqRef.current) return;
      setError(err instanceof Error ? err.message : t('Failed to load sessions'));
    } finally {
      if (seq === reqSeqRef.current) setLoading(false);
    }
  }, [api, navigate, route]);

  useEffect(() => {
    const epochChanged = prevEpochRef.current !== workspaceEpoch;
    if (epochChanged) {
      prevEpochRef.current = workspaceEpoch;
      setSessions([]);
      setSelectedId('');
      setError('');
    }
    void loadSessions(epochChanged);
  }, [loadSessions, workspaceEpoch]);

  const filtered = useMemo(() => {
    const q = search.trim().toLowerCase();
    return sessions.filter((s) => {
      if (statusFilter !== 'all' && s.status !== statusFilter) return false;
      if (!q) return true;
      return (
        s.id.toLowerCase().includes(q) ||
        (s.title || '').toLowerCase().includes(q) ||
        (s.agent?.name || '').toLowerCase().includes(q)
      );
    });
  }, [sessions, search, statusFilter]);

  const selectedSession = useMemo(
    () => sessions.find((s) => s.id === selectedId) || null,
    [sessions, selectedId],
  );

  const selectSession = (id: string) => {
    setSelectedId(id);
    navigate(`/traces?session=${encodeURIComponent(id)}`, false);
  };

  return (
    <div data-testid="traces-hub-page">
      <div className="page-header">
        <h1 className="page-title">{t('Traces & Map')}</h1>
      </div>

      {error && <div className="alert alert-error">{error}</div>}

      <div className="trace-hub-layout">
        <aside className="trace-session-list">
          <div style={{ display: 'flex', flexDirection: 'column', gap: 8, marginBottom: 10 }}>
            <input
              type="search"
              className="input"
              style={{ borderRadius: 999, height: 30, fontSize: 12.5 }}
              placeholder={t('Search sessions...')}
              value={search}
              onChange={(e) => setSearch(e.target.value)}
            />
            <div className="row-gap" style={{ flexWrap: 'nowrap', gap: 2, justifyContent: 'space-between' }}>
              {(['all', 'running', 'idle', 'terminated'] as const).map((st) => (
                <button
                  key={st}
                  type="button"
                  className={`trace-chip ${statusFilter === st ? 'is-active' : ''}`}
                  style={{ padding: '0 7px', fontSize: 11.5, height: 24 }}
                  onClick={() => setStatusFilter(st)}
                >
                  {STATUS_LABEL[st]}
                </button>
              ))}
            </div>
          </div>

          {loading && sessions.length === 0 ? (
            <div className="empty-state" style={{ padding: 14 }}>{t('Loading...')}</div>
          ) : filtered.length === 0 ? (
            <div className="empty-state" style={{ padding: 14 }}>{sessions.length === 0 ? t('No sessions yet') : t('No sessions match')}</div>
          ) : (
            filtered.map((s) => (
              <div
                key={s.id}
                className={`trace-session-item ${selectedId === s.id ? 'is-active' : ''}`}
              >
                <button
                  type="button"
                  className="trace-session-main"
                  onClick={() => selectSession(s.id)}
                >
                  <div style={{ display: 'flex', justifyContent: 'space-between', alignItems: 'center', gap: 6, width: '100%' }}>
                    <span style={{ fontWeight: 600, fontSize: 12.5, lineHeight: '17px', textAlign: 'left', minWidth: 0, overflowWrap: 'anywhere' }} title={s.title || s.id}>
                      {s.title || s.id}
                    </span>
                    <span className={`pill pill-${s.status === 'terminated' ? 'terminated' : s.status === 'running' ? 'running' : 'idle'}`} style={{ flexShrink: 0 }}>
                      {STATUS_LABEL[s.status] || s.status}
                    </span>
                  </div>
                  <div className="mono" style={{ color: 'var(--ink-3)', fontSize: 11 }}>{compactSessionId(s.id)}</div>
                </button>
                <button
                  type="button"
                  className="btn btn-sm btn-ghost trace-session-open"
                  title={t('Open session')}
                  aria-label={t('Open session {name}', { name: s.title || s.id })}
                  style={{ height: 24, padding: '0 6px', fontSize: 12, flexShrink: 0 }}
                  onClick={() => navigate(`/sessions/${encodeURIComponent(s.id)}`)}
                >
                  ↗
                </button>
              </div>
            ))
          )}
        </aside>

        <div style={{ minWidth: 0 }}>
          <DistributedTraceView
            sessionId={selectedId}
            sessionTitle={selectedSession?.title || undefined}
            isRunning={selectedSession?.status === 'running'}
            navigate={navigate}
            showOpenSession={true}
          />
        </div>
      </div>
    </div>
  );
};
