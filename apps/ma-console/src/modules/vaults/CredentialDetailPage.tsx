import React, { useState } from 'react';
import { APIRequestError } from '../../core/types';
import { t } from '../../core/i18n';
import { useAuth } from '../auth/AuthContext';
import { IdChip, PageHead, Pair, Pairs, Panel } from '../ui/controls';
import { Icon } from '../ui/icons';
import { useLeaveOnSpaceChange, useLoad } from '../ui/useLoad';
import { CRED_TYPE_LABEL, NET_LABEL, credName } from './credentials';

/** One credential of a vault. A secret it holds is write-only and is never shown. */
export const CredentialDetailPage: React.FC<{ vaultId: string; credId: string; navigate: (subpath: string, replace?: boolean) => void }> = ({ vaultId, credId, navigate }) => {
  const { api, canEdit } = useAuth();
  const [actionError, setActionError] = useState('');
  const [busy, setBusy] = useState(false);
  useLeaveOnSpaceChange(navigate, '/vaults');
  const back = `/vaults/${encodeURIComponent(vaultId)}`;

  const { data: cred, error, reload } = useLoad(() => api.getVaultCredential(vaultId, credId), t('Failed to load credentials'), [api, vaultId, credId]);

  if (!cred) {
    return (
      <div>
        <PageHead title={t('Credentials')} onBack={() => navigate(back)} />
        {error ? <div className="alert alert-error">{error}</div> : <div className="empty-state">{t('Loading...')}</div>}
      </div>
    );
  }
  const auth = cred.auth;

  const run = async (work: () => Promise<unknown>, failed: string, leave = false) => {
    setActionError('');
    setBusy(true);
    try {
      await work();
      if (leave) navigate(back);
      else await reload();
    } catch (err) {
      setActionError(err instanceof APIRequestError ? err.message : failed);
      if (!leave) await reload();
    } finally {
      setBusy(false);
    }
  };

  return (
    <div data-testid="cred-detail">
      <PageHead
        title={credName(cred)}
        onBack={() => navigate(back)}
        under={
          <>
            <IdChip id={cred.id} />
            {cred.archived_at ? (
              <span className="pill pill-warn">{t('archived')}</span>
            ) : auth.needs_reauth ? (
              <span className="pill pill-terminated">{t('needs reauth')}</span>
            ) : (
              <span className="pill pill-success">{t('active##valid')}</span>
            )}
          </>
        }
      >
        {canEdit && !cred.archived_at && auth.type === 'mcp_oauth' && (
          <button
            type="button"
            className="btn"
            data-testid="btn-refresh-cred"
            disabled={busy}
            onClick={() => {
              if (auth.needs_reauth) navigate(`${back}/credentials/connect?from=${encodeURIComponent(cred.id)}`);
              else void run(() => api.refreshVaultCredential(vaultId, cred.id), t('Failed to refresh OAuth token'));
            }}
          >
            <Icon name="refresh" />
            {auth.needs_reauth ? t('Reconnect') : t('Refresh')}
          </button>
        )}
        {!cred.archived_at && (
          <button type="button" className="btn" data-testid="btn-archive-cred" disabled={busy} onClick={() => void run(() => api.archiveVaultCredential(vaultId, cred.id), t('Failed to archive credential'))}>
            <Icon name="archive" />
            {t('Archive')}
          </button>
        )}
        <button type="button" className="btn btn-danger" data-testid="btn-delete-cred" disabled={busy} onClick={() => void run(() => api.deleteVaultCredential(vaultId, cred.id), t('Failed to delete credential'), true)}>
          <Icon name="trash" />
          {t('Delete')}
        </button>
      </PageHead>

      {actionError && <div className="alert alert-error">{actionError}</div>}

      <Panel title={t('Basic info')}>
        <Pairs>
          <Pair label={t('Name')} testId="cred-detail-name">{credName(cred)}</Pair>
          <Pair label={t('Type')} testId="cred-detail-type">{CRED_TYPE_LABEL[auth.type] ?? auth.type}</Pair>
          {auth.type === 'environment_variable' ? (
            <>
              <Pair label={t('Variable name')} testId="cred-detail-secret-name"><span className="mono">{auth.secret_name}</span></Pair>
              {auth.value != null ? (
                <Pair label={t('Value')} testId="cred-detail-value"><span className="mono">{auth.value}</span></Pair>
              ) : (
              <>
              <Pair label={t('Networking')} testId="cred-detail-net">{NET_LABEL[auth.networking?.type || 'limited'] ?? auth.networking?.type}</Pair>
              {(auth.networking?.type || 'limited') === 'limited' && (
                <Pair label={t('Allowed Hosts')} testId="cred-detail-hosts">
                  {(auth.networking?.allowed_hosts || []).length > 0 ? (
                    <span className="chip-row">
                      {(auth.networking?.allowed_hosts || []).map((h) => <span key={h} className="badge is-mono">{h}</span>)}
                    </span>
                  ) : (
                    t('no hosts')
                  )}
                </Pair>
              )}
              {auth.injection_location?.bearer ? (
                <Pair label={t('Inject in header')}>Authorization: Bearer</Pair>
              ) : (
                <>
                  <Pair label={t('Inject in header')}>{auth.injection_location?.header ? t('Yes') : t('No')}</Pair>
                  <Pair label={t('Inject in body')}>{auth.injection_location?.body ? t('Yes') : t('No')}</Pair>
                </>
              )}
              </>
              )}
            </>
          ) : (
            <>
              <Pair label={t('MCP Server URL')} testId="cred-detail-url" wide><span className="mono">{auth.mcp_server_url || '—'}</span></Pair>
              {auth.refresh?.client_id && <Pair label={t('Client ID')}><span className="mono">{auth.refresh.client_id}</span></Pair>}
              {auth.scopes && <Pair label={t('Scopes')}><span className="mono">{auth.scopes}</span></Pair>}
              {auth.expires_at && <Pair label={t('Expires')}>{new Date(auth.expires_at).toLocaleString()}</Pair>}
            </>
          )}
          <Pair label={t('Created')}>{new Date(cred.created_at).toLocaleString()}</Pair>
          <Pair label={t('Updated')}>{new Date(cred.updated_at).toLocaleString()}</Pair>
        </Pairs>
      </Panel>
    </div>
  );
};
