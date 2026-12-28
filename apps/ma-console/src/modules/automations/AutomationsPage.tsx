import React, { useCallback, useEffect, useRef, useState } from 'react';
import { t } from '../../core/i18n';
import { APIRequestError, type Automation } from '../../core/types';
import { useAuth } from '../auth/AuthContext';
import { CreateButton, ListBody, PageHead, RefreshButton, RowActions, Switch } from '../ui/controls';
import { STATUS_LABEL, statusPillClass } from './labels';

export const AutomationsPage: React.FC<{
  navigate: (subpath: string) => void;
}> = ({ navigate }) => {
  const { api, canEdit, workspaceEpoch } = useAuth();
  const [items, setItems] = useState<Automation[]>([]);
  const [includeArchived, setIncludeArchived] = useState(false);
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState('');
  const [busyIds, setBusyIds] = useState<Record<string, boolean>>({});
  const loadSeqRef = useRef(0);

  const epochRef = useRef(workspaceEpoch);
  epochRef.current = workspaceEpoch;

  useEffect(() => {
    setItems([]);
    setError('');
    loadSeqRef.current += 1;
    setBusyIds({});
  }, [workspaceEpoch]);

  const load = useCallback(async () => {
    const startEpoch = epochRef.current;
    const seq = ++loadSeqRef.current;
    setLoading(true);
    setError('');
    try {
      const autoRes = await api.listAutomations(includeArchived);
      if (epochRef.current !== startEpoch || loadSeqRef.current !== seq) return;
      setItems(autoRes.data || []);
    } catch (err) {
      if (epochRef.current !== startEpoch || loadSeqRef.current !== seq) return;
      setError(err instanceof APIRequestError ? err.message : t('Failed to load automations'));
    } finally {
      if (epochRef.current === startEpoch && loadSeqRef.current === seq) {
        setLoading(false);
      }
    }
  }, [api, includeArchived, workspaceEpoch]);

  useEffect(() => {
    void load();
  }, [load]);

  const runAction = async (depId: string, fn: () => Promise<unknown>) => {
    const startEpoch = epochRef.current;
    setBusyIds((prev) => ({ ...prev, [depId]: true }));
    setError('');
    try {
      await fn();
      if (epochRef.current !== startEpoch) return;
      await load();
    } catch (err) {
      if (epochRef.current !== startEpoch) return;
      setError(err instanceof APIRequestError ? err.message : t('Operation failed'));
    } finally {
      if (epochRef.current === startEpoch) {
        setBusyIds((prev) => {
          const next = { ...prev };
          delete next[depId];
          return next;
        });
      }
    }
  };

  const newButton = (testId: string) => <CreateButton testId={testId} label={t('New Automation')} onClick={() => navigate('/automations/new')} />;

  return (
    <div>
      <PageHead title={t('Automations')}>
        <Switch testId="auto-include-archived" checked={includeArchived} onChange={setIncludeArchived} label={t('Include archived')} />
        <RefreshButton onClick={() => void load()} />
        {canEdit && items.length > 0 && newButton('btn-new-automation')}
      </PageHead>

      {error && <div className="alert alert-error">{error}</div>}

      <ListBody loading={loading} count={items.length} empty={t('No automations yet.')} action={canEdit && newButton('btn-new-automation-empty')}>
        <table data-testid="automations-table">
          <thead>
            <tr>
              <th>{t('Name')}</th>
              <th>{t('Schedule')}</th>
              <th>{t('Next Run')}</th>
              <th>{t('Status')}</th>
              <th>{t('Last Run')}</th>
              <th className="cell-actions" />
            </tr>
          </thead>
          <tbody>
            {items.map((dep) => (
              <tr key={dep.id} data-testid={`auto-row-${dep.id}`}>
                <td>
                  <div className="cell-main">
                    <button type="button" className="text-link" data-testid={`auto-open-${dep.id}`} onClick={() => navigate(`/automations/${dep.id}`)}>{dep.name}</button>
                  </div>
                </td>
                <td>
                  <div className="mono">{dep.schedule_cron ? `${dep.schedule_cron} (${dep.schedule_timezone})` : t('manual / trigger only')}</div>
                </td>
                <td>{dep.next_fire_at ? new Date(dep.next_fire_at).toLocaleString() : '-'}</td>
                <td>
                  <span className={`pill ${statusPillClass(dep.status)}`}>{STATUS_LABEL[dep.status] ?? dep.status}</span>
                  {dep.paused_reason && (
                    <div className="cell-sub" title={dep.paused_reason}>
                      {dep.paused_reason.slice(0, 64)}
                    </div>
                  )}
                </td>
                <td>
                  <div className="cell-main">
                    {dep.last_run_status ? (
                      <span className={`pill ${statusPillClass(dep.last_run_status)}`}>{STATUS_LABEL[dep.last_run_status] ?? dep.last_run_status}</span>
                    ) : (
                      '-'
                    )}
                    {dep.last_session_id && (
                      <button type="button" className="text-link" onClick={() => navigate('/sessions/' + encodeURIComponent(dep.last_session_id!))}>
                        {t('Open')}
                      </button>
                    )}
                  </div>
                </td>
                <td className="cell-actions">
                  <RowActions
                    testId={`auto-actions-${dep.id}`}
                    actions={[
                      canEdit && dep.status !== 'archived' && { label: t('Run Now'), icon: 'play', testId: `btn-run-auto-${dep.id}`, disabled: Boolean(busyIds[dep.id]), onClick: () => void runAction(dep.id, () => api.triggerAutomationRun(dep.id)) },
                      dep.status === 'active' && { label: t('Pause'), icon: 'pause', testId: `btn-pause-auto-${dep.id}`, disabled: Boolean(busyIds[dep.id]), onClick: () => void runAction(dep.id, () => api.pauseAutomation(dep.id, 'Paused from Console')) },
                      dep.status !== 'active' && dep.status !== 'archived' && { label: t('Resume'), icon: 'play', testId: `btn-unpause-auto-${dep.id}`, disabled: Boolean(busyIds[dep.id]), onClick: () => void runAction(dep.id, () => api.unpauseAutomation(dep.id)) },
                      canEdit && dep.status !== 'archived' && { label: t('Edit'), icon: 'pencil', testId: `btn-edit-auto-${dep.id}`, disabled: Boolean(busyIds[dep.id]), onClick: () => navigate(`/automations/${dep.id}/edit`) },
                      { label: t('Runs'), icon: 'list', testId: `btn-runs-auto-${dep.id}`, onClick: () => navigate(`/automations/${dep.id}/runs`) },
                      dep.status !== 'archived' && { label: t('Archive'), icon: 'archive', danger: true, testId: `btn-archive-auto-${dep.id}`, disabled: Boolean(busyIds[dep.id]), onClick: () => void runAction(dep.id, () => api.archiveAutomation(dep.id)) },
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
