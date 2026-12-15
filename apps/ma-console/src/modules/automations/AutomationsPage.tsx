import React, { useCallback, useEffect, useRef, useState } from 'react';
import { t, tn } from '../../core/i18n';
import {
  APIRequestError,
  type Agent,
  type Automation,
  type AutomationRun,
  type Environment,
  type WebhookEndpoint,
} from '../../core/types';
import { useAuth } from '../auth/AuthContext';

// Server values shown as labels; a value not listed here is shown as it is.
const STATUS_LABEL: Record<string, string> = {
  active: t('active##enabled'),
  paused: t('paused'),
  archived: t('archived'),
  pending: t('pending'),
  dispatching: t('dispatching'),
  succeeded: t('succeeded'),
  failed: t('failed'),
  skipped: t('skipped'),
};
const OVERLAP_LABEL: Record<string, string> = { forbid: t('forbid'), allow: t('allow') };
const TRIGGER_LABEL: Record<string, string> = { cron: t('cron'), manual: t('manual'), webhook: t('webhook'), channel: t('channel') };
const WEBHOOK_STATUS_LABEL: Record<string, string> = { enabled: t('enabled'), disabled: t('disabled') };

export const AutomationsPage: React.FC<{
  navigate: (subpath: string) => void;
}> = ({ navigate }) => {
  const { api, canEdit, workspaceEpoch } = useAuth();
  const [items, setItems] = useState<Automation[]>([]);
  const [agents, setAgents] = useState<Agent[]>([]);
  const [envs, setEnvs] = useState<Environment[]>([]);
  const [webhooks, setWebhooks] = useState<WebhookEndpoint[]>([]);
  const [includeArchived, setIncludeArchived] = useState(false);
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState('');

  // Create / Edit modal state
  const [modalOpen, setModalOpen] = useState(false);
  const [editing, setEditing] = useState<Automation | null>(null);
  // A user opens the form of an automation to read it: every field disabled, nothing to save.
  const viewing = canEdit ? null : editing;
  const [name, setName] = useState('');
  const [description, setDescription] = useState('');
  const [agentId, setAgentId] = useState('');
  const [envId, setEnvId] = useState('');
  const [sessionTitle, setSessionTitle] = useState('');
  const [initialMessageText, setInitialMessageText] = useState('');
  const [scheduleCron, setScheduleCron] = useState('');
  const [scheduleTimezone, setScheduleTimezone] = useState('UTC');
  const [overlapPolicy, setOverlapPolicy] = useState<'forbid' | 'allow'>('forbid');
  const [webhookEndpointId, setWebhookEndpointId] = useState('');
  const [newWebhookUrl, setNewWebhookUrl] = useState('');
  const [enableTrigger, setEnableTrigger] = useState(false);
  const [rotateTrigger, setRotateTrigger] = useState(false);

  const [previewTimes, setPreviewTimes] = useState<string[]>([]);
  const [previewError, setPreviewError] = useState('');
  const [previewing, setPreviewing] = useState(false);
  const [saving, setSaving] = useState(false);
  const [formError, setFormError] = useState('');

  // Revealed one-time trigger secret banner
  const [revealedSecret, setRevealedSecret] = useState<{ id: string; name: string; secret: string } | null>(null);
  const [revealedWebhookSecret, setRevealedWebhookSecret] = useState<{ id: string; url: string; secret: string } | null>(null);
  const [copied, setCopied] = useState(false);
  const [copyError, setCopyError] = useState('');

  // Run history modal state
  const [runsModalDep, setRunsModalDep] = useState<Automation | null>(null);
  const [runs, setRuns] = useState<AutomationRun[]>([]);
  const [runsLoading, setRunsLoading] = useState(false);
  const [runsError, setRunsError] = useState('');
  const [busyIds, setBusyIds] = useState<Record<string, boolean>>({});
  const loadSeqRef = useRef(0);

  const epochRef = useRef(workspaceEpoch);
  epochRef.current = workspaceEpoch;

  useEffect(() => {
    setItems([]);
    setAgents([]);
    setEnvs([]);
    setWebhooks([]);
    setRuns([]);
    setError('');
    setFormError('');
    setPreviewTimes([]);
    setPreviewError('');
    setRunsError('');
    setModalOpen(false);
    setEditing(null);
    setRunsModalDep(null);
    setRevealedSecret(null);
    setRevealedWebhookSecret(null);
    setCopied(false);
    setCopyError('');
    setSaving(false);
    setPreviewing(false);
    setRunsLoading(false);
    loadSeqRef.current += 1;
    setBusyIds({});
  }, [workspaceEpoch]);

  const load = useCallback(async () => {
    const startEpoch = epochRef.current;
    const seq = ++loadSeqRef.current;
    setLoading(true);
    setError('');
    try {
      const [autoRes, agRes, envRes, whRes] = await Promise.all([
        api.listAutomations(includeArchived),
        api.listAgents(false),
        api.listEnvironments(false),
        api.listWebhookEndpoints(),
      ]);
      if (epochRef.current !== startEpoch || loadSeqRef.current !== seq) return;
      setItems(autoRes.data || []);
      setAgents(agRes.data || []);
      setEnvs(envRes.data || []);
      setWebhooks(whRes.data || []);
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

  const openCreate = () => {
    setEditing(null);
    setName('');
    setDescription('');
    setAgentId(agents[0]?.id || '');
    setEnvId(envs[0]?.id || '');
    setSessionTitle('');
    setInitialMessageText('');
    setScheduleCron('*/15 * * * *');
    setScheduleTimezone('UTC');
    setOverlapPolicy('forbid');
    setWebhookEndpointId('');
    setNewWebhookUrl('');
    setEnableTrigger(false);
    setRotateTrigger(false);
    setPreviewTimes([]);
    setPreviewError('');
    setFormError('');
    setModalOpen(true);
  };

  const openEdit = (dep: Automation) => {
    setEditing(dep);
    setName(dep.name);
    setDescription(dep.description || '');
    const rawAg = dep.session_params?.agent;
    setAgentId(typeof rawAg === 'string' ? rawAg : rawAg?.id || '');
    setEnvId(dep.session_params?.environment_id || '');
    setSessionTitle(dep.session_params?.title || '');
    const firstText = dep.initial_message?.content?.find((b) => b.type === 'text')?.text || '';
    setInitialMessageText(firstText);
    setScheduleCron(dep.schedule_cron || '');
    setScheduleTimezone(dep.schedule_timezone || 'UTC');
    setOverlapPolicy(dep.overlap_policy === 'allow' ? 'allow' : 'forbid');
    setWebhookEndpointId(dep.webhook_endpoint_id || '');
    setNewWebhookUrl('');
    setEnableTrigger(dep.trigger_enabled);
    setRotateTrigger(false);
    setPreviewTimes(dep.next_fire_times || []);
    setPreviewError('');
    setFormError('');
    setModalOpen(true);
  };

  const handlePreviewSchedule = async () => {
    const startEpoch = epochRef.current;
    setPreviewing(true);
    setPreviewError('');
    try {
      const res = await api.previewAutomationSchedule(scheduleCron.trim(), scheduleTimezone.trim() || 'UTC');
      if (epochRef.current !== startEpoch) return;
      setPreviewTimes(res.next_fire_times || []);
    } catch (err) {
      if (epochRef.current !== startEpoch) return;
      setPreviewTimes([]);
      setPreviewError(err instanceof APIRequestError ? err.message : t('Invalid cron or timezone'));
    } finally {
      if (epochRef.current === startEpoch) {
        setPreviewing(false);
      }
    }
  };

  const submitForm = async (e: React.FormEvent) => {
    e.preventDefault();
    if (!agentId || !envId) {
      setFormError(t('Select both an Agent and an Environment first.'));
      return;
    }
    const msgText = initialMessageText.trim();
    if (!msgText) {
      setFormError(t('Message is required.'));
      return;
    }
    const startEpoch = epochRef.current;
    setSaving(true);
    setFormError('');
    try {
      let resolvedWebhookId = webhookEndpointId;
      if (webhookEndpointId === '__create__') {
        const u = newWebhookUrl.trim();
        if (!u) {
          setFormError(t('Enter a callback URL or select None.'));
          setSaving(false);
          return;
        }
        const existing = webhooks.find((w) => w.url === u && w.status === 'enabled');
        if (existing) {
          resolvedWebhookId = existing.id;
        } else {
          const createdWh = await api.createWebhookEndpoint({
            url: u,
            description: `Automation callback for ${name.trim()}`,
            event_types: ['deployment.paused', 'deployment_run.failed', 'deployment_run.succeeded', 'session.status_idled'],
          });
          if (epochRef.current !== startEpoch) return;
          resolvedWebhookId = createdWh.id;
          setWebhooks((prev) => [createdWh, ...prev]);
          setWebhookEndpointId(createdWh.id);
          setNewWebhookUrl('');
          if (createdWh.secret) {
            setRevealedWebhookSecret({ id: createdWh.id, url: createdWh.url, secret: createdWh.secret });
          }
        }
      }

      const origAgent = editing?.session_params?.agent;
      const origAgentId = typeof origAgent === 'string' ? origAgent : origAgent?.id || '';
      const preservedAgent =
        editing && origAgent && typeof origAgent === 'object' && origAgentId === agentId
          ? origAgent
          : agentId;

      const session_params = {
        ...(editing?.session_params || {}),
        agent: preservedAgent,
        environment_id: envId,
      };
      if (sessionTitle.trim()) {
        session_params.title = sessionTitle.trim();
      } else {
        delete session_params.title;
      }

      const origBlocks = editing?.initial_message?.content || [];
      const textIdx = origBlocks.findIndex((b) => b.type === 'text');
      const nextContent =
        editing && origBlocks.length > 0
          ? origBlocks.map((b, idx) =>
              idx === (textIdx >= 0 ? textIdx : 0) && b.type === 'text' ? { ...b, text: msgText } : b
            )
          : [{ type: 'text', text: msgText }];
      if (editing && origBlocks.length > 0 && textIdx < 0) {
        nextContent.unshift({ type: 'text', text: msgText });
      }
      const initial_message = {
        type: 'user.message' as const,
        content: nextContent,
      };

      let saved: Automation;
      if (editing) {
        saved = await api.updateAutomation(editing.id, {
          name: name.trim(),
          description: description.trim(),
          session_params,
          initial_message,
          schedule_cron: scheduleCron.trim(),
          schedule_timezone: scheduleTimezone.trim() || 'UTC',
          overlap_policy: overlapPolicy,
          webhook_endpoint_id: resolvedWebhookId,
          ...(rotateTrigger ? { rotate_trigger: true } : {}),
        });
      } else {
        saved = await api.createAutomation({
          name: name.trim(),
          description: description.trim(),
          session_params,
          initial_message,
          schedule_cron: scheduleCron.trim(),
          schedule_timezone: scheduleTimezone.trim() || 'UTC',
          overlap_policy: overlapPolicy,
          ...(resolvedWebhookId ? { webhook_endpoint_id: resolvedWebhookId } : {}),
          enable_trigger: enableTrigger,
        });
      }
      if (epochRef.current !== startEpoch) return;
      setModalOpen(false);
      if (saved.trigger_secret) {
        setRevealedSecret({ id: saved.id, name: saved.name, secret: saved.trigger_secret });
        setCopied(false);
        setCopyError('');
      }
      await load();
    } catch (err) {
      if (epochRef.current !== startEpoch) return;
      setFormError(err instanceof APIRequestError ? err.message : t('Failed to save automation'));
    } finally {
      if (epochRef.current === startEpoch) {
        setSaving(false);
      }
    }
  };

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

  const openRunsModal = async (dep: Automation) => {
    const startEpoch = epochRef.current;
    setRunsModalDep(dep);
    setRuns([]);
    setRunsError('');
    setRunsLoading(true);
    try {
      const res = await api.listAutomationRuns(dep.id);
      if (epochRef.current !== startEpoch) return;
      setRuns(res.data || []);
    } catch (err) {
      if (epochRef.current !== startEpoch) return;
      setRunsError(err instanceof APIRequestError ? err.message : t('Failed to load run history'));
    } finally {
      if (epochRef.current === startEpoch) {
        setRunsLoading(false);
      }
    }
  };

  const copySecret = async (sec: string) => {
    setCopyError('');
    if (navigator.clipboard && typeof navigator.clipboard.writeText === 'function') {
      try {
        await navigator.clipboard.writeText(sec);
        setCopied(true);
        return;
      } catch {
        // Legacy fallback below.
      }
    }
    const ta = document.createElement('textarea');
    ta.value = sec;
    ta.setAttribute('readonly', '');
    ta.style.position = 'fixed';
    ta.style.opacity = '0';
    document.body.appendChild(ta);
    try {
      ta.focus();
      ta.select();
      const ok = document.execCommand('copy');
      if (!ok) {
        throw new Error('copy rejected');
      }
      setCopied(true);
    } catch {
      setCopied(false);
      setCopyError(t('Clipboard unavailable. Select the secret and copy it.'));
    } finally {
      ta.remove();
    }
  };

  const statusPillClass = (st: string) => {
    if (st === 'active' || st === 'succeeded') return 'pill-success';
    if (st === 'paused' || st === 'skipped' || st === 'pending' || st === 'dispatching') return 'pill-warn';
    if (st === 'archived') return 'pill-idle';
    return 'pill-terminated';
  };

  return (
    <div>
      <div className="page-header">
        <h1 className="page-title">{t('Automations')}</h1>
        <div className="page-actions">
          <label className="check-row">
            <input
              type="checkbox"
              data-testid="auto-include-archived"
              checked={includeArchived}
              onChange={(e) => setIncludeArchived(e.target.checked)}
            />
            {t('Include archived')}
          </label>
          <button type="button" className="btn" onClick={() => void load()}>{t('Refresh')}</button>
          {canEdit && (
            <button
              type="button"
              data-testid="btn-new-automation"
              className="btn btn-primary"
              onClick={openCreate}
            >
              {t('New Automation')}
            </button>
          )}
        </div>
      </div>

      {error && <div className="alert alert-error">{error}</div>}

      {revealedWebhookSecret && (
        <div
          className="alert alert-success"
          data-testid="auto-webhook-secret-banner"
          style={{ flexDirection: 'column', alignItems: 'flex-start', gap: 6 }}
        >
          <div style={{ display: 'flex', justifyContent: 'space-between', width: '100%', alignItems: 'center' }}>
            <div>
              {tn('Webhook signing secret for {url} ({id}), shown once:', { url: <strong>{revealedWebhookSecret.url}</strong>, id: revealedWebhookSecret.id })}
            </div>
            <button type="button" className="btn btn-sm" onClick={() => setRevealedWebhookSecret(null)}>
              {t('Dismiss')}
            </button>
          </div>
          <code className="mono" style={{ wordBreak: 'break-all', userSelect: 'all' }}>{revealedWebhookSecret.secret}</code>
        </div>
      )}

      {revealedSecret && (
        <div
          className="alert alert-success"
          data-testid="auto-trigger-secret-banner"
          style={{ flexDirection: 'column', alignItems: 'flex-start', gap: 8 }}
        >
          <div style={{ display: 'flex', justifyContent: 'space-between', width: '100%', alignItems: 'center' }}>
            <div>
              {tn('Trigger secret for {name} ({id}), shown once:', { name: <strong>{revealedSecret.name}</strong>, id: revealedSecret.id })}
            </div>
            <div className="row-gap">
              <button type="button" className="btn btn-sm" onClick={() => void copySecret(revealedSecret.secret)}>
                {copied ? t('Copied') : t('Copy Secret')}
              </button>
              <button
                type="button"
                className="btn btn-sm"
                onClick={() => {
                  setRevealedSecret(null);
                  setCopyError('');
                }}
              >
                {t('Dismiss')}
              </button>
            </div>
          </div>
          <code className="mono" style={{ wordBreak: 'break-all', userSelect: 'all' }}>{revealedSecret.secret}</code>
          {copyError && <div style={{ fontSize: 12, color: 'var(--danger, #b91c1c)' }}>{copyError}</div>}
          <div style={{ fontSize: 12, color: 'var(--ink-muted)' }}>
            {tn('Trigger endpoint: {endpoint} (headers {timestamp}, {eventId}, and {signature} over {payload})', {
              endpoint: <code className="mono">POST /v1/hooks/triggers/{revealedSecret.id}</code>,
              timestamp: <code className="mono">X-OAC-Timestamp</code>,
              eventId: <code className="mono">X-OAC-Event-Id</code>,
              signature: <code className="mono">X-OAC-Signature: v1=&lt;hex&gt;</code>,
              payload: <code className="mono">&lt;timestamp&gt;.&lt;body&gt;</code>,
            })}
          </div>
        </div>
      )}

      <div className="table-wrap">
        <table data-testid="automations-table">
          <thead>
            <tr>
              <th>{t('Name')}</th>
              <th>{t('Schedule')}</th>
              <th>{t('Next Run')}</th>
              <th>{t('Status')}</th>
              <th>{t('Last Run')}</th>
              <th />
            </tr>
          </thead>
          <tbody>
            {loading ? (
              <tr><td colSpan={6} className="empty-state">{t('Loading...')}</td></tr>
            ) : items.length === 0 ? (
              <tr><td colSpan={6} className="empty-state">{t('No automations yet.')}</td></tr>
            ) : (
              items.map((dep) => (
                <tr key={dep.id} data-testid={`auto-row-${dep.id}`}>
                  <td>
                    {canEdit ? (
                      <div style={{ fontWeight: 600 }}>{dep.name}</div>
                    ) : (
                      <button type="button" className="text-link" data-testid={`auto-open-${dep.id}`} onClick={() => openEdit(dep)}>{dep.name}</button>
                    )}
                    <div className="mono" style={{ fontSize: 11, color: 'var(--ink-muted)' }}>{dep.id}</div>
                    {dep.description && <div style={{ fontSize: 12, color: 'var(--ink-muted)' }}>{dep.description}</div>}
                  </td>
                  <td className="mono" style={{ fontSize: 12 }}>
                    {dep.schedule_cron ? `${dep.schedule_cron} (${dep.schedule_timezone})` : t('manual / trigger only')}
                    <div style={{ fontSize: 11, color: 'var(--ink-muted)' }}>
                      {dep.trigger_enabled
                        ? t('overlap: {policy} • webhook trigger', { policy: OVERLAP_LABEL[dep.overlap_policy] ?? dep.overlap_policy })
                        : t('overlap: {policy}', { policy: OVERLAP_LABEL[dep.overlap_policy] ?? dep.overlap_policy })}
                    </div>
                  </td>
                  <td style={{ fontSize: 12, color: 'var(--ink-muted)' }}>
                    {dep.next_fire_at || '-'}
                  </td>
                  <td>
                    <span className={`pill ${statusPillClass(dep.status)}`}>{STATUS_LABEL[dep.status] ?? dep.status}</span>
                    {dep.paused_reason && (
                      <div style={{ fontSize: 11, color: 'var(--ink-muted)', marginTop: 4 }} title={dep.paused_reason}>
                        {dep.paused_reason.slice(0, 64)}
                      </div>
                    )}
                  </td>
                  <td style={{ fontSize: 12 }}>
                    {dep.last_run_status ? (
                      <span className={`pill ${statusPillClass(dep.last_run_status)}`}>{STATUS_LABEL[dep.last_run_status] ?? dep.last_run_status}</span>
                    ) : (
                      <span style={{ color: 'var(--ink-muted)' }}>-</span>
                    )}
                    {dep.last_session_id && (
                      <div style={{ marginTop: 4 }}>
                        <button
                          type="button"
                          className="btn btn-sm"
                          onClick={() => navigate('/sessions/' + encodeURIComponent(dep.last_session_id!))}
                        >
                          {dep.last_session_id}
                        </button>
                      </div>
                    )}
                  </td>
                  <td>
                    <div className="row-gap" style={{ flexWrap: 'wrap' }}>
                      {dep.status !== 'archived' && (
                        <>
                          {canEdit && (
                            <button
                              type="button"
                              data-testid={`btn-run-auto-${dep.id}`}
                              className="btn btn-sm btn-primary"
                              disabled={Boolean(busyIds[dep.id])}
                              onClick={() => void runAction(dep.id, () => api.triggerAutomationRun(dep.id))}
                            >
                              {t('Run Now')}
                            </button>
                          )}
                          {dep.status === 'active' ? (
                            <button
                              type="button"
                              data-testid={`btn-pause-auto-${dep.id}`}
                              className="btn btn-sm"
                              disabled={Boolean(busyIds[dep.id])}
                              onClick={() => void runAction(dep.id, () => api.pauseAutomation(dep.id, 'Paused from Console'))}
                            >
                              {t('Pause')}
                            </button>
                          ) : (
                            <button
                              type="button"
                              data-testid={`btn-unpause-auto-${dep.id}`}
                              className="btn btn-sm"
                              disabled={Boolean(busyIds[dep.id])}
                              onClick={() => void runAction(dep.id, () => api.unpauseAutomation(dep.id))}
                            >
                              {t('Resume')}
                            </button>
                          )}
                          {canEdit && (
                            <button
                              type="button"
                              data-testid={`btn-edit-auto-${dep.id}`}
                              className="btn btn-sm"
                              disabled={Boolean(busyIds[dep.id])}
                              onClick={() => openEdit(dep)}
                            >
                              {t('Edit')}
                            </button>
                          )}
                        </>
                      )}
                      <button
                        type="button"
                        data-testid={`btn-runs-auto-${dep.id}`}
                        className="btn btn-sm"
                        onClick={() => void openRunsModal(dep)}
                      >
                        {t('Runs')}
                      </button>
                      {dep.status !== 'archived' && (
                        <button
                          type="button"
                          data-testid={`btn-archive-auto-${dep.id}`}
                          className="btn btn-sm btn-danger"
                          disabled={Boolean(busyIds[dep.id])}
                          onClick={() => void runAction(dep.id, () => api.archiveAutomation(dep.id))}
                        >
                          {t('Archive')}
                        </button>
                      )}
                    </div>
                  </td>
                </tr>
              ))
            )}
          </tbody>
        </table>
      </div>

      {modalOpen && (canEdit || editing) && (
        <div className="modal-backdrop">
          <div className="modal" role="dialog" aria-modal="true" aria-label={viewing ? viewing.name : editing ? t('Edit Automation') : t('New Automation')}>
            <div className="modal-header">
              <h2 className="modal-title">{viewing ? viewing.name : editing ? t('Edit {name}', { name: editing.name }) : t('New Automation')}</h2>
              <button type="button" className="btn btn-sm" disabled={saving} onClick={() => setModalOpen(false)}>{t('Close')}</button>
            </div>
            {!viewing && (
              <div className="alert" style={{ marginBottom: 12, fontSize: 12 }}>
                <span>
                  {tn("Scheduled runs stall on manual approvals: set the Agent's tool permission to {alwaysAllow} or {auto}.", {
                    alwaysAllow: <code className="mono">always_allow</code>,
                    auto: <code className="mono">auto</code>,
                  })}
                </span>
              </div>
            )}
            {formError && <div className="alert alert-error">{formError}</div>}
            <form onSubmit={viewing ? (e) => e.preventDefault() : submitForm}>
              <fieldset className="form-lock" disabled={!!viewing}>
                <div className="field">
                  <label htmlFor="auto-name">{t('Name')}</label>
                  <input
                    id="auto-name"
                    data-testid="auto-name"
                    className="input"
                    required
                    value={name}
                    onChange={(e) => setName(e.target.value)}
                  />
                </div>
                <div className="field">
                  <label htmlFor="auto-desc">{t('Description')}</label>
                  <input
                    id="auto-desc"
                    className="input"
                    value={description}
                    onChange={(e) => setDescription(e.target.value)}
                  />
                </div>
                <div className="row-gap">
                  <div className="field" style={{ flex: 1 }}>
                    <label htmlFor="auto-agent">{t('Agent')}</label>
                    <select
                      id="auto-agent"
                      data-testid="auto-agent"
                      className="select"
                      required
                      value={agentId}
                      onChange={(e) => setAgentId(e.target.value)}
                    >
                      <option value="" />
                      {agentId && !agents.some((a) => a.id === agentId) && (
                        <option value={agentId}>{t('{id} (archived / unlisted)', { id: agentId })}</option>
                      )}
                      {agents.map((a) => (
                        <option key={a.id} value={a.id}>{a.name} ({a.id})</option>
                      ))}
                    </select>
                  </div>
                  <div className="field" style={{ flex: 1 }}>
                    <label htmlFor="auto-env">{t('Environment')}</label>
                    <select
                      id="auto-env"
                      data-testid="auto-env"
                      className="select"
                      required
                      value={envId}
                      onChange={(e) => setEnvId(e.target.value)}
                    >
                      <option value="" />
                      {envId && !envs.some((ev) => ev.id === envId) && (
                        <option value={envId}>{t('{id} (archived / unlisted)', { id: envId })}</option>
                      )}
                      {envs.map((ev) => (
                        <option key={ev.id} value={ev.id}>{ev.name} ({ev.id})</option>
                      ))}
                    </select>
                  </div>
                </div>
                <div className="field">
                  <label htmlFor="auto-sess-title">{t('Session Title (optional)')}</label>
                  <input
                    id="auto-sess-title"
                    className="input"
                    value={sessionTitle}
                    onChange={(e) => setSessionTitle(e.target.value)}
                  />
                </div>
                <div className="field">
                  <label htmlFor="auto-init-msg">{t('Message')}</label>
                  <textarea
                    id="auto-init-msg"
                    data-testid="auto-init-msg"
                    className="textarea"
                    required
                    rows={3}
                    value={initialMessageText}
                    onChange={(e) => setInitialMessageText(e.target.value)}
                  />
                </div>
                <div className="row-gap">
                  <div className="field" style={{ flex: 2 }}>
                    <label htmlFor="auto-cron">{t('Cron (5 fields; empty = no schedule)')}</label>
                    <input
                      id="auto-cron"
                      data-testid="auto-cron"
                      className="input mono"
                      value={scheduleCron}
                      onChange={(e) => setScheduleCron(e.target.value)}
                      placeholder="0 9 * * mon-fri"
                    />
                  </div>
                  <div className="field" style={{ flex: 1 }}>
                    <label htmlFor="auto-tz">{t('IANA Timezone')}</label>
                    <input
                      id="auto-tz"
                      className="input mono"
                      value={scheduleTimezone}
                      onChange={(e) => setScheduleTimezone(e.target.value)}
                    />
                  </div>
                  <div className="field" style={viewing ? { display: 'none' } : { alignSelf: 'flex-end' }}>
                    <button
                      type="button"
                      data-testid="btn-preview-cron"
                      className="btn"
                      disabled={previewing || saving || !scheduleCron.trim()}
                      onClick={() => void handlePreviewSchedule()}
                    >
                      {previewing ? t('Checking...') : t('Preview Next 3')}
                    </button>
                  </div>
                </div>
                {previewError && <div style={{ fontSize: 12, color: 'var(--danger, #b91c1c)', marginBottom: 8 }}>{previewError}</div>}
                {previewTimes.length > 0 && (
                  <div className="mono" style={{ fontSize: 11, color: 'var(--ink-muted)', marginBottom: 10 }}>
                    {t('Next 3 runs: {times}', { times: previewTimes.join(' | ') })}
                  </div>
                )}
                <div className="row-gap">
                  <div className="field" style={{ flex: 1 }}>
                    <label htmlFor="auto-overlap">{t('Overlap')}</label>
                    <select
                      id="auto-overlap"
                      className="select"
                      value={overlapPolicy}
                      onChange={(e) => setOverlapPolicy(e.target.value as 'forbid' | 'allow')}
                    >
                      <option value="forbid">{t('forbid (skip if previous session still running)')}</option>
                      <option value="allow">{t('allow (concurrent sessions permitted)')}</option>
                    </select>
                  </div>
                  <div className="field" style={{ flex: 1 }}>
                    <label htmlFor="auto-wh">{t('Webhook callback (optional)')}</label>
                    <select
                      id="auto-wh"
                      className="select"
                      value={webhookEndpointId}
                      onChange={(e) => setWebhookEndpointId(e.target.value)}
                    >
                      <option value="">{t('None')}</option>
                      {webhookEndpointId && webhookEndpointId !== '__create__' && !webhooks.some((w) => w.id === webhookEndpointId) && (
                        <option value={webhookEndpointId}>{t('{id} (archived / unlisted)', { id: webhookEndpointId })}</option>
                      )}
                      {webhooks.map((w) => (
                        <option key={w.id} value={w.id}>{w.url} ({WEBHOOK_STATUS_LABEL[w.status] ?? w.status})</option>
                      ))}
                      <option value="__create__">{t('+ New Webhook Endpoint')}</option>
                    </select>
                  </div>
                </div>
                {webhookEndpointId === '__create__' && (
                  <div className="field">
                    <label htmlFor="auto-wh-new">{t('Callback URL')}</label>
                    <input
                      id="auto-wh-new"
                      className="input"
                      type="url"
                      value={newWebhookUrl}
                      onChange={(e) => setNewWebhookUrl(e.target.value)}
                    />
                  </div>
                )}
                <div className="field">
                  {!editing ? (
                    <label className="check-row">
                      <input
                        type="checkbox"
                        checked={enableTrigger}
                        onChange={(e) => setEnableTrigger(e.target.checked)}
                      />
                      {t('Enable Inbound HMAC Webhook Trigger')}
                    </label>
                  ) : viewing ? (
                    <label className="check-row">
                      <input type="checkbox" checked={viewing.trigger_enabled} readOnly />
                      {t('Enable Inbound HMAC Webhook Trigger')}
                    </label>
                  ) : (
                    <label className="check-row">
                      <input
                        type="checkbox"
                        checked={rotateTrigger}
                        onChange={(e) => setRotateTrigger(e.target.checked)}
                      />
                      {editing.trigger_enabled ? t('Rotate Inbound Trigger Secret') : t('Enable Inbound HMAC Webhook Trigger')}
                    </label>
                  )}
                </div>
              </fieldset>
              {!viewing && (
                <div className="modal-footer">
                  <button type="button" className="btn" disabled={saving} onClick={() => setModalOpen(false)}>{t('Cancel')}</button>
                  <button type="submit" data-testid="btn-submit-auto" className="btn btn-primary" disabled={saving}>
                    {saving ? t('Saving...') : editing ? t('Save') : t('Create')}
                  </button>
                </div>
              )}
            </form>
          </div>
        </div>
      )}

      {runsModalDep && (
        <div className="modal-backdrop">
          <div className="modal" role="dialog" aria-modal="true" aria-label={t('Run History for {name}', { name: runsModalDep.name })} style={{ maxWidth: 820 }}>
            <div className="modal-header">
              <h2 className="modal-title">{t('Run History for {name}', { name: runsModalDep.name })}</h2>
              <button
                type="button"
                className="btn btn-sm"
                onClick={() => {
                  setRunsModalDep(null);
                  setRunsError('');
                }}
              >
                {t('Close')}
              </button>
            </div>
            {runsError && <div className="alert alert-error">{runsError}</div>}
            <div className="table-wrap">
              <table>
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
                  {runsLoading ? (
                    <tr><td colSpan={5} className="empty-state">{t('Loading...')}</td></tr>
                  ) : runs.length === 0 ? (
                    <tr><td colSpan={5} className="empty-state">{t('No runs yet.')}</td></tr>
                  ) : (
                    runs.map((r) => (
                      <tr key={r.id}>
                        <td className="mono">{TRIGGER_LABEL[r.trigger_source] ?? r.trigger_source}</td>
                        <td style={{ fontSize: 12 }}>{r.planned_at}</td>
                        <td><span className={`pill ${statusPillClass(r.status)}`}>{STATUS_LABEL[r.status] ?? r.status}</span></td>
                        <td style={{ fontSize: 12, color: 'var(--ink-muted)' }}>
                          {r.skip_reason || r.error_message || '-'}
                        </td>
                        <td>
                          {r.session_id ? (
                            <button
                              type="button"
                              className="btn btn-sm"
                              onClick={() => {
                                setRunsModalDep(null);
                                navigate('/sessions/' + encodeURIComponent(r.session_id!));
                              }}
                            >
                              {r.session_id}
                            </button>
                          ) : (
                            '-'
                          )}
                        </td>
                      </tr>
                    ))
                  )}
                </tbody>
              </table>
            </div>
          </div>
        </div>
      )}
    </div>
  );
};
