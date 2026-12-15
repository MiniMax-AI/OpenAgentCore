import React, { useCallback, useEffect, useRef, useState } from 'react';
import { t, tn } from '../../core/i18n';
import { APIRequestError, type WebhookDelivery, type WebhookEndpoint } from '../../core/types';
import { useAuth } from '../auth/AuthContext';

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
  const { api, workspaceEpoch } = useAuth();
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
      setError(err instanceof APIRequestError ? err.message : t('Failed to load webhooks'));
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

  return (
    <div>
      <div className="page-header">
        <h1 className="page-title">{t('Webhooks')}</h1>
        <div className="page-actions">
          <button type="button" className="btn" onClick={() => void load()}>{t('Refresh')}</button>
          <button
            type="button"
            data-testid="btn-new-webhook"
            className="btn btn-primary"
            onClick={() => {
              setUrl('');
              setDescription('');
              setEventTypesText('');
              setFormError('');
              setModalOpen(true);
            }}
          >
            {t('New Webhook Endpoint')}
          </button>
        </div>
      </div>

      {error && <div className="alert alert-error">{error}</div>}

      {revealedSecret && (
        <div className="card" data-testid="webhook-secret-reveal">
          <div style={{ fontWeight: 600, marginBottom: 6 }}>
            {tn('Signing Secret Created for {id} (shown once — save now)', { id: <span className="mono">{revealedSecret.id}</span> })}
          </div>
          <div className="row-gap">
            <code data-testid="webhook-secret-value" className="mono" style={{ padding: '4px 8px', background: 'var(--inset)', borderRadius: 4, wordBreak: 'break-all' }}>
              {revealedSecret.secret}
            </code>
            <button
              type="button"
              className="btn btn-sm"
              onClick={() => void navigator.clipboard?.writeText(revealedSecret.secret)}
            >
              {t('Copy')}
            </button>
            <button type="button" className="btn btn-sm" onClick={() => setRevealedSecret(null)}>
              {t('Dismiss')}
            </button>
          </div>
        </div>
      )}

      <div className="table-wrap" style={{ marginBottom: 20 }}>
        <table data-testid="webhooks-table">
          <thead>
            <tr>
              <th>{t('Endpoint')}</th>
              <th>{t('Event Types')}</th>
              <th>{t('Status')}</th>
              <th>{t('Actions')}</th>
            </tr>
          </thead>
          <tbody>
            {loading ? (
              <tr><td colSpan={4} className="empty-state">{t('Loading webhook endpoints...')}</td></tr>
            ) : endpoints.length === 0 ? (
              <tr><td colSpan={4} className="empty-state">{t('No webhook endpoints yet. Add one with New Webhook Endpoint to receive events at your URL.')}</td></tr>
            ) : (
              endpoints.map((ep) => (
                <tr key={ep.id} data-testid={`webhook-row-${ep.id}`}>
                  <td>
                    <div className="mono" style={{ fontWeight: 600 }}>{ep.url}</div>
                    <div className="mono" style={{ fontSize: 12, color: 'var(--ink-muted)' }}>
                      {ep.id}{ep.description ? ` — ${ep.description}` : ''}
                    </div>
                  </td>
                  <td className="mono" style={{ fontSize: 12 }}>
                    {ep.event_types && ep.event_types.length > 0 ? ep.event_types.join(', ') : t('all supported events')}
                  </td>
                  <td>
                    <span className={`pill ${ep.status === 'enabled' ? 'pill-success' : 'pill-warn'}`}>
                      {ENDPOINT_STATUS_LABEL[ep.status] ?? ep.status}
                    </span>
                    {ep.disabled_reason && (
                      <div className="mono" style={{ fontSize: 11, color: 'var(--danger, #b91c1c)', marginTop: 4 }}>
                        {t('reason: {reason}', { reason: ep.disabled_reason })}
                      </div>
                    )}
                  </td>
                  <td>
                    <div className="row-gap">
                      <button
                        type="button"
                        data-testid={`btn-toggle-webhook-${ep.id}`}
                        className="btn btn-sm"
                        disabled={busyId === ep.id}
                        onClick={() => void toggleStatus(ep)}
                      >
                        {ep.status === 'enabled' ? t('Disable') : t('Re-enable')}
                      </button>
                      <button
                        type="button"
                        data-testid={`btn-delete-webhook-${ep.id}`}
                        className="btn btn-sm btn-danger"
                        disabled={busyId === ep.id}
                        onClick={() => void remove(ep.id)}
                      >
                        {t('Delete')}
                      </button>
                    </div>
                  </td>
                </tr>
              ))
            )}
          </tbody>
        </table>
      </div>

      {deliveries.length > 0 && (
        <div className="card">
          <h2 style={{ fontSize: 15, marginTop: 0 }}>{t('Pending Deliveries')}</h2>
          <div style={{ overflowX: 'auto' }}>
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
                    <td className="mono">{d.id}</td>
                    <td className="mono">{d.event_type}</td>
                    <td className="mono">{d.endpoint_id}</td>
                    <td>{DELIVERY_STATUS_LABEL[d.status] ?? d.status}</td>
                    <td>{d.attempts}</td>
                  </tr>
                ))}
              </tbody>
            </table>
          </div>
        </div>
      )}

      {modalOpen && (
        <div className="modal-backdrop">
          <div className="modal" role="dialog" aria-modal="true" aria-label={t('New Webhook Endpoint')}>
            <div className="modal-header">
              <h2 className="modal-title">{t('New Webhook Endpoint')}</h2>
              <button type="button" className="btn btn-sm" onClick={() => setModalOpen(false)}>{t('Close')}</button>
            </div>
            {formError && <div className="alert alert-error">{formError}</div>}
            <form onSubmit={submitCreate}>
              <div className="field">
                <label htmlFor="wh-url">{t('Target URL')}</label>
                <input
                  id="wh-url"
                  data-testid="webhook-url-input"
                  className="input mono"
                  required
                  placeholder="https://example.com/webhooks/oac"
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
                  placeholder={t('Production event consumer')}
                  value={description}
                  onChange={(e) => setDescription(e.target.value)}
                />
              </div>
              <div className="field">
                <label htmlFor="wh-events">{t('Subscribed Event Types (comma/newline separated, empty = all)')}</label>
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
                  {saving ? t('Creating...') : t('Create Endpoint')}
                </button>
              </div>
            </form>
          </div>
        </div>
      )}
    </div>
  );
};
