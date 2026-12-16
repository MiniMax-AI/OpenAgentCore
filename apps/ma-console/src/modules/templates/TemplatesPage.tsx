import React, { useRef, useState } from 'react';
import { APIRequestError, type EnvironmentPackages, type Template } from '../../core/types';
import { t } from '../../core/i18n';
import { useAuth } from '../auth/AuthContext';
import { MANAGERS } from '../environments/SoftwarePanel';
import { CreateButton, EmptyBox, PageHead, RefreshButton, Toolbar } from '../ui/controls';
import { Icon } from '../ui/icons';
import { useLoad } from '../ui/useLoad';
import { SaveTemplateDialog } from './SaveTemplateDialog';

/** The names of the packages a template's environment installs. */
export function templatePackages(tpl: Template): string[] {
  const pkgs = (tpl.environment?.config?.packages || {}) as EnvironmentPackages;
  return MANAGERS.flatMap((m) => pkgs[m] || []);
}

/** The templates of this space and the published ones, a card each. */
export const TemplatesPage: React.FC<{ navigate: (subpath: string) => void }> = ({ navigate }) => {
  const { api, canEdit, workspaceEpoch } = useAuth();
  const [saving, setSaving] = useState(false);
  const fileRef = useRef<HTMLInputElement | null>(null);

  const { data, error, setError, loading, reload } = useLoad(
    async () => ((await api.listTemplates()).data || []) as Template[],
    t('Failed to load templates'),
    [api, workspaceEpoch],
  );
  const templates = data || [];

  // A template file is the document as it was exported.
  const importFile = async (file: File) => {
    setError('');
    try {
      const created = await api.createTemplate(JSON.parse(await file.text()));
      navigate(`/templates/${created.id}`);
    } catch (err) {
      setError(err instanceof APIRequestError ? err.message : t('{file} is not a template file.', { file: file.name }));
    }
  };

  const newButton = <CreateButton testId="btn-new-template" label={t('New Template')} onClick={() => setSaving(true)} />;

  return (
    <div>
      <PageHead title={t('Templates')} />
      <Toolbar>
        <RefreshButton onClick={() => void reload()} />
        {canEdit && (
          <>
            <input
              ref={fileRef}
              type="file"
              accept="application/json,.json"
              hidden
              data-testid="template-import-input"
              onChange={(e) => {
                const file = e.target.files?.[0];
                e.target.value = '';
                if (file) void importFile(file);
              }}
            />
            <button type="button" className="btn" data-testid="btn-import-template" onClick={() => fileRef.current?.click()}>
              <Icon name="upload" />
              {t('Import')}
            </button>
            {newButton}
          </>
        )}
      </Toolbar>

      {error && <div className="alert alert-error" data-testid="templates-error">{error}</div>}
      {saving && <SaveTemplateDialog onClose={() => setSaving(false)} onSaved={(tpl) => navigate(`/templates/${tpl.id}`)} />}

      {templates.length === 0 ? (
        loading ? <div className="empty-box is-loading" role="status">{t('Loading...')}</div> : <EmptyBox text={t('No templates yet.')}>{canEdit && newButton}</EmptyBox>
      ) : (
        <div className="tpl-grid" data-testid="templates-grid">
          {templates.map((tpl) => {
            const credentials = tpl.agent?.credentials || [];
            const packages = templatePackages(tpl);
            return (
              <button key={tpl.id} type="button" className="tpl-card" data-testid={`template-card-${tpl.name}`} onClick={() => navigate(`/templates/${tpl.id}`)}>
                <span className="tpl-card-head">
                  {tpl.icon && <span className="tpl-icon" aria-hidden="true">{tpl.icon}</span>}
                  <span className="tpl-name">{tpl.name}</span>
                  {tpl.published && <span className="badge is-accent">{t('published')}</span>}
                </span>
                {tpl.description && <span className="tpl-desc">{tpl.description}</span>}
                {(tpl.tags || []).length > 0 && (
                  <span className="chip-row">
                    {(tpl.tags || []).map((tag) => <span key={tag} className="badge">{tag}</span>)}
                  </span>
                )}
                {credentials.length > 0 && (
                  <span className="tpl-row">
                    <span className="tpl-label">{t('Credentials')}</span>
                    <span className="chip-row">
                      {credentials.map((c) => <span key={c.name} className="badge is-mono">{c.name}</span>)}
                    </span>
                  </span>
                )}
                {packages.length > 0 && (
                  <span className="tpl-row">
                    <span className="tpl-label">{t('Software')}</span>
                    <span className="chip-row">
                      {packages.map((name) => <span key={name} className="badge is-mono">{name}</span>)}
                    </span>
                  </span>
                )}
                <span className="tpl-foot">
                  {tpl.author && <span>{tpl.author}</span>}
                  <span className="mono">v{tpl.version}</span>
                  <span>{new Date(tpl.updated_at).toLocaleString()}</span>
                </span>
              </button>
            );
          })}
        </div>
      )}
    </div>
  );
};
