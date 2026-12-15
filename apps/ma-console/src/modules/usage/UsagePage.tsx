import React, { useCallback, useEffect, useRef, useState } from 'react';
import { t } from '../../core/i18n';
import { APIRequestError, type RuntimeSegment } from '../../core/types';
import { useAuth } from '../auth/AuthContext';

export const UsagePage: React.FC<{ navigate: (subpath: string) => void }> = ({ navigate }) => {
  const { api, workspaceEpoch } = useAuth();
  const [segments, setSegments] = useState<RuntimeSegment[]>([]);
  const [totalActiveMs, setTotalActiveMs] = useState(0);
  const [nextPage, setNextPage] = useState<string | null>(null);
  const [sessionFilter, setSessionFilter] = useState('');
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState('');
  const reqIdRef = useRef(0);
  const epochRef = useRef(workspaceEpoch);

  useEffect(() => {
    epochRef.current = workspaceEpoch;
    reqIdRef.current += 1;
    setSegments([]);
    setTotalActiveMs(0);
    setNextPage(null);
    setError('');
  }, [workspaceEpoch]);

  const load = useCallback(async (pageToken?: string, append = false) => {
    const reqId = ++reqIdRef.current;
    const reqEpoch = epochRef.current;
    setLoading(true);
    setError('');
    try {
      const res = await api.listUsageSegments({
        session_id: sessionFilter.trim() || undefined,
        limit: 50,
        page: pageToken,
      });
      if (reqId !== reqIdRef.current || reqEpoch !== epochRef.current) return;
      setTotalActiveMs(res.total_active_ms || 0);
      setNextPage(res.next_page || null);
      setSegments((prev) => (append ? [...prev, ...(res.data || [])] : (res.data || [])));
    } catch (err) {
      if (reqId !== reqIdRef.current || reqEpoch !== epochRef.current) return;
      setError(err instanceof APIRequestError ? err.message : t('Failed to load usage segments'));
    } finally {
      if (reqId === reqIdRef.current && reqEpoch === epochRef.current) {
        setLoading(false);
      }
    }
  }, [api, sessionFilter]);

  useEffect(() => {
    const timer = window.setTimeout(() => {
      void load();
    }, 150);
    return () => window.clearTimeout(timer);
  }, [load, workspaceEpoch]);

  return (
    <div>
      <div className="page-header">
        <div>
          <h1 className="page-title">{t('Usage')}</h1>
          <div className="mono" style={{ color: 'var(--ink-muted)', marginTop: 4 }} data-testid="usage-total-active">
            {t('Total Active Runtime: {seconds}s ({ms} ms)', { seconds: (totalActiveMs / 1000).toFixed(2), ms: totalActiveMs })}
          </div>
        </div>
        <div className="page-actions">
          <input
            data-testid="usage-session-filter"
            className="input mono"
            style={{ width: 220 }}
            placeholder={t('Filter by session ID')}
            value={sessionFilter}
            onChange={(e) => setSessionFilter(e.target.value)}
          />
          <button type="button" className="btn" onClick={() => void load()} disabled={loading}>
            {t('Refresh')}
          </button>
        </div>
      </div>

      {error && <div className="alert alert-error">{error}</div>}

      <div className="table-wrap">
        <table data-testid="usage-segments-table">
          <thead>
            <tr>
              <th>{t('Segment ID')}</th>
              <th>{t('Session')}</th>
              <th>{t('Tier')}</th>
              <th>{t('Started')}</th>
              <th>{t('Ended / State')}</th>
              <th>{t('Active (s)')}</th>
              <th>{t('Close Reason')}</th>
              <th>{t('Tokens (in/out)')}</th>
            </tr>
          </thead>
          <tbody>
            {loading && segments.length === 0 ? (
              <tr><td colSpan={8} className="empty-state">{t('Loading segments...')}</td></tr>
            ) : segments.length === 0 ? (
              <tr><td colSpan={8} className="empty-state">
                {sessionFilter.trim() ? t('No usage for this session ID.') : t('No usage yet. Runtime appears here after a session has run.')}
              </td></tr>
            ) : (
              segments.map((seg) => (
                <tr key={seg.id} data-testid={`segment-row-${seg.id}`}>
                  <td className="mono">{seg.id}</td>
                  <td>
                    <button
                      type="button"
                      className="btn btn-sm mono"
                      onClick={() => navigate(`/sessions/${seg.session_id}`)}
                    >
                      {seg.session_id}
                    </button>
                  </td>
                  <td><span className="pill pill-idle">{seg.spec_tier}</span></td>
                  <td className="mono">{new Date(seg.started_at).toLocaleString()}</td>
                  <td className="mono">{seg.ended_at ? new Date(seg.ended_at).toLocaleString() : t('running')}</td>
                  <td className="mono">{(seg.active_ms / 1000).toFixed(2)}</td>
                  <td className="mono">{seg.close_reason || t('open')}</td>
                  <td className="mono">{seg.input_tokens} / {seg.output_tokens}</td>
                </tr>
              ))
            )}
          </tbody>
        </table>
      </div>
      {nextPage && (
        <div style={{ marginTop: 12 }}>
          <button type="button" className="btn" onClick={() => void load(nextPage, true)} disabled={loading}>
            {t('Load More')}
          </button>
        </div>
      )}
    </div>
  );
};
