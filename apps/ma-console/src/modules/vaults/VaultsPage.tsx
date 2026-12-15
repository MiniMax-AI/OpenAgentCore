import React, { useCallback, useEffect, useRef, useState } from 'react';
import { APIRequestError, type Vault } from '../../core/types';
import { useAuth } from '../auth/AuthContext';
import { CreateButton, IdChip, ListBody, PageHead, RefreshButton, RowActions, Switch, Toolbar } from '../ui/controls';
import { t } from '../../core/i18n';

export const VaultsPage: React.FC<{ navigate: (subpath: string) => void }> = ({ navigate }) => {
  const { api, canEdit, workspaceEpoch } = useAuth();
  const [vaults, setVaults] = useState<Vault[]>([]);
  const [includeArchived, setIncludeArchived] = useState(false);
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState('');

  const [vaultModalOpen, setVaultModalOpen] = useState(false);
  const [vaultName, setVaultName] = useState('');
  const [vaultMeta, setVaultMeta] = useState('{}');
  const [savingVault, setSavingVault] = useState(false);
  const [vaultFormErr, setVaultFormErr] = useState('');

  const listReqRef = useRef(0);

  const closeVaultModal = () => {
    setVaultModalOpen(false);
    setVaultName('');
    setVaultMeta('{}');
    setVaultFormErr('');
  };

  useEffect(() => {
    closeVaultModal();
  }, [workspaceEpoch]);

  const load = useCallback(async () => {
    const reqId = ++listReqRef.current;
    setLoading(true);
    setError('');
    try {
      const res = await api.listVaults(includeArchived);
      if (reqId !== listReqRef.current) return;
      setVaults(res.data || []);
    } catch (err) {
      if (reqId !== listReqRef.current) return;
      setError(err instanceof APIRequestError ? err.message : t('Failed to load vaults'));
    } finally {
      if (reqId === listReqRef.current) setLoading(false);
    }
  }, [api, includeArchived, workspaceEpoch]);

  useEffect(() => {
    void load();
  }, [load]);

  const submitVault = async (e: React.FormEvent) => {
    e.preventDefault();
    setSavingVault(true);
    setVaultFormErr('');
    try {
      let metadata: Record<string, string> = {};
      if (vaultMeta.trim()) {
        const parsed = JSON.parse(vaultMeta) as unknown;
        if (!parsed || typeof parsed !== 'object' || Array.isArray(parsed)) {
          throw new Error(t('Metadata must be a JSON object of string values.'));
        }
        for (const [k, v] of Object.entries(parsed as Record<string, unknown>)) {
          if (typeof v !== 'string') {
            throw new Error(t('Metadata key "{k}" must have a string value.', { k }));
          }
          metadata[k] = v;
        }
      }
      const created = await api.createVault({ display_name: vaultName.trim(), metadata });
      closeVaultModal();
      navigate(`/vaults/${created.id}`);
    } catch (err) {
      setVaultFormErr(err instanceof Error ? err.message : t('Failed to create vault'));
    } finally {
      setSavingVault(false);
    }
  };

  const archiveVault = async (id: string) => {
    try {
      await api.archiveVault(id);
      await load();
    } catch (err) {
      setError(err instanceof APIRequestError ? err.message : t('Failed to archive vault'));
    }
  };

  const deleteVault = async (id: string) => {
    try {
      await api.deleteVault(id);
      await load();
    } catch (err) {
      setError(err instanceof APIRequestError ? err.message : t('Failed to delete vault'));
    }
  };

  const newButton = (testId: string) => (
    <CreateButton testId={testId} label={t('New Vault')} onClick={() => { setVaultFormErr(''); setVaultModalOpen(true); }} />
  );

  return (
    <div>
      <PageHead title={t('Vaults')} />
      <Toolbar left={<Switch testId="vault-include-archived" checked={includeArchived} onChange={setIncludeArchived} label={t('Include archived')} />}>
        <RefreshButton onClick={() => void load()} />
        {canEdit && newButton('btn-new-vault')}
      </Toolbar>

      {error && <div className="alert alert-error">{error}</div>}

      <ListBody loading={loading} count={vaults.length} empty={t('No vaults yet.')} action={canEdit && newButton('btn-new-vault-empty')}>
        <table data-testid="vaults-table">
          <thead>
            <tr>
              <th>{t('Name')}</th>
              <th>{t('Status')}</th>
              <th>{t('Updated')}</th>
              <th className="cell-actions" />
            </tr>
          </thead>
          <tbody>
            {vaults.map((v) => (
              <tr key={v.id} data-testid={`vault-row-${v.id}`}>
                <td>
                  <div className="cell-main">
                    <button type="button" className="text-link" data-testid={`vault-open-${v.id}`} onClick={() => navigate(`/vaults/${v.id}`)}>{v.display_name}</button>
                    <IdChip id={v.id} />
                  </div>
                </td>
                <td>
                  <span className={`pill ${v.archived_at ? 'pill-warn' : 'pill-success'}`}>
                    {v.archived_at ? t('archived') : t('active##in-use')}
                  </span>
                </td>
                <td>{new Date(v.updated_at).toLocaleString()}</td>
                <td className="cell-actions">
                  <RowActions
                    testId={`vault-actions-${v.id}`}
                    actions={[
                      { label: t('Credentials'), icon: 'key', testId: `btn-select-vault-${v.id}`, onClick: () => navigate(`/vaults/${v.id}`) },
                      !v.archived_at && { label: t('Archive'), icon: 'archive', testId: `btn-archive-vault-${v.id}`, onClick: () => void archiveVault(v.id) },
                      { label: t('Delete'), icon: 'trash', danger: true, testId: `btn-delete-vault-${v.id}`, onClick: () => void deleteVault(v.id) },
                    ]}
                  />
                </td>
              </tr>
            ))}
          </tbody>
        </table>
      </ListBody>

      {vaultModalOpen && canEdit && (
        <div className="modal-backdrop">
          <div className="modal" role="dialog" aria-modal="true" aria-label={t('New Vault')}>
            <div className="modal-header">
              <h2 className="modal-title">{t('New Vault')}</h2>
              <button type="button" className="btn btn-sm" onClick={closeVaultModal}>{t('Close')}</button>
            </div>
            {vaultFormErr && <div className="alert alert-error">{vaultFormErr}</div>}
            <form onSubmit={submitVault}>
              <div className="field">
                <label htmlFor="v-name">{t('Name')}</label>
                <input
                  id="v-name"
                  data-testid="vault-display-name"
                  className="input"
                  required
                  value={vaultName}
                  onChange={(e) => setVaultName(e.target.value)}
                />
              </div>
              <div className="field">
                <label htmlFor="v-meta">{t('Metadata JSON')}</label>
                <input
                  id="v-meta"
                  data-testid="vault-meta-json"
                  className="input mono"
                  value={vaultMeta}
                  onChange={(e) => setVaultMeta(e.target.value)}
                />
              </div>
              <div className="modal-footer">
                <button type="button" className="btn" onClick={closeVaultModal}>{t('Cancel')}</button>
                <button type="submit" data-testid="vault-submit" className="btn btn-primary" disabled={savingVault}>
                  {savingVault ? t('Creating...') : t('Create')}
                </button>
              </div>
            </form>
          </div>
        </div>
      )}

    </div>
  );
};
