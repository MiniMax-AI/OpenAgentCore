import React, { useCallback, useEffect, useState } from 'react';
import { APIRequestError, type ModelConfig, type ModelConfigInput } from '../../core/types';
import { t } from '../../core/i18n';
import { useAuth } from '../auth/AuthContext';

const THINKING_LABEL: Record<string, string> = {
  off: t('off'),
  low: t('low'),
  medium: t('medium'),
  high: t('high'),
};

export const ModelsPage: React.FC = () => {
  const { api, workspaceEpoch } = useAuth();
  const [models, setModels] = useState<ModelConfig[]>([]);
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState('');
  const [modalOpen, setModalOpen] = useState(false);
  const [editingAlias, setEditingAlias] = useState<string | null>(null);

  const [alias, setAlias] = useState('');
  const [providerType, setProviderType] = useState<'anthropic-messages' | 'openai-completions'>('anthropic-messages');
  const [upstreamModel, setUpstreamModel] = useState('');
  const [baseUrl, setBaseUrl] = useState('');
  const [apiKey, setApiKey] = useState('');
  const [thinkingLevel, setThinkingLevel] = useState('medium');
  const [enabled, setEnabled] = useState(true);
  const [saving, setSaving] = useState(false);
  const [formError, setFormError] = useState('');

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

  const openCreate = () => {
    setEditingAlias(null);
    setAlias('');
    setProviderType('anthropic-messages');
    setUpstreamModel('');
    setBaseUrl('');
    setApiKey('');
    setThinkingLevel('medium');
    setEnabled(true);
    setFormError('');
    setModalOpen(true);
  };

  const openEdit = (m: ModelConfig) => {
    setEditingAlias(m.model_alias);
    setAlias(m.model_alias);
    setProviderType(m.provider_type);
    setUpstreamModel(m.upstream_model);
    setBaseUrl(m.base_url || '');
    setApiKey('');
    setThinkingLevel(m.thinking_level || 'medium');
    setEnabled(m.enabled);
    setFormError('');
    setModalOpen(true);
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
      };
      if (apiKey.trim()) {
        payload.api_key = apiKey.trim();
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

  const remove = async (modelAlias: string) => {
    try {
      await api.deleteModel(modelAlias);
      await load();
    } catch (err) {
      setError(err instanceof APIRequestError ? err.message : t('Failed to delete model config'));
    }
  };

  return (
    <div>
      <div className="page-header">
        <h1 className="page-title">{t('Model Configs')}</h1>
        <div className="page-actions">
          <button type="button" className="btn" onClick={() => void load()}>
            {t('Refresh')}
          </button>
          <button type="button" data-testid="btn-new-model" className="btn btn-primary" onClick={openCreate}>
            {t('New Model Config')}
          </button>
        </div>
      </div>

      {error && <div className="alert alert-error">{error}</div>}

      <div className="table-wrap">
        <table data-testid="models-table">
          <thead>
            <tr>
              <th>{t('Alias')}</th>
              <th>{t('Provider')}</th>
              <th>{t('Upstream Model')}</th>
              <th>{t('Base URL')}</th>
              <th>{t('Thinking')}</th>
              <th>{t('API Key')}</th>
              <th>{t('Status')}</th>
              <th>{t('Actions')}</th>
            </tr>
          </thead>
          <tbody>
            {loading ? (
              <tr>
                <td colSpan={8} className="empty-state">{t('Loading model configs...')}</td>
              </tr>
            ) : models.length === 0 ? (
              <tr>
                <td colSpan={8} className="empty-state">{t('No model configs yet. Add one with New Model Config so agents have a model to call.')}</td>
              </tr>
            ) : (
              models.map((m) => (
                <tr key={m.model_alias} data-testid={`model-row-${m.model_alias}`}>
                  <td className="mono">{m.model_alias}</td>
                  <td>{m.provider_type}</td>
                  <td className="mono">{m.upstream_model}</td>
                  <td className="mono">{m.base_url || '—'}</td>
                  <td>{THINKING_LABEL[m.thinking_level] || m.thinking_level}</td>
                  <td className="mono">{m.masked_api_key || (m.has_api_key ? t('configured') : '—')}</td>
                  <td>
                    <span className={`pill ${m.enabled ? 'pill-success' : 'pill-warn'}`}>
                      {m.enabled ? t('enabled') : t('disabled')}
                    </span>
                  </td>
                  <td>
                    <div className="row-gap">
                      <button
                        type="button"
                        data-testid={`btn-edit-model-${m.model_alias}`}
                        className="btn btn-sm"
                        onClick={() => openEdit(m)}
                      >
                        {t('Edit')}
                      </button>
                      <button
                        type="button"
                        data-testid={`btn-delete-model-${m.model_alias}`}
                        className="btn btn-sm btn-danger"
                        onClick={() => void remove(m.model_alias)}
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
          <div className="modal" role="dialog" aria-modal="true" aria-label={editingAlias ? t('Edit Model Config') : t('New Model Config')}>
            <div className="modal-header">
              <h2 className="modal-title">{editingAlias ? t('Edit {name}', { name: editingAlias }) : t('New Model Config')}</h2>
              <button type="button" className="btn btn-sm" onClick={() => setModalOpen(false)}>{t('Close')}</button>
            </div>
            {formError && <div className="alert alert-error">{formError}</div>}
            <form onSubmit={submit}>
              <div className="field">
                <label htmlFor="mc-alias">{t('Model Alias')}</label>
                <input
                  id="mc-alias"
                  data-testid="mc-alias"
                  className="input"
                  required
                  disabled={!!editingAlias}
                  placeholder="default"
                  value={alias}
                  onChange={(e) => setAlias(e.target.value)}
                />
              </div>
              <div className="grid-2">
                <div className="field">
                  <label htmlFor="mc-provider">{t('Provider Type')}</label>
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
                  <label htmlFor="mc-thinking">{t('Thinking Level')}</label>
                  <select
                    id="mc-thinking"
                    data-testid="mc-thinking"
                    className="select"
                    value={thinkingLevel}
                    onChange={(e) => setThinkingLevel(e.target.value)}
                  >
                    <option value="off">{THINKING_LABEL.off}</option>
                    <option value="low">{THINKING_LABEL.low}</option>
                    <option value="medium">{THINKING_LABEL.medium}</option>
                    <option value="high">{THINKING_LABEL.high}</option>
                  </select>
                </div>
              </div>
              <div className="field">
                <label htmlFor="mc-upstream">{t('Upstream Model')}</label>
                <input
                  id="mc-upstream"
                  data-testid="mc-upstream"
                  className="input"
                  required
                  placeholder="MiniMax-M2.7"
                  value={upstreamModel}
                  onChange={(e) => setUpstreamModel(e.target.value)}
                />
              </div>
              <div className="field">
                <label htmlFor="mc-baseurl">{t('Base URL')}</label>
                <input
                  id="mc-baseurl"
                  data-testid="mc-baseurl"
                  className="input"
                  placeholder="https://api.example.com"
                  value={baseUrl}
                  onChange={(e) => setBaseUrl(e.target.value)}
                />
              </div>
              <div className="field">
                <label htmlFor="mc-apikey">{editingAlias ? t('API Key (leave blank to keep existing key)') : t('API Key')}</label>
                <input
                  id="mc-apikey"
                  data-testid="mc-apikey"
                  className="input"
                  type="password"
                  required={!editingAlias}
                  placeholder={editingAlias ? t('Leave blank to keep encrypted key') : 'sk-...'}
                  value={apiKey}
                  onChange={(e) => setApiKey(e.target.value)}
                />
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
