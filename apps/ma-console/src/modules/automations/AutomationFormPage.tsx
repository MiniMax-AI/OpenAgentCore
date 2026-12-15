import React, { useEffect, useRef, useState } from 'react';
import { t, tn } from '../../core/i18n';
import { APIRequestError, type Automation, type WebhookEndpoint } from '../../core/types';
import { useAuth } from '../auth/AuthContext';
import { IdChip, Switch } from '../ui/controls';
import { Choice, FormAlert, FormCard, FormPage, FormRow } from '../ui/forms';
import { useLeaveOnSpaceChange, useLoad } from '../ui/useLoad';
import { WEBHOOK_STATUS_LABEL, holdSecrets, type OnceSecrets } from './labels';

/** Create an automation or change one: what it runs, when, and what it calls. */
export const AutomationFormPage: React.FC<{ automationId?: string; navigate: (subpath: string, replace?: boolean) => void }> = ({ automationId, navigate }) => {
  const { api, workspaceEpoch } = useAuth();
  const epochRef = useRef(workspaceEpoch);
  epochRef.current = workspaceEpoch;
  useLeaveOnSpaceChange(navigate, '/automations');
  const back = automationId ? `/automations/${encodeURIComponent(automationId)}` : '/automations';

  const [name, setName] = useState('');
  const [description, setDescription] = useState('');
  // Until one is chosen, a new automation takes the first agent and the first environment.
  const [pickedAgent, setAgentId] = useState<string | null>(null);
  const [pickedEnv, setEnvId] = useState<string | null>(null);
  const [sessionTitle, setSessionTitle] = useState('');
  const [initialMessageText, setInitialMessageText] = useState('');
  const [scheduleCron, setScheduleCron] = useState(automationId ? '' : '*/15 * * * *');
  const [scheduleTimezone, setScheduleTimezone] = useState('UTC');
  const [overlapPolicy, setOverlapPolicy] = useState<'forbid' | 'allow'>('forbid');
  const [webhookEndpointId, setWebhookEndpointId] = useState('');
  const [newWebhookUrl, setNewWebhookUrl] = useState('');
  const [enableTrigger, setEnableTrigger] = useState(false);
  const [rotateTrigger, setRotateTrigger] = useState(false);
  const [madeWebhooks, setMadeWebhooks] = useState<WebhookEndpoint[]>([]);
  // The signing secret of an endpoint this form created, should the save after it fail.
  const [webhookSecret, setWebhookSecret] = useState<OnceSecrets['webhook'] | null>(null);

  const [previewTimes, setPreviewTimes] = useState<string[]>([]);
  const [previewError, setPreviewError] = useState('');
  const [previewing, setPreviewing] = useState(false);
  const [saving, setSaving] = useState(false);
  const [formError, setFormError] = useState('');

  const { data: loaded, error: loadError } = useLoad(
    async () => {
      const [agRes, envRes, whRes, dep] = await Promise.all([
        api.listAgents(false),
        api.listEnvironments(false),
        api.listWebhookEndpoints(),
        automationId ? api.getAutomation(automationId) : Promise.resolve(null),
      ]);
      return { agents: agRes.data || [], envs: envRes.data || [], webhooks: whRes.data || [], dep: dep as Automation | null };
    },
    t('Failed to load automations'),
    [api, automationId],
  );
  const editing = loaded?.dep || null;

  // The form takes the automation's current settings.
  useEffect(() => {
    const dep = loaded?.dep;
    if (!dep) return;
    setName(dep.name);
    setDescription(dep.description || '');
    const rawAg = dep.session_params?.agent;
    setAgentId(typeof rawAg === 'string' ? rawAg : rawAg?.id || '');
    setEnvId(dep.session_params?.environment_id || '');
    setSessionTitle(dep.session_params?.title || '');
    setInitialMessageText(dep.initial_message?.content?.find((b) => b.type === 'text')?.text || '');
    setScheduleCron(dep.schedule_cron || '');
    setScheduleTimezone(dep.schedule_timezone || 'UTC');
    setOverlapPolicy(dep.overlap_policy === 'allow' ? 'allow' : 'forbid');
    setWebhookEndpointId(dep.webhook_endpoint_id || '');
    setEnableTrigger(dep.trigger_enabled);
    setPreviewTimes(dep.next_fire_times || []);
  }, [loaded]);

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


  if (!loaded) {
    return loadError ? <div className="alert alert-error">{loadError}</div> : <div className="empty-state">{t('Loading...')}</div>;
  }
  const { agents, envs } = loaded;
  const webhooks = [...madeWebhooks, ...loaded.webhooks];
  const agentId = pickedAgent ?? agents[0]?.id ?? '';
  const envId = pickedEnv ?? envs[0]?.id ?? '';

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
    let madeWebhook: OnceSecrets['webhook'];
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
          // The endpoint exists from here on, whatever happens to the rest of the save.
          setMadeWebhooks((prev) => [createdWh, ...prev]);
          setWebhookEndpointId(createdWh.id);
          setNewWebhookUrl('');
          if (createdWh.secret) {
            madeWebhook = { id: createdWh.id, url: createdWh.url, secret: createdWh.secret };
            setWebhookSecret(madeWebhook);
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
      if (saved.trigger_secret || madeWebhook || webhookSecret) {
        holdSecrets({ automationId: saved.id, trigger: saved.trigger_secret, webhook: madeWebhook || webhookSecret || undefined });
      }
      navigate(`/automations/${saved.id}`);
    } catch (err) {
      if (epochRef.current !== startEpoch) return;
      setFormError(err instanceof APIRequestError ? err.message : t('Failed to save automation'));
    } finally {
      if (epochRef.current === startEpoch) {
        setSaving(false);
      }
    }
  };

  return (
    <FormPage
      title={editing ? t('Edit {name}', { name: editing.name }) : t('New Automation')}
      under={editing && <IdChip id={editing.id} />}
      onCancel={() => navigate(back)}
      onSubmit={submitForm}
      submitLabel={saving ? t('Saving...') : editing ? t('Save') : t('Create')}
      submitTestId="btn-submit-auto"
      busy={saving}
      error={formError}
      notice={
        webhookSecret && (
          <div className="alert alert-success reveal" data-testid="auto-webhook-secret-banner">
            <div className="reveal-head">
              {tn('Webhook signing secret for {url} ({id}), shown once:', { url: <strong>{webhookSecret.url}</strong>, id: webhookSecret.id })}
            </div>
            <code className="mono reveal-value">{webhookSecret.secret}</code>
          </div>
        )
      }
    >
      <FormCard n={1} title={t('Basic info')}>
        <FormRow label={t('Name')} htmlFor="auto-name" required>
          <input id="auto-name" data-testid="auto-name" className="input" required value={name} onChange={(e) => setName(e.target.value)} />
        </FormRow>
        <FormRow label={t('Description')} htmlFor="auto-desc">
          <input id="auto-desc" data-testid="auto-desc" className="input" value={description} onChange={(e) => setDescription(e.target.value)} />
        </FormRow>
        <FormRow label={t('Agent')} htmlFor="auto-agent" required>
          <select id="auto-agent" data-testid="auto-agent" className="select" required value={agentId} onChange={(e) => setAgentId(e.target.value)}>
            <option value="" />
            {agentId && !agents.some((a) => a.id === agentId) && (
              <option value={agentId}>{t('{id} (archived / unlisted)', { id: agentId })}</option>
            )}
            {agents.map((a) => (
              <option key={a.id} value={a.id}>{a.name} ({a.id})</option>
            ))}
          </select>
          <FormAlert>
            {tn("Scheduled runs stall on manual approvals: set the Agent's tool permission to {alwaysAllow} or {auto}.", {
              alwaysAllow: <code className="mono">always_allow</code>,
              auto: <code className="mono">auto</code>,
            })}
          </FormAlert>
        </FormRow>
        <FormRow label={t('Environment')} htmlFor="auto-env" required>
          <select id="auto-env" data-testid="auto-env" className="select" required value={envId} onChange={(e) => setEnvId(e.target.value)}>
            <option value="" />
            {envId && !envs.some((ev) => ev.id === envId) && (
              <option value={envId}>{t('{id} (archived / unlisted)', { id: envId })}</option>
            )}
            {envs.map((ev) => (
              <option key={ev.id} value={ev.id}>{ev.name} ({ev.id})</option>
            ))}
          </select>
        </FormRow>
        <FormRow label={t('Session Title (optional)')} htmlFor="auto-sess-title">
          <input id="auto-sess-title" data-testid="auto-sess-title" className="input" value={sessionTitle} onChange={(e) => setSessionTitle(e.target.value)} />
        </FormRow>
        <FormRow label={t('Message')} htmlFor="auto-init-msg" required>
          <textarea id="auto-init-msg" data-testid="auto-init-msg" className="textarea" required rows={3} value={initialMessageText} onChange={(e) => setInitialMessageText(e.target.value)} />
        </FormRow>
      </FormCard>

      <FormCard n={2} title={t('Schedule')}>
        <FormRow label={t('Cron (5 fields; empty = no schedule)')} htmlFor="auto-cron">
          <div className="form-inline">
            <input id="auto-cron" data-testid="auto-cron" className="input mono" value={scheduleCron} onChange={(e) => setScheduleCron(e.target.value)} placeholder="0 9 * * mon-fri" />
            <button type="button" data-testid="btn-preview-cron" className="btn" disabled={previewing || saving || !scheduleCron.trim()} onClick={() => void handlePreviewSchedule()}>
              {previewing ? t('Checking...') : t('Preview Next 3')}
            </button>
          </div>
          {previewError && <p className="field-note" style={{ color: 'var(--red)' }} data-testid="auto-preview-error">{previewError}</p>}
          {previewTimes.length > 0 && (
            <p className="field-note mono" data-testid="auto-preview-times">{t('Next 3 runs: {times}', { times: previewTimes.join(' | ') })}</p>
          )}
        </FormRow>
        <FormRow label={t('IANA Timezone')} htmlFor="auto-tz">
          <input id="auto-tz" data-testid="auto-tz" className="input mono" style={{ maxWidth: 320 }} value={scheduleTimezone} onChange={(e) => setScheduleTimezone(e.target.value)} />
        </FormRow>
        <FormRow label={t('Overlap')}>
          <Choice
            label={t('Overlap')}
            value={overlapPolicy}
            onChange={setOverlapPolicy}
            options={[
              { value: 'forbid', title: t('forbid'), note: t('Skip if the previous session is still running.'), testId: 'auto-overlap-forbid' },
              { value: 'allow', title: t('allow'), note: t('Concurrent sessions permitted.'), testId: 'auto-overlap-allow' },
            ]}
          />
        </FormRow>
      </FormCard>

      <FormCard n={3} title={t('Webhooks')}>
        <FormRow label={t('Webhook callback (optional)')} htmlFor="auto-wh">
          <select id="auto-wh" data-testid="auto-webhook" className="select" value={webhookEndpointId} onChange={(e) => setWebhookEndpointId(e.target.value)}>
            <option value="">{t('None')}</option>
            {webhookEndpointId && webhookEndpointId !== '__create__' && !webhooks.some((w) => w.id === webhookEndpointId) && (
              <option value={webhookEndpointId}>{t('{id} (archived / unlisted)', { id: webhookEndpointId })}</option>
            )}
            {webhooks.map((w) => (
              <option key={w.id} value={w.id}>{w.url} ({WEBHOOK_STATUS_LABEL[w.status] ?? w.status})</option>
            ))}
            <option value="__create__">{t('+ New Webhook Endpoint')}</option>
          </select>
        </FormRow>
        {webhookEndpointId === '__create__' && (
          <FormRow label={t('Callback URL')} htmlFor="auto-wh-new">
            <input id="auto-wh-new" data-testid="auto-webhook-url" className="input" type="url" value={newWebhookUrl} onChange={(e) => setNewWebhookUrl(e.target.value)} />
          </FormRow>
        )}
        {!editing ? (
          <FormRow label={t('Enable Inbound HMAC Webhook Trigger')} htmlFor="auto-trigger">
            <Switch id="auto-trigger" testId="auto-enable-trigger" checked={enableTrigger} onChange={setEnableTrigger} />
          </FormRow>
        ) : (
          <FormRow label={editing.trigger_enabled ? t('Rotate Inbound Trigger Secret') : t('Enable Inbound HMAC Webhook Trigger')} htmlFor="auto-trigger">
            <Switch id="auto-trigger" testId="auto-rotate-trigger" checked={rotateTrigger} onChange={setRotateTrigger} />
          </FormRow>
        )}
      </FormCard>
    </FormPage>
  );
};
