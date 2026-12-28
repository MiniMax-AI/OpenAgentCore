import React, { useEffect, useState } from 'react';
import { APIRequestError, type CatalogModel, type ModelConfig, type ModelInfo } from '../../core/types';
import { t } from '../../core/i18n';
import { useAuth } from '../auth/AuthContext';
import { Fold, Suggest } from '../ui/forms';
import { INFO_FIELDS, infoPatch, infoTexts, useDiscovered } from './info';

interface Provider {
  id: string;
  label: string;
  type: ModelConfig['provider_type'];
  // Empty for a service of one's own, whose address and protocol are asked for.
  baseUrl: string;
  key: 'required' | 'optional' | 'none';
}

const PROVIDERS: Provider[] = [
  { id: 'minimax', label: 'MiniMax', type: 'anthropic-messages', baseUrl: 'https://api.minimax.io/anthropic', key: 'required' },
  { id: 'minimax-cn', label: t('MiniMax China'), type: 'anthropic-messages', baseUrl: 'https://api.minimaxi.com/anthropic', key: 'required' },
  { id: 'anthropic', label: 'Anthropic', type: 'anthropic-messages', baseUrl: 'https://api.anthropic.com', key: 'required' },
  { id: 'openai', label: 'OpenAI', type: 'openai-completions', baseUrl: 'https://api.openai.com/v1', key: 'required' },
  { id: 'deepseek', label: 'DeepSeek', type: 'openai-completions', baseUrl: 'https://api.deepseek.com/v1', key: 'required' },
  { id: 'openrouter', label: 'OpenRouter', type: 'openai-completions', baseUrl: 'https://openrouter.ai/api/v1', key: 'required' },
  { id: 'ollama', label: 'Ollama', type: 'openai-completions', baseUrl: 'http://host.docker.internal:11434/v1', key: 'none' },
  { id: 'other', label: t('Other'), type: 'openai-completions', baseUrl: '', key: 'optional' },
];
const OTHER = PROVIDERS[PROVIDERS.length - 1];

const bare = (url: string) => url.trim().replace(/\/+$/, '');

/** Whose service a model is at, by its address. */
const providerAt = (url: string): Provider => PROVIDERS.find((p) => p.baseUrl && p.baseUrl === bare(url)) || OTHER;

/** What to call that service: its name, or the host of one's own. */
export function providerName(url: string): string {
  const provider = providerAt(url);
  return provider === OTHER ? bare(url).replace(/^https?:\/\//, '').split('/')[0] || OTHER.label : provider.label;
}

export const THINKING_LABEL: Record<string, string> = {
  off: t('off'),
  none: t('off'),
  low: t('low'),
  medium: t('medium'),
  high: t('high'),
};
const THINKING_LEVELS = ['off', 'low', 'medium', 'high'];

/** Connects a model, or changes one: whose it is, the key, which one. The rest is folded away. */
export const ModelForm: React.FC<{
  model?: ModelConfig | null;
  // What the space's models are called: connecting one more under such a name would replace it.
  taken: string[];
  onSaved: () => Promise<void> | void;
  onCancel?: () => void;
}> = ({ model = null, taken, onSaved, onCancel }) => {
  const { api } = useAuth();
  const [provider, setProvider] = useState(model ? providerAt(model.base_url) : PROVIDERS[0]);
  const [providerType, setProviderType] = useState(model?.provider_type || provider.type);
  const [baseUrl, setBaseUrl] = useState(model?.base_url || provider.baseUrl);
  const [apiKey, setApiKey] = useState('');
  const [upstreamModel, setUpstreamModel] = useState(model?.upstream_model || '');
  const [alias, setAlias] = useState(model?.model_alias || '');
  const [thinkingLevel, setThinkingLevel] = useState(model?.thinking_level || 'medium');
  const [enabled, setEnabled] = useState(model ? model.enabled : true);
  // The record as the form holds it, and which of its values the person has changed: only
  // those are sent, so that what the endpoint and the catalog said stays theirs.
  const [stored, setStored] = useState<ModelInfo | null>(model?.info || null);
  const [info, setInfo] = useState<Record<string, string>>(infoTexts(model?.info));
  const [touched, setTouched] = useState<Set<string>>(new Set());
  const [catalogModel, setCatalogModel] = useState(model?.catalog_model || '');
  const [catalogFound, setCatalogFound] = useState<CatalogModel[]>([]);
  const [saving, setSaving] = useState(false);
  const [error, setError] = useState('');

  // A provider that needs a key is asked for its models once the key is there.
  const { models: discovered, reason } = useDiscovered(api, providerType, baseUrl, provider.key === 'none' ? '' : apiKey,
    provider.key !== 'required' || apiKey.trim() !== '');

  // The catalog is searched for what is typed in its field.
  useEffect(() => {
    if (!touched.has('catalog_model')) return undefined;
    let stale = false;
    const timer = window.setTimeout(() => {
      api.searchModelCatalog(catalogModel.trim()).then((res) => { if (!stale) setCatalogFound(res.data || []); }).catch(() => undefined);
    }, 300);
    return () => { stale = true; window.clearTimeout(timer); };
  }, [api, catalogModel, touched]);

  const pickProvider = (p: Provider) => {
    setProvider(p);
    setProviderType(p.type);
    setBaseUrl(p.baseUrl);
    setUpstreamModel('');
    setError('');
  };

  // What is known of the model, shown in the fields the person has not written in.
  const showRecord = (record: ModelInfo | null, named: string | null) => {
    setStored(record);
    setInfo((cur) => ({ ...infoTexts(record), ...Object.fromEntries([...touched].filter((k) => k in cur).map((k) => [k, cur[k]])) }));
    if (!touched.has('catalog_model')) setCatalogModel(named || '');
  };

  const pickUpstream = (name: string) => {
    setUpstreamModel(name);
    const found = discovered.find((d) => d.id === name);
    if (found && !model) showRecord(found.info, found.catalog_model);
  };

  const setValue = (key: string, value: string) => {
    setInfo((cur) => ({ ...cur, [key]: value }));
    setTouched((cur) => new Set(cur).add(key));
  };

  // A saved key is for the address it was saved with.
  const keyKept = !!model?.has_api_key && bare(baseUrl) === bare(model.base_url);
  const refused = /answered 40[13]\b/.test(reason || '') ? t('This key was refused.') : /did not answer$/.test(reason || '') ? t('No answer from this address.') : '';

  // Agents name the model by what it is called; a path in front of the name is dropped.
  const ownName = upstreamModel.trim().split('/').pop() || '';
  const name = alias.trim() || ownName;
  const clash = !model && taken.includes(name);

  const act = async (fn: () => Promise<void>) => {
    setSaving(true);
    setError('');
    try {
      await fn();
    } catch (err) {
      setError(err instanceof APIRequestError ? err.message : t('Could not save the model.'));
    } finally {
      setSaving(false);
    }
  };

  const submit = (e: React.FormEvent) => {
    e.preventDefault();
    if (clash) return;
    void act(async () => {
      const payload = {
        model_alias: name,
        provider_type: providerType,
        upstream_model: upstreamModel.trim(),
        base_url: bare(baseUrl),
        thinking_level: thinkingLevel,
        enabled,
        info: infoPatch(info, touched, stored),
        ...(provider.key !== 'none' && apiKey.trim() ? { api_key: apiKey.trim() } : {}),
        ...(touched.has('catalog_model') ? { catalog_model: catalogModel.trim() || null } : {}),
      };
      await (model ? api.updateModel(model.model_alias, payload) : api.createModel(payload));
      await onSaved();
    });
  };

  const refresh = () => act(async () => {
    if (!model) return;
    const m = await api.refreshModel(model.model_alias);
    showRecord(m.info || null, m.catalog_model);
  });

  // A model that lists its thinking levels is set to one of them; any other to the usual ones.
  // "none" is such a model's own word for off.
  const listed = (info.efforts || '').split(/[\s,]+/).filter(Boolean);
  const levels = !listed.length ? [...THINKING_LEVELS] : listed.includes('none') ? listed : ['off', ...listed.filter((l) => l !== 'off')];
  if (!levels.includes(thinkingLevel)) levels.push(thinkingLevel);

  const nameField = !model && (
    <div className="field">
      <label htmlFor="mc-alias">{t('Name')}</label>
      <input id="mc-alias" data-testid="mc-alias" className="input" placeholder={ownName} value={alias} onChange={(e) => setAlias(e.target.value)} />
      {clash && <p className="field-error" role="alert" data-testid="mc-clash">{t('{name} is already connected.', { name })}</p>}
    </div>
  );
  // The name is asked for in plain sight when the model's own is taken.
  const askName = taken.includes(ownName);

  const address = (
    <>
      <div className="field">
        <label htmlFor="mc-baseurl">{t('API address')}</label>
        <input id="mc-baseurl" data-testid="mc-baseurl" className="input mono" placeholder="https://" required
          value={baseUrl} onChange={(e) => setBaseUrl(e.target.value)} />
      </div>
      <div className="field">
        <label htmlFor="mc-provider">{t('Protocol')}</label>
        <select id="mc-provider" data-testid="mc-provider" className="select" value={providerType}
          onChange={(e) => setProviderType(e.target.value as ModelConfig['provider_type'])}>
          <option value="openai-completions">OpenAI Chat Completions</option>
          <option value="anthropic-messages">Anthropic Messages</option>
        </select>
      </div>
    </>
  );

  return (
    <form onSubmit={submit} data-testid="model-form">
      {error && <div className="alert alert-error" role="alert">{error}</div>}
      <div className="picks" role="radiogroup" aria-label={t('Model provider')}>
        {PROVIDERS.map((p) => (
          <button key={p.id} type="button" role="radio" aria-checked={p === provider} data-testid={`mc-from-${p.id}`}
            className={`pick ${p === provider ? 'is-on' : ''}`} onClick={() => pickProvider(p)}>
            {p.label}
          </button>
        ))}
      </div>
      {provider === OTHER && address}
      {provider.key !== 'none' && (
        <div className="field">
          <label htmlFor="mc-apikey">{t('API key')}</label>
          <input id="mc-apikey" data-testid="mc-apikey" className="input mono" type="password" autoComplete="off"
            placeholder={keyKept ? model?.masked_api_key : undefined} required={provider.key === 'required' && !keyKept}
            value={apiKey} onChange={(e) => setApiKey(e.target.value)} />
        </div>
      )}
      <div className="field">
        <label htmlFor="mc-upstream">{t('Model')}</label>
        <Suggest id="mc-upstream" testId="mc-upstream" required value={upstreamModel} onChange={pickUpstream}
          options={discovered.map((d) => ({ value: d.id }))} />
        {refused && <p className="field-error" role="alert" data-testid="mc-reason">{refused}</p>}
      </div>

      {askName && nameField}

      <Fold testId="mc-advanced">
        {!askName && nameField}
        {provider !== OTHER && address}
        <div className="field">
          <label htmlFor="mc-thinking">{t('Thinking')}</label>
          <select id="mc-thinking" data-testid="mc-thinking" className="select" value={thinkingLevel} onChange={(e) => setThinkingLevel(e.target.value)}>
            {levels.map((level) => <option key={level} value={level}>{THINKING_LABEL[level] || level}</option>)}
          </select>
        </div>
        <div className="field">
          <label htmlFor="mc-catalog">{t('Catalog model')}</label>
          <Suggest id="mc-catalog" testId="mc-catalog" value={catalogModel}
            onChange={(v) => { setCatalogModel(v); setTouched((cur) => new Set(cur).add('catalog_model')); }}
            options={catalogFound.map((c) => ({ value: c.id }))} />
        </div>
        <div className="grid-fit">
          {INFO_FIELDS.map((f) => (
            <div className="field" key={f.key}>
              <label htmlFor={`mc-info-${f.key}`}>{f.label}</label>
              {f.kind === 'flag' ? (
                <select id={`mc-info-${f.key}`} data-testid={`mc-info-${f.key}`} className="select" value={info[f.key]} onChange={(e) => setValue(f.key, e.target.value)}>
                  <option value="">—</option>
                  <option value="yes">{t('Yes')}</option>
                  <option value="no">{t('No')}</option>
                </select>
              ) : (
                <input id={`mc-info-${f.key}`} data-testid={`mc-info-${f.key}`} className="input"
                  type={f.kind === 'tokens' || f.kind === 'price' ? 'number' : 'text'} min="0" step={f.kind === 'price' ? 'any' : '1'}
                  value={info[f.key]} onChange={(e) => setValue(f.key, e.target.value)} />
              )}
            </div>
          ))}
        </div>
        {model && (
          <div className="fold-foot">
            <label className="check-row">
              <input type="checkbox" data-testid="mc-enabled" checked={enabled} onChange={(e) => setEnabled(e.target.checked)} />
              {t('Enabled')}
            </label>
            <button type="button" data-testid="mc-refresh" className="btn" disabled={saving} onClick={() => void refresh()}>{t('Refresh')}</button>
          </div>
        )}
      </Fold>

      <div className="form-actions">
        {onCancel && <button type="button" className="btn" onClick={onCancel}>{t('Cancel')}</button>}
        <button type="submit" data-testid="mc-submit" className="btn btn-primary" disabled={saving}>
          {saving ? t('Saving...') : model ? t('Save') : t('Connect')}
        </button>
      </div>
    </form>
  );
};
