import React, { useState } from 'react';
import { APIRequestError, type Template, type TemplateUsed } from '../../core/types';
import { t } from '../../core/i18n';
import { AgentCredentials } from '../agents/AgentCredentials';
import { useAuth } from '../auth/AuthContext';
import { SoftwarePanel } from '../environments/SoftwarePanel';
import { IdChip, PageHead, Pair, Pairs, Panel, Tabs, copyText } from '../ui/controls';
import { Icon } from '../ui/icons';
import { useLeaveOnSpaceChange, useLoad } from '../ui/useLoad';

const BUILD_STATUS_LABEL: Record<string, string> = { waiting: t('waiting'), building: t('building'), ready: t('ready'), error: t('error') };
const SKILL_ACTION_LABEL: Record<string, string> = { created: t('created##skill'), reused: t('reused'), new_version: t('new version') };

/** The document of a template: the template without what the server says of it. This is what export writes and import reads. */
function documentOf(tpl: Template): string {
  const { type: _type, id: _id, version: _version, published: _published, created_at: _created, updated_at: _updated, ...doc } = tpl;
  return JSON.stringify(doc, null, 2);
}

/** One template: what it holds, its document, and for an administrator the ways to use and share it. */
export const TemplateDetailPage: React.FC<{ templateId: string; navigate: (subpath: string, replace?: boolean) => void }> = ({ templateId, navigate }) => {
  const { api, canEdit } = useAuth();
  const [tab, setTab] = useState<'overview' | 'json'>('overview');
  const [actionError, setActionError] = useState('');
  const [copied, setCopied] = useState(false);
  // What using the template still has to be told, once that is known.
  const [ask, setAsk] = useState<{ name: boolean; taken?: string; models: string[] | null; error: string } | null>(null);
  const [name, setName] = useState('');
  const [model, setModel] = useState('');
  const [busy, setBusy] = useState(false);
  const [used, setUsed] = useState<TemplateUsed | null>(null);
  useLeaveOnSpaceChange(navigate, '/templates');

  const { data: tpl, setData, error } = useLoad(() => api.getTemplate(templateId), t('Failed to load templates'), [api, templateId]);

  if (!tpl) {
    return (
      <div>
        <PageHead title={t('Templates')} onBack={() => navigate('/templates')} />
        {error ? <div className="alert alert-error">{error}</div> : <div className="empty-state">{t('Loading...')}</div>}
      </div>
    );
  }
  const credentials = tpl.agent?.credentials || [];
  const skills = tpl.skills || [];
  const modelId = typeof tpl.agent?.model === 'string' ? tpl.agent.model : tpl.agent?.model?.id || '';

  const act = async (what: () => Promise<void>, failed: string) => {
    setActionError('');
    try {
      await what();
    } catch (err) {
      setActionError(err instanceof APIRequestError ? err.message : failed);
    }
  };

  const run = async (input: { name?: string; model?: string }) => {
    setBusy(true);
    try {
      setUsed(await api.useTemplate(tpl.id, input));
      setAsk(null);
    } catch (err) {
      const message = err instanceof APIRequestError ? err.message : t('Failed to use the template');
      // A name that is taken is asked for; the rest of what the server refuses is shown as it says it.
      setAsk((cur) => ({ ...cur, name: cur?.name || (err instanceof APIRequestError && err.status === 409), models: cur?.models || null, error: message }));
    } finally {
      setBusy(false);
    }
  };

  // Using asks only for what this space cannot take as the template has it: another name
  // when the agent's or the environment's is here already, a model when the template's is not connected.
  const use = () => act(async () => {
    const [agents, environments, models] = await Promise.all([api.listAgents(), api.listEnvironments(), api.listModels()]);
    const taken =
      (agents.data || []).find((a) => a.name === tpl.agent?.name)?.name ||
      (environments.data || []).find((e) => e.name === tpl.environment?.name)?.name;
    const connected = (models.data || []).filter((m) => m.enabled !== false).map((m) => m.model_alias);
    const choose = tpl.agent && !connected.includes(modelId) ? connected : null;
    setName('');
    setModel('');
    setUsed(null);
    if (taken || choose) setAsk({ name: !!taken, taken, models: choose, error: '' });
    else await run({});
  }, t('Failed to use the template'));

  const exportFile = () => {
    const url = URL.createObjectURL(new Blob([documentOf(tpl) + '\n'], { type: 'application/json' }));
    const a = document.createElement('a');
    a.href = url;
    a.download = `${tpl.name}.json`;
    a.click();
    window.setTimeout(() => URL.revokeObjectURL(url), 1000);
  };

  return (
    <div data-testid="template-detail">
      <PageHead
        title={
          <span className="tpl-title">
            {tpl.icon && <span className="tpl-icon" aria-hidden="true">{tpl.icon}</span>}
            {tpl.name}
          </span>
        }
        onBack={() => navigate('/templates')}
        under={
          <>
            <IdChip id={tpl.id} />
            <span className="badge is-mono" data-testid="template-detail-version">v{tpl.version}</span>
            {tpl.published && <span className="badge is-accent" data-testid="template-detail-published">{t('published')}</span>}
          </>
        }
      >
        {canEdit && (
          <>
            <button type="button" className="btn" data-testid="btn-export-template" onClick={exportFile}>
              <Icon name="download" />
              {t('Export')}
            </button>
            <button
              type="button"
              className="btn"
              data-testid="btn-publish-template"
              onClick={() => void act(async () => setData(await api.publishTemplate(tpl.id, !tpl.published)), t('Failed to save template'))}
            >
              {tpl.published ? t('Unpublish') : t('Publish')}
            </button>
            <button
              type="button"
              className="btn btn-danger"
              data-testid="btn-delete-template"
              onClick={() => void act(async () => {
                await api.deleteTemplate(tpl.id);
                navigate('/templates');
              }, t('Failed to delete template'))}
            >
              <Icon name="trash" />
              {t('Delete')}
            </button>
            <button type="button" className="btn btn-primary" data-testid="btn-use-template" disabled={busy} onClick={() => void use()}>
              <Icon name="play" />
              {t('Use')}
            </button>
          </>
        )}
      </PageHead>

      {actionError && <div className="alert alert-error" data-testid="template-detail-error">{actionError}</div>}

      {ask && (
        <div className="modal-backdrop" role="dialog" aria-modal="true">
          <div className="modal">
            <div className="modal-header">
              <h2 className="modal-title">{t('Use {name}', { name: tpl.name })}</h2>
            </div>
            <form
              data-testid="template-use-form"
              onSubmit={(e) => {
                e.preventDefault();
                void run({ name: name.trim() || undefined, model: model || undefined });
              }}
            >
              {ask.name && (
                <div className="field">
                  <label htmlFor="tpl-use-name">{t('Name')}</label>
                  <input id="tpl-use-name" data-testid="template-use-name" className="input" required autoFocus value={name} onChange={(e) => setName(e.target.value)} />
                  {ask.taken && <p className="field-note" data-testid="template-use-taken">{t('{name} is already in this space.', { name: ask.taken })}</p>}
                </div>
              )}
              {ask.models && (
                <div className="field">
                  <label htmlFor="tpl-use-model">{t('Model')}</label>
                  <select id="tpl-use-model" data-testid="template-use-model" className="select" required value={model} onChange={(e) => setModel(e.target.value)}>
                    <option value="" disabled>{t('{model} is not connected', { model: modelId })}</option>
                    {ask.models.map((m) => <option key={m} value={m}>{m}</option>)}
                  </select>
                </div>
              )}
              {ask.error && <div className="alert alert-error" data-testid="template-use-error">{ask.error}</div>}
              <div className="modal-footer">
                <button type="button" className="btn" disabled={busy} onClick={() => setAsk(null)}>
                  {t('Cancel')}
                </button>
                <button type="submit" className="btn btn-primary" data-testid="btn-use-template-submit" disabled={busy}>
                  {t('Use')}
                </button>
              </div>
            </form>
          </div>
        </div>
      )}

      {used && (
        <>
          <Panel title={t('Created##by-template')} testId="template-used">
            <ul className="fact-list">
              {used.agent && (
                <li>
                  <span className="fact-main">
                    <button type="button" className="text-link" data-testid="template-used-agent" onClick={() => navigate(`/agents/${used.agent?.id}`)}>{used.agent.name}</button>
                  </span>
                  <span className="badge">{t('Agent')}</span>
                </li>
              )}
              {used.environment && (
                <li>
                  <span className="fact-main">
                    <button type="button" className="text-link" data-testid="template-used-environment" onClick={() => navigate(`/environments/${used.environment?.id}${used.build ? '/builds' : ''}`)}>{used.environment.name}</button>
                    {used.build && <span className="cell-sub" data-testid="template-used-build">{t('Build')}: {BUILD_STATUS_LABEL[used.build.status] ?? used.build.status}</span>}
                  </span>
                  <span className="badge">{t('Environment')}</span>
                </li>
              )}
              {used.skills.map((s) => (
                <li key={s.id}>
                  <span className="fact-main">
                    <button type="button" className="text-link" onClick={() => navigate(`/skills/${s.id}`)}>{s.name}</button>
                    <span className="cell-sub">v{s.version} · {SKILL_ACTION_LABEL[s.action] ?? s.action}</span>
                  </span>
                  <span className="badge">{t('Skill')}</span>
                </li>
              ))}
            </ul>
          </Panel>
          {used.agent && (
            <AgentCredentials
              agent={used.agent}
              onChange={() => void api.getAgent(used.agent?.id || '').then((agent) => setUsed((cur) => cur && { ...cur, agent }), () => undefined)}
              navigate={navigate}
            />
          )}
        </>
      )}

      <div className="detail-tabs">
        <Tabs
          value={tab}
          onChange={setTab}
          tabs={[
            { id: 'overview', label: t('Overview'), testId: 'template-tab-overview' },
            { id: 'json', label: 'JSON', testId: 'template-tab-json' },
          ]}
        />
      </div>

      {tab === 'overview' && (
        <>
          <Panel title={t('Basic info')}>
            <Pairs>
              {tpl.description && <Pair label={t('Description')} testId="template-detail-description" wide>{tpl.description}</Pair>}
              {tpl.author && <Pair label={t('Author')}>{tpl.author}</Pair>}
              {modelId && <Pair label={t('Model')}><span className="mono">{modelId}</span></Pair>}
              {(tpl.tags || []).length > 0 && (
                <Pair label={t('Tags')}>
                  <span className="chip-row">
                    {(tpl.tags || []).map((tag) => <span key={tag} className="badge">{tag}</span>)}
                  </span>
                </Pair>
              )}
              <Pair label={t('Updated')}>{new Date(tpl.updated_at).toLocaleString()}</Pair>
            </Pairs>
          </Panel>

          {(tpl.examples || []).length > 0 && (
            <Panel title={t('Examples')} testId="template-detail-examples">
              <ul className="fact-list">
                {(tpl.examples || []).map((text) => <li key={text}><span className="fact-main">{text}</span></li>)}
              </ul>
            </Panel>
          )}

          {credentials.length > 0 && (
            <Panel title={t('Credentials')} testId="template-detail-credentials">
              <ul className="fact-list">
                {credentials.map((c) => (
                  <li key={c.name}>
                    <span className="fact-main">
                      <span className="mono">{c.name}</span>
                      {c.secret && <span className="mono cell-sub">{(c.allowed_hosts || []).join(', ')}</span>}
                    </span>
                  </li>
                ))}
              </ul>
            </Panel>
          )}

          {skills.length > 0 && (
            <Panel title={t('Skills')} testId="template-detail-skills">
              <ul className="fact-list">
                {skills.map((s) => (
                  <li key={s.name}>
                    <span className="fact-main">
                      {s.display_name || s.name}
                      {s.display_name && <span className="mono cell-sub">{s.name}</span>}
                    </span>
                  </li>
                ))}
              </ul>
            </Panel>
          )}

          <SoftwarePanel config={tpl.environment?.config} />
        </>
      )}

      {tab === 'json' && (
        <Panel
          title="JSON"
          right={
            <button type="button" className="btn btn-sm" data-testid="btn-copy-template" onClick={() => void copyText(documentOf(tpl)).then(setCopied)}>
              <Icon name={copied ? 'check' : 'copy'} size={14} />
              {copied ? t('Copied') : t('Copy')}
            </button>
          }
        >
          <pre className="text-block is-tall" data-testid="template-detail-json">{documentOf(tpl)}</pre>
        </Panel>
      )}
    </div>
  );
};
