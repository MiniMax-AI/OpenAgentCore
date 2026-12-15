import React, { useCallback, useEffect, useState } from 'react';
import { t } from '../../core/i18n';
import { APIRequestError, type WorkspaceSummary } from '../../core/types';
import { useAuth } from '../auth/AuthContext';
import { IdChip, PageHead, Toolbar } from '../ui/controls';
import { Icon } from '../ui/icons';

// 3725000 ms reads 1:02:05.
function duration(ms: number): string {
  const s = Math.round(ms / 1000);
  const two = (n: number) => String(n).padStart(2, '0');
  return `${Math.floor(s / 3600)}:${two(Math.floor(s / 60) % 60)}:${two(s % 60)}`;
}

// The administrator's view of who uses the installation: one row per workspace with its
// size and usage, none of its content. Giving someone access is one action here, because
// a new workspace comes with the key to send them.
export const WorkspacesPage: React.FC = () => {
  const { api, user, adminGroupId, currentGroupId, switchingGroup, switchGroup, refreshMe } = useAuth();
  const [rows, setRows] = useState<WorkspaceSummary[] | null>(null);
  const [name, setName] = useState('');
  const [created, setCreated] = useState<{ name: string; key: string } | null>(null);
  const [copied, setCopied] = useState(false);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState('');

  const load = useCallback(async () => {
    try {
      setRows((await api.listWorkspaces()).data || []);
    } catch (err) {
      setError(err instanceof APIRequestError ? err.message : t('Failed to load spaces'));
    }
  }, [api]);

  useEffect(() => {
    void load();
  }, [load]);

  const create = async (e: React.FormEvent) => {
    e.preventDefault();
    if (!name.trim()) return;
    setBusy(true);
    setError('');
    setCopied(false);
    try {
      const ws = await api.createWorkspace(name.trim());
      setCreated({ name: ws.group_name, key: ws.first_key.api_key });
      setName('');
      // The sidebar's list of workspaces gets the new one too.
      await Promise.all([load(), refreshMe()]);
    } catch (err) {
      setError(err instanceof APIRequestError ? err.message : t('Failed to create space'));
    } finally {
      setBusy(false);
    }
  };

  const copyKey = async () => {
    if (!created) return;
    try {
      await navigator.clipboard.writeText(created.key);
      setCopied(true);
    } catch {
      // No clipboard on a plain-http address; the key stays on the page and one click selects it.
    }
  };

  return (
    <div>
      <PageHead title={t('Spaces')} />
      <Toolbar>
        {user ? (
          <form onSubmit={create} className="row-gap">
            <input
              aria-label={t('New space name')}
              data-testid="workspace-name-input"
              className="input"
              style={{ width: 240 }}
              placeholder={t('Name')}
              value={name}
              onChange={(e) => setName(e.target.value)}
            />
            <button type="submit" data-testid="btn-create-workspace" className="btn btn-primary" disabled={busy || !name.trim()}>
              <Icon name="plus" />
              {t('New space')}
            </button>
          </form>
        ) : (
          <p className="field-note" style={{ margin: 0 }}>
            {t('Creating or switching spaces needs an administrator account, not an API key.')}
          </p>
        )}
      </Toolbar>

      {error && <div className="alert alert-error" role="alert">{error}</div>}

      {created && (
        <div className="alert alert-success reveal" data-testid="created-workspace-banner">
          <div className="reveal-head">
            <strong>{t('API key of {name}, shown once:', { name: created.name })}</strong>
            <button type="button" className="btn btn-sm" data-testid="btn-copy-workspace-key" onClick={() => void copyKey()}>
              {copied ? t('Copied') : t('Copy Key')}
            </button>
          </div>
          <div className="mono reveal-value" data-testid="created-workspace-key">
            {created.key}
          </div>
          <div>
            {t('Its user signs in at {address} under "API Key".', { address: `${window.location.origin}/ma/` })}
          </div>
        </div>
      )}

      <div className="table-wrap">
        {/* Nine figures side by side: nothing wraps but the date and time of the last activity. */}
        <table data-testid="workspaces-table" style={{ whiteSpace: 'nowrap' }}>
          <thead>
            <tr>
              <th>{t('Space')}</th>
              <th>{t('Created')}</th>
              <th>{t('Agents')}</th>
              <th>{t('Sessions')}</th>
              <th>{t('Last activity')}</th>
              <th>{t('Tokens (in/out)')}</th>
              <th>{t('Active time')}</th>
              <th className="cell-actions" />
            </tr>
          </thead>
          <tbody>
            {rows === null ? (
              <tr><td colSpan={8} className="empty-state">{t('Loading...')}</td></tr>
            ) : (
              rows.map((w) => (
                <tr key={w.group_id} data-testid={`workspace-row-${w.group_id}`}>
                  <td>
                    <div className="cell-main">
                      <span className="cell-title">
                        {w.group_name || '—'}
                        {w.group_id === adminGroupId && <span className="badge" style={{ marginLeft: 8 }}>{t('administrators')}</span>}
                      </span>
                      <IdChip id={w.group_id} />
                    </div>
                  </td>
                  <td>{new Date(w.created_at).toLocaleDateString()}</td>
                  <td className="mono">{w.agents}</td>
                  <td className="mono">{w.sessions}</td>
                  <td style={{ whiteSpace: 'normal' }}>{w.last_active_at ? new Date(w.last_active_at).toLocaleString() : '—'}</td>
                  <td className="mono">{w.input_tokens.toLocaleString()} / {w.output_tokens.toLocaleString()}</td>
                  <td className="mono">{duration(w.active_ms)}</td>
                  <td className="cell-actions">
                    {w.group_id === currentGroupId ? (
                      <span className="pill pill-success">{t('current')}</span>
                    ) : user && (
                      <button
                        type="button"
                        data-testid={`btn-switch-group-${w.group_id}`}
                        className="btn btn-sm"
                        disabled={switchingGroup}
                        onClick={() => void switchGroup(w.group_id)}
                      >
                        {t('Switch')}
                      </button>
                    )}
                  </td>
                </tr>
              ))
            )}
          </tbody>
        </table>
      </div>
    </div>
  );
};
