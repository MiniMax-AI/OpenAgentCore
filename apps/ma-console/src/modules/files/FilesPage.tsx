import React, { useCallback, useEffect, useRef, useState } from 'react';
import { APIRequestError, type FileMetadata } from '../../core/types';
import { useAuth } from '../auth/AuthContext';
import { CreateButton, IdChip, ListBody, PageHead, RefreshButton, RowActions, Toolbar } from '../ui/controls';
import { t } from '../../core/i18n';

export const FilesPage: React.FC = () => {
  const { api, canEdit, workspaceEpoch } = useAuth();
  const [files, setFiles] = useState<FileMetadata[]>([]);
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState('');

  const [uploadOpen, setUploadOpen] = useState(false);
  const [pickedFile, setPickedFile] = useState<File | null>(null);
  const [ttlSeconds, setTtlSeconds] = useState('');
  const [saving, setSaving] = useState(false);
  const [formError, setFormError] = useState('');
  const listReqRef = useRef(0);

  const closeUpload = () => {
    setUploadOpen(false);
    setPickedFile(null);
    setTtlSeconds('');
    setFormError('');
  };

  useEffect(() => {
    closeUpload();
  }, [workspaceEpoch]);

  const load = useCallback(async () => {
    const reqId = ++listReqRef.current;
    setLoading(true);
    setError('');
    try {
      const res = await api.listFiles();
      if (reqId !== listReqRef.current) return;
      setFiles(res.data || []);
    } catch (err) {
      if (reqId !== listReqRef.current) return;
      setError(err instanceof APIRequestError ? err.message : t('Failed to load files'));
    } finally {
      if (reqId === listReqRef.current) setLoading(false);
    }
  }, [api, workspaceEpoch]);

  useEffect(() => {
    void load();
  }, [load]);

  const submitUpload = async (e: React.FormEvent) => {
    e.preventDefault();
    if (!pickedFile) {
      setFormError(t('Select a file to upload.'));
      return;
    }
    let ttl: number | undefined = undefined;
    if (ttlSeconds.trim() !== '') {
      const parsed = Number(ttlSeconds.trim());
      if (!Number.isInteger(parsed) || parsed <= 0) {
        setFormError(t('Expiry must be a positive whole number of seconds.'));
        return;
      }
      ttl = parsed;
    }
    setSaving(true);
    setFormError('');
    try {
      await api.uploadFile(pickedFile, ttl);
      closeUpload();
      await load();
    } catch (err) {
      setFormError(err instanceof Error ? err.message : t('Failed to upload file'));
    } finally {
      setSaving(false);
    }
  };

  const download = async (f: FileMetadata) => {
    try {
      const blob = await api.downloadFile(f.id);
      const url = URL.createObjectURL(blob);
      const a = document.createElement('a');
      a.href = url;
      a.download = f.filename;
      a.click();
      window.setTimeout(() => URL.revokeObjectURL(url), 1000);
    } catch (err) {
      setError(err instanceof APIRequestError ? err.message : t('Failed to download file'));
    }
  };

  const remove = async (id: string) => {
    try {
      await api.deleteFile(id);
      await load();
    } catch (err) {
      setError(err instanceof APIRequestError ? err.message : t('Failed to delete file'));
    }
  };

  const newButton = (testId: string) => (
    <CreateButton testId={testId} icon="upload" label={t('Upload File')} onClick={() => { setFormError(''); setPickedFile(null); setTtlSeconds(''); setUploadOpen(true); }} />
  );

  return (
    <div>
      <PageHead title={t('Files')} />
      <Toolbar>
        <RefreshButton onClick={() => void load()} />
        {canEdit && newButton('btn-new-file')}
      </Toolbar>

      {error && <div className="alert alert-error">{error}</div>}

      <ListBody loading={loading} count={files.length} empty={t('No files yet.')} action={canEdit && newButton('btn-new-file-empty')}>
        <table data-testid="files-table">
          <thead>
            <tr>
              <th>{t('Filename')}</th>
              <th>{t('Type')}</th>
              <th>{t('Size')}</th>
              <th>{t('Created')}</th>
              <th className="cell-actions" />
            </tr>
          </thead>
          <tbody>
            {files.map((f) => (
              <tr key={f.id} data-testid={`file-row-${f.id}`}>
                <td>
                  <div className="cell-main">
                    <span className="cell-title">{f.filename}</span>
                    <IdChip id={f.id} />
                  </div>
                </td>
                <td className="mono">{f.mime_type}</td>
                <td className="mono">{f.size_bytes} B</td>
                <td>{new Date(f.created_at).toLocaleString()}</td>
                <td className="cell-actions">
                  <RowActions
                    testId={`file-actions-${f.id}`}
                    actions={[
                      { label: t('Download'), icon: 'download', testId: `btn-download-file-${f.id}`, onClick: () => void download(f) },
                      { label: t('Delete'), icon: 'trash', danger: true, testId: `btn-delete-file-${f.id}`, onClick: () => void remove(f.id) },
                    ]}
                  />
                </td>
              </tr>
            ))}
          </tbody>
        </table>
      </ListBody>

      {canEdit && uploadOpen && (
        <div className="modal-backdrop">
          <div className="modal" role="dialog" aria-modal="true" aria-label={t('Upload File')}>
            <div className="modal-header">
              <h2 className="modal-title">{t('Upload File')}</h2>
              <button type="button" className="btn btn-sm" onClick={closeUpload}>{t('Close')}</button>
            </div>
            {formError && <div className="alert alert-error">{formError}</div>}
            <form onSubmit={submitUpload}>
              <div className="field">
                <label htmlFor="f-input">{t('File')}</label>
                <input
                  id="f-input"
                  data-testid="file-upload-input"
                  type="file"
                  required
                  onChange={(e) => setPickedFile(e.target.files?.[0] || null)}
                />
              </div>
              <div className="field">
                <label htmlFor="f-ttl">{t('Expires In Seconds (optional)')}</label>
                <input
                  id="f-ttl"
                  data-testid="file-ttl-input"
                  className="input mono"
                  type="number"
                  min={1}
                  placeholder={t('No expiry')}
                  value={ttlSeconds}
                  onChange={(e) => setTtlSeconds(e.target.value)}
                />
              </div>
              <div className="modal-footer">
                <button type="button" className="btn" onClick={closeUpload}>{t('Cancel')}</button>
                <button type="submit" data-testid="file-submit" className="btn btn-primary" disabled={saving}>
                  {saving ? t('Uploading...') : t('Upload')}
                </button>
              </div>
            </form>
          </div>
        </div>
      )}
    </div>
  );
};
