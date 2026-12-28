import React, { useCallback, useEffect, useState } from 'react';
import { APIRequestError, type ModelConfig } from '../../core/types';
import { t } from '../../core/i18n';
import { useAuth } from '../auth/AuthContext';
import { CreateButton, ListBody, PageHead, Pair, Pairs, RowActions } from '../ui/controls';
import { infoText, priceText, tokenCount } from './info';
import { ModelForm, providerName, THINKING_LABEL } from './ModelForm';

/** A model's record, read: what it is, what it can do, its limits and its prices. */
const ModelRecord: React.FC<{ model: ModelConfig }> = ({ model }) => {
  const { info } = model;
  const limit = (tokens?: number | null) => (tokens ? tokenCount(tokens) : '');
  const cache = info?.cost && (info.cost.cache_read != null || info.cost.cache_write != null)
    ? ` · ${t('cache')} $${info.cost.cache_read ?? '—'} / $${info.cost.cache_write ?? '—'}` : '';
  const flag = (v?: boolean | null) => (v == null ? '' : v ? t('Yes') : t('No'));
  const facts: Array<[string, string | null | undefined]> = [
    [t('Upstream Model'), model.upstream_model],
    [t('API address'), model.base_url],
    [t('API key'), model.masked_api_key || (model.has_api_key ? t('configured') : '')],
    [t('Thinking'), THINKING_LABEL[model.thinking_level] || model.thinking_level],
    [t('Display name'), infoText(info, 'name')],
    [t('Catalog model'), model.catalog_model],
    [t('Family'), infoText(info, 'family')],
    [t('Released'), infoText(info, 'release_date')],
    [t('Knowledge cutoff'), infoText(info, 'knowledge')],
    [t('Context'), limit(info?.limit?.context)],
    [t('Output'), limit(info?.limit?.output)],
    [t('Input modalities'), infoText(info, 'modalities.input')],
    [t('Output modalities'), infoText(info, 'modalities.output')],
    [t('Tool calling'), flag(info?.tool_call)],
    [t('Reasoning'), flag(info?.reasoning)],
    [t('Thinking levels'), infoText(info, 'efforts')],
    [t('In / out per 1M'), info?.cost ? priceText(info) + cache : ''],
  ];
  return <Pairs>{facts.map(([label, value]) => value && <Pair key={label} label={label}>{value}</Pair>)}</Pairs>;
};

export const ModelsPage: React.FC = () => {
  const { api, workspaceEpoch } = useAuth();
  const [models, setModels] = useState<ModelConfig[]>([]);
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState('');
  // The model in the dialog: 'new' for one that is not there yet.
  const [editing, setEditing] = useState<ModelConfig | 'new' | null>(null);
  const [shown, setShown] = useState<string | null>(null);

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

  const remove = async (modelAlias: string) => {
    try {
      await api.deleteModel(modelAlias);
      await load();
    } catch (err) {
      setError(err instanceof APIRequestError ? err.message : t('Failed to delete model config'));
    }
  };

  const newButton = (testId: string) => <CreateButton testId={testId} label={t('Connect a model')} onClick={() => setEditing('new')} />;
  const title = editing === 'new' ? t('Connect a model') : editing ? editing.model_alias : '';

  return (
    <div>
      <PageHead title={t('Models')}>{models.length > 0 && newButton('btn-new-model')}</PageHead>

      {error && <div className="alert alert-error">{error}</div>}

      <ListBody loading={loading} count={models.length} empty={t('No models yet.')} action={newButton('btn-new-model-empty')}>
        <table data-testid="models-table">
          <thead>
            <tr>
              <th>{t('Model')}</th>
              <th>{t('Provider')}</th>
              <th className="cell-actions" />
            </tr>
          </thead>
          <tbody>
            {models.map((m) => (
              <React.Fragment key={m.model_alias}>
                <tr data-testid={`model-row-${m.model_alias}`}>
                  <td><button type="button" className="text-link" data-testid={`btn-show-model-${m.model_alias}`} aria-expanded={shown === m.model_alias} onClick={() => setShown(shown === m.model_alias ? null : m.model_alias)}>{m.model_alias}</button>{!m.enabled && <span className="pill pill-warn" style={{ marginLeft: 8 }}>{t('disabled')}</span>}</td>
                  <td>{providerName(m.base_url)}</td>
                  <td className="cell-actions">
                    <RowActions
                      testId={`model-actions-${m.model_alias}`}
                      actions={[
                        { label: t('Edit'), icon: 'pencil', testId: `btn-edit-model-${m.model_alias}`, onClick: () => setEditing(m) },
                        { label: t('Delete'), icon: 'trash', danger: true, testId: `btn-delete-model-${m.model_alias}`, onClick: () => void remove(m.model_alias) },
                      ]}
                    />
                  </td>
                </tr>
                {shown === m.model_alias && (
                  <tr data-testid={`model-record-${m.model_alias}`}>
                    <td colSpan={3}><ModelRecord model={m} /></td>
                  </tr>
                )}
              </React.Fragment>
            ))}
          </tbody>
        </table>
      </ListBody>

      {editing && (
        <div className="modal-backdrop">
          <div className="modal" role="dialog" aria-modal="true" aria-label={title}>
            <div className="modal-header">
              <h2 className="modal-title">{title}</h2>
            </div>
            <ModelForm
              model={editing === 'new' ? null : editing}
              taken={models.map((m) => m.model_alias)}
              onCancel={() => setEditing(null)}
              onSaved={async () => {
                setEditing(null);
                await load();
              }}
            />
          </div>
        </div>
      )}
    </div>
  );
};
