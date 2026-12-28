import React, { useCallback, useEffect, useRef, useState } from 'react';
import { APIRequestError, type Agent } from '../../core/types';
import { t } from '../../core/i18n';
import { useAuth } from '../auth/AuthContext';
import { CreateButton, ListBody, PageHead, RefreshButton, RowActions, Switch } from '../ui/controls';

export const AgentsPage: React.FC<{ navigate: (subpath: string) => void }> = ({ navigate }) => {
  const { api, canEdit, workspaceEpoch } = useAuth();
  const [agents, setAgents] = useState<Agent[]>([]);
  const listReqRef = useRef(0);
  const [includeArchived, setIncludeArchived] = useState(false);
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState('');

  const load = useCallback(async () => {
    const reqId = ++listReqRef.current;
    setLoading(true);
    setError('');
    try {
      const agRes = await api.listAgents(includeArchived);
      if (reqId !== listReqRef.current) return;
      setAgents(agRes.data || []);
    } catch (err) {
      if (reqId !== listReqRef.current) return;
      setError(err instanceof APIRequestError ? err.message : t('Failed to load agents'));
    } finally {
      if (reqId === listReqRef.current) setLoading(false);
    }
  }, [api, includeArchived, workspaceEpoch]);

  useEffect(() => {
    void load();
  }, [load]);

  const archive = async (id: string) => {
    try {
      await api.archiveAgent(id);
      await load();
    } catch (err) {
      setError(err instanceof APIRequestError ? err.message : t('Failed to archive agent'));
    }
  };

  const newButton = (testId: string) => <CreateButton testId={testId} label={t('New Agent')} onClick={() => navigate('/agents/new')} />;

  return (
    <div>
      <PageHead title={t('Agents')}>
        <Switch testId="agent-include-archived" checked={includeArchived} onChange={setIncludeArchived} label={t('Include archived')} />
        <RefreshButton onClick={() => void load()} />
        {canEdit && agents.length > 0 && newButton('btn-new-agent')}
      </PageHead>

      {error && <div className="alert alert-error">{error}</div>}

      <ListBody loading={loading} count={agents.length} empty={t('No agents yet.')} action={canEdit && newButton('btn-new-agent-empty')}>
        <table data-testid="agents-table">
          <thead>
            <tr>
              <th>{t('Name')}</th>
              <th>{t('Model')}</th>
              <th>{t('Updated')}</th>
              <th className="cell-actions" />
            </tr>
          </thead>
          <tbody>
            {agents.map((a) => {
              const mLabel = typeof a.model === 'string' ? a.model : a.model?.id || '—';
              return (
                <tr key={a.id} data-testid={`agent-row-${a.name}`}>
                  <td>
                    <div className="cell-main">
                      <button type="button" className="text-link" data-testid={`agent-open-${a.name}`} onClick={() => navigate(`/agents/${a.id}`)}>{a.name}</button>
                      {a.archived_at && <span className="pill pill-warn">{t('archived')}</span>}
                    </div>
                  </td>
                  <td>{mLabel}</td>
                  <td>{new Date(a.updated_at).toLocaleString()}</td>
                  <td className="cell-actions">
                    {!a.archived_at && (
                      <RowActions
                        testId={`agent-actions-${a.name}`}
                        actions={[
                          canEdit && { label: t('Edit'), icon: 'pencil', testId: `btn-edit-agent-${a.name}`, onClick: () => navigate(`/agents/${a.id}/edit`) },
                          { label: t('Archive'), icon: 'archive', testId: `btn-archive-agent-${a.name}`, onClick: () => void archive(a.id) },
                        ]}
                      />
                    )}
                  </td>
                </tr>
              );
            })}
          </tbody>
        </table>
      </ListBody>

    </div>
  );
};
