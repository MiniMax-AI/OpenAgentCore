import React, { useCallback, useEffect, useRef, useState } from 'react';
import { APIRequestError, type Vault, type VaultCredential, VaultOAuthConnectResult } from '../../core/types';
import { useAuth } from '../auth/AuthContext';
import { useSandbox } from '../../core/sandbox';
import { t, tn } from '../../core/i18n';

const CRED_TYPE_LABEL: Record<string, string> = {
  environment_variable: t('environment_variable'),
  static_bearer: t('static_bearer'),
  mcp_oauth: t('mcp_oauth'),
};
const NET_LABEL: Record<string, string> = { limited: t('limited'), unrestricted: t('unrestricted') };

export const VaultsPage: React.FC = () => {
  const { api, canEdit, workspaceEpoch } = useAuth();
  const sandbox = useSandbox();
  const [vaults, setVaults] = useState<Vault[]>([]);
  const [includeArchived, setIncludeArchived] = useState(false);
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState('');

  const [vaultModalOpen, setVaultModalOpen] = useState(false);
  const [vaultName, setVaultName] = useState('');
  const [vaultMeta, setVaultMeta] = useState('{}');
  const [savingVault, setSavingVault] = useState(false);
  const [vaultFormErr, setVaultFormErr] = useState('');

  const [selectedVault, setSelectedVault] = useState<Vault | null>(null);
  const [creds, setCreds] = useState<VaultCredential[]>([]);
  const [credsLoading, setCredsLoading] = useState(false);

  const [credModalOpen, setCredModalOpen] = useState(false);
  const [credType, setCredType] = useState<'environment_variable' | 'static_bearer' | 'mcp_oauth'>('environment_variable');
  const [credDisplayName, setCredDisplayName] = useState('');
  const [secretName, setSecretName] = useState('MY_SECRET');
  const [secretValue, setSecretValue] = useState('');
  const [netType, setNetType] = useState<'unrestricted' | 'limited'>('limited');
  const [allowedHosts, setAllowedHosts] = useState('api.example.com');
  const [injHeader, setInjHeader] = useState(true);
  const [injBody, setInjBody] = useState(false);
  const [mcpUrl, setMcpUrl] = useState('https://mcp.example.com/sse');
  const [bearerToken, setBearerToken] = useState('');
  const [savingCred, setSavingCred] = useState(false);
  const [credFormErr, setCredFormErr] = useState('');

  // OAuth Connect modal state
  const [oauthOpen, setOauthOpen] = useState(false);
  const [oauthUrl, setOauthUrl] = useState('https://mcp.example.com/sse');
  const [oauthDisplayName, setOauthDisplayName] = useState('');
  const [oauthClientId, setOauthClientId] = useState('');
  const [oauthRedirectUri, setOauthRedirectUri] = useState('');
  const [oauthScopes, setOauthScopes] = useState('');
  const [oauthConnecting, setOauthConnecting] = useState(false);
  const [oauthErr, setOauthErr] = useState('');
  const [oauthResult, setOauthResult] = useState<VaultOAuthConnectResult | null>(null);
  const [refreshingCredId, setRefreshingCredId] = useState('');

  // A user opens these forms to read a vault or a credential: every field disabled,
  // nothing to save. Secret fields stay empty, as they are write-only.
  const [viewingVault, setViewingVault] = useState<Vault | null>(null);
  const [viewingCred, setViewingCred] = useState<VaultCredential | null>(null);

  const listReqRef = useRef(0);
  const credsReqRef = useRef(0);
  const epochRef = useRef(workspaceEpoch);
  epochRef.current = workspaceEpoch;
  const selectedVaultRef = useRef<Vault | null>(null);
  selectedVaultRef.current = selectedVault;

  const closeVaultModal = () => {
    setVaultModalOpen(false);
    setViewingVault(null);
    setVaultName('');
    setVaultMeta('{}');
    setVaultFormErr('');
  };

  const closeCredModal = () => {
    setCredModalOpen(false);
    setViewingCred(null);
    setSecretValue('');
    setBearerToken('');
    setCredDisplayName('');
    setCredFormErr('');
  };

  const isSafeHttpUrl = (raw: string): boolean => {
    try {
      const u = new URL(raw);
      return u.protocol === 'https:' || u.protocol === 'http:';
    } catch {
      return false;
    }
  };

  const closeOAuthModal = () => {
    setOauthOpen(false);
    setViewingCred(null);
    setOauthConnecting(false);
    setOauthDisplayName('');
    setOauthClientId('');
    setOauthRedirectUri('');
    setOauthScopes('');
    setOauthErr('');
    setOauthResult(null);
  };

  const openReconnectOAuthModal = (cred: VaultCredential) => {
    setOauthUrl(cred.auth.mcp_server_url || 'https://mcp.example.com/sse');
    setOauthDisplayName(cred.display_name || '');
    setOauthClientId(cred.auth.refresh?.client_id || '');
    setOauthRedirectUri('');
    setOauthScopes(cred.auth.scopes || '');
    setOauthErr('');
    setOauthResult(null);
    setOauthConnecting(false);
    setOauthOpen(true);
  };

  const viewingCredName = viewingCred ? viewingCred.display_name || viewingCred.auth.secret_name || viewingCred.id : '';

  const openViewVault = (v: Vault) => {
    setViewingVault(v);
    setVaultName(v.display_name);
    setVaultMeta(JSON.stringify(v.metadata || {}));
    setVaultFormErr('');
    setVaultModalOpen(true);
  };

  const openViewCred = (c: VaultCredential) => {
    setViewingCred(c);
    if (c.auth.type === 'mcp_oauth') {
      openReconnectOAuthModal(c);
      return;
    }
    setCredType(c.auth.type);
    setCredDisplayName(c.display_name || '');
    setSecretName(c.auth.secret_name || '');
    setSecretValue('');
    setNetType(c.auth.networking?.type || 'limited');
    setAllowedHosts((c.auth.networking?.allowed_hosts || []).join(', '));
    setInjHeader(c.auth.injection_location?.header ?? false);
    setInjBody(c.auth.injection_location?.body ?? false);
    setMcpUrl(c.auth.mcp_server_url || '');
    setBearerToken('');
    setCredFormErr('');
    setCredModalOpen(true);
  };

  useEffect(() => {
    setSelectedVault(null);
    setCreds([]);
    setCredsLoading(false);
    setRefreshingCredId('');
    closeVaultModal();
    closeCredModal();
    closeOAuthModal();
    credsReqRef.current += 1;
  }, [workspaceEpoch]);

  const load = useCallback(async () => {
    const reqId = ++listReqRef.current;
    setLoading(true);
    setError('');
    try {
      const res = await api.listVaults(includeArchived);
      if (reqId !== listReqRef.current) return;
      setVaults(res.data || []);
    } catch (err) {
      if (reqId !== listReqRef.current) return;
      setError(err instanceof APIRequestError ? err.message : t('Failed to load vaults'));
    } finally {
      if (reqId === listReqRef.current) setLoading(false);
    }
  }, [api, includeArchived, workspaceEpoch]);

  useEffect(() => {
    void load();
  }, [load]);

  useEffect(() => {
    if (selectedVault) {
      void loadCreds(selectedVault);
    }
  }, [includeArchived]);

  const loadCreds = useCallback(async (v: Vault) => {
    const reqId = ++credsReqRef.current;
    if (selectedVaultRef.current?.id !== v.id) {
      closeOAuthModal();
    }
    setSelectedVault(v);
    setCredsLoading(true);
    try {
      const res = await api.listVaultCredentials(v.id, includeArchived);
      if (reqId !== credsReqRef.current) return;
      setCreds(res.data || []);
    } catch (err) {
      if (reqId !== credsReqRef.current) return;
      setError(err instanceof APIRequestError ? err.message : t('Failed to load credentials'));
    } finally {
      if (reqId === credsReqRef.current) setCredsLoading(false);
    }
  }, [api, includeArchived]);

  const submitVault = async (e: React.FormEvent) => {
    e.preventDefault();
    setSavingVault(true);
    setVaultFormErr('');
    try {
      let metadata: Record<string, string> = {};
      if (vaultMeta.trim()) {
        const parsed = JSON.parse(vaultMeta) as unknown;
        if (!parsed || typeof parsed !== 'object' || Array.isArray(parsed)) {
          throw new Error(t('Metadata must be a JSON object of string values.'));
        }
        for (const [k, v] of Object.entries(parsed as Record<string, unknown>)) {
          if (typeof v !== 'string') {
            throw new Error(t('Metadata key "{k}" must have a string value.', { k }));
          }
          metadata[k] = v;
        }
      }
      const created = await api.createVault({ display_name: vaultName.trim(), metadata });
      closeVaultModal();
      await load();
      await loadCreds(created);
    } catch (err) {
      setVaultFormErr(err instanceof Error ? err.message : t('Failed to create vault'));
    } finally {
      setSavingVault(false);
    }
  };

  const archiveVault = async (id: string) => {
    try {
      const updated = await api.archiveVault(id);
      if (selectedVault?.id === id) {
        setSelectedVault(updated);
      }
      await load();
    } catch (err) {
      setError(err instanceof APIRequestError ? err.message : t('Failed to archive vault'));
    }
  };

  const deleteVault = async (id: string) => {
    try {
      await api.deleteVault(id);
      if (selectedVault?.id === id) {
        setSelectedVault(null);
        setCreds([]);
      }
      await load();
    } catch (err) {
      setError(err instanceof APIRequestError ? err.message : t('Failed to delete vault'));
    }
  };

  const submitCred = async (e: React.FormEvent) => {
    e.preventDefault();
    if (!selectedVault) return;
    setSavingCred(true);
    setCredFormErr('');
    try {
      let auth: Record<string, unknown>;
      if (credType === 'environment_variable') {
        const networking =
          netType === 'unrestricted'
            ? { type: 'unrestricted' }
            : {
                type: 'limited',
                allowed_hosts: allowedHosts.split(',').map((s) => s.trim()).filter(Boolean),
              };
        auth = {
          type: 'environment_variable',
          secret_name: secretName.trim(),
          secret_value: secretValue,
          networking,
          injection_location: { header: injHeader, body: injBody },
        };
      } else if (credType === 'static_bearer') {
        auth = {
          type: 'static_bearer',
          mcp_server_url: mcpUrl.trim(),
          token: bearerToken,
        };
      } else {
        auth = {
          type: 'mcp_oauth',
          mcp_server_url: mcpUrl.trim(),
          access_token: bearerToken,
        };
      }
      await api.createVaultCredential(selectedVault.id, {
        display_name: credDisplayName.trim() || undefined,
        auth,
      });
      closeCredModal();
      await loadCreds(selectedVault);
    } catch (err) {
      setCredFormErr(err instanceof Error ? err.message : t('Failed to add credential'));
    } finally {
      setSavingCred(false);
    }
  };

  const archiveCred = async (credId: string) => {
    if (!selectedVault) return;
    try {
      await api.archiveVaultCredential(selectedVault.id, credId);
      await loadCreds(selectedVault);
    } catch (err) {
      setError(err instanceof APIRequestError ? err.message : t('Failed to archive credential'));
    }
  };

  const deleteCred = async (credId: string) => {
    if (!selectedVault) return;
    try {
      await api.deleteVaultCredential(selectedVault.id, credId);
      await loadCreds(selectedVault);
    } catch (err) {
      setError(err instanceof APIRequestError ? err.message : t('Failed to delete credential'));
    }
  };

  const refreshCred = async (credId: string) => {
    const targetVault = selectedVault;
    if (!targetVault) return;
    const startEpoch = epochRef.current;
    setRefreshingCredId(credId);
    setError('');
    try {
      await api.refreshVaultCredential(targetVault.id, credId);
      if (epochRef.current !== startEpoch || selectedVaultRef.current?.id !== targetVault.id) return;
      await loadCreds(targetVault);
    } catch (err) {
      if (epochRef.current !== startEpoch || selectedVaultRef.current?.id !== targetVault.id) return;
      setError(err instanceof APIRequestError ? err.message : t('Failed to refresh OAuth token'));
      await loadCreds(targetVault);
    } finally {
      if (epochRef.current === startEpoch) setRefreshingCredId('');
    }
  };

  const submitOAuthConnect = async (e: React.FormEvent) => {
    e.preventDefault();
    const targetVault = selectedVault;
    if (!targetVault) return;
    const startEpoch = epochRef.current;
    setOauthConnecting(true);
    setOauthErr('');
    setOauthResult(null);
    try {
      const defaultCb = `${window.location.origin}/v1/oauth/callback`;
      const res = await api.connectVaultOAuth(targetVault.id, {
        mcp_server_url: oauthUrl.trim(),
        redirect_uri: oauthRedirectUri.trim() || defaultCb,
        client_id: oauthClientId.trim() || undefined,
        scopes: oauthScopes.trim() || undefined,
        display_name: oauthDisplayName.trim() || undefined,
      });
      if (epochRef.current !== startEpoch || selectedVaultRef.current?.id !== targetVault.id) return;
      setOauthResult(res);
    } catch (err) {
      if (epochRef.current !== startEpoch || selectedVaultRef.current?.id !== targetVault.id) return;
      setOauthErr(err instanceof APIRequestError ? err.message : t('Failed to start OAuth flow'));
    } finally {
      if (epochRef.current === startEpoch && selectedVaultRef.current?.id === targetVault.id) {
        setOauthConnecting(false);
      }
    }
  };

  return (
    <div>
      <div className="page-header">
        <h1 className="page-title">{t('Vaults')}</h1>
        <div className="page-actions">
          <label className="check-row">
            <input
              type="checkbox"
              checked={includeArchived}
              onChange={(e) => setIncludeArchived(e.target.checked)}
            />
            {t('Include archived')}
          </label>
          <button type="button" className="btn" onClick={() => void load()}>{t('Refresh')}</button>
          {canEdit && (
            <button
              type="button"
              data-testid="btn-new-vault"
              className="btn btn-primary"
              onClick={() => { setVaultFormErr(''); setVaultModalOpen(true); }}
            >
              {t('New Vault')}
            </button>
          )}
        </div>
      </div>

      {error && <div className="alert alert-error">{error}</div>}

      <div className="table-wrap" style={{ marginBottom: 20 }}>
        <table data-testid="vaults-table">
          <thead>
            <tr>
              <th>{t('Name')}</th>
              <th>{t('ID')}</th>
              <th>{t('Status')}</th>
              <th>{t('Updated')}</th>
              <th />
            </tr>
          </thead>
          <tbody>
            {loading ? (
              <tr><td colSpan={5} className="empty-state">{t('Loading...')}</td></tr>
            ) : vaults.length === 0 ? (
              <tr><td colSpan={5} className="empty-state">{t('No vaults yet.')}</td></tr>
            ) : (
              vaults.map((v) => (
                <tr key={v.id} data-testid={`vault-row-${v.id}`}>
                  <td>
                    {canEdit ? v.display_name : (
                      <button type="button" className="text-link" data-testid={`vault-open-${v.id}`} onClick={() => openViewVault(v)}>{v.display_name}</button>
                    )}
                  </td>
                  <td className="mono">{v.id}</td>
                  <td>
                    <span className={`pill ${v.archived_at ? 'pill-warn' : 'pill-success'}`}>
                      {v.archived_at ? t('archived') : t('active##in-use')}
                    </span>
                  </td>
                  <td>{new Date(v.updated_at).toLocaleString()}</td>
                  <td>
                    <div className="row-gap">
                      <button
                        type="button"
                        data-testid={`btn-select-vault-${v.id}`}
                        className="btn btn-sm"
                        onClick={() => void loadCreds(v)}
                      >
                        {t('Credentials')}
                      </button>
                      {!v.archived_at && (
                        <button
                          type="button"
                          data-testid={`btn-archive-vault-${v.id}`}
                          className="btn btn-sm"
                          onClick={() => void archiveVault(v.id)}
                        >
                          {t('Archive')}
                        </button>
                      )}
                      <button
                        type="button"
                        data-testid={`btn-delete-vault-${v.id}`}
                        className="btn btn-sm btn-danger"
                        onClick={() => void deleteVault(v.id)}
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

      {selectedVault && (
        <div className="card">
          <div className="page-header" style={{ marginBottom: 12 }}>
            <h2 style={{ margin: 0, fontSize: 16 }}>
              {tn('Credentials in {name} ({id})', { name: selectedVault.display_name, id: <span className="mono">{selectedVault.id}</span> })}
            </h2>
            {canEdit && !selectedVault.archived_at && (
              <div className="row-gap">
                <button
                  type="button"
                  data-testid="btn-connect-oauth"
                  className="btn btn-sm"
                  onClick={() => {
                    setOauthErr('');
                    setOauthResult(null);
                    setOauthOpen(true);
                  }}
                >
                  {t('Connect OAuth')}
                </button>
                <button
                  type="button"
                  data-testid="btn-new-cred"
                  className="btn btn-primary btn-sm"
                  onClick={() => { setCredFormErr(''); setCredModalOpen(true); }}
                >
                  {t('Add Credential')}
                </button>
              </div>
            )}
          </div>
          <div className="table-wrap">
            <table data-testid="creds-table">
              <thead>
                <tr>
                  <th>{t('Name')}</th>
                  <th>{t('ID')}</th>
                  <th>{t('Type')}</th>
                  <th>{t('Scope')}</th>
                  <th>{t('Status')}</th>
                  <th />
                </tr>
              </thead>
              <tbody>
                {credsLoading ? (
                  <tr><td colSpan={6} className="empty-state">{t('Loading...')}</td></tr>
                ) : creds.length === 0 ? (
                  <tr><td colSpan={6} className="empty-state">{t('No credentials yet.')}</td></tr>
                ) : (
                  creds.map((c) => (
                    <tr key={c.id} data-testid={`cred-row-${c.id}`}>
                      <td>
                        {canEdit ? (c.display_name || c.auth.secret_name || '—') : (
                          <button type="button" className="text-link" data-testid={`cred-open-${c.id}`} onClick={() => openViewCred(c)}>{c.display_name || c.auth.secret_name || c.id}</button>
                        )}
                      </td>
                      <td className="mono">{c.id}</td>
                      <td><span className="pill">{CRED_TYPE_LABEL[c.auth.type] ?? c.auth.type}</span></td>
                      <td className="mono">
                        {c.auth.type === 'environment_variable'
                          ? `${c.auth.secret_name} (${NET_LABEL[c.auth.networking?.type || 'limited'] ?? c.auth.networking?.type})`
                          : c.auth.mcp_server_url || '—'}
                      </td>
                      <td>
                        {c.archived_at ? (
                          <span className="pill pill-warn">{t('archived')}</span>
                        ) : c.auth.needs_reauth ? (
                          <span className="pill pill-terminated" data-testid={`cred-needs-reauth-${c.id}`}>{t('needs reauth')}</span>
                        ) : (
                          <span className="pill pill-success">{t('active##valid')}</span>
                        )}
                      </td>
                      <td>
                        <div className="row-gap">
                          {canEdit && !c.archived_at && c.auth.type === 'mcp_oauth' && (
                            <button
                              type="button"
                              data-testid={`btn-refresh-cred-${c.id}`}
                              className="btn btn-sm"
                              disabled={refreshingCredId === c.id}
                              onClick={() => {
                                if (c.auth.needs_reauth) {
                                  openReconnectOAuthModal(c);
                                } else {
                                  void refreshCred(c.id);
                                }
                              }}
                            >
                              {refreshingCredId === c.id ? t('Refreshing...') : c.auth.needs_reauth ? t('Reconnect') : t('Refresh')}
                            </button>
                          )}
                          {!c.archived_at && (
                            <button
                              type="button"
                              data-testid={`btn-archive-cred-${c.id}`}
                              className="btn btn-sm"
                              onClick={() => void archiveCred(c.id)}
                            >
                              {t('Archive')}
                            </button>
                          )}
                          <button
                            type="button"
                            data-testid={`btn-delete-cred-${c.id}`}
                            className="btn btn-sm btn-danger"
                            onClick={() => void deleteCred(c.id)}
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
        </div>
      )}

      {vaultModalOpen && (canEdit || viewingVault) && (
        <div className="modal-backdrop">
          <div className="modal" role="dialog" aria-modal="true" aria-label={viewingVault ? viewingVault.display_name : t('New Vault')}>
            <div className="modal-header">
              <h2 className="modal-title">{viewingVault ? viewingVault.display_name : t('New Vault')}</h2>
              <button type="button" className="btn btn-sm" onClick={closeVaultModal}>{t('Close')}</button>
            </div>
            {vaultFormErr && <div className="alert alert-error">{vaultFormErr}</div>}
            <form onSubmit={viewingVault ? (e) => e.preventDefault() : submitVault}>
              <fieldset className="form-lock" disabled={!!viewingVault}>
                <div className="field">
                  <label htmlFor="v-name">{t('Name')}</label>
                  <input
                    id="v-name"
                    data-testid="vault-display-name"
                    className="input"
                    required
                    value={vaultName}
                    onChange={(e) => setVaultName(e.target.value)}
                  />
                </div>
                <div className="field">
                  <label htmlFor="v-meta">{t('Metadata JSON')}</label>
                  <input
                    id="v-meta"
                    data-testid="vault-meta-json"
                    className="input mono"
                    value={vaultMeta}
                    onChange={(e) => setVaultMeta(e.target.value)}
                  />
                </div>
              </fieldset>
              {!viewingVault && (
                <div className="modal-footer">
                  <button type="button" className="btn" onClick={closeVaultModal}>{t('Cancel')}</button>
                  <button type="submit" data-testid="vault-submit" className="btn btn-primary" disabled={savingVault}>
                    {savingVault ? t('Creating...') : t('Create')}
                  </button>
                </div>
              )}
            </form>
          </div>
        </div>
      )}

      {credModalOpen && selectedVault && (canEdit || viewingCred) && (
        <div className="modal-backdrop">
          <div className="modal" role="dialog" aria-modal="true" aria-label={viewingCred ? viewingCredName : t('Add Credential')}>
            <div className="modal-header">
              <h2 className="modal-title">{viewingCred ? viewingCredName : t('Add Credential')}</h2>
              <button type="button" className="btn btn-sm" onClick={closeCredModal}>{t('Close')}</button>
            </div>
            {credFormErr && <div className="alert alert-error">{credFormErr}</div>}
            <form onSubmit={viewingCred ? (e) => e.preventDefault() : submitCred}>
              <fieldset className="form-lock" disabled={!!viewingCred}>
                <div className="field">
                  <label htmlFor="c-type">{t('Type')}</label>
                  <select
                    id="c-type"
                    data-testid="cred-type"
                    className="select"
                    value={credType}
                    onChange={(e) => setCredType(e.target.value as 'environment_variable' | 'static_bearer' | 'mcp_oauth')}
                  >
                    <option value="environment_variable">{CRED_TYPE_LABEL.environment_variable}</option>
                    <option value="static_bearer">{CRED_TYPE_LABEL.static_bearer}</option>
                    <option value="mcp_oauth">{CRED_TYPE_LABEL.mcp_oauth}</option>
                  </select>
                  {credType === 'environment_variable' && sandbox != null && !sandbox.secretsStayOutside && (
                    <p className="field-note" data-testid="cred-type-note">
                      {t('Sessions that use this credential will not start: it must stay outside the sandbox, which {sandbox} sandboxes cannot do. It needs MicroSandbox.', { sandbox: sandbox.label })}
                    </p>
                  )}
                </div>
                <div className="field">
                  <label htmlFor="c-disp">{t('Name (optional)')}</label>
                  <input
                    id="c-disp"
                    data-testid="cred-display-name"
                    className="input"
                    value={credDisplayName}
                    onChange={(e) => setCredDisplayName(e.target.value)}
                  />
                </div>
                {credType === 'environment_variable' ? (
                  <>
                    <div className="field">
                      <label htmlFor="c-sname">{t('Secret Name (env var)')}</label>
                      <input
                        id="c-sname"
                        data-testid="cred-secret-name"
                        className="input mono"
                        required
                        value={secretName}
                        onChange={(e) => setSecretName(e.target.value)}
                      />
                    </div>
                    <div className="field">
                      <label htmlFor="c-sval">{t('Secret Value (write-only)')}</label>
                      <input
                        id="c-sval"
                        data-testid="cred-secret-value"
                        className="input"
                        type="password"
                        required
                        value={secretValue}
                        onChange={(e) => setSecretValue(e.target.value)}
                      />
                    </div>
                    <div className="field">
                      <label htmlFor="c-net">{t('Networking')}</label>
                      <select
                        id="c-net"
                        className="select"
                        value={netType}
                        onChange={(e) => setNetType(e.target.value as 'unrestricted' | 'limited')}
                      >
                        <option value="limited">{NET_LABEL.limited}</option>
                        <option value="unrestricted">{NET_LABEL.unrestricted}</option>
                      </select>
                    </div>
                    {netType === 'limited' && (
                      <div className="field">
                        <label htmlFor="c-hosts">{t('Allowed Hosts (comma separated)')}</label>
                        <input
                          id="c-hosts"
                          className="input mono"
                          value={allowedHosts}
                          onChange={(e) => setAllowedHosts(e.target.value)}
                        />
                      </div>
                    )}
                    <div className="field row-gap">
                      <label className="check-row">
                        <input type="checkbox" checked={injHeader} onChange={(e) => setInjHeader(e.target.checked)} />
                        {t('Inject in header')}
                      </label>
                      <label className="check-row">
                        <input type="checkbox" checked={injBody} onChange={(e) => setInjBody(e.target.checked)} />
                        {t('Inject in body')}
                      </label>
                    </div>
                  </>
                ) : (
                  <>
                    <div className="field">
                      <label htmlFor="c-url">{t('MCP Server URL')}</label>
                      <input
                        id="c-url"
                        data-testid="cred-mcp-url"
                        className="input mono"
                        required
                        value={mcpUrl}
                        onChange={(e) => setMcpUrl(e.target.value)}
                      />
                    </div>
                    <div className="field">
                      <label htmlFor="c-tok">{credType === 'static_bearer' ? t('Bearer Token (write-only)') : t('Access Token (write-only)')}</label>
                      <input
                        id="c-tok"
                        data-testid="cred-token"
                        className="input"
                        type="password"
                        required
                        value={bearerToken}
                        onChange={(e) => setBearerToken(e.target.value)}
                      />
                    </div>
                  </>
                )}
              </fieldset>
              {!viewingCred && (
                <div className="modal-footer">
                  <button type="button" className="btn" onClick={closeCredModal}>{t('Cancel')}</button>
                  <button type="submit" data-testid="cred-submit" className="btn btn-primary" disabled={savingCred}>
                    {savingCred ? t('Saving...') : t('Add Credential')}
                  </button>
                </div>
              )}
            </form>
          </div>
        </div>
      )}

      {oauthOpen && selectedVault && (canEdit || viewingCred) && (
        <div className="modal-backdrop">
          <div className="modal" role="dialog" aria-modal="true" aria-label={viewingCred ? viewingCredName : t('Connect MCP OAuth')}>
            <div className="modal-header">
              <h2 className="modal-title">{viewingCred ? viewingCredName : t('Connect MCP OAuth')}</h2>
              <button type="button" className="btn btn-sm" onClick={closeOAuthModal}>{t('Close')}</button>
            </div>
            {oauthErr && <div className="alert alert-error">{oauthErr}</div>}
            {oauthResult && (
              <div className="alert alert-success" data-testid="oauth-connect-result" style={{ flexDirection: 'column', alignItems: 'flex-start', gap: 6 }}>
                <div>{t('Authorization link (valid for 10 minutes):')}</div>
                {isSafeHttpUrl(oauthResult.authorization_url) ? (
                  <a href={oauthResult.authorization_url} target="_blank" rel="noreferrer" className="mono" style={{ wordBreak: 'break-all' }}>
                    {oauthResult.authorization_url}
                  </a>
                ) : (
                  <span className="mono" style={{ color: 'var(--danger)' }}>
                    {t('Unsafe authorization URL scheme rejected: {url}', { url: oauthResult.authorization_url })}
                  </span>
                )}
                <div style={{ fontSize: 12, color: 'var(--ink-muted)' }}>
                  {t('Open the link to authorize, then refresh the credentials of this vault.')}
                </div>
              </div>
            )}
            <form onSubmit={viewingCred ? (e) => e.preventDefault() : submitOAuthConnect}>
              <fieldset className="form-lock" disabled={!!viewingCred}>
                <div className="field">
                  <label htmlFor="oa-url">{t('MCP Server URL')}</label>
                  <input
                    id="oa-url"
                    data-testid="oauth-mcp-url"
                    className="input mono"
                    type="url"
                    required
                    value={oauthUrl}
                    onChange={(e) => setOauthUrl(e.target.value)}
                  />
                </div>
                <div className="field">
                  <label htmlFor="oa-disp">{t('Name (optional)')}</label>
                  <input
                    id="oa-disp"
                    className="input"
                    value={oauthDisplayName}
                    onChange={(e) => setOauthDisplayName(e.target.value)}
                  />
                </div>
                <div className="field">
                  <label htmlFor="oa-cid">{t('Client ID (optional if statically registered)')}</label>
                  <input
                    id="oa-cid"
                    className="input mono"
                    value={oauthClientId}
                    onChange={(e) => setOauthClientId(e.target.value)}
                  />
                </div>
                <div className="field" style={viewingCred ? { display: 'none' } : undefined}>
                  <label htmlFor="oa-redir">{t('Redirect URI (optional)')}</label>
                  <input
                    id="oa-redir"
                    className="input mono"
                    placeholder={`${window.location.origin}/v1/oauth/callback`}
                    value={oauthRedirectUri}
                    onChange={(e) => setOauthRedirectUri(e.target.value)}
                  />
                </div>
                <div className="field">
                  <label htmlFor="oa-scopes">{t('Scopes (optional space-separated)')}</label>
                  <input
                    id="oa-scopes"
                    className="input mono"
                    value={oauthScopes}
                    onChange={(e) => setOauthScopes(e.target.value)}
                  />
                </div>
              </fieldset>
              {!viewingCred && (
                <div className="modal-footer">
                  <button type="button" className="btn" onClick={closeOAuthModal}>{t('Close')}</button>
                  <button type="submit" data-testid="oauth-submit" className="btn btn-primary" disabled={oauthConnecting}>
                    {oauthConnecting ? t('Starting...##oauth') : t('Start OAuth')}
                  </button>
                </div>
              )}
            </form>
          </div>
        </div>
      )}
    </div>
  );
};
