import React, { useCallback, useEffect, useState } from 'react';
import { t } from '../../core/i18n';
import { APIRequestError, type WorkspaceSummary } from '../../core/types';
import { useAuth } from '../auth/AuthContext';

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
      setError(err instanceof APIRequestError ? err.message : t('Failed to load workspaces'));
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
      setError(err instanceof APIRequestError ? err.message : t('Failed to create workspace'));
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
      <div className="page-header">
        <div>
          <h1 className="page-title">{t('Workspaces')}</h1>
          <p className="page-subtitle">
            {t('One workspace per person or team. Its API key is their way in to the Console, the CLI and the API.')}
          </p>
        </div>
      </div>

      {error && <div className="alert alert-error" role="alert">{error}</div>}

      {user ? (
        <form onSubmit={create} className="row-gap" style={{ marginBottom: 14 }}>
          <input
            aria-label={t('New workspace name')}
            data-testid="workspace-name-input"
            className="input"
            style={{ maxWidth: 280 }}
            placeholder={t('Name, e.g. the person or the team')}
            value={name}
            onChange={(e) => setName(e.target.value)}
          />
          <button type="submit" data-testid="btn-create-workspace" className="btn btn-primary" disabled={busy || !name.trim()}>
            {t('New workspace')}
          </button>
        </form>
      ) : (
        <p className="field-note" style={{ marginBottom: 14 }}>
          {t('Sign in with an administrator account to create a workspace or switch into one. An API key cannot.')}
        </p>
      )}

      {created && (
        <div className="alert alert-success" style={{ flexDirection: 'column', alignItems: 'stretch' }} data-testid="created-workspace-banner">
          <div className="row-gap" style={{ justifyContent: 'space-between' }}>
            <strong>{t('{name} is ready. Send its user this API key now — it will not be shown again:', { name: created.name })}</strong>
            <button type="button" className="btn btn-sm" data-testid="btn-copy-workspace-key" onClick={() => void copyKey()}>
              {copied ? t('Copied') : t('Copy Key')}
            </button>
          </div>
          <div className="mono" data-testid="created-workspace-key" style={{ fontWeight: 700, wordBreak: 'break-all', userSelect: 'all' }}>
            {created.key}
          </div>
          <div>
            {t('They sign in at {address} under "API Key". The same key works for the CLI and the API.', { address: `${window.location.origin}/ma/` })}
          </div>
        </div>
      )}

      <div className="table-wrap">
        {/* Nine figures side by side: nothing wraps but the date and time of the last activity. */}
        <table data-testid="workspaces-table" style={{ whiteSpace: 'nowrap' }}>
          <thead>
            <tr>
              <th>{t('Workspace')}</th>
              <th>{t('Created')}</th>
              <th>{t('Agents')}</th>
              <th>{t('Sessions')}</th>
              <th>{t('Last activity')}</th>
              <th>{t('Tokens (in/out)')}</th>
              <th>{t('Active time')}</th>
              <th />
            </tr>
          </thead>
          <tbody>
            {rows === null ? (
              <tr><td colSpan={8} className="empty-state">{t('Loading...')}</td></tr>
            ) : (
              rows.map((w) => (
                <tr key={w.group_id} data-testid={`workspace-row-${w.group_id}`}>
                  <td>
                    {w.group_name || '—'}
                    {w.group_id === adminGroupId && (
                      <span className="pill pill-idle" style={{ marginLeft: 8 }} title={t('Its members and its API keys administer this installation.')}>
                        {t('administrators')}
                      </span>
                    )}
                    <div className="mono" style={{ color: 'var(--ink-3)' }}>{w.group_id}</div>
                  </td>
                  <td className="mono">{new Date(w.created_at).toLocaleDateString()}</td>
                  <td className="mono">{w.agents}</td>
                  <td className="mono">{w.sessions}</td>
                  <td className="mono" style={{ whiteSpace: 'normal' }}>{w.last_active_at ? new Date(w.last_active_at).toLocaleString() : '—'}</td>
                  <td className="mono">{w.input_tokens.toLocaleString()} / {w.output_tokens.toLocaleString()}</td>
                  <td className="mono">{duration(w.active_ms)}</td>
                  <td>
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
