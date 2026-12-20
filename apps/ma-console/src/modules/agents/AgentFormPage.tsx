import React, { useEffect, useRef, useState } from 'react';
import { type Agent, type AgentMCPServerDef, type AgentSkillRef, type AgentToolConfig, type AgentToolDef, type HarnessList, type ModelName, type SkillHead } from '../../core/types';
import { t } from '../../core/i18n';
import { mcpEnabled, supportsToolPolicy } from './toolPolicy';
import { useAuth } from '../auth/AuthContext';
import { IdChip, Switch } from '../ui/controls';
import { AddButton, FormCard, FormEmpty, FormPage, FormPart, FormRow } from '../ui/forms';
import { Icon } from '../ui/icons';
import { useLeaveOnSpaceChange, useLoad } from '../ui/useLoad';

/** Create an agent, or save a new version of one: a page of numbered cards. */
export const AgentFormPage: React.FC<{ agentId?: string; navigate: (subpath: string, replace?: boolean) => void }> = ({ agentId, navigate }) => {
  const { api, workspaceEpoch } = useAuth();
  const workspaceEpochRef = useRef(workspaceEpoch);
  workspaceEpochRef.current = workspaceEpoch;
  const nextRowIdRef = useRef(1);
  useLeaveOnSpaceChange(navigate, '/agents');
  const back = agentId ? `/agents/${encodeURIComponent(agentId)}` : '/agents';

  const [selectedSkills, setSelectedSkills] = useState<AgentSkillRef[]>([]);
  const [name, setName] = useState('');
  const [description, setDescription] = useState('');
  const [modelId, setModelId] = useState('');
  // The harness as "", "id" or "id@version"; sent only once it is changed here.
  const [harness, setHarness] = useState('');
  const [harnessChanged, setHarnessChanged] = useState(false);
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
    enabled: boolean;
    policy: 'always_allow' | 'always_ask';
  };
  const [mcpRows, setMcpRows] = useState<MCPRowState[]>([]);
  const [customToolsJson, setCustomToolsJson] = useState('');
  const [saving, setSaving] = useState(false);
  const [formError, setFormError] = useState('');

  // The form takes the agent's current settings.
  const fill = (a: Agent) => {
    setName(a.name);
    setDescription(a.description || '');
    setModelId(typeof a.model === 'string' ? a.model : a.model?.id || '');
    setHarness(a.harness ? [a.harness.id, a.harness.version].filter(Boolean).join('@') : '');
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
        return {
          id: `mcp-row-${nextRowIdRef.current++}`,
          origName: srv.name,
          type: srv.type === 'sse' ? 'sse' : 'url',
          name: srv.name,
          url: srv.url,
          enabled: mcpEnabled(mts),
          policy: mts?.default_config?.permission_policy?.type ?? 'always_ask',
        };
      })
    );
    const customTools = (a.tools || []).filter((t) => t.type === 'custom');
    setSelectedSkills((a.skills || []).filter((s) => !!s.skill_id));
    setCustomToolsJson(customTools.length > 0 ? JSON.stringify(customTools, null, 2) : '');
  };


  // What the form offers, and when editing, the agent as it is now.
  const { data: loaded, error: loadError } = useLoad(
    async () => {
      const [mcRes, skRes, harnesses, agent] = await Promise.all([
        api.listModels(),
        api.listSkills(),
        api.listHarnesses().catch((): HarnessList => ({ data: [], default_harness: null })),
        agentId ? api.getAgent(agentId) : Promise.resolve(null),
      ]);
      return { models: (mcRes.data || []) as ModelName[], skills: (skRes.data || []) as SkillHead[], harnesses, agent };
    },
    t('Failed to load agents'),
    [api, agentId],
  );
  const models = loaded?.models || [];
  const skillsList = loaded?.skills || [];
  const editing = loaded?.agent || null;
  // What the harness list offers: the default, each harness at its default version, and
  // each version; and what the agent names now, should it be gone.
  const builds = (loaded?.harnesses.data || []).filter((h) => h.status === 'available');
  const def = loaded?.harnesses.default_harness;
  const showPolicy = supportsToolPolicy(loaded?.harnesses, harness);
  const harnessOptions: { value: string; label: string }[] = [
    { value: '', label: def ? t('Default ({name})', { name: [def.id, def.version].filter(Boolean).join('@') }) : t('Default') },
  ];
  for (const id of new Set(builds.map((h) => h.id))) {
    // The id alone runs with its default version, so it is offered when that one can run.
    const current = builds.find((h) => h.id === id && h.default);
    if (current) harnessOptions.push({ value: id, label: t('{id} (now {version})', { id, version: current.version }) });
    for (const h of builds.filter((b) => b.id === id)) harnessOptions.push({ value: `${id}@${h.version}`, label: `${id}@${h.version}` });
  }
  if (!harnessOptions.some((o) => o.value === harness)) {
    harnessOptions.push({ value: harness, label: t('{name} (not available)', { name: harness }) });
  }
  useEffect(() => {
    if (!loaded) return;
    if (loaded.agent) {
      fill(loaded.agent);
    } else {
      setModelId(loaded.models[0]?.model_alias || '');
    }
  }, [loaded]);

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
        const prevMts = existingMCPToolsets.get(row.origName ?? srvName);
        // Preserve a server that only exposes selected tools. Turning it off
        // must also turn off its explicit per-tool grants.
        const enableAll = row.enabled && (!mcpEnabled(prevMts) || prevMts?.default_config?.enabled !== false);
        tools.push({
          ...(prevMts || {}),
          type: 'mcp_toolset',
          mcp_server_name: srvName,
          ...(!row.enabled && prevMts?.configs ? {
            configs: prevMts.configs.map((c) => c.enabled ? { ...c, enabled: false } : c),
          } : {}),
          default_config: {
            ...(prevMts?.default_config || {}),
            enabled: enableAll,
            ...(showPolicy && row.enabled ? { permission_policy: { type: row.policy } } : {}),
          },
        });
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
            ...(showPolicy ? { permission_policy: { type: permPolicy } } : {}),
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

      const resolvedModelId = modelId.trim();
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
      if (harnessChanged) {
        const at = harness.indexOf('@');
        const [id, version] = at < 0 ? [harness, ''] : [harness.slice(0, at), harness.slice(at + 1)];
        payload.harness = id ? (version ? { id, version } : { id }) : null;
      }

      if (editing) {
        payload.version = editing.version;
        await api.updateAgent(editing.id, payload);
      } else {
        await api.createAgent(payload);
      }
      if (workspaceEpochRef.current !== epochAtSubmit) return;
      navigate(back);
    } catch (err) {
      if (workspaceEpochRef.current !== epochAtSubmit) return;
      setFormError(err instanceof Error ? err.message : t('Failed to save agent'));
    } finally {
      if (workspaceEpochRef.current === epochAtSubmit) setSaving(false);
    }
  };


  if (!loaded) {
    return loadError ? <div className="alert alert-error">{loadError}</div> : <div className="empty-state">{t('Loading...')}</div>;
  }

  return (
    <FormPage
      title={editing ? t('Edit {name} (v{version})', { name: editing.name, version: editing.version }) : t('New Agent')}
      under={editing && <IdChip id={editing.id} />}
      onCancel={() => navigate(back)}
      onSubmit={submit}
      submitLabel={saving ? t('Saving...') : editing ? t('Save New Version') : t('Create')}
      submitTestId="agent-submit"
      busy={saving}
      error={formError}
    >
      <FormCard n={1} title={t('Basic info')}>
        <FormRow label={t('Name')} htmlFor="ag-name" required>
          <input id="ag-name" data-testid="agent-name" className="input" required value={name} onChange={(e) => setName(e.target.value)} />
        </FormRow>
        <FormRow label={t('Description')} htmlFor="ag-desc">
          <textarea id="ag-desc" data-testid="agent-desc" className="textarea" style={{ minHeight: 56 }} value={description} onChange={(e) => setDescription(e.target.value)} />
        </FormRow>
        <FormRow label={t('Model')} htmlFor="ag-model" required>
          <input
            id="ag-model"
            data-testid="agent-model"
            list="model-alias-list"
            className="input"
            style={{ maxWidth: 320 }}
            required
            value={modelId}
            onChange={(e) => setModelId(e.target.value)}
          />
          <datalist id="model-alias-list">
            {models.map((m) => (
              <option key={m.model_alias} value={m.model_alias} />
            ))}
          </datalist>
        </FormRow>
        <FormRow label={t('Harness')} htmlFor="ag-harness">
          <select
            id="ag-harness"
            data-testid="agent-harness"
            className="select"
            style={{ maxWidth: 320 }}
            value={harness}
            onChange={(e) => {
              setHarness(e.target.value);
              setHarnessChanged(true);
            }}
          >
            {harnessOptions.map((o) => (
              <option key={o.value} value={o.value}>
                {o.label}
              </option>
            ))}
          </select>
        </FormRow>
        <FormRow label={t('System Prompt')} htmlFor="ag-system">
          <textarea
            id="ag-system"
            data-testid="agent-system"
            className="textarea mono"
            style={{ minHeight: 120 }}
            value={systemPrompt}
            onChange={(e) => setSystemPrompt(e.target.value)}
          />
        </FormRow>
      </FormCard>

      <FormCard n={2} title={t('Tools')}>
        <FormRow label={t('Built-in tools')} htmlFor="ag-toolset">
          <Switch id="ag-toolset" testId="agent-toolset" checked={enableToolset} onChange={setEnableToolset} />
        </FormRow>
        {enableToolset && showPolicy && (
          <FormRow label={t('Tool permission')} htmlFor="ag-policy">
            <select
              id="ag-policy"
              data-testid="agent-policy"
              className="select"
              style={{ maxWidth: 320 }}
              value={permPolicy}
              onChange={(e) => setPermPolicy(e.target.value as 'always_allow' | 'always_ask')}
            >
              <option value="always_allow">{t('always_allow')}</option>
              <option value="always_ask">{t('always_ask')}</option>
            </select>
          </FormRow>
        )}
        {enableToolset && (
          <FormRow label={<span className="mono">web_fetch</span>} htmlFor="ag-web-fetch">
            <Switch id="ag-web-fetch" testId="agent-web-fetch" checked={enableWebFetch} onChange={setEnableWebFetch} />
          </FormRow>
        )}
        <FormPart title={t('MCP servers')}>
          {mcpRows.length > 0 && (
            <div className="form-list">
              {mcpRows.map((row, idx) => (
                <div key={row.id} className="form-list-row">
                  <input
                    type="text"
                    data-testid={`agent-mcp-name-${idx}`}
                    className="input"
                    aria-label={t('Name')}
                    placeholder="server-name"
                    value={row.name}
                    onChange={(e) => setMcpRows((prev) => prev.map((r) => (r.id === row.id ? { ...r, name: e.target.value } : r)))}
                  />
                  <input
                    type="url"
                    data-testid={`agent-mcp-url-${idx}`}
                    className="input"
                    style={{ flexGrow: 2 }}
                    aria-label="URL"
                    placeholder="https://mcp.example.com/mcp"
                    value={row.url}
                    onChange={(e) => setMcpRows((prev) => prev.map((r) => (r.id === row.id ? { ...r, url: e.target.value } : r)))}
                  />
                  {showPolicy ? (
                    <select
                      data-testid={`agent-mcp-policy-${idx}`}
                      className="select"
                      style={{ flex: '0 1 150px' }}
                      aria-label={t('Tool permission')}
                      value={row.enabled ? row.policy : 'off'}
                      onChange={(e) => {
                        const value = e.target.value;
                        const policy = value === 'always_ask' || value === 'always_allow' ? value : row.policy;
                        setMcpRows((prev) => prev.map((r) => r.id === row.id ? { ...r, enabled: value !== 'off', policy } : r));
                      }}
                    >
                      <option value="always_ask">{t('always_ask')}</option>
                      <option value="always_allow">{t('always_allow')}</option>
                      <option value="off">{t('disabled')}</option>
                    </select>
                  ) : (
                    <input
                      type="checkbox"
                      role="switch"
                      className="switch"
                      aria-label={row.name || t('MCP servers')}
                      data-testid={`agent-mcp-enabled-${idx}`}
                      checked={row.enabled}
                      onChange={(e) => {
                        const enabled = e.target.checked;
                        setMcpRows((prev) => prev.map((r) => r.id === row.id ? { ...r, enabled } : r));
                      }}
                    />
                  )}
                  <button
                    type="button"
                    data-testid={`agent-mcp-remove-${idx}`}
                    className="icon-btn is-danger"
                    aria-label={t('Remove')}
                    title={t('Remove')}
                    onClick={() => setMcpRows((prev) => prev.filter((r) => r.id !== row.id))}
                  >
                    <Icon name="trash" />
                  </button>
                </div>
              ))}
            </div>
          )}
          <div>
            <AddButton
              testId="agent-add-mcp"
              label={t('Add')}
              onClick={() =>
                setMcpRows((prev) => [
                  ...prev,
                  { id: `mcp-row-${nextRowIdRef.current++}`, type: 'url', name: '', url: '', enabled: true, policy: 'always_ask' },
                ])
              }
            />
          </div>
        </FormPart>
        <FormPart title={t('Custom Tools JSON (optional array)')}>
          <textarea
            id="ag-custom-tools"
            data-testid="agent-custom-tools"
            aria-label={t('Custom Tools JSON (optional array)')}
            className="textarea mono"
            placeholder='[{"type":"custom","name":"lookup","description":"...","input_schema":{"type":"object"}}]'
            value={customToolsJson}
            onChange={(e) => setCustomToolsJson(e.target.value)}
          />
        </FormPart>
      </FormCard>

      <FormCard n={3} title={t('Skills')}>
        {skillsList.length === 0 ? (
          <FormEmpty>{t('No skills yet.')}</FormEmpty>
        ) : (
          <div className="form-list">
            {skillsList.map((sk) => {
              const existing = selectedSkills.find((s) => s.skill_id === sk.id);
              return (
                <label key={sk.id} className="form-list-row check-row">
                  <input
                    type="checkbox"
                    data-testid={`agent-skill-${sk.id}`}
                    checked={!!existing}
                    onChange={(e) => {
                      setSelectedSkills((prev) => (e.target.checked ? [...prev, { type: 'custom', skill_id: sk.id }] : prev.filter((x) => x.skill_id !== sk.id)));
                    }}
                  />
                  <span style={{ color: 'var(--ink)' }}>{sk.display_name}</span>
                  <span className="mono">
                    {sk.name || sk.id} {existing?.version ? t('pinned v{version}', { version: existing.version }) : t('latest v{version}', { version: sk.latest_version_id })}
                  </span>
                </label>
              );
            })}
          </div>
        )}
      </FormCard>
    </FormPage>
  );
};
