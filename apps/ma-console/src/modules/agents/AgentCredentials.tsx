import React, { useEffect, useState } from 'react';
import { APIRequestError, type Agent, type AgentConnect, type Vault } from '../../core/types';
import { t } from '../../core/i18n';
import { useAuth } from '../auth/AuthContext';
import { Panel, copyText } from '../ui/controls';
import { Icon } from '../ui/icons';
import { useLoad } from '../ui/useLoad';

/**
 * What an agent needs from its vaults and which of it is there, with the link that lets
 * someone enter the rest. onChange is called when the agent may have changed: a link gives
 * an agent without a vault its first one.
 */
export const AgentCredentials: React.FC<{ agent: Agent; onChange: () => void; navigate: (subpath: string) => void }> = ({ agent, onChange, navigate }) => {
  const { api, canEdit } = useAuth();
  const [link, setLink] = useState<AgentConnect | null>(null);
  const [copied, setCopied] = useState(false);
  const vaultIds = (agent.vault_ids || []).join(',');

  // The agent's vaults and the variables they fill.
  const { data, error, setError, reload } = useLoad(
    async () => {
      const vaults: Vault[] = [];
      const held = new Set<string>();
      for (const id of vaultIds ? vaultIds.split(',') : []) {
        const [vault, creds] = await Promise.all([api.getVault(id), api.listVaultCredentials(id)]).catch(() => [null, null]);
        if (!vault || !creds) continue;
        vaults.push(vault);
        for (const c of creds.data || []) if (c.auth.type === 'environment_variable' && c.auth.secret_name) held.add(c.auth.secret_name);
      }
      return { vaults, held };
    },
    t('Failed to load agents'),
    [api, vaultIds],
  );

  // A link that waits to be used is asked about until it is, and then the vaults are read again.
  useEffect(() => {
    if (link?.status !== 'pending') return;
    const timer = window.setInterval(() => {
      api.getAgentConnect(agent.id, link.id).then((now) => {
        if (now.status === 'pending') return;
        setLink(now.status === 'used' ? null : { ...link, status: now.status });
        onChange();
        void reload();
      }, () => undefined);
    }, 3000);
    return () => window.clearInterval(timer);
  }, [api, agent.id, link, onChange, reload]);

  const needs = agent.credentials || [];
  const vaults = data?.vaults || [];
  if (!data || (needs.length === 0 && vaults.length === 0)) return null;
  const held = data.held;

  const connect = async () => {
    setError('');
    try {
      setCopied(false);
      setLink(await api.createAgentConnect(agent.id));
      onChange();
    } catch (err) {
      setError(err instanceof APIRequestError ? err.message : t('Failed to make the link'));
    }
  };

  return (
    <Panel
      title={t('Credentials')}
      testId="agent-detail-credentials"
      right={
        canEdit && !agent.archived_at && needs.some((c) => !held.has(c.name)) && (
          <button type="button" className="btn" data-testid="btn-connect-agent" onClick={() => void connect()}>
            <Icon name="key" />
            {t('Connect')}
          </button>
        )
      }
    >
      {error && <div className="alert alert-error">{error}</div>}
      {link?.path && (
        link.status === 'pending' ? (
          <div className="alert alert-success reveal" data-testid="agent-connect-link">
            <div className="reveal-head">
              <span>{t('Whoever opens this link can enter the missing values, once, within 30 minutes:')}</span>
              <button type="button" className="btn btn-sm" onClick={() => void copyText(window.location.origin + link.path).then(setCopied)}>
                {copied ? t('Copied') : t('Copy')}
              </button>
            </div>
            <div className="mono reveal-value" data-testid="agent-connect-url">{window.location.origin + link.path}</div>
          </div>
        ) : (
          <div className="alert alert-error" data-testid="agent-connect-link">{t('The link expired unused.')}</div>
        )
      )}
      <ul className="fact-list">
        {needs.map((c) => (
          <li key={c.name} data-testid={`agent-credential-${c.name}`}>
            <span className="fact-main">
              <span className="mono">{c.name}</span>
              {c.secret && <span className="mono cell-sub">{(c.allowed_hosts || []).join(', ')}</span>}
            </span>
            <span className={`pill ${held.has(c.name) ? 'pill-success' : 'pill-warn'}`}>{held.has(c.name) ? t('set##credential') : t('missing')}</span>
          </li>
        ))}
        {vaults.map((v) => (
          <li key={v.id}>
            <span className="fact-main">
              <button type="button" className="text-link" onClick={() => navigate(`/vaults/${v.id}`)}>{v.display_name}</button>
            </span>
            <span className="badge">{t('vault')}</span>
          </li>
        ))}
      </ul>
    </Panel>
  );
};
