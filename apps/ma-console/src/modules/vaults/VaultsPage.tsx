import React, { useCallback, useEffect, useRef, useState } from 'react';
import { APIRequestError, type Vault, type VaultCredential, VaultOAuthConnectResult } from '../../core/types';
import { useAuth } from '../auth/AuthContext';
import { useSandbox } from '../../core/sandbox';

export const VaultsPage: React.FC = () => {
  const { api, workspaceEpoch } = useAuth();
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

  const listReqRef = useRef(0);
  const credsReqRef = useRef(0);
  const epochRef = useRef(workspaceEpoch);
  epochRef.current = workspaceEpoch;
  const selectedVaultRef = useRef<Vault | null>(null);
  selectedVaultRef.current = selectedVault;

  const closeVaultModal = () => {
    setVaultModalOpen(false);
    setVaultName('');
    setVaultMeta('{}');
    setVaultFormErr('');
  };

  const closeCredModal = () => {
    setCredModalOpen(false);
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
      setError(err instanceof APIRequestError ? err.message : 'Failed to load vaults');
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
      setError(err instanceof APIRequestError ? err.message : 'Failed to load credentials');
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
          throw new Error('Metadata must be a JSON object of string values.');
        }
        for (const [k, v] of Object.entries(parsed as Record<string, unknown>)) {
          if (typeof v !== 'string') {
            throw new Error(`Metadata key "${k}" must have a string value.`);
          }
          metadata[k] = v;
        }
      }
      const created = await api.createVault({ display_name: vaultName.trim(), metadata });
      closeVaultModal();
      await load();
      await loadCreds(created);
    } catch (err) {
      setVaultFormErr(err instanceof Error ? err.message : 'Failed to create vault');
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
      setError(err instanceof APIRequestError ? err.message : 'Failed to archive vault');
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
      setError(err instanceof APIRequestError ? err.message : 'Failed to delete vault');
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
      setCredFormErr(err instanceof Error ? err.message : 'Failed to add credential');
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
      setError(err instanceof APIRequestError ? err.message : 'Failed to archive credential');
    }
  };

  const deleteCred = async (credId: string) => {
    if (!selectedVault) return;
    try {
      await api.deleteVaultCredential(selectedVault.id, credId);
      await loadCreds(selectedVault);
    } catch (err) {
      setError(err instanceof APIRequestError ? err.message : 'Failed to delete credential');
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
      setError(err instanceof APIRequestError ? err.message : 'Failed to refresh OAuth token');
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
      setOauthErr(err instanceof APIRequestError ? err.message : 'Failed to start OAuth flow');
    } finally {
      if (epochRef.current === startEpoch && selectedVaultRef.current?.id === targetVault.id) {
        setOauthConnecting(false);
      }
    }
  };

  return (
    <div>
      <div className="page-header">
        <h1 className="page-title">Vaults</h1>
        <div className="page-actions">
          <label className="check-row">
            <input
              type="checkbox"
              checked={includeArchived}
              onChange={(e) => setIncludeArchived(e.target.checked)}
            />
            Include archived
          </label>
          <button type="button" className="btn" onClick={() => void load()}>Refresh</button>
          <button
            type="button"
            data-testid="btn-new-vault"
            className="btn btn-primary"
            onClick={() => { setVaultFormErr(''); setVaultModalOpen(true); }}
          >
            New Vault
          </button>
        </div>
      </div>

      {error && <div className="alert alert-error">{error}</div>}

      <div className="table-wrap" style={{ marginBottom: 20 }}>
        <table data-testid="vaults-table">
          <thead>
            <tr>
              <th>Display Name</th>
              <th>Vault ID</th>
              <th>Status</th>
              <th>Updated</th>
              <th>Actions</th>
            </tr>
          </thead>
          <tbody>
            {loading ? (
              <tr><td colSpan={5} className="empty-state">Loading vaults...</td></tr>
            ) : vaults.length === 0 ? (
              <tr><td colSpan={5} className="empty-state">No vaults yet. Create one with New Vault to store credentials for sessions.</td></tr>
            ) : (
              vaults.map((v) => (
                <tr key={v.id} data-testid={`vault-row-${v.id}`}>
                  <td>{v.display_name}</td>
                  <td className="mono">{v.id}</td>
                  <td>
                    <span className={`pill ${v.archived_at ? 'pill-warn' : 'pill-success'}`}>
                      {v.archived_at ? 'archived' : 'active'}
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
                        Credentials
                      </button>
                      {!v.archived_at && (
                        <button
                          type="button"
                          data-testid={`btn-archive-vault-${v.id}`}
                          className="btn btn-sm"
                          onClick={() => void archiveVault(v.id)}
                        >
                          Archive
                        </button>
                      )}
                      <button
                        type="button"
                        data-testid={`btn-delete-vault-${v.id}`}
                        className="btn btn-sm btn-danger"
                        onClick={() => void deleteVault(v.id)}
                      >
                        Delete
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
              Credentials in {selectedVault.display_name} (<span className="mono">{selectedVault.id}</span>)
            </h2>
            {!selectedVault.archived_at && (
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
                  Connect OAuth
                </button>
                <button
                  type="button"
                  data-testid="btn-new-cred"
                  className="btn btn-primary btn-sm"
                  onClick={() => { setCredFormErr(''); setCredModalOpen(true); }}
                >
                  Add Credential
                </button>
              </div>
            )}
          </div>
          <div className="table-wrap">
            <table data-testid="creds-table">
              <thead>
                <tr>
                  <th>Name</th>
                  <th>ID</th>
                  <th>Type</th>
                  <th>Scope</th>
                  <th>Status</th>
                  <th>Actions</th>
                </tr>
              </thead>
              <tbody>
                {credsLoading ? (
                  <tr><td colSpan={6} className="empty-state">Loading credentials...</td></tr>
                ) : creds.length === 0 ? (
                  <tr><td colSpan={6} className="empty-state">No credentials stored in this vault.</td></tr>
                ) : (
                  creds.map((c) => (
                    <tr key={c.id} data-testid={`cred-row-${c.id}`}>
                      <td>{c.display_name || c.auth.secret_name || '—'}</td>
                      <td className="mono">{c.id}</td>
                      <td><span className="pill">{c.auth.type}</span></td>
                      <td className="mono">
                        {c.auth.type === 'environment_variable'
                          ? `${c.auth.secret_name} (${c.auth.networking?.type || 'limited'})`
                          : c.auth.mcp_server_url || '—'}
                      </td>
                      <td>
                        {c.archived_at ? (
                          <span className="pill pill-warn">archived</span>
                        ) : c.auth.needs_reauth ? (
                          <span className="pill pill-terminated" data-testid={`cred-needs-reauth-${c.id}`}>needs reauth</span>
                        ) : (
                          <span className="pill pill-success">active</span>
                        )}
                      </td>
                      <td>
                        <div className="row-gap">
                          {!c.archived_at && c.auth.type === 'mcp_oauth' && (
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
                              {refreshingCredId === c.id ? 'Refreshing...' : c.auth.needs_reauth ? 'Reconnect' : 'Refresh'}
                            </button>
                          )}
                          {!c.archived_at && (
                            <button
                              type="button"
                              data-testid={`btn-archive-cred-${c.id}`}
                              className="btn btn-sm"
                              onClick={() => void archiveCred(c.id)}
                            >
                              Archive
                            </button>
                          )}
                          <button
                            type="button"
                            data-testid={`btn-delete-cred-${c.id}`}
                            className="btn btn-sm btn-danger"
                            onClick={() => void deleteCred(c.id)}
                          >
                            Delete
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

      {vaultModalOpen && (
        <div className="modal-backdrop">
          <div className="modal" role="dialog" aria-modal="true" aria-label="New Vault">
            <div className="modal-header">
              <h2 className="modal-title">New Vault</h2>
              <button type="button" className="btn btn-sm" onClick={closeVaultModal}>Close</button>
            </div>
            {vaultFormErr && <div className="alert alert-error">{vaultFormErr}</div>}
            <form onSubmit={submitVault}>
              <div className="field">
                <label htmlFor="v-name">Display Name</label>
                <input
                  id="v-name"
                  data-testid="vault-display-name"
                  className="input"
                  required
                  placeholder="Production Credentials"
                  value={vaultName}
                  onChange={(e) => setVaultName(e.target.value)}
                />
              </div>
              <div className="field">
                <label htmlFor="v-meta">Metadata JSON</label>
                <input
                  id="v-meta"
                  data-testid="vault-meta-json"
                  className="input mono"
                  value={vaultMeta}
                  onChange={(e) => setVaultMeta(e.target.value)}
                />
              </div>
              <div className="modal-footer">
                <button type="button" className="btn" onClick={closeVaultModal}>Cancel</button>
                <button type="submit" data-testid="vault-submit" className="btn btn-primary" disabled={savingVault}>
                  {savingVault ? 'Creating...' : 'Create Vault'}
                </button>
              </div>
            </form>
          </div>
        </div>
      )}

      {credModalOpen && selectedVault && (
        <div className="modal-backdrop">
          <div className="modal" role="dialog" aria-modal="true" aria-label="Add Credential">
            <div className="modal-header">
              <h2 className="modal-title">Add Credential</h2>
              <button type="button" className="btn btn-sm" onClick={closeCredModal}>Close</button>
            </div>
            {credFormErr && <div className="alert alert-error">{credFormErr}</div>}
            <form onSubmit={submitCred}>
              <div className="field">
                <label htmlFor="c-type">Credential Type</label>
                <select
                  id="c-type"
                  data-testid="cred-type"
                  className="select"
                  value={credType}
                  onChange={(e) => setCredType(e.target.value as 'environment_variable' | 'static_bearer' | 'mcp_oauth')}
                >
                  <option value="environment_variable">environment_variable</option>
                  <option value="static_bearer">static_bearer</option>
                  <option value="mcp_oauth">mcp_oauth</option>
                </select>
                {credType === 'environment_variable' && sandbox != null && !sandbox.secretsStayOutside && (
                  <p className="field-note" data-testid="cred-type-note">
                    Sessions that use this credential will not start: it is meant to stay outside the sandbox, and this
                    installation's {sandbox.label} sandboxes cannot do that. It needs MicroSandbox.
                  </p>
                )}
              </div>
              <div className="field">
                <label htmlFor="c-disp">Display Name (optional)</label>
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
                    <label htmlFor="c-sname">Secret Name (env var)</label>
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
                    <label htmlFor="c-sval">Secret Value (write-only)</label>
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
                    <label htmlFor="c-net">Networking Scope</label>
                    <select
                      id="c-net"
                      className="select"
                      value={netType}
                      onChange={(e) => setNetType(e.target.value as 'unrestricted' | 'limited')}
                    >
                      <option value="limited">limited</option>
                      <option value="unrestricted">unrestricted</option>
                    </select>
                  </div>
                  {netType === 'limited' && (
                    <div className="field">
                      <label htmlFor="c-hosts">Allowed Hosts (comma separated)</label>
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
                      Inject in header
                    </label>
                    <label className="check-row">
                      <input type="checkbox" checked={injBody} onChange={(e) => setInjBody(e.target.checked)} />
                      Inject in body
                    </label>
                  </div>
                </>
              ) : (
                <>
                  <div className="field">
                    <label htmlFor="c-url">MCP Server URL</label>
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
                    <label htmlFor="c-tok">{credType === 'static_bearer' ? 'Bearer Token' : 'Access Token'} (write-only)</label>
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
              <div className="modal-footer">
                <button type="button" className="btn" onClick={closeCredModal}>Cancel</button>
                <button type="submit" data-testid="cred-submit" className="btn btn-primary" disabled={savingCred}>
                  {savingCred ? 'Saving...' : 'Add Credential'}
                </button>
              </div>
            </form>
          </div>
        </div>
      )}

      {oauthOpen && selectedVault && (
        <div className="modal-backdrop">
          <div className="modal" role="dialog" aria-modal="true" aria-label="Connect MCP OAuth">
            <div className="modal-header">
              <h2 className="modal-title">Connect MCP OAuth — {selectedVault.display_name}</h2>
              <button type="button" className="btn btn-sm" onClick={closeOAuthModal}>Close</button>
            </div>
            {oauthErr && <div className="alert alert-error">{oauthErr}</div>}
            {oauthResult && (
              <div className="alert alert-success" data-testid="oauth-connect-result" style={{ flexDirection: 'column', alignItems: 'flex-start', gap: 6 }}>
                <div>Authorization link (valid for 10 minutes):</div>
                {isSafeHttpUrl(oauthResult.authorization_url) ? (
                  <a href={oauthResult.authorization_url} target="_blank" rel="noreferrer" className="mono" style={{ wordBreak: 'break-all' }}>
                    {oauthResult.authorization_url}
                  </a>
                ) : (
                  <span className="mono" style={{ color: 'var(--danger)' }}>
                    Unsafe authorization URL scheme rejected: {oauthResult.authorization_url}
                  </span>
                )}
                <div style={{ fontSize: 12, color: 'var(--ink-muted)' }}>
                  Open the link to authorize, then refresh credentials in this vault once complete.
                </div>
              </div>
            )}
            <form onSubmit={submitOAuthConnect}>
              <div className="field">
                <label htmlFor="oa-url">MCP Server URL</label>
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
                <label htmlFor="oa-disp">Display Name (optional)</label>
                <input
                  id="oa-disp"
                  className="input"
                  placeholder="My MCP Server OAuth"
                  value={oauthDisplayName}
                  onChange={(e) => setOauthDisplayName(e.target.value)}
                />
              </div>
              <div className="field">
                <label htmlFor="oa-cid">Client ID (optional if statically registered)</label>
                <input
                  id="oa-cid"
                  className="input mono"
                  placeholder="client_..."
                  value={oauthClientId}
                  onChange={(e) => setOauthClientId(e.target.value)}
                />
              </div>
              <div className="field">
                <label htmlFor="oa-redir">Redirect URI (optional; defaults to this server callback)</label>
                <input
                  id="oa-redir"
                  className="input mono"
                  placeholder={`${window.location.origin}/v1/oauth/callback`}
                  value={oauthRedirectUri}
                  onChange={(e) => setOauthRedirectUri(e.target.value)}
                />
              </div>
              <div className="field">
                <label htmlFor="oa-scopes">Scopes (optional space-separated)</label>
                <input
                  id="oa-scopes"
                  className="input mono"
                  placeholder="mcp:tools read:data"
                  value={oauthScopes}
                  onChange={(e) => setOauthScopes(e.target.value)}
                />
              </div>
              <div className="modal-footer">
                <button type="button" className="btn" onClick={closeOAuthModal}>Close</button>
                <button type="submit" data-testid="oauth-submit" className="btn btn-primary" disabled={oauthConnecting}>
                  {oauthConnecting ? 'Starting...' : 'Start OAuth'}
                </button>
              </div>
            </form>
          </div>
        </div>
      )}
    </div>
  );
};
