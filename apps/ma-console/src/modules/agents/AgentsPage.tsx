import React, { useCallback, useEffect, useRef, useState } from 'react';
import { APIRequestError, type Agent } from '../../core/types';
import { t } from '../../core/i18n';
import { useAuth } from '../auth/AuthContext';
import { CreateButton, IdChip, ListBody, PageHead, RefreshButton, RowActions, Switch, Toolbar } from '../ui/controls';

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
      <PageHead title={t('Agents')} />
      <Toolbar left={<Switch testId="agent-include-archived" checked={includeArchived} onChange={setIncludeArchived} label={t('Include archived')} />}>
        <RefreshButton onClick={() => void load()} />
        {canEdit && newButton('btn-new-agent')}
      </Toolbar>

      {error && <div className="alert alert-error">{error}</div>}

      <ListBody loading={loading} count={agents.length} empty={t('No agents yet.')} action={canEdit && newButton('btn-new-agent')}>
        <table data-testid="agents-table">
          <thead>
            <tr>
              <th>{t('Name')}</th>
              <th>{t('Version')}</th>
              <th>{t('Model')}</th>
              <th>{t('Harness')}</th>
              <th>{t('Tools')}</th>
              <th>{t('Status')}</th>
              <th>{t('Updated')}</th>
              <th className="cell-actions" />
            </tr>
          </thead>
          <tbody>
            {agents.map((a) => {
              const mLabel = typeof a.model === 'string' ? a.model : a.model?.id || '—';
              const hLabel = a.harness?.id ? `${a.harness.id}@${a.harness.version || 'latest'}` : t('default');
              return (
                <tr key={a.id} data-testid={`agent-row-${a.name}`}>
                  <td>
                    <div className="cell-main">
                      <button type="button" className="text-link" data-testid={`agent-open-${a.name}`} onClick={() => navigate(`/agents/${a.id}`)}>{a.name}</button>
                      <IdChip id={a.id} />
                      {a.description && <span className="cell-sub">{a.description}</span>}
                    </div>
                  </td>
                  <td data-testid={`agent-version-${a.name}`}><span className="badge is-mono">v{a.version}</span></td>
                  <td className="mono">{mLabel}</td>
                  <td className="mono">{hLabel}</td>
                  <td>
                    {(a.tools || []).length}
                    {(a.mcp_servers || []).length > 0 && (
                      <span className="badge" style={{ marginLeft: 6 }}>
                        {(a.mcp_servers || []).length} MCP
                      </span>
                    )}
                  </td>
                  <td>
                    <span className={`pill ${a.archived_at ? 'pill-warn' : 'pill-success'}`}>
                      {a.archived_at ? t('archived') : t('active##in-use')}
                    </span>
                  </td>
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
