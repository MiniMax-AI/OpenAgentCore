import React, { useCallback, useEffect, useRef, useState } from 'react';
import { t, tn } from '../../core/i18n';
import { APIRequestError, type EdgeDispatcher } from '../../core/types';
import { useAuth } from '../auth/AuthContext';

const RESERVED_LABEL_KEYS = new Set(['__proto__', 'constructor', 'prototype']);

// Server values shown as labels; a value not listed here is shown as it is.
const STATUS_LABEL: Record<string, string> = { active: t('active##valid'), revoked: t('revoked') };

function parseLabelsText(text: string): { labels?: Record<string, string>; error?: string } {
  const lines = text
    .split('\n')
    .map((l) => l.trim())
    .filter(Boolean);
  if (lines.length === 0) {
    return {};
  }
  if (lines.length > 32) {
    return { error: t('At most 32 labels are allowed per edge dispatcher.') };
  }
  const out: Record<string, string> = Object.create(null) as Record<string, string>;
  const seen = new Set<string>();
  for (const line of lines) {
    const eq = line.indexOf('=');
    if (eq <= 0 || eq === line.length - 1) {
      return { error: t('Invalid label "{line}". Expected key=value format.', { line }) };
    }
    const k = line.slice(0, eq).trim();
    const v = line.slice(eq + 1).trim();
    if (!k || !v) {
      return { error: t('Invalid label "{line}". Both key and value must be non-empty.', { line }) };
    }
    if (RESERVED_LABEL_KEYS.has(k)) {
      return { error: t('Label key "{key}" is reserved.', { key: k }) };
    }
    if (seen.has(k)) {
      return { error: t('Duplicate label key "{key}".', { key: k }) };
    }
    seen.add(k);
    out[k] = v;
  }
  return { labels: out };
}

export const EdgeDispatchersPage: React.FC = () => {
  const { api, workspaceEpoch } = useAuth();
  const [items, setItems] = useState<EdgeDispatcher[]>([]);
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState('');

  const [modalOpen, setModalOpen] = useState(false);
  const [name, setName] = useState('');
  const [labelsText, setLabelsText] = useState('');
  const [saving, setSaving] = useState(false);
  const [formError, setFormError] = useState('');

  const [revealedToken, setRevealedToken] = useState<{ id: string; name: string; token: string } | null>(null);
  const [copied, setCopied] = useState(false);
  const [copyError, setCopyError] = useState('');
  const [confirmRevokeId, setConfirmRevokeId] = useState<string | null>(null);
  const [busyId, setBusyId] = useState('');

  const epochRef = useRef(workspaceEpoch);
  epochRef.current = workspaceEpoch;

  useEffect(() => {
    setItems([]);
    setError('');
    setModalOpen(false);
    setRevealedToken(null);
    setCopied(false);
    setCopyError('');
    setConfirmRevokeId(null);
    setSaving(false);
    setFormError('');
    setBusyId('');
  }, [workspaceEpoch]);

  const load = useCallback(async () => {
    const startEpoch = epochRef.current;
    setLoading(true);
    setError('');
    try {
      const res = await api.listEdgeDispatchers();
      if (epochRef.current !== startEpoch) return;
      setItems(res.data || []);
    } catch (err) {
      if (epochRef.current !== startEpoch) return;
      setError(err instanceof APIRequestError ? err.message : t('Failed to load edge dispatchers'));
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
    const trimmedName = name.trim();
    if (!trimmedName || trimmedName.length > 128) {
      setFormError(t('Dispatcher name is required and must be at most 128 characters.'));
      return;
    }
    const parsed = parseLabelsText(labelsText);
    if (parsed.error) {
      setFormError(parsed.error);
      return;
    }
    const startEpoch = epochRef.current;
    setSaving(true);
    setFormError('');
    try {
      const created = await api.createEdgeDispatcher({
        name: trimmedName,
        labels: parsed.labels,
      });
      if (epochRef.current !== startEpoch) return;
      setModalOpen(false);
      setName('');
      setLabelsText('');
      if (created.token) {
        setRevealedToken({ id: created.id, name: created.name, token: created.token });
        setCopied(false);
        setCopyError('');
      }
      await load();
    } catch (err) {
      if (epochRef.current !== startEpoch) return;
      setFormError(err instanceof APIRequestError ? err.message : t('Failed to register edge dispatcher'));
    } finally {
      if (epochRef.current === startEpoch) {
        setSaving(false);
      }
    }
  };

  const copyToken = async (tok: string) => {
    setCopyError('');
    if (navigator.clipboard && typeof navigator.clipboard.writeText === 'function') {
      try {
        await navigator.clipboard.writeText(tok);
        setCopied(true);
        return;
      } catch {
        // Fall through to legacy textarea selection copy for non-HTTPS origins.
      }
    }
    const ta = document.createElement('textarea');
    ta.value = tok;
    ta.setAttribute('readonly', '');
    ta.style.position = 'fixed';
    ta.style.opacity = '0';
    document.body.appendChild(ta);
    try {
      ta.focus();
      ta.select();
      const ok = document.execCommand('copy');
      if (!ok) {
        throw new Error('copy command rejected');
      }
      setCopied(true);
    } catch {
      setCopied(false);
      setCopyError(t('Clipboard unavailable — please select and copy the token manually.'));
    } finally {
      ta.remove();
    }
  };

  const revoke = async (id: string) => {
    const startEpoch = epochRef.current;
    setBusyId(id);
    setError('');
    try {
      await api.revokeEdgeDispatcher(id);
      if (epochRef.current !== startEpoch) return;
      setConfirmRevokeId(null);
      if (revealedToken?.id === id) {
        setRevealedToken(null);
      }
      await load();
    } catch (err) {
      if (epochRef.current !== startEpoch) return;
      setError(err instanceof APIRequestError ? err.message : t('Failed to revoke edge dispatcher'));
    } finally {
      if (epochRef.current === startEpoch) {
        setBusyId('');
      }
    }
  };

  return (
    <div>
      <div className="page-header">
        <h1 className="page-title">{t('Edge Dispatchers')}</h1>
        <div className="page-actions">
          <button type="button" className="btn" onClick={() => void load()}>{t('Refresh')}</button>
          <button
            type="button"
            data-testid="btn-new-edge-dispatcher"
            className="btn btn-primary"
            onClick={() => {
              setName('');
              setLabelsText('');
              setFormError('');
              setModalOpen(true);
            }}
          >
            {t('Register Edge Dispatcher')}
          </button>
        </div>
      </div>

      {error && <div className="alert alert-error">{error}</div>}

      {revealedToken && (
        <div
          className="alert alert-success"
          data-testid="edge-token-banner"
          style={{ flexDirection: 'column', alignItems: 'flex-start', gap: 8 }}
        >
          <div style={{ display: 'flex', justifyContent: 'space-between', width: '100%', alignItems: 'center' }}>
            <div>
              {tn('Edge token created for {name} ({id}). Save it now — it cannot be retrieved again:', { name: <strong>{revealedToken.name}</strong>, id: revealedToken.id })}
            </div>
            <div className="row-gap">
              <button
                type="button"
                data-testid="btn-copy-edge-token"
                className="btn btn-sm"
                onClick={() => void copyToken(revealedToken.token)}
              >
                {copied ? t('Copied') : t('Copy Token')}
              </button>
              <button
                type="button"
                data-testid="btn-dismiss-edge-token"
                className="btn btn-sm"
                onClick={() => {
                  setRevealedToken(null);
                  setCopyError('');
                }}
              >
                {t('Dismiss')}
              </button>
            </div>
          </div>
          <code className="mono" data-testid="edge-revealed-token" style={{ wordBreak: 'break-all', userSelect: 'all' }}>
            {revealedToken.token}
          </code>
          {copyError && <div style={{ fontSize: 12, color: 'var(--danger, #b91c1c)' }}>{copyError}</div>}
          <div style={{ fontSize: 12, color: 'var(--ink-muted)' }}>
            {tn('Example launch command (point {rpcUrl} at the Control Plane internal RPC endpoint on port 8081 and {workerUrl} at the Control Plane Worker RPC endpoint on port 8082 reachable from your sandboxes; bind Sessions to a {selfHosted} Environment):', {
              rpcUrl: <code className="mono">-rpc-url</code>,
              workerUrl: <code className="mono">-worker-public-url</code>,
              selfHosted: <code className="mono">self_hosted</code>,
            })}
          </div>
          <code className="mono" style={{ fontSize: 12, wordBreak: 'break-all' }}>
            {`OAC_EDGE_TOKEN="${revealedToken.token}" oac-dispatcher -rpc-url http://<CONTROL_PLANE_HOST>:8081 -worker-public-url http://<CONTROL_PLANE_HOST>:8082/rpc -poll-scope-env-type self_hosted -sandbox-provider microsandbox`}
          </code>
        </div>
      )}

      <div className="table-wrap">
        <table data-testid="edge-dispatchers-table">
          <thead>
            <tr>
              <th>{t('Name')}</th>
              <th>{t('ID')}</th>
              <th>{t('Status')}</th>
              <th>{t('Labels')}</th>
              <th>{t('Last Seen')}</th>
              <th>{t('Created')}</th>
              <th>{t('Actions')}</th>
            </tr>
          </thead>
          <tbody>
            {loading ? (
              <tr><td colSpan={7} className="empty-state">{t('Loading edge dispatchers...')}</td></tr>
            ) : items.length === 0 ? (
              <tr><td colSpan={7} className="empty-state">{t('No edge dispatchers yet. Register one to run sandboxes inside your own network.')}</td></tr>
            ) : (
              items.map((d) => {
                const labelEntries = Object.entries(d.labels || {});
                return (
                  <tr key={d.id} data-testid={`edge-row-${d.id}`}>
                    <td style={{ fontWeight: 600 }}>{d.name}</td>
                    <td className="mono">{d.id}</td>
                    <td>
                      <span className={`pill ${d.status === 'active' ? 'pill-success' : 'pill-warn'}`}>
                        {STATUS_LABEL[d.status] ?? d.status}
                      </span>
                    </td>
                    <td className="mono" style={{ fontSize: 12 }}>
                      {labelEntries.length === 0
                        ? '-'
                        : labelEntries.map(([k, v]) => `${k}=${v}`).join(', ')}
                    </td>
                    <td style={{ fontSize: 12, color: 'var(--ink-muted)' }}>
                      {d.last_seen_at || t('never')}
                    </td>
                    <td style={{ fontSize: 12, color: 'var(--ink-muted)' }}>
                      {d.created_at}
                    </td>
                    <td>
                      {d.status === 'active' ? (
                        confirmRevokeId === d.id ? (
                          <div className="row-gap">
                            <button
                              type="button"
                              data-testid={`btn-confirm-revoke-edge-${d.id}`}
                              className="btn btn-sm btn-danger"
                              disabled={busyId === d.id}
                              onClick={() => void revoke(d.id)}
                            >
                              {t('Confirm Revoke')}
                            </button>
                            <button
                              type="button"
                              className="btn btn-sm"
                              disabled={busyId === d.id}
                              onClick={() => setConfirmRevokeId(null)}
                            >
                              {t('Cancel')}
                            </button>
                          </div>
                        ) : (
                          <button
                            type="button"
                            data-testid={`btn-revoke-edge-${d.id}`}
                            className="btn btn-sm btn-danger"
                            onClick={() => setConfirmRevokeId(d.id)}
                          >
                            {t('Revoke')}
                          </button>
                        )
                      ) : (
                        <span style={{ fontSize: 12, color: 'var(--ink-muted)' }}>{t('Revoked')}</span>
                      )}
                    </td>
                  </tr>
                );
              })
            )}
          </tbody>
        </table>
      </div>

      {modalOpen && (
        <div className="modal-backdrop">
          <div className="modal" role="dialog" aria-modal="true" aria-label={t('Register Edge Dispatcher')}>
            <div className="modal-header">
              <h2 className="modal-title">{t('Register Edge Dispatcher')}</h2>
              <button type="button" className="btn btn-sm" disabled={saving} onClick={() => setModalOpen(false)}>{t('Close')}</button>
            </div>
            {formError && <div className="alert alert-error">{formError}</div>}
            <form onSubmit={submitCreate}>
              <div className="field">
                <label htmlFor="edge-name">{t('Name')}</label>
                <input
                  id="edge-name"
                  data-testid="edge-name"
                  className="input"
                  required
                  maxLength={128}
                  placeholder="vpc-prod-east-01"
                  value={name}
                  onChange={(e) => setName(e.target.value)}
                />
              </div>
              <div className="field">
                <label htmlFor="edge-labels">{t('Labels (optional, one key=value per line)')}</label>
                <textarea
                  id="edge-labels"
                  data-testid="edge-labels"
                  className="textarea mono"
                  rows={3}
                  placeholder={'region=us-east\nzone=a'}
                  value={labelsText}
                  onChange={(e) => setLabelsText(e.target.value)}
                />
              </div>
              <div className="modal-footer">
                <button type="button" className="btn" disabled={saving} onClick={() => setModalOpen(false)}>{t('Cancel')}</button>
                <button type="submit" data-testid="btn-submit-edge" className="btn btn-primary" disabled={saving}>
                  {saving ? t('Registering...') : t('Register')}
                </button>
              </div>
            </form>
          </div>
        </div>
      )}
    </div>
  );
};
