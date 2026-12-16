import React, { useEffect, useRef, useState } from 'react';
import { APIRequestError, type VaultOAuthConnectResult } from '../../core/types';
import { t } from '../../core/i18n';
import { useSandbox } from '../../core/sandbox';
import { useAuth } from '../auth/AuthContext';
import { IdChip, Switch } from '../ui/controls';
import { Choice, FormAlert, FormCard, FormPage, FormRow } from '../ui/forms';
import { useLeaveOnSpaceChange, useLoad } from '../ui/useLoad';
import { CRED_TYPE_LABEL, NET_LABEL } from './credentials';

type Nav = (subpath: string, replace?: boolean) => void;

/** Add a credential to a vault: what kind it is, then what it holds. */
export const CredentialFormPage: React.FC<{ vaultId: string; navigate: Nav }> = ({ vaultId, navigate }) => {
  const { api } = useAuth();
  const sandbox = useSandbox();
  useLeaveOnSpaceChange(navigate, '/vaults');
  const back = `/vaults/${encodeURIComponent(vaultId)}`;

  const [credType, setCredType] = useState<'environment_variable' | 'static_bearer' | 'mcp_oauth'>('environment_variable');
  const [credDisplayName, setCredDisplayName] = useState('');
  const [secretName, setSecretName] = useState('');
  const [secretValue, setSecretValue] = useState('');
  const [isSecret, setIsSecret] = useState(true);
  const [netType, setNetType] = useState<'unrestricted' | 'limited'>('limited');
  const [allowedHosts, setAllowedHosts] = useState('');
  const [injHeader, setInjHeader] = useState(true);
  const [injBody, setInjBody] = useState(false);
  const [mcpUrl, setMcpUrl] = useState('');
  const [bearerToken, setBearerToken] = useState('');
  const [savingCred, setSavingCred] = useState(false);
  const [credFormErr, setCredFormErr] = useState('');

  const { data: vault, error: loadError } = useLoad(() => api.getVault(vaultId), t('Failed to load vaults'), [api, vaultId]);

  const submitCred = async (e: React.FormEvent) => {
    e.preventDefault();
    setSavingCred(true);
    setCredFormErr('');
    try {
      let auth: Record<string, unknown>;
      if (credType === 'environment_variable') {
        const networking =
          netType === 'unrestricted'
            ? { type: 'unrestricted' }
            : {
                type: 'limited',
                allowed_hosts: allowedHosts.split(',').map((s) => s.trim()).filter(Boolean),
              };
        auth = isSecret
          ? {
              type: 'environment_variable',
              secret_name: secretName.trim(),
              secret_value: secretValue,
              networking,
              injection_location: { header: injHeader, body: injBody },
            }
          : { type: 'environment_variable', secret_name: secretName.trim(), value: secretValue };
      } else if (credType === 'static_bearer') {
        auth = {
          type: 'static_bearer',
          mcp_server_url: mcpUrl.trim(),
          token: bearerToken,
        };
      } else {
        auth = {
          type: 'mcp_oauth',
          mcp_server_url: mcpUrl.trim(),
          access_token: bearerToken,
        };
      }
      await api.createVaultCredential(vaultId, {
        display_name: credDisplayName.trim() || undefined,
        auth,
      });
      navigate(back);
    } catch (err) {
      setCredFormErr(err instanceof Error ? err.message : t('Failed to add credential'));
    } finally {
      setSavingCred(false);
    }
  };

  if (!vault) {
    return loadError ? <div className="alert alert-error">{loadError}</div> : <div className="empty-state">{t('Loading...')}</div>;
  }

  return (
    <FormPage
      title={t('Add Credential')}
      under={<><span>{vault.display_name}</span><IdChip id={vault.id} /></>}
      onCancel={() => navigate(back)}
      onSubmit={submitCred}
      submitLabel={savingCred ? t('Saving...') : t('Add Credential')}
      submitTestId="cred-submit"
      busy={savingCred}
      error={credFormErr}
    >
      <FormCard n={1} title={t('Basic info')}>
        <FormRow label={t('Type')} htmlFor="c-type">
          <select
            id="c-type"
            data-testid="cred-type"
            className="select"
            style={{ maxWidth: 320 }}
            value={credType}
            onChange={(e) => setCredType(e.target.value as 'environment_variable' | 'static_bearer' | 'mcp_oauth')}
          >
            <option value="environment_variable">{CRED_TYPE_LABEL.environment_variable}</option>
            <option value="static_bearer">{CRED_TYPE_LABEL.static_bearer}</option>
            <option value="mcp_oauth">{CRED_TYPE_LABEL.mcp_oauth}</option>
          </select>
        </FormRow>
        <FormRow label={t('Name (optional)')} htmlFor="c-disp">
          <input id="c-disp" data-testid="cred-display-name" className="input" value={credDisplayName} onChange={(e) => setCredDisplayName(e.target.value)} />
        </FormRow>
      </FormCard>

      {credType === 'environment_variable' ? (
        <>
          <FormCard n={2} title={CRED_TYPE_LABEL.environment_variable}>
            {isSecret && sandbox != null && !sandbox.secretsStayOutside && (
              <FormAlert testId="cred-type-note">
                {t('Sessions that use this credential will not start: it must stay outside the sandbox, which {sandbox} sandboxes cannot do. It needs Docker or MicroSandbox.', { sandbox: sandbox.label })}
              </FormAlert>
            )}
            <FormRow label={t('Variable name')} htmlFor="c-sname" required>
              <input id="c-sname" data-testid="cred-secret-name" className="input mono" required value={secretName} onChange={(e) => setSecretName(e.target.value)} />
            </FormRow>
            <FormRow label={t('Secret')} htmlFor="c-secret">
              <Switch id="c-secret" testId="cred-is-secret" checked={isSecret} onChange={setIsSecret} />
            </FormRow>
            <FormRow label={isSecret ? t('Secret Value (write-only)') : t('Value')} htmlFor="c-sval" required>
              <input id="c-sval" data-testid="cred-secret-value" className="input" type={isSecret ? 'password' : 'text'} autoComplete={isSecret ? 'new-password' : 'off'} required value={secretValue} onChange={(e) => setSecretValue(e.target.value)} />
            </FormRow>
            {isSecret && (
              <>
                <FormRow label={t('Inject in header')} htmlFor="c-inj-header">
                  <Switch id="c-inj-header" testId="cred-inject-header" checked={injHeader} onChange={setInjHeader} />
                </FormRow>
                <FormRow label={t('Inject in body')} htmlFor="c-inj-body">
                  <Switch id="c-inj-body" testId="cred-inject-body" checked={injBody} onChange={setInjBody} />
                </FormRow>
              </>
            )}
          </FormCard>
          {isSecret && <FormCard n={3} title={t('Networking')}>
            <Choice
              label={t('Networking')}
              value={netType}
              onChange={setNetType}
              options={[
                { value: 'limited', title: NET_LABEL.limited, testId: 'cred-net-limited' },
                { value: 'unrestricted', title: NET_LABEL.unrestricted, testId: 'cred-net-unrestricted' },
              ]}
            />
            {netType === 'limited' && (
              <FormRow label={t('Allowed Hosts (comma separated)')} htmlFor="c-hosts">
                <input id="c-hosts" data-testid="cred-hosts" className="input mono" value={allowedHosts} onChange={(e) => setAllowedHosts(e.target.value)} />
              </FormRow>
            )}
          </FormCard>}
        </>
      ) : (
        <FormCard n={2} title={t('MCP server')}>
          <FormRow label={t('MCP Server URL')} htmlFor="c-url" required>
            <input id="c-url" data-testid="cred-mcp-url" className="input mono" required value={mcpUrl} onChange={(e) => setMcpUrl(e.target.value)} />
          </FormRow>
          <FormRow label={credType === 'static_bearer' ? t('Bearer Token (write-only)') : t('Access Token (write-only)')} htmlFor="c-tok" required>
            <input id="c-tok" data-testid="cred-token" className="input" type="password" autoComplete="new-password" required value={bearerToken} onChange={(e) => setBearerToken(e.target.value)} />
          </FormRow>
        </FormCard>
      )}
    </FormPage>
  );
};

const isSafeHttpUrl = (raw: string): boolean => {
  try {
    const u = new URL(raw);
    return u.protocol === 'https:' || u.protocol === 'http:';
  } catch {
    return false;
  }
};

/**
 * Connect a vault to an MCP server through OAuth: the form answers with a link to authorize
 * at. fromCredId fills it in from a credential that needs to sign in again.
 */
export const OAuthConnectPage: React.FC<{ vaultId: string; fromCredId?: string; navigate: Nav }> = ({ vaultId, fromCredId, navigate }) => {
  const { api, workspaceEpoch } = useAuth();
  const epochRef = useRef(workspaceEpoch);
  epochRef.current = workspaceEpoch;
  useLeaveOnSpaceChange(navigate, '/vaults');
  const back = `/vaults/${encodeURIComponent(vaultId)}`;

  const [oauthUrl, setOauthUrl] = useState('');
  const [oauthDisplayName, setOauthDisplayName] = useState('');
  const [oauthClientId, setOauthClientId] = useState('');
  const [oauthRedirectUri, setOauthRedirectUri] = useState('');
  const [oauthScopes, setOauthScopes] = useState('');
  const [oauthConnecting, setOauthConnecting] = useState(false);
  const [oauthErr, setOauthErr] = useState('');
  const [oauthResult, setOauthResult] = useState<VaultOAuthConnectResult | null>(null);

  const { data, error: loadError } = useLoad(
    async () => {
      const [vault, cred] = await Promise.all([api.getVault(vaultId), fromCredId ? api.getVaultCredential(vaultId, fromCredId) : Promise.resolve(null)]);
      return { vault, cred };
    },
    t('Failed to load vaults'),
    [api, vaultId, fromCredId],
  );
  useEffect(() => {
    const cred = data?.cred;
    if (!cred) return;
    setOauthUrl(cred.auth.mcp_server_url || '');
    setOauthDisplayName(cred.display_name || '');
    setOauthClientId(cred.auth.refresh?.client_id || '');
    setOauthScopes(cred.auth.scopes || '');
  }, [data]);

  const submitOAuthConnect = async (e: React.FormEvent) => {
    e.preventDefault();
    const startEpoch = epochRef.current;
    setOauthConnecting(true);
    setOauthErr('');
    setOauthResult(null);
    try {
      const defaultCb = `${window.location.origin}/v1/oauth/callback`;
      const res = await api.connectVaultOAuth(vaultId, {
        mcp_server_url: oauthUrl.trim(),
        redirect_uri: oauthRedirectUri.trim() || defaultCb,
        client_id: oauthClientId.trim() || undefined,
        scopes: oauthScopes.trim() || undefined,
        display_name: oauthDisplayName.trim() || undefined,
      });
      if (epochRef.current !== startEpoch) return;
      setOauthResult(res);
    } catch (err) {
      if (epochRef.current !== startEpoch) return;
      setOauthErr(err instanceof APIRequestError ? err.message : t('Failed to start OAuth flow'));
    } finally {
      if (epochRef.current === startEpoch) setOauthConnecting(false);
    }
  };

  if (!data) {
    return loadError ? <div className="alert alert-error">{loadError}</div> : <div className="empty-state">{t('Loading...')}</div>;
  }

  return (
    <FormPage
      title={t('Connect MCP OAuth')}
      under={<><span>{data.vault.display_name}</span><IdChip id={data.vault.id} /></>}
      onCancel={() => navigate(back)}
      onSubmit={submitOAuthConnect}
      submitLabel={oauthConnecting ? t('Starting...##oauth') : t('Start OAuth')}
      submitTestId="oauth-submit"
      busy={oauthConnecting}
      error={oauthErr}
      notice={
        oauthResult && (
          <div className="alert alert-success reveal" data-testid="oauth-connect-result">
            <div className="reveal-head">{t('Authorization link (valid for 10 minutes):')}</div>
            {isSafeHttpUrl(oauthResult.authorization_url) ? (
              <a href={oauthResult.authorization_url} target="_blank" rel="noreferrer" className="mono reveal-value">
                {oauthResult.authorization_url}
              </a>
            ) : (
              <span className="mono reveal-value" style={{ color: 'var(--red)' }}>
                {t('Unsafe authorization URL scheme rejected: {url}', { url: oauthResult.authorization_url })}
              </span>
            )}
            <div>{t('Open the link to authorize, then refresh the credentials of this vault.')}</div>
          </div>
        )
      }
    >
      <FormCard n={1} title={t('MCP server')}>
        <FormRow label={t('MCP Server URL')} htmlFor="oa-url" required>
          <input id="oa-url" data-testid="oauth-mcp-url" className="input mono" type="url" required value={oauthUrl} onChange={(e) => setOauthUrl(e.target.value)} />
        </FormRow>
        <FormRow label={t('Name (optional)')} htmlFor="oa-disp">
          <input id="oa-disp" data-testid="oauth-display-name" className="input" value={oauthDisplayName} onChange={(e) => setOauthDisplayName(e.target.value)} />
        </FormRow>
      </FormCard>
      <FormCard n={2} title="OAuth">
        <FormRow label={t('Client ID (optional if statically registered)')} htmlFor="oa-cid">
          <input id="oa-cid" data-testid="oauth-client-id" className="input mono" value={oauthClientId} onChange={(e) => setOauthClientId(e.target.value)} />
        </FormRow>
        <FormRow label={t('Redirect URI (optional)')} htmlFor="oa-redir">
          <input
            id="oa-redir"
            className="input mono"
            placeholder={`${window.location.origin}/v1/oauth/callback`}
            value={oauthRedirectUri}
            onChange={(e) => setOauthRedirectUri(e.target.value)}
          />
        </FormRow>
        <FormRow label={t('Scopes (optional space-separated)')} htmlFor="oa-scopes">
          <input id="oa-scopes" data-testid="oauth-scopes" className="input mono" value={oauthScopes} onChange={(e) => setOauthScopes(e.target.value)} />
        </FormRow>
      </FormCard>
    </FormPage>
  );
};
