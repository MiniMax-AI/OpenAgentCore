import React, { useCallback, useEffect, useState } from 'react';
import { t } from '../../core/i18n';
import { APIRequestError, type APIKeyCreated, type APIKeyView, type GroupMember } from '../../core/types';
import { useAuth } from '../auth/AuthContext';

const ROLE_LABEL: Record<string, string> = { owner: t('owner'), admin: t('admin'), member: t('member') };
const STATUS_LABEL: Record<string, string> = { active: t('active'), revoked: t('revoked') };

export const AccountPage: React.FC = () => {
  const { api, user, groups, currentGroupId, currentRole, workspaceEpoch, switchGroup } = useAuth();
  const [members, setMembers] = useState<GroupMember[]>([]);
  const [keys, setKeys] = useState<APIKeyView[]>([]);
  const [createdKey, setCreatedKey] = useState<APIKeyCreated | null>(null);
  const [copied, setCopied] = useState(false);

  const activeWsName = groups.find((g) => g.group_id === currentGroupId)?.group_name || currentGroupId;
  const [wsName, setWsName] = useState('');
  const [memberEmail, setMemberEmail] = useState('');
  const [memberRole, setMemberRole] = useState<'member' | 'admin'>('member');
  const [keyName, setKeyName] = useState('');
  const [error, setError] = useState('');

  const load = useCallback(async () => {
    setError('');
    try {
      const [mRes, kRes] = await Promise.all([api.listMembers(), api.listAPIKeys()]);
      setMembers(mRes.data || []);
      setKeys(kRes.data || []);
    } catch (err) {
      setError(err instanceof APIRequestError ? err.message : t('Failed to load workspace details'));
    }
  }, [api, workspaceEpoch]);

  useEffect(() => {
    setCreatedKey(null);
    setCopied(false);
    setError('');
    void load();
  }, [load, currentGroupId]);

  const createWorkspace = async (e: React.FormEvent) => {
    e.preventDefault();
    if (!wsName.trim()) return;
    setError('');
    try {
      const grp = await api.createGroup(wsName.trim());
      setWsName('');
      setCreatedKey(null);
      await switchGroup(grp.group_id);
    } catch (err) {
      setError(err instanceof APIRequestError ? err.message : t('Failed to create workspace'));
    }
  };

  const addMember = async (e: React.FormEvent) => {
    e.preventDefault();
    if (!memberEmail.trim()) return;
    setError('');
    try {
      await api.addMember(memberEmail.trim(), memberRole);
      setMemberEmail('');
      await load();
    } catch (err) {
      setError(err instanceof APIRequestError ? err.message : t('Failed to add member'));
    }
  };

  const createKey = async (e: React.FormEvent) => {
    e.preventDefault();
    setError('');
    setCopied(false);
    try {
      const created = await api.createAPIKey(keyName.trim() || 'console-key');
      setCreatedKey(created);
      setKeyName('');
      await load();
    } catch (err) {
      setError(err instanceof APIRequestError ? err.message : t('Failed to create API key'));
    }
  };

  const revokeKey = async (keyId: string) => {
    setError('');
    try {
      await api.revokeAPIKey(keyId);
      await load();
    } catch (err) {
      setError(err instanceof APIRequestError ? err.message : t('Failed to revoke API key'));
    }
  };

  const copyPlainKey = async () => {
    if (!createdKey) return;
    try {
      await navigator.clipboard.writeText(createdKey.api_key);
      setCopied(true);
    } catch {
      // Clipboard may be unavailable in insecure headless context; plaintext stays visible in DOM.
    }
  };

  const cmaBase = `${window.location.origin}/cma`;

  return (
    <div>
      <div className="page-header">
        <h1 className="page-title">{t('Account & Keys')}</h1>
      </div>

      {error && <div className="alert alert-error" data-testid="account-error">{error}</div>}

      <div className="card">
        <h2 className="card-title">{t('Current Account')}</h2>
        <div className="grid-2">
          <div>
            <div><strong>{t('Email:')}</strong> {user?.email}</div>
            <div><strong>{t('User ID:')}</strong> <span className="mono">{user?.user_id}</span></div>
          </div>
          <div>
            <div><strong>{t('Active Workspace:')}</strong> <span className="mono" data-testid="active-group-id">{currentGroupId}</span></div>
            <div><strong>{t('Role:')}</strong> {ROLE_LABEL[currentRole] || currentRole}</div>
          </div>
        </div>
      </div>

      <div className="card">
        <h2 className="card-title">{t('Workspaces')}</h2>
        <form onSubmit={createWorkspace} className="row-gap" style={{ marginBottom: 14 }}>
          <input
            aria-label={t('New workspace name')}
            data-testid="workspace-name-input"
            className="input"
            style={{ maxWidth: 280 }}
            placeholder={t('New workspace name')}
            value={wsName}
            onChange={(e) => setWsName(e.target.value)}
          />
          <button type="submit" data-testid="btn-create-workspace" className="btn btn-primary">
            {t('Create Workspace')}
          </button>
        </form>
        <div className="table-wrap">
          <table data-testid="workspaces-table">
            <thead>
              <tr>
                <th>{t('Name')}</th>
                <th>{t('Workspace ID')}</th>
                <th>{t('Role')}</th>
                <th>{t('Status')}</th>
              </tr>
            </thead>
            <tbody>
              {groups.map((g) => (
                <tr key={g.group_id}>
                  <td>{g.group_name}</td>
                  <td className="mono">{g.group_id}</td>
                  <td>{ROLE_LABEL[g.role] || g.role}</td>
                  <td>
                    {g.group_id === currentGroupId ? (
                      <span className="pill pill-success">{t('active##current')}</span>
                    ) : (
                      <button
                        type="button"
                        data-testid={`btn-switch-group-${g.group_id}`}
                        className="btn btn-sm"
                        onClick={() => void switchGroup(g.group_id)}
                      >
                        {t('Switch')}
                      </button>
                    )}
                  </td>
                </tr>
              ))}
            </tbody>
          </table>
        </div>
      </div>

      <div className="card">
        <h2 className="card-title">{t('Workspace Members ({name})', { name: activeWsName })}</h2>
        {(currentRole === 'owner' || currentRole === 'admin') && (
          <form onSubmit={addMember} className="row-gap" style={{ marginBottom: 14 }}>
            <input
              aria-label={t('Member email')}
              data-testid="member-email-input"
              className="input"
              style={{ maxWidth: 240 }}
              type="email"
              placeholder="teammate@example.com"
              value={memberEmail}
              onChange={(e) => setMemberEmail(e.target.value)}
            />
            <select
              aria-label={t('Member role')}
              data-testid="member-role-select"
              className="select"
              style={{ maxWidth: 130 }}
              value={memberRole}
              onChange={(e) => setMemberRole(e.target.value as 'member' | 'admin')}
            >
              <option value="member">{t('member')}</option>
              <option value="admin">{t('admin')}</option>
            </select>
            <button type="submit" data-testid="btn-add-member" className="btn btn-primary">{t('Add Member')}</button>
          </form>
        )}
        <div className="table-wrap">
          <table data-testid="members-table">
            <thead>
              <tr>
                <th>{t('Email')}</th>
                <th>{t('User ID')}</th>
                <th>{t('Role')}</th>
                <th>{t('Status')}</th>
              </tr>
            </thead>
            <tbody>
              {members.map((m) => (
                <tr key={m.user_id}>
                  <td>{m.email}</td>
                  <td className="mono">{m.user_id}</td>
                  <td>{ROLE_LABEL[m.role] || m.role}</td>
                  <td>{STATUS_LABEL[m.status] || m.status}</td>
                </tr>
              ))}
            </tbody>
          </table>
        </div>
      </div>

      <div className="card">
        <h2 className="card-title">{t('API Keys ({name})', { name: activeWsName })}</h2>
        <form onSubmit={createKey} className="row-gap" style={{ marginBottom: 14 }}>
          <input
            aria-label={t('API key name')}
            data-testid="apikey-name-input"
            className="input"
            style={{ maxWidth: 260 }}
            placeholder={t('Key label (e.g. sdk-dev)')}
            value={keyName}
            onChange={(e) => setKeyName(e.target.value)}
          />
          <button type="submit" data-testid="btn-create-apikey" className="btn btn-primary">{t('Create API Key')}</button>
        </form>

        {createdKey && (
          <div className="alert alert-success" style={{ flexDirection: 'column', alignItems: 'stretch' }} data-testid="created-api-key-banner">
            <div className="row-gap" style={{ justifyContent: 'space-between' }}>
              <strong>{t('Save this API key now — it will not be shown again:')}</strong>
              <button type="button" className="btn btn-sm" onClick={() => void copyPlainKey()}>
                {copied ? t('Copied') : t('Copy Key')}
              </button>
            </div>
            <div className="mono" data-testid="created-api-key-value" style={{ fontWeight: 700, wordBreak: 'break-all' }}>
              {createdKey.api_key}
            </div>
            <pre className="pre-box">{`import Anthropic from '@anthropic-ai/sdk';
const client = new Anthropic({
  apiKey: '${createdKey.api_key}',
  baseURL: '${cmaBase}',
});`}</pre>
          </div>
        )}

        <div className="table-wrap">
          <table data-testid="apikeys-table">
            <thead>
              <tr>
                <th>{t('Name')}</th>
                <th>{t('Key ID')}</th>
                <th>{t('Prefix')}</th>
                <th>{t('Status')}</th>
                <th>{t('Actions')}</th>
              </tr>
            </thead>
            <tbody>
              {keys.length === 0 ? (
                <tr><td colSpan={5} className="empty-state">{t('No API keys created for this workspace yet.')}</td></tr>
              ) : (
                keys.map((k) => {
                  const revoked = k.revoked_at > 0;
                  return (
                    <tr key={k.key_id} data-testid={`apikey-row-${k.key_id}`}>
                      <td>{k.name || '—'}</td>
                      <td className="mono">{k.key_id}</td>
                      <td className="mono">{k.key_prefix}...</td>
                      <td>
                        <span className={`pill ${revoked ? 'pill-terminated' : 'pill-success'}`}>
                          {revoked ? t('revoked') : t('active##valid')}
                        </span>
                      </td>
                      <td>
                        {!revoked && (
                          <button
                            type="button"
                            data-testid={`btn-revoke-apikey-${k.key_id}`}
                            className="btn btn-sm btn-danger"
                            onClick={() => void revokeKey(k.key_id)}
                          >
                            {t('Revoke')}
                          </button>
                        )}
                      </td>
                    </tr>
                  );
                })
              )}
            </tbody>
          </table>
        </div>
      </div>
    </div>
  );
};
