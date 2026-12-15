import React, { useEffect, useState } from 'react';
import { APIRequestError, type SkillVersion } from '../../core/types';
import { t } from '../../core/i18n';
import { useAuth } from '../auth/AuthContext';
import { IdChip, ListBody, PageHead, Pair, Pairs, Panel, RowActions } from '../ui/controls';
import { Icon } from '../ui/icons';
import { useLeaveOnSpaceChange, useLoad } from '../ui/useLoad';

const SOURCE_LABEL: Record<string, string> = { custom: t('custom') };

/** One skill: what it is, and its versions. */
export const SkillDetailPage: React.FC<{ skillId: string; navigate: (subpath: string, replace?: boolean) => void }> = ({ skillId, navigate }) => {
  const { api, canEdit } = useAuth();
  const [actionError, setActionError] = useState('');
  const [busy, setBusy] = useState(false);
  const [verSkillMd, setVerSkillMd] = useState('');
  useLeaveOnSpaceChange(navigate, '/skills');

  const { data, error, reload } = useLoad(
    async () => {
      const [skill, versions] = await Promise.all([api.getSkill(skillId), api.listSkillVersions(skillId)]);
      return { skill, versions: (versions.data || []) as SkillVersion[] };
    },
    t('Failed to load skills'),
    [api, skillId],
  );
  const slug = data ? data.skill.name || data.skill.display_name || 'skill' : '';
  useEffect(() => {
    if (slug) setVerSkillMd(`---\nname: ${slug}\ndescription: Updated skill instructions\n---\nUpdated checklist.`);
  }, [slug]);

  if (!data) {
    return (
      <div>
        <PageHead title={t('Skills')} onBack={() => navigate('/skills')} />
        {error ? <div className="alert alert-error">{error}</div> : <div className="empty-state">{t('Loading...')}</div>}
      </div>
    );
  }
  const { skill, versions } = data;

  const run = async (work: () => Promise<unknown>, failed: string, leave = false) => {
    setActionError('');
    setBusy(true);
    try {
      await work();
      if (leave) navigate('/skills');
      else await reload();
    } catch (err) {
      setActionError(err instanceof APIRequestError ? err.message : failed);
    } finally {
      setBusy(false);
    }
  };

  const downloadZip = async (versionId: string) => {
    setActionError('');
    try {
      const blob = await api.downloadSkillVersionZip(skill.id, versionId);
      const url = URL.createObjectURL(blob);
      const a = document.createElement('a');
      a.href = url;
      a.download = `${skill.name || skill.id}-v${versionId}.zip`;
      a.click();
      window.setTimeout(() => URL.revokeObjectURL(url), 1000);
    } catch (err) {
      setActionError(err instanceof APIRequestError ? err.message : t('Failed to download skill zip'));
    }
  };

  const uploadVersion = () =>
    run(
      () => api.createSkillVersion(skill.id, [{ relPath: `${slug}/SKILL.md`, blob: new Blob([verSkillMd], { type: 'text/markdown' }) }]),
      t('Failed to upload skill version'),
    );

  return (
    <div data-testid="skill-detail">
      <PageHead
        title={skill.display_name}
        onBack={() => navigate('/skills')}
        under={
          <>
            <IdChip id={skill.id} />
            <span className="badge is-mono" data-testid="skill-detail-version">v{skill.latest_version_id}</span>
          </>
        }
      >
        <button type="button" className="btn btn-danger" data-testid="btn-delete-skill" disabled={busy} onClick={() => void run(() => api.deleteSkill(skill.id), t('Failed to delete skill'), true)}>
          <Icon name="trash" />
          {t('Delete')}
        </button>
      </PageHead>

      {actionError && <div className="alert alert-error">{actionError}</div>}

      <Panel title={t('Basic info')}>
        <Pairs>
          <Pair label={t('Name')} testId="skill-detail-name">{skill.display_name}</Pair>
          <Pair label={t('Source')}>{SOURCE_LABEL[skill.source?.type || 'custom'] ?? skill.source?.type}</Pair>
          {skill.name && <Pair label={t('Slug')} testId="skill-detail-slug"><span className="mono">{skill.name}</span></Pair>}
          <Pair label={t('Latest Version')}><span className="mono">v{skill.latest_version_id}</span></Pair>
          <Pair label={t('Created')}>{new Date(skill.created_at).toLocaleString()}</Pair>
          <Pair label={t('Updated')}>{new Date(skill.updated_at).toLocaleString()}</Pair>
        </Pairs>
      </Panel>

      <div className="section-head">
        <h2 className="section-title">{t('Versions')}</h2>
      </div>
      <ListBody loading={false} count={versions.length} empty={t('No versions yet.')}>
        <table data-testid="skill-versions-table">
          <thead>
            <tr>
              <th>{t('Version')}</th>
              <th>{t('Description')}</th>
              <th>{t('Created')}</th>
              <th className="cell-actions" />
            </tr>
          </thead>
          <tbody>
            {versions.map((v) => (
              <tr key={v.id} data-testid={`skill-version-row-${v.id}`}>
                <td>
                  <span className="badge is-mono">v{v.id}</span>
                  {v.id === skill.latest_version_id && <span className="badge is-accent" style={{ marginLeft: 6 }}>{t('current')}</span>}
                </td>
                <td>{v.description || '—'}</td>
                <td>{new Date(v.created_at).toLocaleString()}</td>
                <td className="cell-actions">
                  <RowActions
                    testId={`skill-version-actions-${v.id}`}
                    actions={[
                      { label: t('Download ZIP'), icon: 'download', testId: `btn-skill-download-zip-${v.id}`, onClick: () => void downloadZip(v.id) },
                      { label: t('Delete'), icon: 'trash', danger: true, testId: `btn-skill-delete-ver-${v.id}`, onClick: () => void run(() => api.deleteSkillVersion(skill.id, v.id), t('Failed to delete skill version')) },
                    ]}
                  />
                </td>
              </tr>
            ))}
          </tbody>
        </table>
      </ListBody>

      {canEdit && (
        <Panel
          title={t('New version (SKILL.md)')}
          right={
            <button type="button" data-testid="btn-skill-upload-version" className="btn btn-primary" disabled={busy} onClick={() => void uploadVersion()}>
              <Icon name="upload" />
              {t('Publish Version')}
            </button>
          }
        >
          <textarea
            data-testid="skill-version-md"
            aria-label={t('New version (SKILL.md)')}
            className="textarea mono"
            style={{ minHeight: 140 }}
            value={verSkillMd}
            onChange={(e) => setVerSkillMd(e.target.value)}
          />
        </Panel>
      )}
    </div>
  );
};
