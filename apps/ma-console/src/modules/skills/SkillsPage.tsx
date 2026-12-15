import React, { useCallback, useEffect, useRef, useState } from 'react';
import { APIRequestError, type SkillHead, type SkillVersion } from '../../core/types';
import { useAuth } from '../auth/AuthContext';
import { CreateButton, IdChip, ListBody, PageHead, RefreshButton, RowActions, Toolbar } from '../ui/controls';
import { t } from '../../core/i18n';

const SOURCE_LABEL: Record<string, string> = { custom: t('custom') };

export const SkillsPage: React.FC = () => {
  const { api, canEdit, workspaceEpoch } = useAuth();
  const [skills, setSkills] = useState<SkillHead[]>([]);
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState('');

  const [createOpen, setCreateOpen] = useState(false);
  const [slug, setSlug] = useState('repo-check');
  const [displayName, setDisplayName] = useState('');
  const [skillMd, setSkillMd] = useState('---\nname: repo-check\ndescription: Inspect repository checks\n---\nRun diagnostics carefully.');
  const [pickedFiles, setPickedFiles] = useState<File[]>([]);
  const [saving, setSaving] = useState(false);
  const [formError, setFormError] = useState('');

  const [versionsFor, setVersionsFor] = useState<SkillHead | null>(null);
  const [versions, setVersions] = useState<SkillVersion[]>([]);
  const [verLoading, setVerLoading] = useState(false);
  const [verSkillMd, setVerSkillMd] = useState('');
  const [verError, setVerError] = useState('');

  const listReqRef = useRef(0);
  const verReqRef = useRef(0);

  const closeCreate = () => {
    setCreateOpen(false);
    setPickedFiles([]);
    setFormError('');
  };

  const closeVersions = () => {
    verReqRef.current += 1;
    setVersionsFor(null);
    setVersions([]);
    setVerError('');
  };

  useEffect(() => {
    closeCreate();
    closeVersions();
  }, [workspaceEpoch]);

  const load = useCallback(async () => {
    const reqId = ++listReqRef.current;
    setLoading(true);
    setError('');
    try {
      const res = await api.listSkills();
      if (reqId !== listReqRef.current) return;
      setSkills(res.data || []);
    } catch (err) {
      if (reqId !== listReqRef.current) return;
      setError(err instanceof APIRequestError ? err.message : t('Failed to load skills'));
    } finally {
      if (reqId === listReqRef.current) setLoading(false);
    }
  }, [api, workspaceEpoch]);

  useEffect(() => {
    void load();
  }, [load]);

  const openVersions = async (sk: SkillHead) => {
    const reqId = ++verReqRef.current;
    setVersionsFor(sk);
    setVerLoading(true);
    setVerError('');
    const sName = sk.name || sk.display_name || 'skill';
    setVerSkillMd(`---\nname: ${sName}\ndescription: Updated skill instructions\n---\nUpdated checklist.`);
    try {
      const res = await api.listSkillVersions(sk.id);
      if (reqId !== verReqRef.current) return;
      setVersions(res.data || []);
    } catch (err) {
      if (reqId !== verReqRef.current) return;
      setVerError(err instanceof APIRequestError ? err.message : t('Failed to load versions'));
    } finally {
      if (reqId === verReqRef.current) setVerLoading(false);
    }
  };

  const submitCreate = async (e: React.FormEvent) => {
    e.preventDefault();
    setSaving(true);
    setFormError('');
    try {
      const bundle: Array<{ relPath: string; blob: Blob }> = [];
      if (pickedFiles.length > 0) {
        const cleanSlug = slug.trim() || 'custom-skill';
        for (const f of pickedFiles) {
          const rel = (f as File & { webkitRelativePath?: string }).webkitRelativePath || `${cleanSlug}/${f.name}`;
          bundle.push({ relPath: rel, blob: f });
        }
      } else {
        const cleanSlug = slug.trim();
        if (!cleanSlug) throw new Error(t('Skill slug is required.'));
        bundle.push({
          relPath: `${cleanSlug}/SKILL.md`,
          blob: new Blob([skillMd], { type: 'text/markdown' }),
        });
      }
      await api.createSkill(bundle, displayName);
      closeCreate();
      await load();
    } catch (err) {
      setFormError(err instanceof Error ? err.message : t('Failed to create skill'));
    } finally {
      setSaving(false);
    }
  };

  const uploadVersion = async () => {
    if (!versionsFor) return;
    const sName = versionsFor.name || versionsFor.display_name || 'skill';
    setVerLoading(true);
    setVerError('');
    try {
      await api.createSkillVersion(versionsFor.id, [
        { relPath: `${sName}/SKILL.md`, blob: new Blob([verSkillMd], { type: 'text/markdown' }) },
      ]);
      const [verRes] = await Promise.all([api.listSkillVersions(versionsFor.id), load()]);
      setVersions(verRes.data || []);
    } catch (err) {
      setVerError(err instanceof APIRequestError ? err.message : t('Failed to upload skill version'));
    } finally {
      setVerLoading(false);
    }
  };

  const downloadZip = async (sk: SkillHead, versionId: string) => {
    try {
      const blob = await api.downloadSkillVersionZip(sk.id, versionId);
      const url = URL.createObjectURL(blob);
      const a = document.createElement('a');
      a.href = url;
      a.download = `${sk.name || sk.id}-v${versionId}.zip`;
      a.click();
      window.setTimeout(() => URL.revokeObjectURL(url), 1000);
    } catch (err) {
      setVerError(err instanceof APIRequestError ? err.message : t('Failed to download skill zip'));
    }
  };

  const removeSkill = async (id: string) => {
    try {
      await api.deleteSkill(id);
      if (versionsFor?.id === id) closeVersions();
      await load();
    } catch (err) {
      setError(err instanceof APIRequestError ? err.message : t('Failed to delete skill'));
    }
  };

  const removeVersion = async (sk: SkillHead, versionId: string) => {
    setVerError('');
    try {
      await api.deleteSkillVersion(sk.id, versionId);
      const [verRes] = await Promise.all([api.listSkillVersions(sk.id), load()]);
      setVersions(verRes.data || []);
    } catch (err) {
      setVerError(err instanceof APIRequestError ? err.message : t('Failed to delete skill version'));
    }
  };

  const newButton = (testId: string) => (
    <CreateButton testId={testId} icon="upload" label={t('Upload Skill')} onClick={() => { setFormError(''); setPickedFiles([]); setCreateOpen(true); }} />
  );

  return (
    <div>
      <PageHead title={t('Skills')} />
      <Toolbar>
        <RefreshButton onClick={() => void load()} />
        {canEdit && newButton('btn-new-skill')}
      </Toolbar>

      {error && <div className="alert alert-error">{error}</div>}

      <ListBody loading={loading} count={skills.length} empty={t('No skills yet.')} action={canEdit && newButton('btn-new-skill-empty')}>
        <table data-testid="skills-table">
          <thead>
            <tr>
              <th>{t('Name')}</th>
              <th>{t('Latest Version')}</th>
              <th>{t('Source')}</th>
              <th>{t('Updated')}</th>
              <th className="cell-actions" />
            </tr>
          </thead>
          <tbody>
            {skills.map((sk) => (
              <tr key={sk.id} data-testid={`skill-row-${sk.id}`}>
                <td>
                  <div className="cell-main">
                    <span className="cell-title">{sk.display_name}</span>
                    <IdChip id={sk.id} />
                    {sk.name && sk.name !== sk.display_name && <span className="cell-sub mono">{sk.name}</span>}
                  </div>
                </td>
                <td><span className="badge is-mono">v{sk.latest_version_id}</span></td>
                <td>{SOURCE_LABEL[sk.source?.type || 'custom'] ?? sk.source?.type}</td>
                <td>{new Date(sk.updated_at).toLocaleString()}</td>
                <td className="cell-actions">
                  <RowActions
                    testId={`skill-actions-${sk.id}`}
                    actions={[
                      { label: t('Versions'), icon: 'layers', testId: `btn-skill-versions-${sk.id}`, onClick: () => void openVersions(sk) },
                      { label: t('Delete'), icon: 'trash', danger: true, testId: `btn-delete-skill-${sk.id}`, onClick: () => void removeSkill(sk.id) },
                    ]}
                  />
                </td>
              </tr>
            ))}
          </tbody>
        </table>
      </ListBody>

      {canEdit && createOpen && (
        <div className="modal-backdrop">
          <div className="modal" role="dialog" aria-modal="true" aria-label={t('Upload Skill')}>
            <div className="modal-header">
              <h2 className="modal-title">{t('Upload Skill')}</h2>
              <button type="button" className="btn btn-sm" onClick={closeCreate}>{t('Close')}</button>
            </div>
            {formError && <div className="alert alert-error">{formError}</div>}
            <form onSubmit={submitCreate}>
              <div className="field">
                <label htmlFor="sk-slug">{t('Slug (top-level dir name)')}</label>
                <input
                  id="sk-slug"
                  data-testid="skill-slug"
                  className="input mono"
                  value={slug}
                  onChange={(e) => setSlug(e.target.value)}
                  required
                />
              </div>
              <div className="field">
                <label htmlFor="sk-disp">{t('Name (optional)')}</label>
                <input
                  id="sk-disp"
                  data-testid="skill-display-name"
                  className="input"
                  placeholder={t('Derived from SKILL.md if blank')}
                  value={displayName}
                  onChange={(e) => setDisplayName(e.target.value)}
                />
              </div>
              <div className="field">
                <label htmlFor="sk-files">{t('Files (optional; used instead of the SKILL.md below)')}</label>
                <input
                  id="sk-files"
                  data-testid="skill-file-input"
                  type="file"
                  multiple
                  onChange={(e) => setPickedFiles(Array.from(e.target.files || []))}
                />
              </div>
              <div className="field">
                <label htmlFor="sk-md">SKILL.md</label>
                <textarea
                  id="sk-md"
                  data-testid="skill-md"
                  className="textarea mono"
                  value={skillMd}
                  onChange={(e) => setSkillMd(e.target.value)}
                />
              </div>
              <div className="modal-footer">
                <button type="button" className="btn" onClick={closeCreate}>{t('Cancel')}</button>
                <button type="submit" data-testid="skill-submit" className="btn btn-primary" disabled={saving}>
                  {saving ? t('Uploading...') : t('Upload Skill')}
                </button>
              </div>
            </form>
          </div>
        </div>
      )}

      {versionsFor && (
        <div className="modal-backdrop">
          <div className="modal" role="dialog" aria-modal="true" aria-label={t('Skill Versions')}>
            <div className="modal-header">
              <h2 className="modal-title">{t('Versions: {name}', { name: versionsFor.display_name })}</h2>
              <button type="button" className="btn btn-sm" onClick={closeVersions}>{t('Close')}</button>
            </div>
            {verError && <div className="alert alert-error">{verError}</div>}
            <div className="table-wrap" style={{ marginBottom: 14 }}>
              <table>
                <thead>
                  <tr>
                    <th>{t('Version')}</th>
                    <th>{t('Description')}</th>
                    <th />
                  </tr>
                </thead>
                <tbody>
                  {verLoading ? (
                    <tr><td colSpan={3} className="empty-state">{t('Loading...')}</td></tr>
                  ) : (
                    versions.map((v) => (
                      <tr key={v.id}>
                        <td className="mono">v{v.id}</td>
                        <td>{v.description || '—'}</td>
                        <td>
                          <div className="row-gap">
                            <button
                              type="button"
                              data-testid={`btn-skill-download-zip-${v.id}`}
                              className="btn btn-sm"
                              onClick={() => void downloadZip(versionsFor, v.id)}
                            >
                              {t('Download ZIP')}
                            </button>
                            <button
                              type="button"
                              data-testid={`btn-skill-delete-ver-${v.id}`}
                              className="btn btn-sm btn-danger"
                              onClick={() => void removeVersion(versionsFor, v.id)}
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
            {canEdit && (
              <>
                <div className="field">
                  <label htmlFor="sk-ver-md">{t('New version (SKILL.md)')}</label>
                  <textarea
                    id="sk-ver-md"
                    data-testid="skill-version-md"
                    className="textarea mono"
                    value={verSkillMd}
                    onChange={(e) => setVerSkillMd(e.target.value)}
                  />
                </div>
                <div className="modal-footer">
                  <button
                    type="button"
                    data-testid="btn-skill-upload-version"
                    className="btn btn-primary"
                    disabled={verLoading}
                    onClick={() => void uploadVersion()}
                  >
                    {t('Publish Version')}
                  </button>
                </div>
              </>
            )}
          </div>
        </div>
      )}
    </div>
  );
};
