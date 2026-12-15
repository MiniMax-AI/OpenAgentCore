import React, { useCallback, useEffect, useRef, useState } from 'react';
import { t, tn } from '../../core/i18n';
import { APIRequestError, type WebhookDelivery, type WebhookEndpoint } from '../../core/types';
import { useAuth } from '../auth/AuthContext';
import { copyText, CreateButton, IdChip, ListBody, PageHead, RefreshButton, RowActions, Toolbar } from '../ui/controls';

const COMMON_EVENT_TYPES = [
  'session.status_run_started',
  'session.status_idled',
  'session.budget_reached',
  'agent.created',
  'agent.updated',
  'environment.created',
  'environment.updated',
  'environment_build.ready',
  'environment_build.error',
  'file.created',
  'vault.created',
  'memory_store.created',
];

// Server values shown as labels; a value not listed here is shown as it is.
const ENDPOINT_STATUS_LABEL: Record<string, string> = { enabled: t('enabled'), disabled: t('disabled') };
const DELIVERY_STATUS_LABEL: Record<string, string> = { pending: t('pending'), dlq: t('dlq') };

export const WebhooksPage: React.FC = () => {
  const { api, canEdit, workspaceEpoch } = useAuth();
  const [endpoints, setEndpoints] = useState<WebhookEndpoint[]>([]);
  const [deliveries, setDeliveries] = useState<WebhookDelivery[]>([]);
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState('');

  const [modalOpen, setModalOpen] = useState(false);
  const [url, setUrl] = useState('');
  const [description, setDescription] = useState('');
  const [eventTypesText, setEventTypesText] = useState('');
  const [saving, setSaving] = useState(false);
  const [formError, setFormError] = useState('');
  const [revealedSecret, setRevealedSecret] = useState<{ id: string; secret: string } | null>(null);
  const [busyId, setBusyId] = useState('');

  const epochRef = useRef(workspaceEpoch);
  epochRef.current = workspaceEpoch;

  useEffect(() => {
    setModalOpen(false);
    setRevealedSecret(null);
    setSaving(false);
    setFormError('');
    setBusyId('');
  }, [workspaceEpoch]);

  const load = useCallback(async () => {
    const startEpoch = epochRef.current;
    setLoading(true);
    setError('');
    try {
      const [epRes, delRes] = await Promise.all([
        api.listWebhookEndpoints(),
        api.listWebhookDeliveries(),
      ]);
      if (epochRef.current !== startEpoch) return;
      setEndpoints(epRes.data || []);
      setDeliveries(delRes.data || []);
    } catch (err) {
      if (epochRef.current !== startEpoch) return;
      setError(err instanceof APIRequestError ? err.message : t('Failed to load webhook endpoints'));
    } finally {
      if (epochRef.current === startEpoch) {
        setLoading(false);
      }
    }
  }, [api, workspaceEpoch]);

  useEffect(() => {
    void load();
  }, [load]);

  const submitCreate = async (e: React.FormEvent) => {
    e.preventDefault();
    const startEpoch = epochRef.current;
    setSaving(true);
    setFormError('');
    try {
      const eventTypes = eventTypesText
        .split(/[\n,]/)
        .map((s) => s.trim())
        .filter(Boolean);
      const created = await api.createWebhookEndpoint({
        url: url.trim(),
        description: description.trim(),
        event_types: eventTypes.length > 0 ? eventTypes : undefined,
      });
      if (epochRef.current !== startEpoch) return;
      setModalOpen(false);
      setUrl('');
      setDescription('');
      setEventTypesText('');
      if (created.secret) {
        setRevealedSecret({ id: created.id, secret: created.secret });
      }
      await load();
    } catch (err) {
      if (epochRef.current !== startEpoch) return;
      setFormError(err instanceof APIRequestError ? err.message : t('Failed to create webhook endpoint'));
    } finally {
      if (epochRef.current === startEpoch) {
        setSaving(false);
      }
    }
  };

  const toggleStatus = async (ep: WebhookEndpoint) => {
    const startEpoch = epochRef.current;
    const nextStatus = ep.status === 'enabled' ? 'disabled' : 'enabled';
    setBusyId(ep.id);
    setError('');
    try {
      await api.updateWebhookEndpoint(ep.id, { status: nextStatus });
      if (epochRef.current !== startEpoch) return;
      await load();
    } catch (err) {
      if (epochRef.current !== startEpoch) return;
      setError(err instanceof APIRequestError ? err.message : t('Failed to update endpoint status'));
    } finally {
      if (epochRef.current === startEpoch) {
        setBusyId('');
      }
    }
  };

  const remove = async (id: string) => {
    const startEpoch = epochRef.current;
    setBusyId(id);
    setError('');
    try {
      await api.deleteWebhookEndpoint(id);
      if (epochRef.current !== startEpoch) return;
      setRevealedSecret((cur) => (cur && cur.id === id ? null : cur));
      await load();
    } catch (err) {
      if (epochRef.current !== startEpoch) return;
      setError(err instanceof APIRequestError ? err.message : t('Failed to delete endpoint'));
    } finally {
      if (epochRef.current === startEpoch) {
        setBusyId('');
      }
    }
  };

  const newButton = (testId: string) => (
    <CreateButton
      testId={testId}
      label={t('New Webhook Endpoint')}
      onClick={() => {
        setUrl('');
        setDescription('');
        setEventTypesText('');
        setFormError('');
        setModalOpen(true);
      }}
    />
  );

  return (
    <div>
      <PageHead title={t('Webhook Endpoints')} />
      <Toolbar>
        <RefreshButton onClick={() => void load()} />
        {canEdit && newButton('btn-new-webhook')}
      </Toolbar>

      {error && <div className="alert alert-error">{error}</div>}

      {revealedSecret && (
        <div className="alert alert-success reveal" data-testid="webhook-secret-reveal">
          <div className="reveal-head">
            <strong>{tn('Signing secret for {id}, shown once:', { id: <span className="mono">{revealedSecret.id}</span> })}</strong>
            <div className="row-gap">
              <button type="button" className="btn btn-sm" onClick={() => void copyText(revealedSecret.secret)}>
                {t('Copy')}
              </button>
              <button type="button" className="btn btn-sm" onClick={() => setRevealedSecret(null)}>
                {t('Dismiss')}
              </button>
            </div>
          </div>
          <code data-testid="webhook-secret-value" className="mono reveal-value">{revealedSecret.secret}</code>
        </div>
      )}

      <ListBody loading={loading} count={endpoints.length} empty={t('No webhook endpoints yet.')} action={canEdit && newButton('btn-new-webhook-empty')}>
        <table data-testid="webhooks-table">
          <thead>
            <tr>
              <th>{t('Endpoint')}</th>
              <th>{t('Event Types')}</th>
              <th>{t('Status')}</th>
              <th className="cell-actions" />
            </tr>
          </thead>
          <tbody>
            {endpoints.map((ep) => (
              <tr key={ep.id} data-testid={`webhook-row-${ep.id}`}>
                <td>
                  <div className="cell-main">
                    <span className="cell-title mono">{ep.url}</span>
                    <IdChip id={ep.id} />
                    {ep.description && <span className="cell-sub">{ep.description}</span>}
                  </div>
                </td>
                <td className="mono">
                  {ep.event_types && ep.event_types.length > 0 ? ep.event_types.join(', ') : t('all supported events')}
                </td>
                <td>
                  <span className={`pill ${ep.status === 'enabled' ? 'pill-success' : 'pill-warn'}`}>
                    {ENDPOINT_STATUS_LABEL[ep.status] ?? ep.status}
                  </span>
                  {ep.disabled_reason && (
                    <div className="cell-sub mono" style={{ color: 'var(--danger)' }}>
                      {t('reason: {reason}', { reason: ep.disabled_reason })}
                    </div>
                  )}
                </td>
                <td className="cell-actions">
                  <RowActions
                    testId={`webhook-actions-${ep.id}`}
                    actions={[
                      { label: ep.status === 'enabled' ? t('Disable') : t('Re-enable'), icon: 'power', testId: `btn-toggle-webhook-${ep.id}`, disabled: busyId === ep.id, onClick: () => void toggleStatus(ep) },
                      { label: t('Delete'), icon: 'trash', danger: true, testId: `btn-delete-webhook-${ep.id}`, disabled: busyId === ep.id, onClick: () => void remove(ep.id) },
                    ]}
                  />
                </td>
              </tr>
            ))}
          </tbody>
        </table>
      </ListBody>

      {deliveries.length > 0 && (
        <>
          <div className="section-head">
            <h2 className="section-title">{t('Pending Deliveries')}</h2>
          </div>
          <div className="table-wrap">
            <table data-testid="webhook-deliveries-table">
              <thead>
                <tr>
                  <th>{t('Event ID')}</th>
                  <th>{t('Type')}</th>
                  <th>{t('Endpoint')}</th>
                  <th>{t('Status')}</th>
                  <th>{t('Attempts')}</th>
                </tr>
              </thead>
              <tbody>
                {deliveries.map((d) => (
                  <tr key={`${d.id}-${d.endpoint_id}`}>
                    <td><IdChip id={d.id} /></td>
                    <td className="mono">{d.event_type}</td>
                    <td><IdChip id={d.endpoint_id} /></td>
                    <td>{DELIVERY_STATUS_LABEL[d.status] ?? d.status}</td>
                    <td>{d.attempts}</td>
                  </tr>
                ))}
              </tbody>
            </table>
          </div>
        </>
      )}

      {canEdit && modalOpen && (
        <div className="modal-backdrop">
          <div className="modal" role="dialog" aria-modal="true" aria-label={t('New Webhook Endpoint')}>
            <div className="modal-header">
              <h2 className="modal-title">{t('New Webhook Endpoint')}</h2>
              <button type="button" className="btn btn-sm" onClick={() => setModalOpen(false)}>{t('Close')}</button>
            </div>
            {formError && <div className="alert alert-error">{formError}</div>}
            <form onSubmit={submitCreate}>
              <div className="field">
                <label htmlFor="wh-url">URL</label>
                <input
                  id="wh-url"
                  data-testid="webhook-url-input"
                  className="input mono"
                  required
                  value={url}
                  onChange={(e) => setUrl(e.target.value)}
                />
              </div>
              <div className="field">
                <label htmlFor="wh-desc">{t('Description')}</label>
                <input
                  id="wh-desc"
                  data-testid="webhook-desc-input"
                  className="input"
                  value={description}
                  onChange={(e) => setDescription(e.target.value)}
                />
              </div>
              <div className="field">
                <label htmlFor="wh-events">{t('Event types (comma or newline separated; empty = all)')}</label>
                <textarea
                  id="wh-events"
                  data-testid="webhook-events-input"
                  className="textarea mono"
                  placeholder={COMMON_EVENT_TYPES.slice(0, 4).join('\n')}
                  value={eventTypesText}
                  onChange={(e) => setEventTypesText(e.target.value)}
                />
              </div>
              <div className="modal-footer">
                <button type="button" className="btn" onClick={() => setModalOpen(false)}>{t('Cancel')}</button>
                <button type="submit" data-testid="webhook-submit" className="btn btn-primary" disabled={saving}>
                  {saving ? t('Creating...') : t('Create')}
                </button>
              </div>
            </form>
          </div>
        </div>
      )}
    </div>
  );
};
