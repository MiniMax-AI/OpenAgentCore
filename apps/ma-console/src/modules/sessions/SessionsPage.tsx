import React, { useCallback, useEffect, useRef, useState } from 'react';
import { t, tn } from '../../core/i18n';
import { APIRequestError, type Agent, type BudgetLimit, type Environment, type FileMetadata, type MemoryStore, type ModelConfig, type Session, type Vault } from '../../core/types';
import { useAuth } from '../auth/AuthContext';

const STATUS_LABEL: Record<string, string> = { running: t('running'), idle: t('idle'), terminated: t('terminated') };

export const SessionsPage: React.FC<{ navigate: (subpath: string) => void }> = ({ navigate }) => {
  const { api, workspaceEpoch } = useAuth();
  const [sessions, setSessions] = useState<Session[]>([]);
  const [agents, setAgents] = useState<Agent[]>([]);
  const [envs, setEnvs] = useState<Environment[]>([]);
  const [models, setModels] = useState<ModelConfig[]>([]);
  const [files, setFiles] = useState<FileMetadata[]>([]);
  const [vaults, setVaults] = useState<Vault[]>([]);
  const [memoryStores, setMemoryStores] = useState<MemoryStore[]>([]);
  const [selectedFiles, setSelectedFiles] = useState<Record<string, { selected: boolean; mountPath: string }>>({});
  const [selectedMemoryStores, setSelectedMemoryStores] = useState<Record<string, { selected: boolean; access: 'read_write' | 'read_only'; instructions: string }>>({});
  const [selectedVaults, setSelectedVaults] = useState<string[]>([]);
  const [gitRepoUrl, setGitRepoUrl] = useState('');
  const [gitRepoMount, setGitRepoMount] = useState('');
  const [gitRepoBranch, setGitRepoBranch] = useState('');
  const [gitRepoToken, setGitRepoToken] = useState('');
  const listReqRef = useRef(0);
  const epochRef = useRef(workspaceEpoch);
  const [includeArchived, setIncludeArchived] = useState(false);
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState('');

  const [modalOpen, setModalOpen] = useState(false);
  const [agentId, setAgentId] = useState('');
  const [envId, setEnvId] = useState('');
  const [modelAlias, setModelAlias] = useState('');
  const [title, setTitle] = useState('');
  const [parentSessionId, setParentSessionId] = useState('');
  const [budgetTokens, setBudgetTokens] = useState('');
  const [budgetSeconds, setBudgetSeconds] = useState('');
  const [budgetUsd, setBudgetUsd] = useState('');
  const [saving, setSaving] = useState(false);
  const [formError, setFormError] = useState('');

  useEffect(() => {
    epochRef.current = workspaceEpoch;
    setModalOpen(false);
    setSelectedFiles({});
    setSelectedMemoryStores({});
    setSelectedVaults([]);
    setGitRepoUrl('');
    setGitRepoMount('');
    setGitRepoBranch('');
    setGitRepoToken('');
    setSaving(false);
    setFormError('');
  }, [workspaceEpoch]);

  const load = useCallback(async () => {
    const reqId = ++listReqRef.current;
    setLoading(true);
    setError('');
    try {
      const [sRes, aRes, eRes, mRes, fRes, vRes, msRes] = await Promise.all([
        api.listSessions(includeArchived),
        api.listAgents(false),
        api.listEnvironments(false),
        api.listModels(),
        api.listFiles(),
        api.listVaults(false),
        api.listMemoryStores(false, 100),
      ]);
      if (reqId !== listReqRef.current) return;
      setSessions(sRes.data || []);
      setAgents(aRes.data || []);
      setEnvs(eRes.data || []);
      setModels(mRes.data || []);
      setFiles(fRes.data || []);
      setVaults(vRes.data || []);
      setMemoryStores(msRes.data || []);
    } catch (err) {
      if (reqId !== listReqRef.current) return;
      setError(err instanceof APIRequestError ? err.message : t('Failed to load sessions'));
    } finally {
      if (reqId === listReqRef.current) setLoading(false);
    }
  }, [api, includeArchived, workspaceEpoch]);

  useEffect(() => {
    void load();
  }, [load]);

  const openCreate = () => {
    setAgentId(agents[0]?.id || '');
    setEnvId(envs[0]?.id || '');
    setModelAlias('');
    setTitle('');
    setParentSessionId('');
    setBudgetTokens('');
    setBudgetSeconds('');
    setBudgetUsd('');
    setSelectedFiles({});
    setSelectedMemoryStores({});
    setSelectedVaults([]);
    setGitRepoUrl('');
    setGitRepoMount('');
    setGitRepoBranch('');
    setGitRepoToken('');
    setSaving(false);
    setFormError('');
    setModalOpen(true);
  };

  const submit = async (e: React.FormEvent) => {
    e.preventDefault();
    if (!agentId || !envId) {
      setFormError(t('Select both an Agent and an Environment first.'));
      return;
    }
    const opEpoch = epochRef.current;
    setSaving(true);
    setFormError('');
    try {
      const fileResources = Object.entries(selectedFiles)
        .filter(([, cfg]) => cfg.selected)
        .map(([fileId, cfg]) => {
          const mp = cfg.mountPath.trim();
          if (mp && (!mp.startsWith('/mnt/session/uploads/') || mp.split('/').includes('..') || mp === '/mnt/session/uploads/')) {
            throw new Error(t('Invalid mount path "{path}": it must be a file path under /mnt/session/uploads/', { path: mp }));
          }
          return {
            type: 'file' as const,
            file_id: fileId,
            mount_path: mp || undefined,
          };
        });
      const memResources = Object.entries(selectedMemoryStores)
        .filter(([, cfg]) => cfg.selected)
        .map(([storeId, cfg]) => ({
          type: 'memory_store' as const,
          memory_store_id: storeId,
          access: cfg.access,
          instructions: cfg.instructions.trim() || undefined,
        }));
      const gitResources = gitRepoUrl.trim()
        ? [
            {
              type: 'github_repository' as const,
              url: gitRepoUrl.trim(),
              mount_path: gitRepoMount.trim() || undefined,
              checkout: gitRepoBranch.trim() ? { type: 'branch' as const, name: gitRepoBranch.trim() } : undefined,
              authorization_token: gitRepoToken.trim() || undefined,
            },
          ]
        : [];
      const resources = [...fileResources, ...memResources, ...gitResources];
      let budgetPayload: BudgetLimit | undefined;
      const tokStr = budgetTokens.trim();
      const secStr = budgetSeconds.trim();
      const usdStr = budgetUsd.trim();
      if (tokStr || secStr || usdStr) {
        const limitObj: BudgetLimit = { type: 'limit' };
        if (tokStr) {
          const bTok = Number(tokStr);
          if (!Number.isInteger(bTok) || bTok <= 0) {
            throw new Error(t('budget.max_tokens must be a positive integer'));
          }
          limitObj.max_tokens = bTok;
        }
        if (secStr) {
          const bSec = Number(secStr);
          if (!Number.isFinite(bSec) || bSec <= 0) {
            throw new Error(t('budget.max_active_seconds must be a positive number'));
          }
          limitObj.max_active_seconds = bSec;
        }
        if (usdStr) {
          const bUsd = Number(usdStr);
          if (!Number.isFinite(bUsd) || bUsd <= 0) {
            throw new Error(t('budget.max_list_cost must be a positive USD amount'));
          }
          limitObj.max_list_cost = { amount: usdStr, currency: 'USD' };
        }
        budgetPayload = limitObj;
      }
      const created = await api.createSession({
        agent: { id: agentId },
        environment_id: envId,
        parent_session_id: parentSessionId.trim() || undefined,
        model_alias: modelAlias.trim() || undefined,
        title: title.trim() || undefined,
        budget: budgetPayload,
        resources: resources.length > 0 ? resources : undefined,
        vault_ids: selectedVaults.length > 0 ? selectedVaults : undefined,
      });
      if (opEpoch !== epochRef.current) return;
      setGitRepoUrl('');
      setGitRepoMount('');
      setGitRepoBranch('');
      setGitRepoToken('');
      setModalOpen(false);
      navigate(`/sessions/${created.id}`);
    } catch (err) {
      if (opEpoch !== epochRef.current) return;
      if (err instanceof APIRequestError || err instanceof Error) {
        setFormError(err.message);
      } else {
        setFormError(t('Failed to create session'));
      }
    } finally {
      if (opEpoch === epochRef.current) setSaving(false);
    }
  };

  const archive = async (id: string) => {
    const opEpoch = epochRef.current;
    try {
      await api.archiveSession(id);
      if (opEpoch !== epochRef.current) return;
      await load();
    } catch (err) {
      if (opEpoch !== epochRef.current) return;
      setError(err instanceof APIRequestError ? err.message : t('Failed to archive session'));
    }
  };

  const remove = async (id: string) => {
    const opEpoch = epochRef.current;
    try {
      await api.deleteSession(id);
      if (opEpoch !== epochRef.current) return;
      await load();
    } catch (err) {
      if (opEpoch !== epochRef.current) return;
      setError(err instanceof APIRequestError ? err.message : t('Failed to delete session'));
    }
  };

  return (
    <div>
      <div className="page-header">
        <h1 className="page-title">{t('Sessions')}</h1>
        <div className="page-actions">
          <label className="check-row">
            <input
              type="checkbox"
              data-testid="session-include-archived"
              checked={includeArchived}
              onChange={(e) => setIncludeArchived(e.target.checked)}
            />
            {t('Include archived')}
          </label>
          <button type="button" className="btn" onClick={() => void load()}>{t('Refresh')}</button>
          <button type="button" data-testid="btn-new-session" className="btn btn-primary" onClick={openCreate}>
            {t('New Session')}
          </button>
        </div>
      </div>

      {error && <div className="alert alert-error">{error}</div>}

      <div className="table-wrap">
        <table data-testid="sessions-table">
          <thead>
            <tr>
              <th>{t('Title / Session ID')}</th>
              <th>{t('Status')}</th>
              <th>{t('Agent')}</th>
              <th>{t('Environment')}</th>
              <th>{t('Updated')}</th>
              <th>{t('Actions')}</th>
            </tr>
          </thead>
          <tbody>
            {loading ? (
              <tr><td colSpan={6} className="empty-state">{t('Loading sessions...')}</td></tr>
            ) : sessions.length === 0 ? (
              <tr><td colSpan={6} className="empty-state">
                {tn('No sessions yet. {link}', { link: <button type="button" className="text-link" onClick={() => navigate('/start')}>{t('Get started')}</button> })}
              </td></tr>
            ) : (
              sessions.map((s) => (
                <tr key={s.id} data-testid={`session-row-${s.id}`}>
                  <td>
                    <button
                      type="button"
                      className="text-link"
                      onClick={() => navigate(`/sessions/${s.id}`)}
                    >
                      {s.title || s.id}
                    </button>
                    {s.title && <div className="mono" style={{ color: 'var(--ink-muted)', marginTop: 3 }}>{s.id}</div>}
                    {s.parent_session_id && (
                      <div className="mono" style={{ fontSize: 11, color: 'var(--ink-muted)', marginTop: 2 }}>
                        {t('child of {id}', { id: s.parent_session_id })}
                      </div>
                    )}
                  </td>
                  <td>
                    <span className={`pill pill-${s.status}`}>{STATUS_LABEL[s.status] ?? s.status}</span>
                    {s.archived_at && <span className="pill pill-warn" style={{ marginLeft: 6 }}>{t('archived')}</span>}
                  </td>
                  <td className="mono">{s.agent ? `${s.agent.name || s.agent.id} (v${s.agent.version})` : '—'}</td>
                  <td className="mono">{s.environment_id}</td>
                  <td>{new Date(s.updated_at).toLocaleString()}</td>
                  <td>
                    <div className="row-gap">
                      <button
                        type="button"
                        data-testid={`btn-open-session-${s.id}`}
                        className="btn btn-sm"
                        onClick={() => navigate(`/sessions/${s.id}`)}
                      >
                        {t('Open')}
                      </button>
                      {!s.archived_at && (
                        <button
                          type="button"
                          data-testid={`btn-archive-session-${s.id}`}
                          className="btn btn-sm"
                          onClick={() => void archive(s.id)}
                        >
                          {t('Archive')}
                        </button>
                      )}
                      <button
                        type="button"
                        data-testid={`btn-delete-session-${s.id}`}
                        className="btn btn-sm btn-danger"
                        onClick={() => void remove(s.id)}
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

      {modalOpen && (
        <div className="modal-backdrop">
          <div className="modal" role="dialog" aria-modal="true" aria-label={t('New Session')}>
            <div className="modal-header">
              <h2 className="modal-title">{t('New Session')}</h2>
              <button type="button" className="btn btn-sm" onClick={() => { setGitRepoUrl(''); setGitRepoMount(''); setGitRepoBranch(''); setGitRepoToken(''); setModalOpen(false); }}>{t('Close')}</button>
            </div>
            {formError && <div className="alert alert-error">{formError}</div>}
            <form onSubmit={submit}>
              <div className="field">
                <label htmlFor="sess-parent">{t('Parent Session ID (optional)')}</label>
                <input
                  id="sess-parent"
                  data-testid="session-parent-id"
                  className="input mono"
                  placeholder={t('sess_... (optional)')}
                  value={parentSessionId}
                  onChange={(e) => setParentSessionId(e.target.value)}
                />
              </div>
              <div className="field">
                <label>{t('Budget Limit (optional; cannot be added later)')}</label>
                <div className="row-gap" style={{ gap: 8 }}>
                  <input
                    data-testid="session-budget-tokens"
                    className="input"
                    type="number"
                    min="1"
                    placeholder="max_tokens"
                    value={budgetTokens}
                    onChange={(e) => setBudgetTokens(e.target.value)}
                  />
                  <input
                    data-testid="session-budget-seconds"
                    className="input"
                    type="number"
                    min="0"
                    step="any"
                    placeholder="max_active_seconds"
                    value={budgetSeconds}
                    onChange={(e) => setBudgetSeconds(e.target.value)}
                  />
                  <input
                    data-testid="session-budget-usd"
                    className="input"
                    type="number"
                    min="0"
                    step="any"
                    placeholder={t('max USD')}
                    value={budgetUsd}
                    onChange={(e) => setBudgetUsd(e.target.value)}
                  />
                </div>
              </div>
              <div className="field">
                <label htmlFor="sess-title">{t('Title')}</label>
                <input
                  id="sess-title"
                  data-testid="session-title"
                  className="input"
                  placeholder={t('Debug workspace task')}
                  value={title}
                  onChange={(e) => setTitle(e.target.value)}
                />
              </div>
              <div className="field">
                <label htmlFor="sess-agent">{t('Agent')}</label>
                <select
                  id="sess-agent"
                  data-testid="session-agent"
                  className="select"
                  required
                  value={agentId}
                  onChange={(e) => setAgentId(e.target.value)}
                >
                  <option value="" disabled>{t('Select an agent...')}</option>
                  {agents.map((a) => (
                    <option key={a.id} value={a.id}>{a.name} ({a.id} v{a.version})</option>
                  ))}
                </select>
              </div>
              <div className="field">
                <label htmlFor="sess-env">{t('Environment')}</label>
                <select
                  id="sess-env"
                  data-testid="session-env"
                  className="select"
                  required
                  value={envId}
                  onChange={(e) => setEnvId(e.target.value)}
                >
                  <option value="" disabled>{t('Select an environment...')}</option>
                  {envs.map((env) => (
                    <option key={env.id} value={env.id}>{env.name} ({env.id})</option>
                  ))}
                </select>
              </div>
              <div className="field">
                <label htmlFor="sess-model">{t('Model Alias Override (optional)')}</label>
                <select
                  id="sess-model"
                  data-testid="session-model-alias"
                  className="select"
                  value={modelAlias}
                  onChange={(e) => setModelAlias(e.target.value)}
                >
                  <option value="">{t('Use Agent default model')}</option>
                  {models.map((m) => (
                    <option key={m.model_alias} value={m.model_alias}>{m.model_alias}</option>
                  ))}
                </select>
              </div>
              {files.length > 0 && (
                <div className="field">
                  <label>{t('Mount Files into /mnt/session/uploads/')}</label>
                  <div className="col-gap" style={{ maxHeight: 150, overflowY: 'auto', border: '1px solid var(--border)', borderRadius: 6, padding: 8 }}>
                    {files.map((f) => {
                      const entry = selectedFiles[f.id] || { selected: false, mountPath: `/mnt/session/uploads/${f.id}-${f.filename}` };
                      return (
                        <div key={f.id} className="col-gap" style={{ gap: 4 }}>
                          <label className="check-row">
                            <input
                              type="checkbox"
                              data-testid={`session-file-${f.id}`}
                              checked={entry.selected}
                              onChange={(e) =>
                                setSelectedFiles((prev) => ({
                                  ...prev,
                                  [f.id]: { selected: e.target.checked, mountPath: entry.mountPath },
                                }))
                              }
                            />
                            <span>{f.filename} <span className="mono">({f.id})</span></span>
                          </label>
                          {entry.selected && (
                            <input
                              type="text"
                              data-testid={`session-file-path-${f.id}`}
                              className="input mono"
                              value={entry.mountPath}
                              onChange={(e) =>
                                setSelectedFiles((prev) => ({
                                  ...prev,
                                  [f.id]: { selected: true, mountPath: e.target.value },
                                }))
                              }
                            />
                          )}
                        </div>
                      );
                    })}
                  </div>
                </div>
              )}
              {memoryStores.length > 0 && (
                <div className="field">
                  <label>{t('Mount Memory Stores into /mnt/memory/')}</label>
                  <div className="col-gap" style={{ maxHeight: 150, overflowY: 'auto', border: '1px solid var(--border)', borderRadius: 6, padding: 8 }}>
                    {memoryStores.map((ms) => {
                      const entry = selectedMemoryStores[ms.id] || { selected: false, access: 'read_write' as const, instructions: '' };
                      return (
                        <div key={ms.id} className="col-gap" style={{ gap: 4 }}>
                          <label className="check-row">
                            <input
                              type="checkbox"
                              data-testid={`session-memory-store-${ms.id}`}
                              checked={entry.selected}
                              onChange={(e) =>
                                setSelectedMemoryStores((prev) => ({
                                  ...prev,
                                  [ms.id]: { ...entry, selected: e.target.checked },
                                }))
                              }
                            />
                            <span>{ms.name} <span className="mono">({ms.id})</span></span>
                          </label>
                          {entry.selected && (
                            <div className="row-gap">
                              <select
                                data-testid={`session-memory-access-${ms.id}`}
                                className="select"
                                style={{ maxWidth: 140 }}
                                value={entry.access}
                                onChange={(e) =>
                                  setSelectedMemoryStores((prev) => ({
                                    ...prev,
                                    [ms.id]: { ...entry, selected: true, access: e.target.value as 'read_write' | 'read_only' },
                                  }))
                                }
                              >
                                <option value="read_write">{t('read_write')}</option>
                                <option value="read_only">{t('read_only')}</option>
                              </select>
                              <input
                                type="text"
                                data-testid={`session-memory-instr-${ms.id}`}
                                className="input"
                                placeholder={t('Instructions (optional)')}
                                value={entry.instructions}
                                onChange={(e) =>
                                  setSelectedMemoryStores((prev) => ({
                                    ...prev,
                                    [ms.id]: { ...entry, selected: true, instructions: e.target.value },
                                  }))
                                }
                              />
                            </div>
                          )}
                        </div>
                      );
                    })}
                  </div>
                </div>
              )}
              <div className="field">
                <label>{t('Clone GitHub Repository into /workspace/ (optional)')}</label>
                <div className="col-gap" style={{ gap: 6 }}>
                  <input
                    data-testid="session-git-url"
                    className="input mono"
                    placeholder="https://github.com/org/repo"
                    value={gitRepoUrl}
                    onChange={(e) => setGitRepoUrl(e.target.value)}
                  />
                  <div className="row-gap" style={{ gap: 8 }}>
                    <input
                      data-testid="session-git-mount"
                      className="input mono"
                      placeholder={t('/workspace/repo (optional)')}
                      value={gitRepoMount}
                      onChange={(e) => setGitRepoMount(e.target.value)}
                    />
                    <input
                      data-testid="session-git-branch"
                      className="input mono"
                      placeholder={t('branch (optional)')}
                      value={gitRepoBranch}
                      onChange={(e) => setGitRepoBranch(e.target.value)}
                    />
                  </div>
                  <input
                    type="password"
                    data-testid="session-git-token"
                    className="input mono"
                    placeholder={t('authorization_token (optional; encrypted at rest)')}
                    value={gitRepoToken}
                    onChange={(e) => setGitRepoToken(e.target.value)}
                  />
                </div>
              </div>
              {vaults.length > 0 && (
                <div className="field">
                  <label>{t('Attach Credential Vaults (optional)')}</label>
                  <div className="col-gap" style={{ maxHeight: 120, overflowY: 'auto', border: '1px solid var(--border)', borderRadius: 6, padding: 8 }}>
                    {vaults.map((v) => (
                      <label key={v.id} className="check-row">
                        <input
                          type="checkbox"
                          data-testid={`session-vault-${v.id}`}
                          checked={selectedVaults.includes(v.id)}
                          onChange={(e) =>
                            setSelectedVaults((prev) =>
                              e.target.checked ? [...prev, v.id] : prev.filter((x) => x !== v.id)
                            )
                          }
                        />
                        <span>{v.display_name} <span className="mono">({v.id})</span></span>
                      </label>
                    ))}
                  </div>
                </div>
              )}
              <div className="modal-footer">
                <button type="button" className="btn" onClick={() => { setGitRepoUrl(''); setGitRepoMount(''); setGitRepoBranch(''); setGitRepoToken(''); setModalOpen(false); }}>{t('Cancel')}</button>
                <button type="submit" data-testid="session-submit" className="btn btn-primary" disabled={saving}>
                  {saving ? t('Creating...') : t('Create & Open')}
                </button>
              </div>
            </form>
          </div>
        </div>
      )}
    </div>
  );
};
