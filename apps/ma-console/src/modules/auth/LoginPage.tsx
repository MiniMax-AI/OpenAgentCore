import React, { useState } from 'react';
import { APIRequestError } from '../../core/types';
import { OacMarkIcon } from '../layout/ConsoleShell';
import { useAuth } from './AuthContext';

export const LoginPage: React.FC<{ onAuthenticated: () => void }> = ({ onAuthenticated }) => {
  const { api, config, refreshMe, clearBanner } = useAuth();
  const [mode, setMode] = useState<'login' | 'signup'>(config.allow_signup && config.first_run ? 'signup' : 'login');
  const [email, setEmail] = useState('');
  const [password, setPassword] = useState('');
  const [submitting, setSubmitting] = useState(false);
  const [error, setError] = useState('');

  const submit = async (e: React.FormEvent) => {
    e.preventDefault();
    setError('');
    setSubmitting(true);
    try {
      const res =
        mode === 'signup'
          ? await api.signup(email.trim(), password)
          : await api.login(email.trim(), password);
      await refreshMe(res.user.group_id);
      // A refused attempt (sign-up closed, rate limit) must not follow the user into the console as a banner.
      clearBanner();
      onAuthenticated();
    } catch (err) {
      if (err instanceof APIRequestError) {
        setError(err.message);
      } else {
        setError('Authentication failed.');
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
        {config.allow_signup && (
          <div className="tabs">
            <button
              type="button"
              data-testid="tab-login"
              className={`tab-btn ${mode === 'login' ? 'active' : ''}`}
              onClick={() => {
                setMode('login');
                setError('');
              }}
            >
              Sign In
            </button>
            <button
              type="button"
              data-testid="tab-signup"
              className={`tab-btn ${mode === 'signup' ? 'active' : ''}`}
              onClick={() => {
                setMode('signup');
                setError('');
              }}
            >
              Create Account
            </button>
          </div>
        )}

        {error && (
          <div className="alert alert-error" role="alert" data-testid="auth-error">
            <span>{error}</span>
          </div>
        )}

        <form onSubmit={submit} data-testid="auth-form">
          <div className="field">
            <label htmlFor="auth-email">Email</label>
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
            <label htmlFor="auth-password">Password</label>
            <input
              id="auth-password"
              data-testid="auth-password"
              className="input"
              type="password"
              required
              minLength={6}
              autoComplete={mode === 'signup' ? 'new-password' : 'current-password'}
              placeholder={mode === "signup" ? "At least 6 characters" : "Password"}
              value={password}
              onChange={(e) => setPassword(e.target.value)}
            />
          </div>
          <button
            type="submit"
            data-testid="auth-submit"
            className="btn btn-primary"
            style={{ width: '100%', height: 38 }}
            disabled={submitting}
          >
            {submitting ? 'Working...' : mode === 'signup' ? 'Create Account' : 'Sign In'}
          </button>
        </form>
      </div>
    </div>
  );
};
