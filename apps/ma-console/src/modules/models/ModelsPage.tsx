import React, { useCallback, useEffect, useState } from 'react';
import { APIRequestError, type CatalogModel, type ModelConfig, type ModelConfigInput, type ModelInfo } from '../../core/types';
import { t } from '../../core/i18n';
import { useAuth } from '../auth/AuthContext';
import { CreateButton, ListBody, PageHead, Pair, Pairs, RefreshButton, RowActions, Toolbar } from '../ui/controls';
import { Suggest } from '../ui/forms';
import { INFO_FIELDS, infoPatch, infoText, infoTexts, priceText, tokenCount, useDiscovered } from './info';

const THINKING_LABEL: Record<string, string> = {
  off: t('off'),
  none: t('off'),
  low: t('low'),
  medium: t('medium'),
  high: t('high'),
};
const THINKING_LEVELS = ['off', 'low', 'medium', 'high'];

/** A model's record, read: what it is, what it can do, its limits and its prices. */
const ModelRecord: React.FC<{ model: ModelConfig }> = ({ model }) => {
  const info = model.info;
  const text = (key: string) => infoText(info, key) || '—';
  const flag = (v?: boolean | null) => (v == null ? '—' : v ? t('Yes') : t('No'));
  const cache = info?.cost && (info.cost.cache_read != null || info.cost.cache_write != null)
    ? ` · ${t('cache')} $${info.cost.cache_read ?? '—'} / $${info.cost.cache_write ?? '—'}` : '';
  return (
    <Pairs>
      <Pair label={t('Name')}>{text('name')}</Pair>
      <Pair label={t('Catalog model')}><span className="mono">{model.catalog_model || '—'}</span></Pair>
      <Pair label={t('Family')}>{text('family')}</Pair>
      <Pair label={t('Released')}>{text('release_date')}</Pair>
      <Pair label={t('Knowledge cutoff')}>{text('knowledge')}</Pair>
      <Pair label={t('Context / output')}>{tokenCount(info?.limit?.context)} / {tokenCount(info?.limit?.output)}</Pair>
      <Pair label={t('Input modalities')}>{text('modalities.input')}</Pair>
      <Pair label={t('Output modalities')}>{text('modalities.output')}</Pair>
      <Pair label={t('Tool calling')}>{flag(info?.tool_call)}</Pair>
      <Pair label={t('Reasoning')}>{flag(info?.reasoning)}</Pair>
      <Pair label={t('Thinking levels')}>{text('efforts')}</Pair>
      <Pair label={t('In / out per 1M')}>{priceText(info)}{cache}</Pair>
    </Pairs>
  );
};

export const ModelsPage: React.FC = () => {
  const { api, workspaceEpoch } = useAuth();
  const [models, setModels] = useState<ModelConfig[]>([]);
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState('');
  const [modalOpen, setModalOpen] = useState(false);
  const [editingAlias, setEditingAlias] = useState<string | null>(null);
  const [shown, setShown] = useState<string | null>(null);

  const [alias, setAlias] = useState('');
  const [providerType, setProviderType] = useState<'anthropic-messages' | 'openai-completions'>('anthropic-messages');
  const [upstreamModel, setUpstreamModel] = useState('');
  const [baseUrl, setBaseUrl] = useState('');
  const [apiKey, setApiKey] = useState('');
  const [thinkingLevel, setThinkingLevel] = useState('medium');
  const [enabled, setEnabled] = useState(true);
  // The record as the form holds it, and which of its values the person has changed: only
  // those are sent, so that what the endpoint and the catalog said stays theirs.
  const [stored, setStored] = useState<ModelInfo | null>(null);
  const [info, setInfo] = useState<Record<string, string>>(infoTexts(null));
  const [touched, setTouched] = useState<Set<string>>(new Set());
  const [catalogModel, setCatalogModel] = useState('');
  const [catalogFound, setCatalogFound] = useState<CatalogModel[]>([]);
  const [saving, setSaving] = useState(false);
  const [formError, setFormError] = useState('');

  const discovered = useDiscovered(api, providerType, baseUrl, apiKey, modalOpen);

  const load = useCallback(async () => {
    setLoading(true);
    setError('');
    try {
      const res = await api.listModels();
      setModels(res.data || []);
    } catch (err) {
      setError(err instanceof APIRequestError ? err.message : t('Failed to load model configs'));
    } finally {
      setLoading(false);
    }
  }, [api, workspaceEpoch]);

  useEffect(() => {
    void load();
  }, [load]);

  // The catalog is searched for what is typed in its field.
  useEffect(() => {
    if (!modalOpen || !touched.has('catalog_model')) return undefined;
    let stale = false;
    const timer = window.setTimeout(() => {
      api.searchModelCatalog(catalogModel.trim()).then((res) => { if (!stale) setCatalogFound(res.data || []); }).catch(() => undefined);
    }, 300);
    return () => { stale = true; window.clearTimeout(timer); };
  }, [api, modalOpen, catalogModel, touched]);

  // What is known of the model, shown in the fields the person has not written in.
  const showRecord = (record: ModelInfo | null, named: string | null) => {
    setStored(record);
    setInfo((cur) => ({ ...infoTexts(record), ...Object.fromEntries([...touched].filter((k) => k in cur).map((k) => [k, cur[k]])) }));
    if (!touched.has('catalog_model')) setCatalogModel(named || '');
  };

  const openForm = (m: ModelConfig | null) => {
    setEditingAlias(m ? m.model_alias : null);
    setAlias(m ? m.model_alias : '');
    setProviderType(m ? m.provider_type : 'anthropic-messages');
    setUpstreamModel(m ? m.upstream_model : '');
    setBaseUrl(m?.base_url || '');
    setApiKey('');
    setThinkingLevel(m?.thinking_level || 'medium');
    setEnabled(m ? m.enabled : true);
    setStored(m?.info || null);
    setInfo(infoTexts(m?.info));
    setTouched(new Set());
    setCatalogModel(m?.catalog_model || '');
    setCatalogFound([]);
    setFormError('');
    setModalOpen(true);
  };

  const pickUpstream = (name: string) => {
    setUpstreamModel(name);
    const found = discovered.find((d) => d.id === name);
    if (found && !editingAlias) showRecord(found.info, found.catalog_model);
  };

  const setValue = (key: string, value: string) => {
    setInfo((cur) => ({ ...cur, [key]: value }));
    setTouched((cur) => new Set(cur).add(key));
  };

  const submit = async (e: React.FormEvent) => {
    e.preventDefault();
    setSaving(true);
    setFormError('');
    try {
      const payload: ModelConfigInput = {
        model_alias: alias.trim(),
        provider_type: providerType,
        upstream_model: upstreamModel.trim(),
        base_url: baseUrl.trim(),
        thinking_level: thinkingLevel,
        enabled,
        info: infoPatch(info, touched, stored),
      };
      if (apiKey.trim()) {
        payload.api_key = apiKey.trim();
      }
      if (touched.has('catalog_model')) {
        payload.catalog_model = catalogModel.trim() || null;
      }
      if (editingAlias) {
        await api.updateModel(editingAlias, payload);
      } else {
        await api.createModel(payload);
      }
      setModalOpen(false);
      await load();
    } catch (err) {
      setFormError(err instanceof APIRequestError ? err.message : t('Failed to save model config'));
    } finally {
      setSaving(false);
    }
  };

  const refresh = async () => {
    if (!editingAlias) return;
    setSaving(true);
    setFormError('');
    try {
      const m = await api.refreshModel(editingAlias);
      showRecord(m.info || null, m.catalog_model);
      await load();
    } catch (err) {
      setFormError(err instanceof APIRequestError ? err.message : t('Failed to save model config'));
    } finally {
      setSaving(false);
    }
  };

  const remove = async (modelAlias: string) => {
    try {
      await api.deleteModel(modelAlias);
      await load();
    } catch (err) {
      setError(err instanceof APIRequestError ? err.message : t('Failed to delete model config'));
    }
  };

  const newButton = (testId: string) => <CreateButton testId={testId} label={t('New Model Config')} onClick={() => openForm(null)} />;

  // A model that lists its thinking levels is set to one of them; any other to the usual ones.
  // "none" is such a model's own word for off.
  const listed = (info.efforts || '').split(/[\s,]+/).filter(Boolean);
  const levels = !listed.length ? [...THINKING_LEVELS] : listed.includes('none') ? listed : ['off', ...listed.filter((l) => l !== 'off')];
  if (!levels.includes(thinkingLevel)) levels.push(thinkingLevel);

  return (
    <div>
      <PageHead title={t('Model Configs')} />
      <Toolbar>
        <RefreshButton onClick={() => void load()} />
        {newButton('btn-new-model')}
      </Toolbar>

      {error && <div className="alert alert-error">{error}</div>}

      <ListBody loading={loading} count={models.length} empty={t('No model configs yet.')} action={newButton('btn-new-model-empty')}>
        <table data-testid="models-table">
          <thead>
            <tr>
              <th>{t('Alias')}</th>
              <th>{t('Upstream Model')}</th>
              <th>{t('Base URL')}</th>
              <th>{t('Context')}</th>
              <th>{t('In / out per 1M')}</th>
              <th>{t('Thinking')}</th>
              <th>{t('API Key')}</th>
              <th>{t('Status')}</th>
              <th className="cell-actions" />
            </tr>
          </thead>
          <tbody>
            {models.map((m) => (
              <React.Fragment key={m.model_alias}>
                <tr data-testid={`model-row-${m.model_alias}`}>
                  <td style={{ whiteSpace: 'nowrap' }}><span className="cell-title mono">{m.model_alias}</span></td>
                  <td>
                    <div className="mono">{m.upstream_model}</div>
                    <div className="cell-sub" style={{ whiteSpace: 'nowrap' }}>{m.provider_type}</div>
                  </td>
                  <td className="mono">{m.base_url || '—'}</td>
                  <td className="mono" data-testid={`model-context-${m.model_alias}`}>{tokenCount(m.info?.limit?.context)}</td>
                  <td className="mono" data-testid={`model-price-${m.model_alias}`}>{priceText(m.info)}</td>
                  <td>{THINKING_LABEL[m.thinking_level] || m.thinking_level}</td>
                  <td className="mono">{m.masked_api_key || (m.has_api_key ? t('configured') : '—')}</td>
                  <td>
                    <span className={`pill ${m.enabled ? 'pill-success' : 'pill-warn'}`}>
                      {m.enabled ? t('enabled') : t('disabled')}
                    </span>
                  </td>
                  <td className="cell-actions">
                    <RowActions
                      testId={`model-actions-${m.model_alias}`}
                      actions={[
                        { label: t('Details'), icon: 'list', testId: `btn-show-model-${m.model_alias}`, onClick: () => setShown(shown === m.model_alias ? null : m.model_alias) },
                        { label: t('Edit'), icon: 'pencil', testId: `btn-edit-model-${m.model_alias}`, onClick: () => openForm(m) },
                        { label: t('Delete'), icon: 'trash', danger: true, testId: `btn-delete-model-${m.model_alias}`, onClick: () => void remove(m.model_alias) },
                      ]}
                    />
                  </td>
                </tr>
                {shown === m.model_alias && (
                  <tr data-testid={`model-record-${m.model_alias}`}>
                    <td colSpan={9}><ModelRecord model={m} /></td>
                  </tr>
                )}
              </React.Fragment>
            ))}
          </tbody>
        </table>
      </ListBody>

      {modalOpen && (
        <div className="modal-backdrop">
          <div className="modal" role="dialog" aria-modal="true" aria-label={editingAlias ? t('Edit Model Config') : t('New Model Config')}>
            <div className="modal-header">
              <h2 className="modal-title">{editingAlias ? t('Edit {name}', { name: editingAlias }) : t('New Model Config')}</h2>
              <button type="button" className="btn btn-sm" onClick={() => setModalOpen(false)}>{t('Close')}</button>
            </div>
            {formError && <div className="alert alert-error">{formError}</div>}
            <form onSubmit={submit}>
              <div className="field">
                <label htmlFor="mc-alias">{t('Alias')}</label>
                <input
                  id="mc-alias"
                  data-testid="mc-alias"
                  className="input"
                  required
                  disabled={!!editingAlias}
                  value={alias}
                  onChange={(e) => setAlias(e.target.value)}
                />
              </div>
              <div className="grid-2">
                <div className="field">
                  <label htmlFor="mc-provider">{t('Provider')}</label>
                  <select
                    id="mc-provider"
                    data-testid="mc-provider"
                    className="select"
                    value={providerType}
                    onChange={(e) => setProviderType(e.target.value as 'anthropic-messages' | 'openai-completions')}
                  >
                    <option value="anthropic-messages">anthropic-messages</option>
                    <option value="openai-completions">openai-completions</option>
                  </select>
                </div>
                <div className="field">
                  <label htmlFor="mc-thinking">{t('Thinking')}</label>
                  <select
                    id="mc-thinking"
                    data-testid="mc-thinking"
                    className="select"
                    value={thinkingLevel}
                    onChange={(e) => setThinkingLevel(e.target.value)}
                  >
                    {levels.map((level) => <option key={level} value={level}>{THINKING_LABEL[level] || level}</option>)}
                  </select>
                </div>
              </div>
              <div className="field">
                <label htmlFor="mc-baseurl">{t('Base URL')}</label>
                <input
                  id="mc-baseurl"
                  data-testid="mc-baseurl"
                  className="input"
                  value={baseUrl}
                  onChange={(e) => setBaseUrl(e.target.value)}
                />
              </div>
              <div className="field">
                <label htmlFor="mc-apikey">{editingAlias ? t('API Key (blank keeps the current key)') : t('API Key')}</label>
                <input
                  id="mc-apikey"
                  data-testid="mc-apikey"
                  className="input"
                  type="password"
                  value={apiKey}
                  onChange={(e) => setApiKey(e.target.value)}
                />
              </div>
              <div className="field">
                <label htmlFor="mc-upstream">{t('Upstream Model')}</label>
                <Suggest id="mc-upstream" testId="mc-upstream" className="input" required value={upstreamModel} onChange={pickUpstream}
                  options={discovered.map((d) => ({ value: d.id, note: d.info.name || undefined }))} />
              </div>
              <div className="field">
                <label htmlFor="mc-catalog">{t('Catalog model')}</label>
                <Suggest id="mc-catalog" testId="mc-catalog" value={catalogModel}
                  onChange={(v) => { setCatalogModel(v); setTouched((cur) => new Set(cur).add('catalog_model')); }}
                  options={catalogFound.map((c) => ({ value: c.id, note: c.name || undefined }))} />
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
              <label className="check-row">
                <input
                  type="checkbox"
                  data-testid="mc-enabled"
                  checked={enabled}
                  onChange={(e) => setEnabled(e.target.checked)}
                />
                {t('Enabled')}
              </label>
              <div className="modal-footer">
                {editingAlias && (
                  <button type="button" data-testid="mc-refresh" className="btn" style={{ marginRight: 'auto' }} disabled={saving} onClick={() => void refresh()}>{t('Refresh')}</button>
                )}
                <button type="button" className="btn" onClick={() => setModalOpen(false)}>{t('Cancel')}</button>
                <button type="submit" data-testid="mc-submit" className="btn btn-primary" disabled={saving}>
                  {saving ? t('Saving...') : t('Save')}
                </button>
              </div>
            </form>
          </div>
        </div>
      )}
    </div>
  );
};
