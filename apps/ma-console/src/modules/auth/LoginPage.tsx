import React, { useState } from 'react';
import { lang, setLang, t } from '../../core/i18n';
import { APIRequestError } from '../../core/types';
import { OacMarkIcon } from '../layout/ConsoleShell';
import { useAuth } from './AuthContext';

// An administrator signs in with an account; everyone else with the API key of their
// workspace. The browser remembers which, so the second visit opens on the right form.
type Mode = 'login' | 'key' | 'signup';
const MODE_KEY = 'oac_sign_in_with';

function rememberedMode(): Mode {
  try {
    return localStorage.getItem(MODE_KEY) === 'key' ? 'key' : 'login';
  } catch {
    return 'login';
  }
}

export const LoginPage: React.FC<{ onAuthenticated: () => void }> = ({ onAuthenticated }) => {
  const { api, config, refreshMe, clearBanner } = useAuth();
  const [mode, setMode] = useState<Mode>(config.allow_signup && config.first_run ? 'signup' : rememberedMode);
  const [email, setEmail] = useState('');
  const [password, setPassword] = useState('');
  const [apiKey, setApiKey] = useState('');
  const [submitting, setSubmitting] = useState(false);
  const [error, setError] = useState('');

  const submit = async (e: React.FormEvent) => {
    e.preventDefault();
    setError('');
    setSubmitting(true);
    try {
      if (mode === 'key') {
        await api.loginWithKey(apiKey.trim());
        await refreshMe();
      } else {
        const res =
          mode === 'signup'
            ? await api.signup(email.trim(), password)
            : await api.login(email.trim(), password);
        await refreshMe(res.user.group_id);
      }
      try {
        localStorage.setItem(MODE_KEY, mode === 'key' ? 'key' : 'login');
      } catch {
        // without storage the next visit opens on the account form
      }
      // A refused attempt (sign-up closed, rate limit) must not follow the user into the console as a banner.
      clearBanner();
      onAuthenticated();
    } catch (err) {
      if (mode === 'key' && err instanceof APIRequestError && err.status === 401) {
        setError(t('This API key is not valid. Check that you copied all of it, or ask your administrator for a new one.'));
      } else if (err instanceof APIRequestError) {
        setError(err.message);
      } else {
        setError(t('Authentication failed.'));
      }
    } finally {
      setSubmitting(false);
    }
  };

  return (
    <div className="auth-screen">
      <div className="auth-card">
        <div className="auth-brand-row" style={{ marginBottom: 18 }}>
          <span className="brand-mark-frame">
            <OacMarkIcon size={22} />
          </span>
          <div className="auth-brand">{config.brand || 'OpenAgentCore'}</div>
        </div>
        <div className="tabs">
          {(['login', 'key', ...(config.allow_signup ? ['signup'] : [])] as Mode[]).map((m) => (
            <button
              key={m}
              type="button"
              data-testid={`tab-${m}`}
              className={`tab-btn ${mode === m ? 'active' : ''}`}
              onClick={() => {
                setMode(m);
                setError('');
              }}
            >
              {m === 'login' ? t('Sign In') : m === 'key' ? t('API Key') : t('Create Account')}
            </button>
          ))}
        </div>

        {error && (
          <div className="alert alert-error" role="alert" data-testid="auth-error">
            <span>{error}</span>
          </div>
        )}

        <form onSubmit={submit} data-testid="auth-form">
          {mode === 'key' ? (
            <div className="field">
              <label htmlFor="auth-key">{t('API key')}</label>
              <input
                id="auth-key"
                data-testid="auth-key"
                className="input mono"
                type="password"
                required
                autoComplete="off"
                placeholder="oac_..."
                value={apiKey}
                onChange={(e) => setApiKey(e.target.value)}
              />
              <p className="field-note">{t('The key of your workspace. The administrator of this installation gives it to you.')}</p>
            </div>
          ) : (
            <>
              <div className="field">
                <label htmlFor="auth-email">{t('Email')}</label>
                <input
                  id="auth-email"
                  data-testid="auth-email"
                  className="input"
                  type="email"
                  required
                  autoComplete="email"
                  placeholder="developer@example.com"
                  value={email}
                  onChange={(e) => setEmail(e.target.value)}
                />
              </div>
              <div className="field">
                <label htmlFor="auth-password">{t('Password')}</label>
                <input
                  id="auth-password"
                  data-testid="auth-password"
                  className="input"
                  type="password"
                  required
                  minLength={6}
                  autoComplete={mode === 'signup' ? 'new-password' : 'current-password'}
                  placeholder={mode === 'signup' ? t('At least 6 characters') : t('Password')}
                  value={password}
                  onChange={(e) => setPassword(e.target.value)}
                />
              </div>
            </>
          )}
          <button
            type="submit"
            data-testid="auth-submit"
            className="btn btn-primary"
            style={{ width: '100%', height: 38 }}
            disabled={submitting}
          >
            {submitting ? t('Working...') : mode === 'signup' ? t('Create Account') : t('Sign In')}
          </button>
        </form>
        <button type="button" data-testid="auth-lang" className="auth-lang" onClick={() => setLang(lang === 'zh' ? 'en' : 'zh')}>
          {lang === 'zh' ? 'English' : '中文'}
        </button>
      </div>
    </div>
  );
};
