import React, { useCallback, useEffect, useState } from 'react';
import { t } from '../../core/i18n';
import { APIRequestError, type APIKeyCreated, type APIKeyView, type GroupMember } from '../../core/types';
import { useAuth } from '../auth/AuthContext';
import { copyText, IdChip, ListBody, PageHead, Pair, Pairs, Panel, RowActions } from '../ui/controls';
import { Icon } from '../ui/icons';

const ROLE_LABEL: Record<string, string> = { owner: t('owner'), admin: t('admin'), member: t('member') };
const STATUS_LABEL: Record<string, string> = { active: t('active'), revoked: t('revoked') };

export const AccountPage: React.FC = () => {
  const { api, user, groups, currentGroupId, currentRole, adminGroupId, workspaceEpoch } = useAuth();
  // Members and keys of the administrators' workspace run the whole installation, so the
  // page says it where they are added.
  const inAdminWorkspace = currentGroupId === adminGroupId;
  const [members, setMembers] = useState<GroupMember[]>([]);
  const [keys, setKeys] = useState<APIKeyView[]>([]);
  const [createdKey, setCreatedKey] = useState<APIKeyCreated | null>(null);
  const [copied, setCopied] = useState(false);

  const activeWsName = groups.find((g) => g.group_id === currentGroupId)?.group_name || currentGroupId;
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
      setError(err instanceof APIRequestError ? err.message : t('Failed to load space details'));
    }
  }, [api, workspaceEpoch]);

  useEffect(() => {
    setCreatedKey(null);
    setCopied(false);
    setError('');
    void load();
  }, [load, currentGroupId]);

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
      const created = await api.createAPIKey(keyName.trim());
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
    // Without a clipboard the key stays on the page to be selected by hand.
    if (await copyText(createdKey.api_key)) setCopied(true);
  };

  return (
    <div>
      <PageHead title={t('Account & Keys')} />

      {error && <div className="alert alert-error" data-testid="account-error">{error}</div>}

      <Panel title={t('Account')}>
        <Pairs>
          <Pair label={t('Email')}>{user?.email}</Pair>
          <Pair label={t('User ID')}>{user && <IdChip id={user.user_id} />}</Pair>
          <Pair label={t('Space')}><IdChip id={currentGroupId} testId="active-group-id" /></Pair>
          <Pair label={t('Role')}>{ROLE_LABEL[currentRole] || currentRole}</Pair>
        </Pairs>
      </Panel>

      <div className="section-head">
        <h2 className="section-title">{t('Members ({name})', { name: activeWsName })}</h2>
        <form onSubmit={addMember} className="row-gap">
          <input
            aria-label={t('Member email')}
            data-testid="member-email-input"
            className="input"
            style={{ width: 220 }}
            type="email"
            placeholder={t('Email')}
            value={memberEmail}
            onChange={(e) => setMemberEmail(e.target.value)}
          />
          <select
            aria-label={t('Member role')}
            data-testid="member-role-select"
            className="select"
            style={{ width: 130 }}
            value={memberRole}
            onChange={(e) => setMemberRole(e.target.value as 'member' | 'admin')}
          >
            <option value="member">{t('member')}</option>
            <option value="admin">{t('admin')}</option>
          </select>
          <button type="submit" data-testid="btn-add-member" className="btn btn-primary"><Icon name="plus" />{t('Add')}</button>
        </form>
      </div>
      {inAdminWorkspace && (
        <p className="field-note" style={{ margin: '0 0 12px' }}>{t('Members of this space administer the installation.')}</p>
      )}
      <div className="table-wrap">
        <table data-testid="members-table">
          <thead>
            <tr>
              <th>{t('Email')}</th>
              <th>{t('Role')}</th>
              <th>{t('Status')}</th>
            </tr>
          </thead>
          <tbody>
            {members.map((m) => (
              <tr key={m.user_id}>
                <td>
                  <div className="cell-main">
                    <span className="cell-title">{m.email}</span>
                    <IdChip id={m.user_id} />
                  </div>
                </td>
                <td>{ROLE_LABEL[m.role] || m.role}</td>
                <td>{STATUS_LABEL[m.status] || m.status}</td>
              </tr>
            ))}
          </tbody>
        </table>
      </div>

      <div className="section-head">
        <h2 className="section-title">{t('API Keys ({name})', { name: activeWsName })}</h2>
        <form onSubmit={createKey} className="row-gap">
          <input
            aria-label={t('API key name')}
            data-testid="apikey-name-input"
            className="input"
            style={{ width: 220 }}
            placeholder={t('Name')}
            required
            value={keyName}
            onChange={(e) => setKeyName(e.target.value)}
          />
          <button type="submit" data-testid="btn-create-apikey" className="btn btn-primary"><Icon name="plus" />{t('Create')}</button>
        </form>
      </div>
      {inAdminWorkspace && (
        <p className="field-note" style={{ margin: '0 0 12px' }} data-testid="apikeys-note">
          {t('Keys of this space are administrator keys. To give someone else access, create a space for them under Spaces.')}
        </p>
      )}

      {createdKey && (
        <div className="alert alert-success reveal" data-testid="created-api-key-banner">
          <div className="reveal-head">
            <strong>{t('API key, shown once:')}</strong>
            <button type="button" className="btn btn-sm" onClick={() => void copyPlainKey()}>
              {copied ? t('Copied') : t('Copy Key')}
            </button>
          </div>
          <div className="mono reveal-value" data-testid="created-api-key-value">
            {createdKey.api_key}
          </div>
        </div>
      )}

      <ListBody loading={false} count={keys.length} empty={t('No API keys yet.')}>
        <table data-testid="apikeys-table">
          <thead>
            <tr>
              <th>{t('Name')}</th>
              <th>{t('Prefix')}</th>
              <th>{t('Status')}</th>
              <th className="cell-actions" />
            </tr>
          </thead>
          <tbody>
            {keys.map((k) => {
              const revoked = k.revoked_at > 0;
              return (
                <tr key={k.key_id} data-testid={`apikey-row-${k.key_id}`}>
                  <td>
                    <div className="cell-main">
                      <span className="cell-title">{k.name || '—'}</span>
                      <IdChip id={k.key_id} />
                    </div>
                  </td>
                  <td className="mono">{k.key_prefix}...</td>
                  <td>
                    <span className={`pill ${revoked ? 'pill-terminated' : 'pill-success'}`}>
                      {revoked ? t('revoked') : t('active##valid')}
                    </span>
                  </td>
                  <td className="cell-actions">
                    <RowActions
                      actions={[
                        !revoked && { label: t('Revoke'), icon: 'ban', danger: true, testId: `btn-revoke-apikey-${k.key_id}`, onClick: () => void revokeKey(k.key_id) },
                      ]}
                    />
                  </td>
                </tr>
              );
            })}
          </tbody>
        </table>
      </ListBody>
    </div>
  );
};
