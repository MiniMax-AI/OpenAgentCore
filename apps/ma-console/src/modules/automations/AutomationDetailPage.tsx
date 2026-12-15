import React, { useState } from 'react';
import { t, tn } from '../../core/i18n';
import { APIRequestError, type AutomationRun } from '../../core/types';
import { useAuth } from '../auth/AuthContext';
import { IdChip, ListBody, PageHead, Pair, Pairs, Panel, Tabs, copyText } from '../ui/controls';
import { Icon } from '../ui/icons';
import { useLeaveOnSpaceChange, useLoad } from '../ui/useLoad';
import { OVERLAP_LABEL, STATUS_LABEL, TRIGGER_LABEL, statusPillClass, takeSecrets, type OnceSecrets } from './labels';

/** One automation: what it runs and when, and the runs it has had. */
export const AutomationDetailPage: React.FC<{ automationId: string; runs?: boolean; navigate: (subpath: string, replace?: boolean) => void }> = ({ automationId, runs: openOnRuns, navigate }) => {
  const { api, canEdit } = useAuth();
  const [tab, setTab] = useState<'overview' | 'runs'>(openOnRuns ? 'runs' : 'overview');
  const [actionError, setActionError] = useState('');
  const [busy, setBusy] = useState(false);
  // What the server gave once when this automation was saved a moment ago.
  const [secrets, setSecrets] = useState<OnceSecrets | null>(() => takeSecrets(automationId));
  const [copied, setCopied] = useState(false);
  const [copyError, setCopyError] = useState('');
  useLeaveOnSpaceChange(navigate, '/automations');

  const { data, error, reload } = useLoad(
    async () => {
      const [dep, runs, agents, envs] = await Promise.all([
        api.getAutomation(automationId),
        api.listAutomationRuns(automationId),
        api.listAgents(true).catch(() => ({ data: [] })),
        api.listEnvironments(true).catch(() => ({ data: [] })),
      ]);
      return { dep, runs: (runs.data || []) as AutomationRun[], agents: agents.data || [], envs: envs.data || [] };
    },
    t('Failed to load automations'),
    [api, automationId],
  );

  if (!data) {
    return (
      <div>
        <PageHead title={t('Automations')} onBack={() => navigate('/automations')} />
        {error ? <div className="alert alert-error">{error}</div> : <div className="empty-state">{t('Loading...')}</div>}
      </div>
    );
  }
  const { dep, runs } = data;
  const rawAgent = dep.session_params?.agent;
  const agentId = typeof rawAgent === 'string' ? rawAgent : rawAgent?.id || '';
  const agent = data.agents.find((a) => a.id === agentId);
  const envId = dep.session_params?.environment_id || '';
  const env = data.envs.find((e) => e.id === envId);
  const message = dep.initial_message?.content?.find((b) => b.type === 'text')?.text || '';
  const live = dep.status !== 'archived';

  const run = async (work: () => Promise<unknown>) => {
    setActionError('');
    setBusy(true);
    try {
      await work();
      await reload();
    } catch (err) {
      setActionError(err instanceof APIRequestError ? err.message : t('Operation failed'));
    } finally {
      setBusy(false);
    }
  };

  const copySecret = async (secret: string) => {
    setCopyError('');
    const ok = await copyText(secret);
    setCopied(ok);
    if (!ok) setCopyError(t('Clipboard unavailable. Select the secret and copy it.'));
  };

  return (
    <div data-testid="auto-detail">
      <PageHead
        title={dep.name}
        onBack={() => navigate('/automations')}
        under={
          <>
            <IdChip id={dep.id} />
            <span className={`pill ${statusPillClass(dep.status)}`} data-testid="auto-detail-status">{STATUS_LABEL[dep.status] ?? dep.status}</span>
          </>
        }
      >
        {live && canEdit && (
          <button type="button" className="btn" data-testid="btn-run-auto" disabled={busy} onClick={() => void run(() => api.triggerAutomationRun(dep.id))}>
            <Icon name="play" />
            {t('Run Now')}
          </button>
        )}
        {dep.status === 'active' && (
          <button type="button" className="btn" data-testid="btn-pause-auto" disabled={busy} onClick={() => void run(() => api.pauseAutomation(dep.id, 'Paused from Console'))}>
            <Icon name="pause" />
            {t('Pause')}
          </button>
        )}
        {live && dep.status !== 'active' && (
          <button type="button" className="btn" data-testid="btn-unpause-auto" disabled={busy} onClick={() => void run(() => api.unpauseAutomation(dep.id))}>
            <Icon name="play" />
            {t('Resume')}
          </button>
        )}
        {live && canEdit && (
          <button type="button" className="btn" data-testid="btn-edit-auto" disabled={busy} onClick={() => navigate(`/automations/${dep.id}/edit`)}>
            <Icon name="pencil" />
            {t('Edit')}
          </button>
        )}
        {live && (
          <button type="button" className="btn btn-danger" data-testid="btn-archive-auto" disabled={busy} onClick={() => void run(() => api.archiveAutomation(dep.id))}>
            <Icon name="archive" />
            {t('Archive')}
          </button>
        )}
      </PageHead>

      {actionError && <div className="alert alert-error">{actionError}</div>}

      {secrets?.webhook && (
        <div className="alert alert-success reveal" data-testid="auto-webhook-secret-banner">
          <div className="reveal-head">
            <div>
              {tn('Webhook signing secret for {url} ({id}), shown once:', { url: <strong>{secrets.webhook.url}</strong>, id: secrets.webhook.id })}
            </div>
            <button type="button" className="btn btn-sm" onClick={() => setSecrets({ ...secrets, webhook: undefined })}>
              {t('Dismiss')}
            </button>
          </div>
          <code className="mono reveal-value">{secrets.webhook.secret}</code>
        </div>
      )}

      {secrets?.trigger && (
        <div className="alert alert-success reveal" data-testid="auto-trigger-secret-banner">
          <div className="reveal-head">
            <div>
              {tn('Trigger secret for {name} ({id}), shown once:', { name: <strong>{dep.name}</strong>, id: dep.id })}
            </div>
            <div className="row-gap">
              <button type="button" className="btn btn-sm" onClick={() => void copySecret(secrets.trigger!)}>
                {copied ? t('Copied') : t('Copy Secret')}
              </button>
              <button
                type="button"
                className="btn btn-sm"
                onClick={() => {
                  setSecrets({ ...secrets, trigger: undefined });
                  setCopyError('');
                }}
              >
                {t('Dismiss')}
              </button>
            </div>
          </div>
          <code className="mono reveal-value">{secrets.trigger}</code>
          {copyError && <div style={{ fontSize: 12, color: 'var(--red)' }}>{copyError}</div>}
          <div className="cell-sub">
            {tn('Trigger endpoint: {endpoint} (headers {timestamp}, {eventId}, and {signature} over {payload})', {
              endpoint: <code className="mono">POST /v1/hooks/triggers/{dep.id}</code>,
              timestamp: <code className="mono">X-OAC-Timestamp</code>,
              eventId: <code className="mono">X-OAC-Event-Id</code>,
              signature: <code className="mono">X-OAC-Signature: v1=&lt;hex&gt;</code>,
              payload: <code className="mono">&lt;timestamp&gt;.&lt;body&gt;</code>,
            })}
          </div>
        </div>
      )}

      <div className="detail-tabs">
        <Tabs
          value={tab}
          onChange={setTab}
          tabs={[
            { id: 'overview', label: t('Overview'), testId: 'auto-tab-overview' },
            { id: 'runs', label: t('Runs'), testId: 'auto-tab-runs' },
          ]}
        />
      </div>

      {tab === 'overview' && (
        <>
          <Panel title={t('Basic info')}>
            <Pairs>
              <Pair label={t('Name')} testId="auto-detail-name">{dep.name}</Pair>
              {dep.paused_reason && <Pair label={STATUS_LABEL[dep.status] ?? dep.status} testId="auto-detail-paused">{dep.paused_reason}</Pair>}
              {dep.description && <Pair label={t('Description')} wide>{dep.description}</Pair>}
              <Pair label={t('Agent')} testId="auto-detail-agent">
                {agent ? <button type="button" className="text-link" onClick={() => navigate(`/agents/${agent.id}`)}>{agent.name}</button> : <span className="mono">{agentId}</span>}
              </Pair>
              <Pair label={t('Environment')} testId="auto-detail-env">
                {env ? <button type="button" className="text-link" onClick={() => navigate(`/environments/${env.id}`)}>{env.name}</button> : <span className="mono">{envId}</span>}
              </Pair>
              {dep.session_params?.title && <Pair label={t('Session Title')}>{dep.session_params.title}</Pair>}
              <Pair label={t('Created')}>{new Date(dep.created_at).toLocaleString()}</Pair>
              <Pair label={t('Updated')}>{new Date(dep.updated_at).toLocaleString()}</Pair>
            </Pairs>
          </Panel>

          <Panel title={t('Message')}>
            <pre className="text-block" data-testid="auto-detail-message">{message}</pre>
          </Panel>

          <Panel title={t('Schedule')} testId="auto-detail-schedule">
            <Pairs>
              <Pair label="Cron" testId="auto-detail-cron">
                {dep.schedule_cron ? <span className="mono">{dep.schedule_cron}</span> : t('manual / trigger only')}
              </Pair>
              <Pair label={t('IANA Timezone')}><span className="mono">{dep.schedule_timezone}</span></Pair>
              <Pair label={t('Overlap')} testId="auto-detail-overlap">{OVERLAP_LABEL[dep.overlap_policy] ?? dep.overlap_policy}</Pair>
              <Pair label={t('Next Run')}>{dep.next_fire_at ? new Date(dep.next_fire_at).toLocaleString() : '-'}</Pair>
              <Pair label={t('Inbound trigger')} testId="auto-detail-trigger">{dep.trigger_enabled ? t('enabled') : t('disabled')}</Pair>
              {dep.webhook_endpoint_id && <Pair label={t('Webhook callback')}><IdChip id={dep.webhook_endpoint_id} /></Pair>}
            </Pairs>
          </Panel>
        </>
      )}

      {tab === 'runs' && (
        <ListBody loading={false} count={runs.length} empty={t('No runs yet.')}>
          <table data-testid="auto-runs-table">
            <thead>
              <tr>
                <th>{t('Trigger')}</th>
                <th>{t('Planned')}</th>
                <th>{t('Status')}</th>
                <th>{t('Reason / Error')}</th>
                <th>{t('Session')}</th>
              </tr>
            </thead>
            <tbody>
              {runs.map((r) => (
                <tr key={r.id}>
                  <td>{TRIGGER_LABEL[r.trigger_source] ?? r.trigger_source}</td>
                  <td>{new Date(r.planned_at).toLocaleString()}</td>
                  <td><span className={`pill ${statusPillClass(r.status)}`}>{STATUS_LABEL[r.status] ?? r.status}</span></td>
                  <td>{r.skip_reason || r.error_message || '-'}</td>
                  <td>
                    {r.session_id ? (
                      <button type="button" className="text-link mono" onClick={() => navigate('/sessions/' + encodeURIComponent(r.session_id!))}>
                        {r.session_id}
                      </button>
                    ) : (
                      '-'
                    )}
                  </td>
                </tr>
              ))}
            </tbody>
          </table>
        </ListBody>
      )}
    </div>
  );
};
