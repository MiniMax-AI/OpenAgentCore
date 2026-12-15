import React, { useCallback, useEffect, useRef, useState } from 'react';
import { APIRequestError, type FileMetadata } from '../../core/types';
import { useAuth } from '../auth/AuthContext';
import { t } from '../../core/i18n';

export const FilesPage: React.FC = () => {
  const { api, workspaceEpoch } = useAuth();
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

  return (
    <div>
      <div className="page-header">
        <h1 className="page-title">{t('Files')}</h1>
        <div className="page-actions">
          <button type="button" className="btn" onClick={() => void load()}>{t('Refresh')}</button>
          <button
            type="button"
            data-testid="btn-new-file"
            className="btn btn-primary"
            onClick={() => { setFormError(''); setPickedFile(null); setTtlSeconds(''); setUploadOpen(true); }}
          >
            {t('Upload File')}
          </button>
        </div>
      </div>

      {error && <div className="alert alert-error">{error}</div>}

      <div className="table-wrap">
        <table data-testid="files-table">
          <thead>
            <tr>
              <th>{t('Filename')}</th>
              <th>{t('File ID')}</th>
              <th>{t('MIME Type')}</th>
              <th>{t('Size')}</th>
              <th>{t('Created')}</th>
              <th>{t('Actions')}</th>
            </tr>
          </thead>
          <tbody>
            {loading ? (
              <tr><td colSpan={6} className="empty-state">{t('Loading files...')}</td></tr>
            ) : files.length === 0 ? (
              <tr><td colSpan={6} className="empty-state">{t('No files yet. Upload one with Upload File, then mount it when you start a session.')}</td></tr>
            ) : (
              files.map((f) => (
                <tr key={f.id} data-testid={`file-row-${f.id}`}>
                  <td>{f.filename}</td>
                  <td className="mono">{f.id}</td>
                  <td className="mono">{f.mime_type}</td>
                  <td className="mono">{f.size_bytes} B</td>
                  <td>{new Date(f.created_at).toLocaleString()}</td>
                  <td>
                    <div className="row-gap">
                      <button
                        type="button"
                        data-testid={`btn-download-file-${f.id}`}
                        className="btn btn-sm"
                        onClick={() => void download(f)}
                      >
                        {t('Download')}
                      </button>
                      <button
                        type="button"
                        data-testid={`btn-delete-file-${f.id}`}
                        className="btn btn-sm btn-danger"
                        onClick={() => void remove(f.id)}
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

      {uploadOpen && (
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
