import React, { useCallback, useEffect, useRef, useState } from 'react';
import { APIRequestError, type Environment } from '../../core/types';
import { t } from '../../core/i18n';
import { useAuth } from '../auth/AuthContext';
import { CreateButton, ListBody, PageHead, RefreshButton, RowActions, Switch } from '../ui/controls';

export const EnvironmentsPage: React.FC<{ navigate: (subpath: string) => void }> = ({ navigate }) => {
  const { api, canEdit, workspaceEpoch } = useAuth();
  const [envs, setEnvs] = useState<Environment[]>([]);
  const [includeArchived, setIncludeArchived] = useState(false);
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState('');
  const epochRef = useRef(workspaceEpoch);
  epochRef.current = workspaceEpoch;

  useEffect(() => {
    setEnvs([]);
    setError('');
  }, [workspaceEpoch]);

  const load = useCallback(async (): Promise<void> => {
    const startEpoch = epochRef.current;
    setLoading(true);
    setError('');
    try {
      const res = await api.listEnvironments(includeArchived);
      if (epochRef.current !== startEpoch) return;
      setEnvs(res.data || []);
    } catch (err) {
      if (epochRef.current !== startEpoch) return;
      setError(err instanceof APIRequestError ? err.message : t('Failed to load environments'));
    } finally {
      if (epochRef.current === startEpoch) {
        setLoading(false);
      }
    }
  }, [api, includeArchived, workspaceEpoch]);

  useEffect(() => {
    void load();
  }, [load]);

  const archive = async (id: string) => {
    const startEpoch = epochRef.current;
    try {
      await api.archiveEnvironment(id);
      if (epochRef.current !== startEpoch) return;
      await load();
    } catch (err) {
      if (epochRef.current !== startEpoch) return;
      setError(err instanceof APIRequestError ? err.message : t('Failed to archive environment'));
    }
  };

  const remove = async (id: string) => {
    const startEpoch = epochRef.current;
    try {
      await api.deleteEnvironment(id);
      if (epochRef.current !== startEpoch) return;
      await load();
    } catch (err) {
      if (epochRef.current !== startEpoch) return;
      setError(err instanceof APIRequestError ? err.message : t('Failed to delete environment'));
    }
  };

  const newButton = (testId: string) => <CreateButton testId={testId} label={t('New Environment')} onClick={() => navigate('/environments/new')} />;

  return (
    <div>
      <PageHead title={t('Environments')}>
        <Switch testId="env-include-archived" checked={includeArchived} onChange={setIncludeArchived} label={t('Include archived')} />
        <RefreshButton onClick={() => void load()} />
        {canEdit && envs.length > 0 && newButton('btn-new-env')}
      </PageHead>

      {error && <div className="alert alert-error">{error}</div>}

      <ListBody loading={loading} count={envs.length} empty={t('No environments yet.')} action={canEdit && newButton('btn-new-env-empty')}>
        <table data-testid="environments-table">
          <thead>
            <tr>
              <th>{t('Name')}</th>
              <th>{t('Networking')}</th>
              <th>{t('Updated')}</th>
              <th className="cell-actions" />
            </tr>
          </thead>
          <tbody>
            {envs.map((env) => {
              const nw = env.networking || { type: 'limited' };
              const netDesc =
                nw.type === 'unrestricted'
                  ? t('unrestricted')
                  : t('limited ({hosts})', { hosts: (nw.allowed_hosts || []).join(', ') || t('no hosts') });
              return (
                <tr key={env.id} data-testid={`env-row-${env.name}`}>
                  <td>
                    <div className="cell-main">
                      <button type="button" className="text-link" data-testid={`env-open-${env.name}`} onClick={() => navigate(`/environments/${env.id}`)}>{env.name}</button>
                      {env.archived_at && <span className="pill pill-warn">{t('archived')}</span>}
                    </div>
                  </td>
                  <td>{netDesc}</td>
                  <td>{new Date(env.updated_at).toLocaleString()}</td>
                  <td className="cell-actions">
                    <RowActions
                      testId={`env-actions-${env.name}`}
                      actions={[
                        { label: t('Builds'), icon: 'layers', testId: `btn-env-builds-${env.name}`, onClick: () => navigate(`/environments/${env.id}/builds`) },
                        canEdit && !env.archived_at && { label: t('Edit'), icon: 'pencil', testId: `btn-edit-env-${env.name}`, onClick: () => navigate(`/environments/${env.id}/edit`) },
                        !env.archived_at && { label: t('Archive'), icon: 'archive', testId: `btn-archive-env-${env.name}`, onClick: () => void archive(env.id) },
                        { label: t('Delete'), icon: 'trash', danger: true, testId: `btn-delete-env-${env.name}`, onClick: () => void remove(env.id) },
                      ]}
                    />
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
