import React, { useState } from 'react';
import { APIRequestError, type Agent, type SkillHead } from '../../core/types';
import { t } from '../../core/i18n';
import { useAuth } from '../auth/AuthContext';
import { SaveTemplateDialog } from '../templates/SaveTemplateDialog';
import { IdChip, PageHead, Pair, Pairs, Panel, Tabs } from '../ui/controls';
import { Icon } from '../ui/icons';
import { useLeaveOnSpaceChange, useLoad } from '../ui/useLoad';
import { hasSelectedTools, supportsToolPolicy } from './toolPolicy';
import { AgentCredentials } from './AgentCredentials';

const POLICY_LABEL: Record<string, string> = { always_allow: t('always_allow'), always_ask: t('always_ask') };

const modelOf = (a: Agent): string => (typeof a.model === 'string' ? a.model : a.model?.id || '—');
const harnessOf = (a: Agent): string => [a.harness?.id, a.harness?.version].filter(Boolean).join('@');

/** One agent: what it is set to, the versions it has had, and the object as the API returns it. */
export const AgentDetailPage: React.FC<{ agentId: string; navigate: (subpath: string, replace?: boolean) => void }> = ({ agentId, navigate }) => {
  const { api, canEdit } = useAuth();
  const [tab, setTab] = useState<'overview' | 'versions' | 'json'>('overview');
  const [actionError, setActionError] = useState('');
  const [saving, setSaving] = useState(false);
  useLeaveOnSpaceChange(navigate, '/agents');

  const { data, setData, error, reload } = useLoad(
    async () => {
      const [agent, versions, harnesses, skills] = await Promise.all([
        api.getAgent(agentId),
        api.listAgentVersions(agentId),
        api.listHarnesses().catch(() => undefined),
        api.listSkills().catch(() => ({ data: [] as SkillHead[] })),
      ]);
      return { agent, harnesses, versions: versions.data || [], skills: skills.data || [] };
    },
    t('Failed to load agents'),
    [api, agentId],
  );

  if (!data) {
    return (
      <div>
        <PageHead title={t('Agents')} onBack={() => navigate('/agents')} />
        {error ? <div className="alert alert-error">{error}</div> : <div className="empty-state">{t('Loading...')}</div>}
      </div>
    );
  }
  const { agent, versions, skills } = data;

  const archive = async () => {
    setActionError('');
    try {
      const archived = await api.archiveAgent(agent.id);
      setData({ ...data, agent: archived });
    } catch (err) {
      setActionError(err instanceof APIRequestError ? err.message : t('Failed to archive agent'));
    }
  };

  const showPolicy = supportsToolPolicy(data.harnesses, harnessOf(agent));
  const tools = agent.tools || [];
  const toolset = tools.find((x) => x.type === 'agent_toolset_20260401');
  const customTools = tools.filter((x) => x.type === 'custom');
  const mcpToolsets = new Map(tools.filter((x) => x.type === 'mcp_toolset' && !!x.mcp_server_name).map((x) => [x.mcp_server_name as string, x]));
  const servers = agent.mcp_servers || [];
  const attached = (agent.skills || []).filter((s) => !!s.skill_id);

  return (
    <div data-testid="agent-detail">
      <PageHead
        title={agent.name}
        onBack={() => navigate('/agents')}
        under={
          <>
            <IdChip id={agent.id} />
            <span className="badge is-mono" data-testid="agent-detail-version">v{agent.version}</span>
            <span className={`pill ${agent.archived_at ? 'pill-warn' : 'pill-success'}`}>{agent.archived_at ? t('archived') : t('active##in-use')}</span>
          </>
        }
      >
        {!agent.archived_at && (
          <>
            {canEdit && (
              <button type="button" className="btn" data-testid="btn-edit-agent" onClick={() => navigate(`/agents/${agent.id}/edit`)}>
                <Icon name="pencil" />
                {t('Edit')}
              </button>
            )}
            {canEdit && (
              <button type="button" className="btn" data-testid="btn-save-template" onClick={() => setSaving(true)}>
                <Icon name="layers" />
                {t('Save as template')}
              </button>
            )}
            <button type="button" className="btn" data-testid="btn-archive-agent" onClick={() => void archive()}>
              <Icon name="archive" />
              {t('Archive')}
            </button>
          </>
        )}
      </PageHead>

      {actionError && <div className="alert alert-error">{actionError}</div>}
      {saving && <SaveTemplateDialog agentId={agent.id} onClose={() => setSaving(false)} onSaved={(tpl) => navigate(`/templates/${tpl.id}`)} />}

      <div className="detail-tabs">
        <Tabs
          value={tab}
          onChange={setTab}
          tabs={[
            { id: 'overview', label: t('Overview'), testId: 'agent-tab-overview' },
            { id: 'versions', label: t('Versions ({n})', { n: versions.length }), testId: 'agent-tab-versions' },
            { id: 'json', label: 'JSON', testId: 'agent-tab-json' },
          ]}
        />
      </div>

      {tab === 'overview' && (
        <>
          <Panel title={t('Basic info')}>
            <Pairs>
              <Pair label={t('Name')} testId="agent-detail-name">{agent.name}</Pair>
              <Pair label={t('Model')} testId="agent-detail-model"><span className="mono">{modelOf(agent)}</span></Pair>
              {agent.fallback_model?.id && <Pair label={t('Fallback model')} testId="agent-detail-fallback-model"><span className="mono">{agent.fallback_model.id}</span></Pair>}
              <Pair label={t('Harness')}><span className="mono">{harnessOf(agent) || t('Default')}</span></Pair>
              <Pair label={t('Version')}><span className="mono">v{agent.version}</span></Pair>
              {agent.description && <Pair label={t('Description')} wide>{agent.description}</Pair>}
              <Pair label={t('Created')}>{new Date(agent.created_at).toLocaleString()}</Pair>
              <Pair label={t('Updated')}>{new Date(agent.updated_at).toLocaleString()}</Pair>
            </Pairs>
          </Panel>

          {agent.system && (
            <Panel title={t('System Prompt')}>
              <pre className="text-block" data-testid="agent-detail-system">{agent.system}</pre>
            </Panel>
          )}

          {(toolset || customTools.length > 0) && (
            <Panel title={t('Tools')} testId="agent-detail-tools">
              <ul className="fact-list">
                {toolset && (
                  <li data-testid="agent-detail-toolset">
                    <span className="fact-main">{t('Built-in tools')}</span>
                    {showPolicy && (
                      <span className="badge" data-testid="agent-detail-policy">
                        {POLICY_LABEL[toolset.default_config?.permission_policy?.type || 'always_allow']}
                      </span>
                    )}
                  </li>
                )}
                {(toolset?.configs || []).map((c) => (
                  <li key={c.name}>
                    <span className="fact-main mono">{c.name}</span>
                    <span className="badge">{c.enabled === false ? t('disabled') : t('enabled')}</span>
                  </li>
                ))}
                {customTools.map((c) => (
                  <li key={c.name}>
                    <span className="fact-main">
                      <span className="mono">{c.name}</span>
                      {c.description && <span className="cell-sub">{c.description}</span>}
                    </span>
                    <span className="badge">{t('custom')}</span>
                  </li>
                ))}
              </ul>
            </Panel>
          )}

          {servers.length > 0 && (
            <Panel title={t('MCP servers')} testId="agent-detail-mcp">
              <ul className="fact-list">
                {servers.map((srv) => {
                  // A server's tools are the agent's through its mcp_toolset entry.
                  const set = mcpToolsets.get(srv.name);
                  const defaultOff = !set || set.default_config?.enabled === false;
                  return (
                    <li key={srv.name}>
                      <span className="fact-main">
                        {srv.name}
                        <span className="mono cell-sub">{srv.url}</span>
                      </span>
                      {(defaultOff ? !hasSelectedTools(set) : showPolicy) && (
                        <span className="badge">{defaultOff ? t('disabled') : POLICY_LABEL[set?.default_config?.permission_policy?.type || 'always_ask']}</span>
                      )}
                    </li>
                  );
                })}
              </ul>
            </Panel>
          )}

          <AgentCredentials agent={agent} onChange={reload} navigate={navigate} />

          {attached.length > 0 && (
            <Panel title={t('Skills')} testId="agent-detail-skills">
              <ul className="fact-list">
                {attached.map((s) => {
                  const head = skills.find((k) => k.id === s.skill_id);
                  return (
                    <li key={s.skill_id}>
                      <span className="fact-main">
                        {head ? (
                          <button type="button" className="text-link" onClick={() => navigate(`/skills/${s.skill_id}`)}>{head.display_name}</button>
                        ) : (
                          <span className="mono">{s.skill_id}</span>
                        )}
                      </span>
                      <span className="badge is-mono">
                        {s.version ? t('pinned v{version}', { version: s.version }) : head ? t('latest v{version}', { version: head.latest_version_id }) : s.type}
                      </span>
                    </li>
                  );
                })}
              </ul>
            </Panel>
          )}
        </>
      )}

      {tab === 'versions' && (
        <div className="table-wrap">
          <table data-testid="agent-versions-table">
            <thead>
              <tr>
                <th>{t('Version')}</th>
                <th>{t('Name')}</th>
                <th>{t('Model')}</th>
                <th>{t('Tools')}</th>
                <th>{t('Updated')}</th>
              </tr>
            </thead>
            <tbody>
              {versions.map((v) => (
                <tr key={v.version} data-testid={`agent-version-row-${v.version}`}>
                  <td>
                    <span className="badge is-mono">v{v.version}</span>
                    {v.version === agent.version && <span className="badge is-accent" style={{ marginLeft: 6 }}>{t('current')}</span>}
                  </td>
                  <td>{v.name}</td>
                  <td className="mono">{modelOf(v)}</td>
                  <td>{(v.tools || []).length}</td>
                  <td>{new Date(v.updated_at).toLocaleString()}</td>
                </tr>
              ))}
            </tbody>
          </table>
        </div>
      )}

      {tab === 'json' && (
        <Panel title="JSON">
          <pre className="text-block is-tall" data-testid="agent-detail-json">{JSON.stringify(agent, null, 2)}</pre>
        </Panel>
      )}
    </div>
  );
};
