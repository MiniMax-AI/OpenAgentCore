import React, { useRef, useState } from 'react';
import { t } from '../../core/i18n';
import { APIRequestError, type BudgetLimit } from '../../core/types';
import { useAuth } from '../auth/AuthContext';
import { FormCard, FormPage, FormPart, FormRow } from '../ui/forms';
import { useLeaveOnSpaceChange, useLoad } from '../ui/useLoad';

/** Start a session: who runs it and where, then what it may spend and reach. */
export const SessionFormPage: React.FC<{ navigate: (subpath: string, replace?: boolean) => void }> = ({ navigate }) => {
  const { api, workspaceEpoch } = useAuth();
  const epochRef = useRef(workspaceEpoch);
  epochRef.current = workspaceEpoch;
  useLeaveOnSpaceChange(navigate, '/sessions');

  const [selectedFiles, setSelectedFiles] = useState<Record<string, { selected: boolean; mountPath: string }>>({});
  const [selectedMemoryStores, setSelectedMemoryStores] = useState<Record<string, { selected: boolean; access: 'read_write' | 'read_only'; instructions: string }>>({});
  const [selectedVaults, setSelectedVaults] = useState<string[]>([]);
  const [gitRepoUrl, setGitRepoUrl] = useState('');
  const [gitRepoMount, setGitRepoMount] = useState('');
  const [gitRepoBranch, setGitRepoBranch] = useState('');
  const [gitRepoToken, setGitRepoToken] = useState('');
  // Until one is chosen, the first agent and the first environment stand selected.
  const [pickedAgent, setAgentId] = useState<string | null>(null);
  const [pickedEnv, setEnvId] = useState<string | null>(null);
  const [modelAlias, setModelAlias] = useState('');
  const [title, setTitle] = useState('');
  const [parentSessionId, setParentSessionId] = useState('');
  const [budgetTokens, setBudgetTokens] = useState('');
  const [budgetSeconds, setBudgetSeconds] = useState('');
  const [budgetUsd, setBudgetUsd] = useState('');
  const [saving, setSaving] = useState(false);
  const [formError, setFormError] = useState('');

  const { data: offered, error: loadError } = useLoad(
    async () => {
      const [aRes, eRes, mRes, fRes, vRes, msRes] = await Promise.all([
        api.listAgents(false),
        api.listEnvironments(false),
        api.listModels(),
        api.listFiles(),
        api.listVaults(false),
        api.listMemoryStores(false, 100),
      ]);
      return { agents: aRes.data || [], envs: eRes.data || [], models: mRes.data || [], files: fRes.data || [], vaults: vRes.data || [], memoryStores: msRes.data || [] };
    },
    t('Failed to load sessions'),
    [api],
  );
  if (!offered) {
    return loadError ? <div className="alert alert-error">{loadError}</div> : <div className="empty-state">{t('Loading...')}</div>;
  }
  const { agents, envs, models, files, vaults, memoryStores } = offered;
  const agentId = pickedAgent ?? agents[0]?.id ?? '';
  const envId = pickedEnv ?? envs[0]?.id ?? '';
  // A cost budget is counted at the price of the model the session will run with.
  const agentModel = agents.find((a) => a.id === agentId)?.model;
  const sessionModel = modelAlias || (typeof agentModel === 'string' ? agentModel : agentModel?.id) || '';
  const priced = !!models.find((m) => m.model_alias === sessionModel)?.info?.cost;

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
      const usdStr = priced ? budgetUsd.trim() : '';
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

  return (
    <FormPage
      title={t('New Session')}
      onCancel={() => navigate('/sessions')}
      onSubmit={submit}
      submitLabel={saving ? t('Creating...') : t('Create & Open')}
      submitTestId="session-submit"
      busy={saving}
      error={formError}
    >
      <FormCard n={1} title={t('Basic info')}>
        <FormRow label={t('Agent')} htmlFor="sess-agent" required>
          <select id="sess-agent" data-testid="session-agent" className="select" required value={agentId} onChange={(e) => setAgentId(e.target.value)}>
            <option value="" disabled />
            {agents.map((a) => (
              <option key={a.id} value={a.id}>{a.name} ({a.id} v{a.version})</option>
            ))}
          </select>
        </FormRow>
        <FormRow label={t('Environment')} htmlFor="sess-env" required>
          <select id="sess-env" data-testid="session-env" className="select" required value={envId} onChange={(e) => setEnvId(e.target.value)}>
            <option value="" disabled />
            {envs.map((env) => (
              <option key={env.id} value={env.id}>{env.name} ({env.id})</option>
            ))}
          </select>
        </FormRow>
        <FormRow label={t('Title')} htmlFor="sess-title">
          <input id="sess-title" data-testid="session-title" className="input" value={title} onChange={(e) => setTitle(e.target.value)} />
        </FormRow>
        <FormRow label={t('Model (optional)')} htmlFor="sess-model">
          <select id="sess-model" data-testid="session-model-alias" className="select" style={{ maxWidth: 320 }} value={modelAlias} onChange={(e) => setModelAlias(e.target.value)}>
            <option value="">{t('Agent default')}</option>
            {models.map((m) => (
              <option key={m.model_alias} value={m.model_alias}>{m.model_alias}</option>
            ))}
          </select>
        </FormRow>
        <FormRow label={t('Parent Session ID (optional)')} htmlFor="sess-parent">
          <input id="sess-parent" data-testid="session-parent-id" className="input mono" value={parentSessionId} onChange={(e) => setParentSessionId(e.target.value)} />
        </FormRow>
      </FormCard>

      <FormCard n={2} title={t('Limits & access')}>
        <FormPart title={t('Budget Limit (optional; cannot be added later)')}>
          <div className="form-inline">
            <input data-testid="session-budget-tokens" className="input" type="number" min="1" placeholder="max_tokens" aria-label="max_tokens" value={budgetTokens} onChange={(e) => setBudgetTokens(e.target.value)} />
            <input data-testid="session-budget-seconds" className="input" type="number" min="0" step="any" placeholder="max_active_seconds" aria-label="max_active_seconds" value={budgetSeconds} onChange={(e) => setBudgetSeconds(e.target.value)} />
            <input data-testid="session-budget-usd" className="input" type="number" min="0" step="any" placeholder={t('max USD')} aria-label={t('max USD')} disabled={!priced} value={priced ? budgetUsd : ''} onChange={(e) => setBudgetUsd(e.target.value)} />
          </div>
        </FormPart>
        {vaults.length > 0 && (
          <FormPart title={t('Vaults (optional)')}>
            <div className="form-list">
            {vaults.map((v) => (
              <label key={v.id} className="form-list-row check-row">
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
          </FormPart>
        )}
        {memoryStores.length > 0 && (
          <FormPart title={t('Mount Memory Stores into /mnt/memory/')}>
            <div className="form-list">
            {memoryStores.map((ms) => {
              const entry = selectedMemoryStores[ms.id] || { selected: false, access: 'read_write' as const, instructions: '' };
              return (
                <div key={ms.id} className="form-list-row">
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
                    <>
                      <select
                        data-testid={`session-memory-access-${ms.id}`}
                        className="select"
                        style={{ flex: '0 1 140px' }}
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
                    </>
                  )}
                </div>
              );
            })}
            </div>
          </FormPart>
        )}
        <FormPart title={t('Clone GitHub Repository into /workspace/ (optional)')}>
          <input data-testid="session-git-url" className="input mono" placeholder="https://github.com/org/repo" aria-label="URL" value={gitRepoUrl} onChange={(e) => setGitRepoUrl(e.target.value)} />
          <div className="form-inline">
            <input data-testid="session-git-mount" className="input mono" placeholder={t('/workspace/repo (optional)')} aria-label={t('/workspace/repo (optional)')} value={gitRepoMount} onChange={(e) => setGitRepoMount(e.target.value)} />
            <input data-testid="session-git-branch" className="input mono" placeholder={t('branch (optional)')} aria-label={t('branch (optional)')} value={gitRepoBranch} onChange={(e) => setGitRepoBranch(e.target.value)} />
          </div>
          <input
            type="password"
            autoComplete="new-password"
            data-testid="session-git-token"
            className="input mono"
            placeholder={t('authorization_token (optional; encrypted at rest)')}
            aria-label={t('authorization_token (optional; encrypted at rest)')}
            value={gitRepoToken}
            onChange={(e) => setGitRepoToken(e.target.value)}
          />
        </FormPart>
        {files.length > 0 && (
          <FormPart title={t('Mount Files into /mnt/session/uploads/')}>
            <div className="form-list">
            {files.map((f) => {
              const entry = selectedFiles[f.id] || { selected: false, mountPath: `/mnt/session/uploads/${f.id}-${f.filename}` };
              return (
                <div key={f.id} className="form-list-row">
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
                  aria-label={t('Mount Files into /mnt/session/uploads/')}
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
          </FormPart>
        )}
      </FormCard>
    </FormPage>
  );
};
