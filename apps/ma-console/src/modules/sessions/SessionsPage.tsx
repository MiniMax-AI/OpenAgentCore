import React, { useCallback, useEffect, useRef, useState } from 'react';
import { t } from '../../core/i18n';
import { APIRequestError, type Session } from '../../core/types';
import { useAuth } from '../auth/AuthContext';
import { CreateButton, IdChip, ListBody, PageHead, RefreshButton, RowActions, Switch, Toolbar } from '../ui/controls';

const STATUS_LABEL: Record<string, string> = { running: t('running'), idle: t('idle'), terminated: t('terminated') };

export const SessionsPage: React.FC<{ navigate: (subpath: string) => void }> = ({ navigate }) => {
  const { api, canEdit, workspaceEpoch } = useAuth();
  const [sessions, setSessions] = useState<Session[]>([]);
  const listReqRef = useRef(0);
  const epochRef = useRef(workspaceEpoch);
  epochRef.current = workspaceEpoch;
  const [includeArchived, setIncludeArchived] = useState(false);
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState('');

  const load = useCallback(async () => {
    const reqId = ++listReqRef.current;
    setLoading(true);
    setError('');
    try {
      const sRes = await api.listSessions(includeArchived);
      if (reqId !== listReqRef.current) return;
      setSessions(sRes.data || []);
    } catch (err) {
      if (reqId !== listReqRef.current) return;
      setError(err instanceof APIRequestError ? err.message : t('Failed to load sessions'));
    } finally {
      if (reqId === listReqRef.current) setLoading(false);
    }
  }, [api, includeArchived, workspaceEpoch]);

  useEffect(() => {
    void load();
  }, [load]);

  const archive = async (id: string) => {
    const opEpoch = epochRef.current;
    try {
      await api.archiveSession(id);
      if (opEpoch !== epochRef.current) return;
      await load();
    } catch (err) {
      if (opEpoch !== epochRef.current) return;
      setError(err instanceof APIRequestError ? err.message : t('Failed to archive session'));
    }
  };

  const remove = async (id: string) => {
    const opEpoch = epochRef.current;
    try {
      await api.deleteSession(id);
      if (opEpoch !== epochRef.current) return;
      await load();
    } catch (err) {
      if (opEpoch !== epochRef.current) return;
      setError(err instanceof APIRequestError ? err.message : t('Failed to delete session'));
    }
  };

  const newButton = (testId: string) => <CreateButton testId={testId} label={t('New Session')} onClick={() => navigate('/sessions/new')} />;

  return (
    <div>
      <PageHead title={t('Sessions')} />
      <Toolbar left={<Switch testId="session-include-archived" checked={includeArchived} onChange={setIncludeArchived} label={t('Include archived')} />}>
        <RefreshButton onClick={() => void load()} />
        {canEdit && newButton('btn-new-session')}
      </Toolbar>

      {error && <div className="alert alert-error">{error}</div>}

      <ListBody loading={loading} count={sessions.length} empty={t('No sessions yet.')} action={canEdit && newButton('btn-new-session-empty')}>
        <table data-testid="sessions-table">
          <thead>
            <tr>
              <th>{t('Session')}</th>
              <th>{t('Status')}</th>
              <th>{t('Agent')}</th>
              <th>{t('Environment')}</th>
              <th>{t('Updated')}</th>
              <th className="cell-actions" />
            </tr>
          </thead>
          <tbody>
            {sessions.map((s) => (
              <tr key={s.id} data-testid={`session-row-${s.id}`}>
                <td>
                  <div className="cell-main">
                    <button type="button" className="text-link" onClick={() => navigate(`/sessions/${s.id}`)}>
                      {s.title || s.id}
                    </button>
                    {s.title && <IdChip id={s.id} />}
                    {s.parent_session_id && <span className="cell-sub mono">{t('child of {id}', { id: s.parent_session_id })}</span>}
                  </div>
                </td>
                <td>
                  <span className={`pill pill-${s.status}`}>{STATUS_LABEL[s.status] ?? s.status}</span>
                  {s.archived_at && <span className="pill pill-warn" style={{ marginLeft: 8 }}>{t('archived')}</span>}
                </td>
                <td>{s.agent ? <>{s.agent.name || s.agent.id} <span className="badge is-mono">v{s.agent.version}</span></> : '—'}</td>
                <td className="mono">{s.environment_id}</td>
                <td>{new Date(s.updated_at).toLocaleString()}</td>
                <td className="cell-actions">
                  <RowActions
                    testId={`session-actions-${s.id}`}
                    actions={[
                      { label: t('Open'), icon: 'open', testId: `btn-open-session-${s.id}`, onClick: () => navigate(`/sessions/${s.id}`) },
                      !s.archived_at && { label: t('Archive'), icon: 'archive', testId: `btn-archive-session-${s.id}`, onClick: () => void archive(s.id) },
                      { label: t('Delete'), icon: 'trash', danger: true, testId: `btn-delete-session-${s.id}`, onClick: () => void remove(s.id) },
                    ]}
                  />
                </td>
              </tr>
            ))}
          </tbody>
        </table>
      </ListBody>

    </div>
  );
};
