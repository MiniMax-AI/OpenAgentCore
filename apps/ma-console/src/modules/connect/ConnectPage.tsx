import React, { useEffect, useState } from 'react';
import { t } from '../../core/i18n';
import type { AgentCredentialNeed } from '../../core/types';
import { OacMarkIcon } from '../layout/ConsoleShell';

interface Link {
  agent_name: string;
  credentials: AgentCredentialNeed[];
}

// What the server answers a link with, in the reader's language where the page knows it.
async function ask(token: string, values?: Record<string, string>): Promise<Link> {
  const res = await fetch(`/v1/connect/${encodeURIComponent(token)}`, {
    method: values ? 'POST' : 'GET',
    headers: values ? { 'Content-Type': 'application/json' } : undefined,
    body: values ? JSON.stringify({ values }) : undefined,
    credentials: 'omit',
  });
  if (res.ok) return (await res.json()) as Link;
  if (res.status === 404) throw new Error(t('This link has been used or has expired. Ask for a new one.'));
  if (res.status === 429) throw new Error(t('Too many attempts. Try again in a minute.'));
  const body = (await res.json().catch(() => ({}))) as { error?: { message?: string } };
  throw new Error(body.error?.message || t('Request failed ({status})', { status: res.status }));
}

/**
 * The page a connect link opens, for whoever holds the link: the values an agent still
 * needs, entered once. It needs no sign-in and shows nothing that is already stored.
 */
export const ConnectPage: React.FC<{ token: string }> = ({ token }) => {
  const [link, setLink] = useState<Link | null>(null);
  const [values, setValues] = useState<Record<string, string>>({});
  const [error, setError] = useState('');
  const [busy, setBusy] = useState(false);
  const [done, setDone] = useState(false);

  useEffect(() => {
    let live = true;
    ask(token).then((l) => live && setLink(l), (err: Error) => live && setError(err.message));
    return () => {
      live = false;
    };
  }, [token]);

  const submit = async (e: React.FormEvent) => {
    e.preventDefault();
    setError('');
    setBusy(true);
    try {
      await ask(token, values);
      setDone(true);
    } catch (err) {
      setError((err as Error).message);
    } finally {
      setBusy(false);
    }
  };

  return (
    <div className="auth-screen">
      <div className="auth-card" data-testid="connect-page">
        <div className="auth-brand-row">
          <span className="brand-mark-frame">
            <OacMarkIcon size={22} />
          </span>
          <div className="auth-brand" data-testid="connect-agent">{link ? link.agent_name : 'OpenAgentCore'}</div>
        </div>
        {error && (
          <div className="alert alert-error" role="alert" data-testid="connect-error">
            <span>{error}</span>
          </div>
        )}
        {done || link?.credentials.length === 0 ? (
          <div className="alert alert-success" data-testid="connect-done">{t('Saved. You can close this page.')}</div>
        ) : link ? (
          <form onSubmit={submit} data-testid="connect-form">
            {link.credentials.map((c) => (
              <div className="field" key={c.name}>
                <label htmlFor={`connect-${c.name}`} className="mono">{c.name}</label>
                <input
                  id={`connect-${c.name}`}
                  data-testid={`connect-${c.name}`}
                  className="input mono"
                  type={c.secret ? 'password' : 'text'}
                  autoComplete="off"
                  required
                  value={values[c.name] || ''}
                  onChange={(e) => setValues({ ...values, [c.name]: e.target.value })}
                />
                {c.secret && <div className="cell-sub">{t('Sent only to {hosts}', { hosts: (c.allowed_hosts || []).join(', ') })}</div>}
              </div>
            ))}
            <button type="submit" data-testid="connect-submit" className="btn btn-primary" style={{ width: '100%', height: 38 }} disabled={busy}>
              {busy ? t('Saving...') : t('Save')}
            </button>
          </form>
        ) : (
          !error && <div className="empty-state">{t('Loading...')}</div>
        )}
      </div>
    </div>
  );
};
