import React, { useState } from 'react';
import { APIRequestError, type Agent, type Environment, type Template } from '../../core/types';
import { t } from '../../core/i18n';
import { useAuth } from '../auth/AuthContext';
import { useLoad } from '../ui/useLoad';

/** Save an agent and an environment of this space, either or both, as a new template. */
export const SaveTemplateDialog: React.FC<{
  agentId?: string;
  environmentId?: string;
  onClose: () => void;
  onSaved: (template: Template) => void;
}> = ({ agentId: fromAgent = '', environmentId: fromEnvironment = '', onClose, onSaved }) => {
  const { api } = useAuth();
  const [name, setName] = useState('');
  const [description, setDescription] = useState('');
  const [agentId, setAgentId] = useState(fromAgent);
  const [environmentId, setEnvironmentId] = useState(fromEnvironment);
  const [icon, setIcon] = useState('');
  const [author, setAuthor] = useState('');
  const [tags, setTags] = useState('');
  const [examples, setExamples] = useState('');
  const [busy, setBusy] = useState(false);

  const { data, error, setError } = useLoad(
    async () => {
      const [agents, environments] = await Promise.all([api.listAgents(), api.listEnvironments()]);
      return { agents: (agents.data || []) as Agent[], environments: (environments.data || []) as Environment[] };
    },
    t('Failed to load templates'),
    [api],
  );

  const submit = async (e: React.FormEvent) => {
    e.preventDefault();
    setBusy(true);
    setError('');
    const list = (text: string, by: RegExp) => text.split(by).map((x) => x.trim()).filter(Boolean);
    try {
      onSaved(await api.createTemplate({
        name: name.trim(),
        description: description.trim() || undefined,
        icon: icon.trim() || undefined,
        author: author.trim() || undefined,
        tags: list(tags, /[,，\n]/),
        examples: list(examples, /\n/),
        agent_id: agentId || undefined,
        environment_id: environmentId || undefined,
      }));
    } catch (err) {
      setError(err instanceof APIRequestError ? err.message : t('Failed to save template'));
      setBusy(false);
    }
  };

  return (
    <div className="modal-backdrop" role="dialog" aria-modal="true">
      <div className="modal">
        <div className="modal-header">
          <h2 className="modal-title">{t('New Template')}</h2>
        </div>
        <form onSubmit={(e) => void submit(e)}>
          <div className="field">
            <label htmlFor="tpl-name">{t('Name')}</label>
            <input id="tpl-name" data-testid="template-name-input" className="input" required value={name} onChange={(e) => setName(e.target.value)} />
          </div>
          <div className="field">
            <label htmlFor="tpl-desc">{t('Description')}</label>
            <input id="tpl-desc" data-testid="template-desc-input" className="input" value={description} onChange={(e) => setDescription(e.target.value)} />
          </div>
          <div className="grid-2">
            <div className="field">
              <label htmlFor="tpl-agent">{t('Agent')}</label>
              <select id="tpl-agent" data-testid="template-agent-select" className="select" value={agentId} onChange={(e) => setAgentId(e.target.value)}>
                <option value="">—</option>
                {(data?.agents || []).map((a) => <option key={a.id} value={a.id}>{a.name}</option>)}
              </select>
            </div>
            <div className="field">
              <label htmlFor="tpl-env">{t('Environment')}</label>
              <select id="tpl-env" data-testid="template-env-select" className="select" value={environmentId} onChange={(e) => setEnvironmentId(e.target.value)}>
                <option value="">—</option>
                {(data?.environments || []).map((env) => <option key={env.id} value={env.id}>{env.name}</option>)}
              </select>
            </div>
          </div>
          <div className="grid-2">
            <div className="field">
              <label htmlFor="tpl-icon">{t('Icon')}</label>
              <input id="tpl-icon" data-testid="template-icon-input" className="input" maxLength={16} value={icon} onChange={(e) => setIcon(e.target.value)} />
            </div>
            <div className="field">
              <label htmlFor="tpl-author">{t('Author')}</label>
              <input id="tpl-author" data-testid="template-author-input" className="input" value={author} onChange={(e) => setAuthor(e.target.value)} />
            </div>
          </div>
          <div className="field">
            <label htmlFor="tpl-tags">{t('Tags (comma separated)')}</label>
            <input id="tpl-tags" data-testid="template-tags-input" className="input" value={tags} onChange={(e) => setTags(e.target.value)} />
          </div>
          <div className="field">
            <label htmlFor="tpl-examples">{t('Examples (one per line)')}</label>
            <textarea id="tpl-examples" data-testid="template-examples-input" className="textarea" rows={3} value={examples} onChange={(e) => setExamples(e.target.value)} />
          </div>
          {error && <div className="alert alert-error" data-testid="template-save-error">{error}</div>}
          <div className="modal-footer">
            <button type="button" className="btn" onClick={onClose} disabled={busy}>
              {t('Cancel')}
            </button>
            <button type="submit" data-testid="btn-save-template-submit" className="btn btn-primary" disabled={busy || (!agentId && !environmentId)}>
              {busy ? t('Saving...') : t('Save')}
            </button>
          </div>
        </form>
      </div>
    </div>
  );
};
