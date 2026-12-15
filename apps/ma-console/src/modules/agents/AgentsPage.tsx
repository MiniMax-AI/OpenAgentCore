import React, { useCallback, useEffect, useRef, useState } from 'react';
import { APIRequestError, type Agent, type AgentMCPServerDef, type AgentSkillRef, type AgentToolConfig, type AgentToolDef, type ModelName, type SkillHead } from '../../core/types';
import { t } from '../../core/i18n';
import { useAuth } from '../auth/AuthContext';

export const AgentsPage: React.FC = () => {
  const { api, config, isAdmin, workspaceEpoch } = useAuth();
  const [agents, setAgents] = useState<Agent[]>([]);
  const [models, setModels] = useState<ModelName[]>([]);
  const [skillsList, setSkillsList] = useState<SkillHead[]>([]);
  const [selectedSkills, setSelectedSkills] = useState<AgentSkillRef[]>([]);
  const listReqRef = useRef(0);
  const workspaceEpochRef = useRef(workspaceEpoch);
  workspaceEpochRef.current = workspaceEpoch;
  const nextRowIdRef = useRef(1);
  const [includeArchived, setIncludeArchived] = useState(false);
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState('');

  const [modalOpen, setModalOpen] = useState(false);
  const [editing, setEditing] = useState<Agent | null>(null);
  const [name, setName] = useState('');
  const [description, setDescription] = useState('');
  const [modelId, setModelId] = useState('default');
  const [harnessId, setHarnessId] = useState('');
  const [systemPrompt, setSystemPrompt] = useState('');
  const [enableToolset, setEnableToolset] = useState(true);
  const [permPolicy, setPermPolicy] = useState<'always_allow' | 'always_ask'>('always_allow');
  const [enableWebFetch, setEnableWebFetch] = useState(false);
  type MCPRowState = {
    id: string;
    origName?: string;
    type: 'url' | 'sse';
    name: string;
    url: string;
    policy: 'always_allow' | 'always_ask';
    hasToolset: boolean;
    toolsetEnabled: boolean;
  };
  const [mcpRows, setMcpRows] = useState<MCPRowState[]>([]);
  const [customToolsJson, setCustomToolsJson] = useState('');
  const [saving, setSaving] = useState(false);
  const [formError, setFormError] = useState('');

  useEffect(() => {
    setModalOpen(false);
    setEditing(null);
    setSelectedSkills([]);
    setEnableWebFetch(false);
    setMcpRows([]);
    setSaving(false);
    setFormError('');
  }, [workspaceEpoch]);

  const load = useCallback(async () => {
    const reqId = ++listReqRef.current;
    setLoading(true);
    setError('');
    try {
      const [agRes, mcRes, skRes] = await Promise.all([
        api.listAgents(includeArchived),
        api.listModels(),
        api.listSkills(),
      ]);
      if (reqId !== listReqRef.current) return;
      setAgents(agRes.data || []);
      setModels(mcRes.data || []);
      setSkillsList(skRes.data || []);
    } catch (err) {
      if (reqId !== listReqRef.current) return;
      setError(err instanceof APIRequestError ? err.message : t('Failed to load agents'));
    } finally {
      if (reqId === listReqRef.current) setLoading(false);
    }
  }, [api, includeArchived, workspaceEpoch]);

  useEffect(() => {
    void load();
  }, [load]);

  const defaultHarness = config.harnesses?.[0]?.id || 'minimax-code';

  const openCreate = () => {
    setEditing(null);
    setName('');
    setDescription('');
    setModelId(models[0]?.model_alias || 'default');
    setHarnessId(defaultHarness);
    setSystemPrompt('You are a helpful coding assistant.');
    setEnableToolset(true);
    setPermPolicy('always_allow');
    setEnableWebFetch(false);
    setMcpRows([]);
    setCustomToolsJson('');
    setSelectedSkills([]);
    setFormError('');
    setModalOpen(true);
  };

  const openEdit = (a: Agent) => {
    setEditing(a);
    setName(a.name);
    setDescription(a.description || '');
    setModelId(typeof a.model === 'string' ? a.model : a.model?.id || 'default');
    setHarnessId(a.harness?.id || defaultHarness);
    setSystemPrompt(a.system || '');
    const toolset = (a.tools || []).find((t) => t.type === 'agent_toolset_20260401');
    setEnableToolset(!!toolset);
    setPermPolicy(toolset?.default_config?.permission_policy?.type === 'always_ask' ? 'always_ask' : 'always_allow');
    const wfCfg = toolset?.configs?.find((c) => c.name === 'web_fetch');
    const toolsetDefaultEnabled = toolset?.default_config?.enabled ?? true;
    setEnableWebFetch(wfCfg?.enabled ?? toolsetDefaultEnabled);
    const mcpToolsets = new Map(
      (a.tools || [])
        .filter((t) => t.type === 'mcp_toolset' && !!t.mcp_server_name)
        .map((t) => [t.mcp_server_name as string, t])
    );
    setMcpRows(
      (a.mcp_servers || []).map((srv) => {
        const mts = mcpToolsets.get(srv.name);
        const pol = mts?.default_config?.permission_policy?.type === 'always_allow' ? 'always_allow' : 'always_ask';
        return {
          id: `mcp-row-${nextRowIdRef.current++}`,
          origName: srv.name,
          type: srv.type === 'sse' ? 'sse' : 'url',
          name: srv.name,
          url: srv.url,
          policy: pol,
          hasToolset: !!mts,
          toolsetEnabled: mts?.default_config?.enabled ?? true,
        };
      })
    );
    const customTools = (a.tools || []).filter((t) => t.type === 'custom');
    setSelectedSkills((a.skills || []).filter((s) => !!s.skill_id));
    setCustomToolsJson(customTools.length > 0 ? JSON.stringify(customTools, null, 2) : '');
    setFormError('');
    setModalOpen(true);
  };

  const submit = async (e: React.FormEvent) => {
    e.preventDefault();
    const epochAtSubmit = workspaceEpochRef.current;
    setSaving(true);
    setFormError('');
    try {
      const existingToolset = editing?.tools?.find((t) => t.type === 'agent_toolset_20260401');
      const existingMCPToolsets = new Map(
        (editing?.tools || [])
          .filter((t) => t.type === 'mcp_toolset' && !!t.mcp_server_name)
          .map((t) => [t.mcp_server_name as string, t])
      );
      const existingMCPServers = new Map(
        (editing?.mcp_servers || []).map((s) => [s.name, s])
      );
      const otherExistingTools = (editing?.tools || []).filter(
        (t) => t.type !== 'agent_toolset_20260401' && t.type !== 'custom' && t.type !== 'mcp_toolset'
      );
      const tools: AgentToolDef[] = [...otherExistingTools];

      const normalizedMCP: AgentMCPServerDef[] = [];
      const seenMcpNames = new Set<string>();
      for (let i = 0; i < mcpRows.length; i += 1) {
        const row = mcpRows[i];
        const srvName = row.name.trim();
        const srvUrl = row.url.trim();
        if (!srvName) {
          throw new Error(t('MCP server #{n}: name is required.', { n: i + 1 }));
        }
        if (srvName.length > 255) {
          throw new Error(t('MCP server #{n}: name must be at most 255 characters.', { n: i + 1 }));
        }
        if (seenMcpNames.has(srvName)) {
          throw new Error(t('Duplicate MCP server name "{name}".', { name: srvName }));
        }
        seenMcpNames.add(srvName);
        let parsedUrl: URL;
        try {
          parsedUrl = new URL(srvUrl);
        } catch {
          throw new Error(t('MCP server "{name}": invalid URL.', { name: srvName }));
        }
        if ((parsedUrl.protocol !== 'http:' && parsedUrl.protocol !== 'https:') || !parsedUrl.hostname) {
          throw new Error(t('MCP server "{name}": URL must use http:// or https://.', { name: srvName }));
        }
        const prevSrv = existingMCPServers.get(row.origName ?? srvName);
        normalizedMCP.push({
          ...(prevSrv || {}),
          type: row.type,
          name: srvName,
          url: srvUrl,
        });
        if (row.hasToolset) {
          const prevMts = existingMCPToolsets.get(row.origName ?? srvName);
          tools.push({
            ...(prevMts || {}),
            type: 'mcp_toolset',
            mcp_server_name: srvName,
            default_config: {
              ...(prevMts?.default_config || {}),
              enabled: row.toolsetEnabled,
              permission_policy: { type: row.policy },
            },
          });
        }
      }

      if (enableToolset) {
        const otherToolsetConfigs = (existingToolset?.configs || []).filter(
          (c) => c.name !== 'web_fetch'
        );
        const prevWf = existingToolset?.configs?.find((c) => c.name === 'web_fetch');
        const nextConfigs: AgentToolConfig[] = [
          ...otherToolsetConfigs,
          { ...(prevWf || {}), name: 'web_fetch', enabled: enableWebFetch },
        ];
        const nextToolset: AgentToolDef = {
          ...(existingToolset || {}),
          type: 'agent_toolset_20260401',
          default_config: {
            ...(existingToolset?.default_config || {}),
            enabled: existingToolset?.default_config?.enabled ?? true,
            permission_policy: { type: permPolicy },
          },
          configs: nextConfigs,
        };
        tools.push(nextToolset);
      }
      if (customToolsJson.trim()) {
        let parsed: unknown;
        try {
          parsed = JSON.parse(customToolsJson);
        } catch {
          throw new Error(t('Custom tools JSON must be a valid JSON array.'));
        }
        if (!Array.isArray(parsed)) {
          throw new Error(t('Custom tools JSON must be an array.'));
        }
        for (let i = 0; i < parsed.length; i += 1) {
          const item = parsed[i];
          if (!item || typeof item !== 'object' || (item as { type?: unknown }).type !== 'custom') {
            throw new Error(t('Custom tool #{n} must be an object with "type": "custom".', { n: i + 1 }));
          }
          tools.push(item as AgentToolDef);
        }
      }

      const resolvedModelId = modelId.trim() || 'default';
      const preservedModel =
        editing && typeof editing.model === 'object' && editing.model !== null && (editing.model.speed || editing.model.effort)
          ? { ...editing.model, id: resolvedModelId }
          : resolvedModelId;

      const payload: Record<string, unknown> = {
        name: name.trim(),
        description: description.trim(),
        model: preservedModel,
        system: systemPrompt,
        mcp_servers: normalizedMCP,
        tools,
        skills: selectedSkills.map((s) => (s.version ? { type: s.type, skill_id: s.skill_id, version: s.version } : { type: s.type, skill_id: s.skill_id })),
      };
      if (harnessId.trim()) {
        const matched = (config.harnesses || []).find((h) => h.id === harnessId.trim());
        payload.harness = matched ? { id: matched.id, version: matched.version } : { id: harnessId.trim() };
      }

      if (editing) {
        payload.version = editing.version;
        await api.updateAgent(editing.id, payload);
      } else {
        await api.createAgent(payload);
      }
      if (workspaceEpochRef.current !== epochAtSubmit) return;
      setModalOpen(false);
      await load();
    } catch (err) {
      if (workspaceEpochRef.current !== epochAtSubmit) return;
      setFormError(err instanceof Error ? err.message : t('Failed to save agent'));
    } finally {
      if (workspaceEpochRef.current === epochAtSubmit) setSaving(false);
    }
  };

  const archive = async (id: string) => {
    try {
      await api.archiveAgent(id);
      await load();
    } catch (err) {
      setError(err instanceof APIRequestError ? err.message : t('Failed to archive agent'));
    }
  };

  return (
    <div>
      <div className="page-header">
        <h1 className="page-title">{t('Agents')}</h1>
        <div className="page-actions">
          <label className="check-row">
            <input
              type="checkbox"
              data-testid="agent-include-archived"
              checked={includeArchived}
              onChange={(e) => setIncludeArchived(e.target.checked)}
            />
            {t('Include archived')}
          </label>
          <button type="button" className="btn" onClick={() => void load()}>{t('Refresh')}</button>
          <button type="button" data-testid="btn-new-agent" className="btn btn-primary" onClick={openCreate}>
            {t('New Agent')}
          </button>
        </div>
      </div>

      {error && <div className="alert alert-error">{error}</div>}

      <div className="table-wrap">
        <table data-testid="agents-table">
          <thead>
            <tr>
              <th>{t('Name')}</th>
              <th>{t('ID')}</th>
              <th>{t('Version')}</th>
              <th>{t('Model')}</th>
              <th>{t('Harness')}</th>
              <th>{t('Tools')}</th>
              <th>{t('Status')}</th>
              <th>{t('Actions')}</th>
            </tr>
          </thead>
          <tbody>
            {loading ? (
              <tr><td colSpan={8} className="empty-state">{t('Loading agents...')}</td></tr>
            ) : agents.length === 0 ? (
              <tr><td colSpan={8} className="empty-state">{t('No agents yet. Create one with New Agent.')}</td></tr>
            ) : (
              agents.map((a) => {
                const mLabel = typeof a.model === 'string' ? a.model : a.model?.id || '—';
                const hLabel = a.harness?.id ? `${a.harness.id}@${a.harness.version || 'latest'}` : t('default');
                return (
                  <tr key={a.id} data-testid={`agent-row-${a.name}`}>
                    <td>
                      <div style={{ fontWeight: 600 }}>{a.name}</div>
                      {a.description && <div style={{ fontSize: 12, color: 'var(--ink-muted)' }}>{a.description}</div>}
                    </td>
                    <td className="mono">{a.id}</td>
                    <td className="mono" data-testid={`agent-version-${a.name}`}>v{a.version}</td>
                    <td className="mono">{mLabel}</td>
                    <td className="mono">{hLabel}</td>
                    <td>
                      {(a.tools || []).length}
                      {(a.mcp_servers || []).length > 0 && (
                        <span className="pill pill-idle" style={{ marginLeft: 6 }}>
                          {(a.mcp_servers || []).length} MCP
                        </span>
                      )}
                    </td>
                    <td>
                      <span className={`pill ${a.archived_at ? 'pill-warn' : 'pill-success'}`}>
                        {a.archived_at ? t('archived') : t('active##in-use')}
                      </span>
                    </td>
                    <td>
                      {!a.archived_at && (
                        <div className="row-gap">
                          <button
                            type="button"
                            data-testid={`btn-edit-agent-${a.name}`}
                            className="btn btn-sm"
                            onClick={() => openEdit(a)}
                          >
                            {t('Edit')}
                          </button>
                          <button
                            type="button"
                            data-testid={`btn-archive-agent-${a.name}`}
                            className="btn btn-sm"
                            onClick={() => void archive(a.id)}
                          >
                            {t('Archive')}
                          </button>
                        </div>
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
          <div className="modal" role="dialog" aria-modal="true" aria-label={editing ? t('Edit Agent') : t('New Agent')}>
            <div className="modal-header">
              <h2 className="modal-title">{editing ? t('Edit {name} (v{version})', { name: editing.name, version: editing.version }) : t('New Agent')}</h2>
              <button type="button" className="btn btn-sm" onClick={() => setModalOpen(false)}>{t('Close')}</button>
            </div>
            {formError && <div className="alert alert-error">{formError}</div>}
            <form onSubmit={submit}>
              <div className="field">
                <label htmlFor="ag-name">{t('Name')}</label>
                <input
                  id="ag-name"
                  data-testid="agent-name"
                  className="input"
                  required
                  placeholder="coding-agent"
                  value={name}
                  onChange={(e) => setName(e.target.value)}
                />
              </div>
              <div className="field">
                <label htmlFor="ag-desc">{t('Description')}</label>
                <input
                  id="ag-desc"
                  className="input"
                  placeholder={t('Optional description')}
                  value={description}
                  onChange={(e) => setDescription(e.target.value)}
                />
              </div>
              <div className="grid-2">
                {isAdmin ? (
                  <div className="field">
                    <label htmlFor="ag-model">{t('Model Alias / ID')}</label>
                    <input
                      id="ag-model"
                      data-testid="agent-model"
                      list="model-alias-list"
                      className="input"
                      required
                      value={modelId}
                      onChange={(e) => setModelId(e.target.value)}
                    />
                    <datalist id="model-alias-list">
                      <option value="default" />
                      {models.map((m) => (
                        <option key={m.model_alias} value={m.model_alias} />
                      ))}
                    </datalist>
                  </div>
                ) : (
                  // A user picks one of the installation's models by name; an agent made
                  // elsewhere keeps the model it has.
                  <div className="field">
                    <label htmlFor="ag-model">{t('Model')}</label>
                    <select id="ag-model" data-testid="agent-model" className="select" required value={modelId} onChange={(e) => setModelId(e.target.value)}>
                      {[...new Set([...(editing ? [modelId] : []), ...models.map((m) => m.model_alias)])].map((alias) => (
                        <option key={alias} value={alias}>{alias}</option>
                      ))}
                    </select>
                    {models.length === 0 && (
                      <p className="field-note">{t('No model is connected yet. Ask the administrator of this installation to connect one.')}</p>
                    )}
                  </div>
                )}
                <div className="field">
                  <label htmlFor="ag-harness">{t('Harness')}</label>
                  <select
                    id="ag-harness"
                    data-testid="agent-harness"
                    className="select"
                    value={harnessId}
                    onChange={(e) => setHarnessId(e.target.value)}
                  >
                    {(config.harnesses || []).map((h) => (
                      <option key={`${h.id}@${h.version}`} value={h.id}>
                        {h.id}@{h.version}
                      </option>
                    ))}
                    {!(config.harnesses || []).some((h) => h.id === harnessId) && harnessId && (
                      <option value={harnessId}>{harnessId}</option>
                    )}
                  </select>
                </div>
              </div>
              <div className="field">
                <label htmlFor="ag-system">{t('System Prompt')}</label>
                <textarea
                  id="ag-system"
                  data-testid="agent-system"
                  className="textarea"
                  value={systemPrompt}
                  onChange={(e) => setSystemPrompt(e.target.value)}
                />
              </div>
              <div className="grid-2">
                <label className="check-row" style={{ marginBottom: 14 }}>
                  <input
                    type="checkbox"
                    data-testid="agent-toolset"
                    checked={enableToolset}
                    onChange={(e) => setEnableToolset(e.target.checked)}
                  />
                  {t('Built-in tools (agent_toolset_20260401)')}
                </label>
                {enableToolset && (
                  <div className="field">
                    <label htmlFor="ag-policy">{t('Tool Permission Policy')}</label>
                    <select
                      id="ag-policy"
                      data-testid="agent-policy"
                      className="select"
                      value={permPolicy}
                      onChange={(e) => setPermPolicy(e.target.value as 'always_allow' | 'always_ask')}
                    >
                      <option value="always_allow">{t('always_allow')}</option>
                      <option value="always_ask">{t('always_ask')}</option>
                    </select>
                  </div>
                )}
              </div>
              {enableToolset && (
                <div className="field">
                  <label>{t('Web Tools')}</label>
                  <div className="row-gap">
                    <label className="check-row">
                      <input
                        type="checkbox"
                        data-testid="agent-web-fetch"
                        checked={enableWebFetch}
                        onChange={(e) => setEnableWebFetch(e.target.checked)}
                      />
                      web_fetch
                    </label>
                  </div>
                </div>
              )}
              <div className="field">
                <div className="row-gap" style={{ justifyContent: 'space-between', marginBottom: 6 }}>
                  <label style={{ marginBottom: 0 }}>{t('Remote MCP Servers')}</label>
                  <button
                    type="button"
                    data-testid="agent-add-mcp"
                    className="btn btn-sm"
                    onClick={() =>
                      setMcpRows((prev) => [
                        ...prev,
                        {
                          id: `mcp-row-${nextRowIdRef.current++}`,
                          type: 'url',
                          name: '',
                          url: '',
                          policy: 'always_ask',
                          hasToolset: true,
                          toolsetEnabled: true,
                        },
                      ])
                    }
                  >
                    {t('+ Add MCP Server')}
                  </button>
                </div>
                {mcpRows.length === 0 ? (
                  <div className="empty-state" style={{ padding: '6px 0', textAlign: 'left' }}>{t('No remote MCP servers configured.')}</div>
                ) : (
                  <div className="col-gap">
                    {mcpRows.map((row, idx) => (
                      <div key={row.id} className="row-gap" style={{ alignItems: 'center' }}>
                        <input
                          type="text"
                          data-testid={`agent-mcp-name-${idx}`}
                          className="input"
                          style={{ flex: '1 1 120px' }}
                          placeholder="server-name"
                          value={row.name}
                          onChange={(e) =>
                            setMcpRows((prev) => prev.map((r) => (r.id === row.id ? { ...r, name: e.target.value } : r)))
                          }
                        />
                        <input
                          type="url"
                          data-testid={`agent-mcp-url-${idx}`}
                          className="input"
                          style={{ flex: '2 1 200px' }}
                          placeholder="https://mcp.example.com/mcp"
                          value={row.url}
                          onChange={(e) =>
                            setMcpRows((prev) => prev.map((r) => (r.id === row.id ? { ...r, url: e.target.value } : r)))
                          }
                        />
                        <select
                          data-testid={`agent-mcp-policy-${idx}`}
                          className="select"
                          style={{ width: 130 }}
                          value={row.policy}
                          onChange={(e) =>
                            setMcpRows((prev) =>
                              prev.map((r) =>
                                r.id === row.id ? { ...r, policy: e.target.value as 'always_allow' | 'always_ask' } : r
                              )
                            )
                          }
                        >
                          <option value="always_ask">{t('always_ask')}</option>
                          <option value="always_allow">{t('always_allow')}</option>
                        </select>
                        <button
                          type="button"
                          data-testid={`agent-mcp-remove-${idx}`}
                          className="btn btn-sm"
                          onClick={() => setMcpRows((prev) => prev.filter((r) => r.id !== row.id))}
                        >
                          {t('Remove')}
                        </button>
                      </div>
                    ))}
                  </div>
                )}
              </div>
              <div className="field">
                <label>{t('Skills (optional)')}</label>
                {skillsList.length === 0 ? (
                  <div className="empty-state" style={{ padding: '8px 0', textAlign: 'left' }}>{t('No skills in this workspace yet. Upload one on the Skills page.')}</div>
                ) : (
                  <div className="col-gap" style={{ maxHeight: 140, overflowY: 'auto', border: '1px solid var(--border)', borderRadius: 6, padding: 8 }}>
                    {skillsList.map((sk) => {
                      const existing = selectedSkills.find((s) => s.skill_id === sk.id);
                      const checked = !!existing;
                      return (
                        <label key={sk.id} className="check-row">
                          <input
                            type="checkbox"
                            data-testid={`agent-skill-${sk.id}`}
                            checked={checked}
                            onChange={(e) => {
                              setSelectedSkills((prev) =>
                                e.target.checked
                                  ? [...prev, { type: 'custom', skill_id: sk.id }]
                                  : prev.filter((x) => x.skill_id !== sk.id)
                              );
                            }}
                          />
                          <span>
                            {sk.display_name}{' '}
                            <span className="mono">
                              ({sk.name || sk.id} {existing?.version ? t('pinned v{version}', { version: existing.version }) : t('latest v{version}', { version: sk.latest_version_id })})
                            </span>
                          </span>
                        </label>
                      );
                    })}
                  </div>
                )}
              </div>
              <div className="field">
                <label htmlFor="ag-custom-tools">{t('Custom Tools JSON (optional array)')}</label>
                <textarea
                  id="ag-custom-tools"
                  className="textarea mono"
                  placeholder='[{"type":"custom","name":"lookup","description":"...","input_schema":{"type":"object"}}]'
                  value={customToolsJson}
                  onChange={(e) => setCustomToolsJson(e.target.value)}
                />
              </div>
              <div className="modal-footer">
                <button type="button" className="btn" onClick={() => setModalOpen(false)}>{t('Cancel')}</button>
                <button type="submit" data-testid="agent-submit" className="btn btn-primary" disabled={saving}>
                  {saving ? t('Saving...') : editing ? t('Save New Version') : t('Create Agent')}
                </button>
              </div>
            </form>
          </div>
        </div>
      )}
    </div>
  );
};
