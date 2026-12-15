import React, { useCallback, useEffect, useMemo, useState } from 'react';
import { t, tn } from '../../core/i18n';
import { APIRequestError, type Agent, type Environment, type ModelConfig } from '../../core/types';
import { useAuth } from '../auth/AuthContext';

// The shortest path from a fresh install to an agent's first reply: connect a model,
// create an agent, send a message. Each step is skipped once the workspace has what it makes.
// Connecting a model is the administrator's step; a user starts at the agent.

interface Provider {
  id: string;
  label: string;
  type: ModelConfig['provider_type'];
  baseUrl: string;
  model: string;
  modelHint: string;
  // A local model server takes no real key; the field is hidden and this value is stored.
  fixedKey?: string;
}

const PROVIDERS: Provider[] = [
  { id: 'minimax', label: 'MiniMax', type: 'anthropic-messages', baseUrl: 'https://api.minimax.io/anthropic', model: 'MiniMax-M2.7', modelHint: 'MiniMax-M2.7' },
  { id: 'anthropic', label: 'Anthropic', type: 'anthropic-messages', baseUrl: 'https://api.anthropic.com', model: 'claude-fable-5-2', modelHint: 'claude-fable-5-2' },
  { id: 'openai', label: t('OpenAI-compatible'), type: 'openai-completions', baseUrl: '', model: '', modelHint: t('The model name your endpoint serves') },
  { id: 'ollama', label: t('Ollama on this machine'), type: 'openai-completions', baseUrl: 'http://host.docker.internal:11434/v1', model: '', modelHint: t('A model you have pulled, e.g. qwen3:8b'), fixedKey: 'ollama' },
];

const EXAMPLES = [
  t('Introduce yourself and list what you can do here.'),
  t('Write a haiku about a server that never sleeps.'),
  t('Explain what a managed agent is in three sentences.'),
];

const SANDBOX_DOCS = 'https://github.com/MiniMax-AI/OpenAgentCore/blob/main/docs/install.md#attach-a-sandbox';

type StepId = 'model' | 'agent' | 'message';

function failure(err: unknown, fallback: string): string {
  return err instanceof APIRequestError ? err.message : fallback;
}

export const GetStartedPage: React.FC<{ navigate: (subpath: string) => void }> = ({ navigate }) => {
  const { api, isAdmin, user, workspaceEpoch } = useAuth();
  const [loaded, setLoaded] = useState(false);
  const [models, setModels] = useState<ModelConfig[]>([]);
  const [agents, setAgents] = useState<Agent[]>([]);
  const [environments, setEnvironments] = useState<Environment[]>([]);
  const [hasSession, setHasSession] = useState(false);
  const [sandboxOnline, setSandboxOnline] = useState(false);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);

  const [providerId, setProviderId] = useState(PROVIDERS[0].id);
  const provider = PROVIDERS.find((p) => p.id === providerId) || PROVIDERS[0];
  const [baseUrl, setBaseUrl] = useState(provider.baseUrl);
  const [modelName, setModelName] = useState(provider.model);
  const [apiKey, setApiKey] = useState('');

  const [agentName, setAgentName] = useState(t('Assistant'));
  const [instructions, setInstructions] = useState(t('You are a helpful assistant. Be concise and say when you are unsure.'));
  const [withTools, setWithTools] = useState(false);

  const [agentModel, setAgentModel] = useState('');
  const [agentId, setAgentId] = useState('');
  const [message, setMessage] = useState('');

  const load = useCallback(async () => {
    const [m, a, e, s, c] = await Promise.allSettled([
      api.listModels(),
      api.listAgents(),
      api.listEnvironments(),
      api.listSessions(false, undefined, 1),
      api.getSandbox(),
    ]);
    if (m.status === 'fulfilled') setModels(m.value.data || []);
    if (a.status === 'fulfilled') {
      setAgents(a.value.data || []);
      setAgentId((cur) => cur || a.value.data?.[0]?.id || '');
    }
    if (e.status === 'fulfilled') setEnvironments(e.value.data || []);
    if (s.status === 'fulfilled') setHasSession((s.value.data || []).length > 0);
    const online = c.status === 'fulfilled' && c.value.online;
    setSandboxOnline(online);
    setWithTools(online);
    setLoaded(true);
  }, [api]);

  useEffect(() => {
    setLoaded(false);
    void load();
  }, [load, workspaceEpoch]);

  // A user's list holds only the models that can be used.
  const usable = useMemo(() => models.filter((m) => !isAdmin || m.enabled), [models, isAdmin]);
  const model = usable.find((m) => m.model_alias === agentModel) || usable[0] || null;
  const current: StepId | 'done' = !model ? 'model' : agents.length === 0 ? 'agent' : !hasSession ? 'message' : 'done';

  const pickProvider = (p: Provider) => {
    setProviderId(p.id);
    setBaseUrl(p.baseUrl);
    setModelName(p.model);
    setError(null);
  };

  const act = async (fn: () => Promise<void>, fallback: string) => {
    setBusy(true);
    setError(null);
    try {
      await fn();
    } catch (err) {
      setError(failure(err, fallback));
    } finally {
      setBusy(false);
    }
  };

  const connectModel = (ev: React.FormEvent) => {
    ev.preventDefault();
    void act(async () => {
      await api.createModel({
        model_alias: 'default',
        provider_type: provider.type,
        upstream_model: modelName.trim(),
        base_url: baseUrl.trim().replace(/\/+$/, ''),
        api_key: provider.fixedKey || apiKey.trim(),
      });
      setApiKey('');
      await load();
    }, t('Could not save the model. Check the address and key, then try again.'));
  };

  const createAgent = (ev: React.FormEvent) => {
    ev.preventDefault();
    void act(async () => {
      if (!model) return;
      const agent = await api.createAgent({
        name: agentName.trim(),
        model: { id: model.model_alias },
        system: instructions.trim(),
        ...(withTools ? { tools: [{ type: 'agent_toolset_20260401' }] } : {}),
      });
      setAgentId(agent.id);
      await load();
    }, t('Could not create the agent.'));
  };

  const startSession = (ev: React.FormEvent) => {
    ev.preventDefault();
    void act(async () => {
      // A session runs in an environment; a new workspace gets a default one.
      const environment =
        environments[0] || (await api.createEnvironment({ name: 'default', networking: { type: 'unrestricted' } }));
      const text = message.trim();
      const session = await api.createSession({
        agent: agentId,
        environment_id: environment.id,
        title: text.length > 60 ? `${text.slice(0, 57)}...` : text,
        initial_events: [{ type: 'user.message', content: [{ type: 'text', text }] }],
      });
      navigate(`/sessions/${encodeURIComponent(session.id)}`);
    }, t('Could not start the session.'));
  };

  if (!loaded) {
    return <div className="empty-state">{t('Loading...')}</div>;
  }

  // Without a model a user has no step to take: both of theirs wait for the administrator.
  const order: StepId[] = isAdmin ? ['model', 'agent', 'message'] : ['agent', 'message'];
  const stateOf = (id: StepId): 'done' | 'current' | 'todo' => {
    if (current === 'done') return 'done';
    const at = order.indexOf(current);
    const i = order.indexOf(id);
    return at < 0 ? 'todo' : i < at ? 'done' : i === at ? 'current' : 'todo';
  };
  const numberOf = (id: StepId) => order.indexOf(id) + 1;
  const pickedAgent = agents.find((a) => a.id === agentId) || agents[0];

  return (
    <div className="st-page" data-testid="start-page">
      <div className="page-header">
        <div>
          <h1 className="page-title">{t('Get started')}</h1>
          <p className="page-subtitle">
            {current === 'done' ? t('This workspace is set up.') : isAdmin ? t('Three steps to your first agent reply.') : t('Two steps to your first agent reply.')}
          </p>
        </div>
      </div>

      {error && <div className="alert alert-error" role="alert">{error}</div>}
      {!isAdmin && !model && (
        <div className="alert" data-testid="start-no-model">
          {t('No model is connected yet. Ask the administrator of this installation to connect one.')}
        </div>
      )}

      <ol className="st-steps">
        {isAdmin && <Step n={1} state={stateOf('model')} title={t('Connect a model')}
          summary={model ? t('{model} at {address}', { model: model.upstream_model, address: model.base_url.replace(/^https?:\/\//, '') }) : ''}
          action={{ label: t('Model Configs'), go: () => navigate('/models') }}>
          <p className="st-lead">{t('The model your agents think with. The key is stored encrypted and never shown again.')}</p>
          <form onSubmit={connectModel} data-testid="start-model-form">
            <div className="st-seg" role="radiogroup" aria-label={t('Model provider')}>
              {PROVIDERS.map((p) => (
                <button key={p.id} type="button" role="radio" aria-checked={p.id === providerId}
                  className={`st-seg-btn ${p.id === providerId ? 'is-on' : ''}`} onClick={() => pickProvider(p)}>
                  {p.label}
                </button>
              ))}
            </div>
            {!provider.fixedKey && (
              <div className="field">
                <label htmlFor="st-key">{t('API key')}</label>
                <input id="st-key" data-testid="start-api-key" className="input mono" type="password" autoComplete="off"
                  value={apiKey} onChange={(e) => setApiKey(e.target.value)} required />
              </div>
            )}
            <div className="grid-2">
              <div className="field">
                <label htmlFor="st-model">{t('Model')}</label>
                <input id="st-model" data-testid="start-model-name" className="input mono" value={modelName}
                  placeholder={provider.modelHint} onChange={(e) => setModelName(e.target.value)} required />
              </div>
              <div className="field">
                <label htmlFor="st-url">{t('API address')}</label>
                <input id="st-url" data-testid="start-base-url" className="input mono" value={baseUrl}
                  placeholder="https://api.example.com/v1" onChange={(e) => setBaseUrl(e.target.value)} required />
              </div>
            </div>
            <button type="submit" className="btn btn-primary" data-testid="start-connect" disabled={busy}>
              {busy ? t('Connecting...') : t('Connect model')}
            </button>
          </form>
        </Step>}

        <Step n={numberOf('agent')} state={stateOf('agent')} title={t('Create an agent')}
          summary={pickedAgent ? pickedAgent.name : ''}
          action={{ label: t('Agents'), go: () => navigate('/agents') }}>
          <p className="st-lead">{t('An agent is a model plus instructions and tools. You can change all of it later.')}</p>
          <form onSubmit={createAgent} data-testid="start-agent-form">
            <div className="field">
              <label htmlFor="st-agent-name">{t('Name')}</label>
              <input id="st-agent-name" className="input" value={agentName} onChange={(e) => setAgentName(e.target.value)} required />
            </div>
            {usable.length > 1 && (
              <div className="field">
                <label htmlFor="st-agent-model">{t('Model')}</label>
                <select id="st-agent-model" data-testid="start-agent-model" className="input select" value={model?.model_alias || ''}
                  onChange={(e) => setAgentModel(e.target.value)}>
                  {usable.map((m) => <option key={m.model_alias} value={m.model_alias}>{m.model_alias}</option>)}
                </select>
              </div>
            )}
            <div className="field">
              <label htmlFor="st-instructions">{t('Instructions')}</label>
              <textarea id="st-instructions" className="textarea" rows={3} value={instructions}
                onChange={(e) => setInstructions(e.target.value)} />
            </div>
            <label className="check-row st-check">
              <input type="checkbox" checked={withTools} onChange={(e) => setWithTools(e.target.checked)} />
              {t('Let it run commands and edit files')}
            </label>
            {!sandboxOnline && (
              <p className="st-note">
                {isAdmin
                  ? tn('This needs a sandbox, and none is attached yet. Without one the agent can still talk and call MCP or custom tools. {link}', {
                      link: <a className="text-link" href={SANDBOX_DOCS} target="_blank" rel="noreferrer">{t('How to attach a sandbox')}</a>,
                    })
                  : t('This needs a sandbox, and this installation has none attached yet. Without one the agent can still talk and call MCP or custom tools. The administrator can attach one.')}
              </p>
            )}
            <button type="submit" className="btn btn-primary" data-testid="start-create-agent" disabled={busy}>
              {busy ? t('Creating...') : t('Create agent')}
            </button>
          </form>
        </Step>

        <Step n={numberOf('message')} state={stateOf('message')} title={t('Send the first message')}
          summary={hasSession ? t('Done##step') : ''}
          action={{ label: t('Sessions'), go: () => navigate('/sessions') }}>
          <p className="st-lead">{t('This starts a session: one conversation with the agent, kept with its full history.')}</p>
          <form onSubmit={startSession} data-testid="start-message-form">
            {agents.length > 1 && (
              <div className="field">
                <label htmlFor="st-agent">{t('Agent')}</label>
                <select id="st-agent" className="input select" value={agentId} onChange={(e) => setAgentId(e.target.value)}>
                  {agents.map((a) => <option key={a.id} value={a.id}>{a.name}</option>)}
                </select>
              </div>
            )}
            <div className="field">
              <label htmlFor="st-message">{t('Message')}</label>
              <textarea id="st-message" data-testid="start-message" className="textarea" rows={3} value={message}
                onChange={(e) => setMessage(e.target.value)} required />
            </div>
            <div className="st-examples">
              {EXAMPLES.map((text) => (
                <button key={text} type="button" className="st-example" onClick={() => setMessage(text)}>{text}</button>
              ))}
            </div>
            <button type="submit" className="btn btn-primary" data-testid="start-send" disabled={busy || !message.trim()}>
              {busy ? t('Starting...') : t('Start session')}
            </button>
          </form>
        </Step>
      </ol>

      {current === 'done' && (
        <div className="st-next">
          <h2 className="card-title">{t('Where to go next')}</h2>
          <ul>
            <li>{tn('{link} to talk to your agents and watch them work.', { link: <button type="button" className="text-link" onClick={() => navigate('/sessions')}>{t('Sessions')}</button> })}</li>
            {isAdmin && user ? (
              <>
                <li>{tn('{link} to give someone else access: a workspace of their own and its key.', { link: <button type="button" className="text-link" onClick={() => navigate('/workspaces')}>{t('Workspaces')}</button> })}</li>
                <li>{tn('{link} to create an API key and call the API from your own code.', { link: <button type="button" className="text-link" onClick={() => navigate('/account')}>{t('Account & Keys')}</button> })}</li>
              </>
            ) : (
              <li>{tn('{link} to use the same key with the CLI and the API.', { link: <button type="button" className="text-link" onClick={() => navigate('/workspace')}>{t('Workspace##mine')}</button> })}</li>
            )}
            {isAdmin && <li>{tn('{link} to see every running part of this install.', { link: <button type="button" className="text-link" onClick={() => navigate('/cluster')}>{t('Cluster')}</button> })}</li>}
            {isAdmin && !sandboxOnline && (
              <li>{tn('{link} so agents can run commands and edit files.', { link: <a className="text-link" href={SANDBOX_DOCS} target="_blank" rel="noreferrer">{t('Attach a sandbox')}</a> })}</li>
            )}
          </ul>
        </div>
      )}
    </div>
  );
};

const Step: React.FC<{
  n: number;
  state: 'done' | 'current' | 'todo';
  title: string;
  summary: string;
  action: { label: string; go: () => void };
  children: React.ReactNode;
}> = ({ n, state, title, summary, action, children }) => (
  <li className={`st-step is-${state}`} data-testid={`start-step-${n}`} aria-current={state === 'current' ? 'step' : undefined}>
    <span className="st-mark" aria-hidden="true">
      {state === 'done' ? (
        <svg viewBox="0 0 16 16" width="12" height="12"><path d="M3.5 8.5l3 3 6-7" fill="none" stroke="currentColor" strokeWidth="2" strokeLinecap="round" strokeLinejoin="round" /></svg>
      ) : n}
    </span>
    <div className="st-body">
      <div className="st-head">
        <h2 className="st-title">{title}</h2>
        {state === 'done' && (
          <>
            <span className="st-summary">{summary}</span>
            <button type="button" className="text-link" onClick={action.go}>{action.label}</button>
          </>
        )}
      </div>
      {state === 'current' && children}
    </div>
  </li>
);
