import React, { useState } from 'react';
import { APIRequestError, type VaultCredential } from '../../core/types';
import { t } from '../../core/i18n';
import { useAuth } from '../auth/AuthContext';
import { CreateButton, IdChip, ListBody, PageHead, Pair, Pairs, Panel, RowActions, Switch } from '../ui/controls';
import { Icon } from '../ui/icons';
import { useLeaveOnSpaceChange, useLoad } from '../ui/useLoad';
import { CRED_TYPE_LABEL, credName, credTarget } from './credentials';

/** One vault: what it is, and the credentials it keeps. */
export const VaultDetailPage: React.FC<{ vaultId: string; navigate: (subpath: string, replace?: boolean) => void }> = ({ vaultId, navigate }) => {
  const { api, canEdit } = useAuth();
  const [includeArchived, setIncludeArchived] = useState(false);
  const [actionError, setActionError] = useState('');
  const [refreshingCredId, setRefreshingCredId] = useState('');
  useLeaveOnSpaceChange(navigate, '/vaults');
  const here = `/vaults/${encodeURIComponent(vaultId)}`;

  const { data, error, loading, reload } = useLoad(
    async () => {
      const [vault, creds] = await Promise.all([api.getVault(vaultId), api.listVaultCredentials(vaultId, includeArchived)]);
      return { vault, creds: (creds.data || []) as VaultCredential[] };
    },
    t('Failed to load vaults'),
    [api, vaultId, includeArchived],
  );

  if (!data) {
    return (
      <div>
        <PageHead title={t('Vaults')} onBack={() => navigate('/vaults')} />
        {error ? <div className="alert alert-error">{error}</div> : <div className="empty-state">{t('Loading...')}</div>}
      </div>
    );
  }
  const { vault, creds } = data;
  const metadata = Object.entries(vault.metadata || {});

  const run = async (work: () => Promise<unknown>, failed: string, after?: () => void) => {
    setActionError('');
    try {
      await work();
      if (after) after();
      else await reload();
    } catch (err) {
      setActionError(err instanceof APIRequestError ? err.message : failed);
    }
  };

  const refreshCred = async (credId: string) => {
    setRefreshingCredId(credId);
    setActionError('');
    try {
      await api.refreshVaultCredential(vault.id, credId);
    } catch (err) {
      setActionError(err instanceof APIRequestError ? err.message : t('Failed to refresh OAuth token'));
    } finally {
      setRefreshingCredId('');
      await reload();
    }
  };

  return (
    <div data-testid="vault-detail">
      <PageHead
        title={vault.display_name}
        onBack={() => navigate('/vaults')}
        under={
          <>
            <IdChip id={vault.id} />
            <span className={`pill ${vault.archived_at ? 'pill-warn' : 'pill-success'}`}>{vault.archived_at ? t('archived') : t('active##in-use')}</span>
          </>
        }
      >
        {!vault.archived_at && (
          <button type="button" className="btn" data-testid="btn-archive-vault" onClick={() => void run(() => api.archiveVault(vault.id), t('Failed to archive vault'))}>
            <Icon name="archive" />
            {t('Archive')}
          </button>
        )}
        <button type="button" className="btn btn-danger" data-testid="btn-delete-vault" onClick={() => void run(() => api.deleteVault(vault.id), t('Failed to delete vault'), () => navigate('/vaults'))}>
          <Icon name="trash" />
          {t('Delete')}
        </button>
      </PageHead>

      {(actionError || error) && <div className="alert alert-error">{actionError || error}</div>}

      <Panel title={t('Basic info')}>
        <Pairs>
          <Pair label={t('Name')} testId="vault-detail-name">{vault.display_name}</Pair>
          <Pair label={t('Created')}>{new Date(vault.created_at).toLocaleString()}</Pair>
          {metadata.length > 0 && (
            <Pair label={t('Metadata')} testId="vault-detail-meta">
              <span className="chip-row">
                {metadata.map(([k, v]) => <span key={k} className="badge is-mono">{k}={v}</span>)}
              </span>
            </Pair>
          )}
          <Pair label={t('Updated')}>{new Date(vault.updated_at).toLocaleString()}</Pair>
        </Pairs>
      </Panel>

      <div className="section-head">
        <h2 className="section-title">{t('Credentials')}</h2>
        <div className="row-gap">
          <Switch testId="cred-include-archived" checked={includeArchived} onChange={setIncludeArchived} label={t('Include archived')} />
          {canEdit && !vault.archived_at && (
            <>
              <button type="button" data-testid="btn-connect-oauth" className="btn" onClick={() => navigate(`${here}/credentials/connect`)}>
                {t('Connect OAuth')}
              </button>
              <CreateButton testId="btn-new-cred" label={t('Add Credential')} onClick={() => navigate(`${here}/credentials/new`)} />
            </>
          )}
        </div>
      </div>
      <ListBody loading={loading} count={creds.length} empty={t('No credentials yet.')}>
        <table data-testid="creds-table">
          <thead>
            <tr>
              <th>{t('Name')}</th>
              <th>{t('Type')}</th>
              <th>{t('Scope')}</th>
              <th>{t('Status')}</th>
              <th>{t('Updated')}</th>
              <th className="cell-actions" />
            </tr>
          </thead>
          <tbody>
            {creds.map((c) => (
              <tr key={c.id} data-testid={`cred-row-${c.id}`}>
                <td>
                  <div className="cell-main">
                    <button type="button" className="text-link" data-testid={`cred-open-${c.id}`} onClick={() => navigate(`${here}/credentials/${c.id}`)}>{credName(c)}</button>
                    <IdChip id={c.id} />
                  </div>
                </td>
                <td>{CRED_TYPE_LABEL[c.auth.type] ?? c.auth.type}</td>
                <td className="mono">{credTarget(c)}</td>
                <td>
                  {c.archived_at ? (
                    <span className="pill pill-warn">{t('archived')}</span>
                  ) : c.auth.needs_reauth ? (
                    <span className="pill pill-terminated" data-testid={`cred-needs-reauth-${c.id}`}>{t('needs reauth')}</span>
                  ) : (
                    <span className="pill pill-success">{t('active##valid')}</span>
                  )}
                </td>
                <td>{new Date(c.updated_at).toLocaleString()}</td>
                <td className="cell-actions">
                  <RowActions
                    testId={`cred-actions-${c.id}`}
                    actions={[
                      canEdit && !c.archived_at && c.auth.type === 'mcp_oauth' && {
                        label: refreshingCredId === c.id ? t('Refreshing...') : c.auth.needs_reauth ? t('Reconnect') : t('Refresh'),
                        icon: 'refresh',
                        testId: `btn-refresh-cred-${c.id}`,
                        disabled: refreshingCredId === c.id,
                        onClick: () => {
                          if (c.auth.needs_reauth) navigate(`${here}/credentials/connect?from=${encodeURIComponent(c.id)}`);
                          else void refreshCred(c.id);
                        },
                      },
                      !c.archived_at && { label: t('Archive'), icon: 'archive', testId: `btn-archive-cred-${c.id}`, onClick: () => void run(() => api.archiveVaultCredential(vault.id, c.id), t('Failed to archive credential')) },
                      { label: t('Delete'), icon: 'trash', danger: true, testId: `btn-delete-cred-${c.id}`, onClick: () => void run(() => api.deleteVaultCredential(vault.id, c.id), t('Failed to delete credential')) },
                    ]}
                  />
                </td>
              </tr>
            ))}
          </tbody>
        </table>
      </ListBody>
    </div>
  );
};
