import React, { useEffect, useRef, useState } from 'react';
import { lang, setLang, t, type Lang } from '../../core/i18n';
import { useAuth } from '../auth/AuthContext';
import { Icon } from '../ui/icons';

export interface NavEntry {
  path: string;
  label: string;
  testId: string;
  // Who sees it. Without it, everyone: the entry is about the workspace's own things.
  //   admin: administrators: the installation, and the setup steps only they can carry out.
  //   account: an administrator signed in with an account, who can hand out access.
  only?: 'admin' | 'account';
}

interface NavGroup {
  id: string;
  label: string;
  items: NavEntry[];
}

const NAV_GROUPS: NavGroup[] = [
  {
    id: 'resources',
    label: t('Resources'),
    items: [
      { path: '/quick-start', label: t('Quick Start'), testId: 'nav-quick-start', only: 'admin' },
      { path: '/templates', label: t('Templates'), testId: 'nav-templates' },
      { path: '/agents', label: t('Agents'), testId: 'nav-agents' },
      { path: '/environments', label: t('Environments'), testId: 'nav-environments' },
      { path: '/skills', label: t('Skills'), testId: 'nav-skills' },
      { path: '/files', label: t('Files'), testId: 'nav-files' },
      { path: '/vaults', label: t('Vaults'), testId: 'nav-vaults' },
      { path: '/memory-stores', label: t('Memory Stores'), testId: 'nav-memory' },
      { path: '/sessions', label: t('Sessions'), testId: 'nav-sessions' },
      { path: '/webhooks', label: t('Webhook Endpoints'), testId: 'nav-webhooks' },
      { path: '/automations', label: t('Automations'), testId: 'nav-automations' },
      { path: '/traces', label: t('Traces & Map'), testId: 'nav-traces' },
    ],
  },
  {
    id: 'space',
    label: t('Space Management'),
    items: [
      { path: '/account', label: t('Account & Keys'), testId: 'nav-account', only: 'account' },
      { path: '/usage', label: t('Usage'), testId: 'nav-usage' },
    ],
  },
  {
    id: 'system',
    label: t('System'),
    items: [
      { path: '/models', label: t('Model Configs'), testId: 'nav-models', only: 'admin' },
      { path: '/spaces', label: t('Spaces'), testId: 'nav-workspaces', only: 'admin' },
      { path: '/cluster', label: t('Cluster'), testId: 'nav-cluster', only: 'admin' },
      { path: '/edge', label: t('Edge Dispatchers'), testId: 'nav-edge', only: 'admin' },
    ],
  },
];

type ThemePref = 'light' | 'dark' | 'system';

const ROLE_LABEL: Record<string, string> = { owner: t('owner'), admin: t('admin'), member: t('member') };

function applyThemePreference(pref: ThemePref): void {
  try {
    localStorage.setItem('oac_theme', pref);
  } catch {
    // Ignore storage failures
  }
  const prefersDark =
    typeof window !== 'undefined' &&
    Boolean(window.matchMedia?.('(prefers-color-scheme: dark)').matches);
  const resolved = pref === 'dark' || (pref === 'system' && prefersDark) ? 'dark' : 'light';
  const root = document.documentElement;
  root.setAttribute('data-theme', resolved);
  root.dataset.themePref = pref;
  if (resolved === 'dark') {
    root.classList.add('dark');
  } else {
    root.classList.remove('dark');
  }
}

export const OacMarkIcon: React.FC<{ size?: number }> = ({ size = 18 }) => (
  <svg viewBox="232 244 756 780" width={size} height={size} aria-hidden="true">
    <path
      d="M 588.500 247.500 C 482.038 258.932, 384.992 313.332, 317.342 399.500 C 241.675 495.881, 215.170 625.903, 247.575 741.747 C 285.409 876.998, 396.299 984.807, 527.500 1013.894 C 573.849 1024.169, 627.260 1025.623, 677 1017.964 C 780.514 1002.024, 876.331 944.643, 948.289 855.500 C 967.400 831.824, 987.086 801.273, 985.647 797.522 C 984.937 795.673, 904.376 744.245, 903.572 745.128 C 903.385 745.332, 901.319 749.325, 898.980 754 C 892.404 767.143, 880.011 786.376, 870.305 798.499 C 861.349 809.685, 841.417 831, 839.911 831 C 839.456 831, 838.926 782.513, 838.732 723.250 C 838.422 628.124, 838.183 614.283, 836.696 605.117 C 816.784 482.366, 703.587 402.140, 584.478 426.362 C 501.463 443.243, 431.784 511.254, 414 592.759 C 391.575 695.536, 444.831 796.779, 540 832.292 C 593.282 852.175, 661.017 845.557, 715.796 815.117 C 727.188 808.787, 741.006 799.755, 743.477 797.025 C 744.485 795.911, 745.690 795, 746.155 795 C 746.620 795, 747 817.488, 747 844.974 L 747 894.949 744.056 896.471 C 738.990 899.091, 717.003 907.070, 705.123 910.599 C 657.494 924.751, 607.787 926.746, 561.151 916.378 C 448.026 891.230, 357.961 799.046, 338.509 688.500 C 308.967 520.602, 428.454 363.695, 600.492 344.473 C 714.005 331.789, 825.907 394.237, 886.008 503.808 C 892.987 516.532, 893.355 516.997, 895.386 515.673 C 898.015 513.958, 931.494 493.905, 955.500 479.665 C 965.400 473.792, 974.115 468.594, 974.867 468.113 C 977.865 466.193, 950.810 421.104, 933.996 400 C 864.951 313.340, 778.345 263.056, 673 248.466 C 656.745 246.215, 605.885 245.634, 588.500 247.500 M 607.585 516.107 C 555.949 523.638, 513.408 564.461, 504.530 615 C 493.290 678.986, 530.313 736.554, 592.500 751.785 C 605.725 755.025, 637.608 754.155, 652.500 750.149 C 733.815 728.273, 770.193 636.477, 724.629 568.135 C 699.042 529.755, 653.329 509.435, 607.585 516.107"
      fill="currentColor"
      fillRule="evenodd"
    />
  </svg>
);

const NavIcon: React.FC<{ path: string }> = ({ path }) => {
  const props = {
    width: 16,
    height: 16,
    viewBox: '0 0 24 24',
    fill: 'none',
    stroke: 'currentColor',
    strokeWidth: 1.75,
    strokeLinecap: 'round' as const,
    strokeLinejoin: 'round' as const,
    'aria-hidden': true as const,
  };
  switch (path) {
    case '/quick-start':
      return (
        <svg {...props}>
          <path d="M4 14a1 1 0 0 1-.78-1.63l9.9-10.2a.5.5 0 0 1 .86.46l-1.92 6.02A1 1 0 0 0 13 10h7a1 1 0 0 1 .78 1.63l-9.9 10.2a.5.5 0 0 1-.86-.46l1.92-6.02A1 1 0 0 0 11 14z" />
        </svg>
      );
    case '/sessions':
      return (
        <svg {...props}>
          <path d="M21 12h-8" /><path d="M21 6H8" /><path d="M21 18h-8" />
          <path d="M3 6v4c0 1.1.9 2 2 2h3" /><path d="M3 10v6c0 1.1.9 2 2 2h3" />
        </svg>
      );
    case '/traces':
      return (
        <svg {...props}>
          <rect x="16" y="16" width="6" height="6" rx="1" />
          <rect x="2" y="16" width="6" height="6" rx="1" />
          <rect x="9" y="2" width="6" height="6" rx="1" />
          <path d="M5 16v-3a1 1 0 0 1 1-1h12a1 1 0 0 1 1 1v3" />
          <path d="M12 12V8" />
        </svg>
      );
    case '/cluster':
      return (
        <svg {...props}>
          <rect x="3" y="3" width="7" height="7" rx="1.5" /><rect x="14" y="3" width="7" height="7" rx="1.5" />
          <rect x="3" y="14" width="7" height="7" rx="1.5" /><rect x="14" y="14" width="7" height="7" rx="1.5" />
          <path d="M10 6.5h4" /><path d="M6.5 10v4" /><path d="M17.5 10v4" />
        </svg>
      );
    case '/usage':
      return (
        <svg {...props}>
          <path d="M22 12h-2.48a2 2 0 0 0-1.93 1.46l-2.35 8.36a.25.25 0 0 1-.48 0L9.24 2.18a.25.25 0 0 0-.48 0l-2.35 8.36A2 2 0 0 1 4.49 12H2" />
        </svg>
      );
    case '/templates':
      return (
        <svg {...props}>
          <rect width="18" height="7" x="3" y="3" rx="1" /><rect width="9" height="7" x="3" y="14" rx="1" /><rect width="5" height="7" x="16" y="14" rx="1" />
        </svg>
      );
    case '/agents':
      return (
        <svg {...props}>
          <path d="M12 8V4H8" /><rect width="16" height="12" x="4" y="8" rx="2" />
          <path d="M2 14h2" /><path d="M20 14h2" /><path d="M15 13v2" /><path d="M9 13v2" />
        </svg>
      );
    case '/automations':
      return (
        <svg {...props}>
          <circle cx="12" cy="12" r="10" /><polyline points="12 6 12 12 16 14" />
        </svg>
      );
    case '/skills':
      return (
        <svg {...props}>
          <path d="M15.39 4.39a1 1 0 0 0 1.68-.474 2.5 2.5 0 1 1 3.014 3.015 1 1 0 0 0-.474 1.68l1.683 1.682a2.414 2.414 0 0 1 0 3.414L19.61 15.39a1 1 0 0 1-1.68-.474 2.5 2.5 0 1 0-3.014 3.015 1 1 0 0 1 .474 1.68l-1.683 1.682a2.414 2.414 0 0 1-3.414 0L8.61 19.61a1 1 0 0 0-1.68.474 2.5 2.5 0 1 1-3.014-3.015 1 1 0 0 0 .474-1.68l-1.683-1.682a2.414 2.414 0 0 1 0-3.414L4.39 8.61a1 1 0 0 1 1.68.474 2.5 2.5 0 1 0 3.014-3.015 1 1 0 0 1-.474-1.68l1.683-1.682a2.414 2.414 0 0 1 3.414 0z" />
        </svg>
      );
    case '/files':
      return (
        <svg {...props}>
          <path d="M15 2H6a2 2 0 0 0-2 2v16a2 2 0 0 0 2 2h12a2 2 0 0 0 2-2V7Z" />
          <path d="M14 2v4a2 2 0 0 0 2 2h4" /><path d="M10 9H8" /><path d="M16 13H8" /><path d="M16 17H8" />
        </svg>
      );
    case '/vaults':
      return (
        <svg {...props}>
          <rect width="18" height="18" x="3" y="3" rx="2" />
          <circle cx="12" cy="12" r="3" /><path d="M12 9v-2" /><path d="M12 17v-2" /><path d="M9 12H7" /><path d="M17 12h-2" />
        </svg>
      );
    case '/memory-stores':
      return (
        <svg {...props}>
          <ellipse cx="12" cy="5" rx="9" ry="3" />
          <path d="M3 5v14a9 3 0 0 0 18 0V5" /><path d="M3 12a9 3 0 0 0 18 0" />
        </svg>
      );
    case '/environments':
      return (
        <svg {...props}>
          <path d="m12.83 2.18a2 2 0 0 0-1.66 0L2.6 6.08a1 1 0 0 0 0 1.83l8.58 3.91a2 2 0 0 0 1.66 0l8.58-3.9a1 1 0 0 0 0-1.83Z" />
          <path d="m22 17.65-9.17 4.16a2 2 0 0 1-1.66 0L2 17.65" />
          <path d="m22 12.65-9.17 4.16a2 2 0 0 1-1.66 0L2 12.65" />
        </svg>
      );
    case '/edge':
      return (
        <svg {...props}>
          <rect width="20" height="8" x="2" y="2" rx="2" /><rect width="20" height="8" x="2" y="14" rx="2" />
          <line x1="6" x2="6.01" y1="6" y2="6" /><line x1="6" x2="6.01" y1="18" y2="18" />
        </svg>
      );
    case '/webhooks':
      return (
        <svg {...props}>
          <path d="M18 16.98h-5.99c-1.1 0-1.95.94-2.48 1.9A4 4 0 0 1 2 17c.01-.7.2-1.4.57-2" />
          <path d="m6 17 3.13-5.78c.53-.97.1-2.18-.5-3.1a4 4 0 1 1 6.89-4.06" />
          <path d="m12 6 3.13 5.73C15.66 12.7 16.9 13 18 13a4 4 0 0 1 0 8" />
        </svg>
      );
    case '/spaces':
      return (
        <svg {...props}>
          <path d="M16 21v-2a4 4 0 0 0-4-4H6a4 4 0 0 0-4 4v2" /><circle cx="9" cy="7" r="4" />
          <path d="M22 21v-2a4 4 0 0 0-3-3.87" /><path d="M16 3.13a4 4 0 0 1 0 7.75" />
        </svg>
      );
    case '/models':
      return (
        <svg {...props}>
          <rect width="16" height="16" x="4" y="4" rx="2" /><rect width="6" height="6" x="9" y="9" rx="1" />
          <path d="M15 2v2" /><path d="M15 20v2" /><path d="M2 15h2" /><path d="M2 9h2" />
          <path d="M20 15h2" /><path d="M20 9h2" /><path d="M9 2v2" /><path d="M9 20v2" />
        </svg>
      );
    default:
      return (
        <svg {...props}>
          <path d="M20 7h-9" /><path d="M14 17H5" /><circle cx="17" cy="17" r="3" /><circle cx="7" cy="7" r="3" />
        </svg>
      );
  }
};

export const ConsoleShell: React.FC<{
  route: string;
  navigate: (subpath: string) => void;
  children: React.ReactNode;
}> = ({ route, navigate, children }) => {
  const { config, user, isAdmin, adminGroupId, groups, currentGroupId, currentRole, switchingGroup, banner, clearBanner, switchGroup, logout } = useAuth();
  const canSee = (item: NavEntry) => (item.only === 'admin' ? isAdmin : item.only === 'account' ? isAdmin && !!user : true);
  // An administrator who has switched into someone else's workspace is told so on every page.
  const visiting = isAdmin && !!adminGroupId && currentGroupId !== adminGroupId;
  const workspaceName = groups.find((g) => g.group_id === currentGroupId)?.group_name || currentGroupId;
  const [themePref, setThemePref] = useState<ThemePref>(() => {
    try {
      const saved = localStorage.getItem('oac_theme');
      if (saved === 'light' || saved === 'dark' || saved === 'system') return saved;
    } catch {
      // ignore
    }
    return 'light';
  });

  useEffect(() => {
    applyThemePreference(themePref);
    if (themePref !== 'system' || !window.matchMedia) return;
    const mq = window.matchMedia('(prefers-color-scheme: dark)');
    const listener = () => applyThemePreference('system');
    mq.addEventListener?.('change', listener);
    return () => mq.removeEventListener?.('change', listener);
  }, [themePref]);

  // Narrow screens: the sidebar is a drawer opened from the top bar.
  const [navOpen, setNavOpen] = useState(false);
  const menuBtnRef = useRef<HTMLButtonElement | null>(null);

  useEffect(() => {
    setNavOpen(false);
  }, [route]);

  useEffect(() => {
    if (!navOpen) return;
    const onKey = (e: KeyboardEvent) => {
      if (e.key !== 'Escape') return;
      setNavOpen(false);
      menuBtnRef.current?.focus();
    };
    window.addEventListener('keydown', onKey);
    return () => window.removeEventListener('keydown', onKey);
  }, [navOpen]);

  // The space switcher: a button that opens the list of spaces.
  const [wsOpen, setWsOpen] = useState(false);
  const wsRef = useRef<HTMLDivElement | null>(null);
  useEffect(() => {
    if (!wsOpen) return;
    const onDown = (e: MouseEvent) => {
      if (!wsRef.current?.contains(e.target as Node)) setWsOpen(false);
    };
    const onKey = (e: KeyboardEvent) => {
      if (e.key === 'Escape') setWsOpen(false);
    };
    document.addEventListener('mousedown', onDown);
    window.addEventListener('keydown', onKey);
    return () => {
      document.removeEventListener('mousedown', onDown);
      window.removeEventListener('keydown', onKey);
    };
  }, [wsOpen]);

  const cleanRoute = route.split('?')[0];
  const roleLabel = ROLE_LABEL[currentRole] || currentRole;

  return (
    <div className={`shell ${navOpen ? 'nav-open' : ''}`}>
      <header className="mobile-bar">
        <button
          ref={menuBtnRef}
          type="button"
          data-testid="btn-nav-menu"
          className="btn btn-sm btn-ghost mobile-menu-btn"
          aria-label={navOpen ? t('Close navigation') : t('Open navigation')}
          aria-expanded={navOpen}
          aria-controls="console-sidebar"
          onClick={() => setNavOpen((open) => !open)}
        >
          <svg width="18" height="18" viewBox="0 0 24 24" fill="none" stroke="currentColor" strokeWidth="1.75" strokeLinecap="round" aria-hidden="true">
            <path d="M4 7h16" /><path d="M4 12h16" /><path d="M4 17h16" />
          </svg>
        </button>
        <span className="brand-name">{config.brand || 'OpenAgentCore'}</span>
        {visiting && <span className="mobile-bar-ws">{workspaceName}</span>}
      </header>
      <div className="sidebar-scrim" onClick={() => setNavOpen(false)} />
      <aside className="sidebar" id="console-sidebar">
        <div className="sidebar-brand">
          <span className="brand-mark-frame">
            <OacMarkIcon size={20} />
          </span>
          <span className="brand-name">{config.brand || 'OpenAgentCore'}</span>
        </div>

        <div className="ws-box" ref={wsRef}>
          <button
            type="button"
            className="ws-btn"
            data-testid="workspace-selector"
            aria-label={t('Space selector')}
            aria-haspopup="listbox"
            aria-expanded={wsOpen}
            disabled={switchingGroup}
            onClick={() => setWsOpen((open) => !open)}
          >
            <span className="ws-ident">
              <span className="ws-name">{workspaceName}</span>
              {roleLabel && <span className="badge">{roleLabel}</span>}
            </span>
            <Icon name="updown" />
          </button>
          {wsOpen && (
            <div className="ws-menu" role="listbox" aria-label={t('Space selector')}>
              {groups.map((g) => (
                <button
                  key={g.group_id}
                  type="button"
                  role="option"
                  aria-selected={g.group_id === currentGroupId}
                  className="ws-option"
                  data-testid={`workspace-option-${g.group_id}`}
                  disabled={switchingGroup}
                  onClick={() => {
                    setWsOpen(false);
                    if (g.group_id !== currentGroupId) void switchGroup(g.group_id);
                  }}
                >
                  <span className="ws-name">{g.group_name || g.group_id}</span>
                  {g.group_id === currentGroupId && <Icon name="check" />}
                </button>
              ))}
            </div>
          )}
          {visiting && (
            <p className="ws-note" data-testid="ws-visiting">
              {t('Viewing as administrator.')}{' '}
              <button type="button" className="text-link" disabled={switchingGroup} onClick={() => void switchGroup(adminGroupId)}>
                {t('Back to mine')}
              </button>
            </p>
          )}
        </div>

        <nav className="nav-list" aria-label={t('Main navigation')}>
          {NAV_GROUPS.map((group) => {
            const visibleItems = group.items.filter(
              (item) => canSee(item) && (item.path !== '/automations' || config.automations_enabled !== false),
            );
            if (visibleItems.length === 0) return null;
            return (
              <div className="nav-group" key={group.id} role="group" aria-labelledby={`nav-group-${group.id}`}>
                <p className="nav-group-label" id={`nav-group-${group.id}`}>
                  {group.label}
                </p>
                {visibleItems.map((item) => {
                  const active = cleanRoute === item.path || cleanRoute.startsWith(item.path + '/');
                  return (
                    <button
                      key={item.path}
                      type="button"
                      data-testid={item.testId}
                      aria-current={active ? 'page' : undefined}
                      className={`nav-item ${active ? 'active' : ''}`}
                      onClick={() => {
                        setNavOpen(false);
                        navigate(item.path);
                      }}
                    >
                      <NavIcon path={item.path} />
                      <span>{item.label}</span>
                    </button>
                  );
                })}
              </div>
            );
          })}
        </nav>

        <div className="sidebar-footer">
          <div className="side-prefs">
            <div className="theme-switch" role="group" aria-label={t('Appearance')}>
              {(['light', 'dark', 'system'] as ThemePref[]).map((opt) => {
                const label = opt === 'light' ? t('Light') : opt === 'dark' ? t('Dark') : t('Auto');
                return (
                  <button
                    key={opt}
                    type="button"
                    data-testid={`theme-btn-${opt}`}
                    className={themePref === opt ? 'active' : ''}
                    aria-label={label}
                    aria-pressed={themePref === opt}
                    title={label}
                    onClick={() => setThemePref(opt)}
                  >
                    <Icon name={opt === 'light' ? 'sun' : opt === 'dark' ? 'moon' : 'monitor'} size={14} />
                  </button>
                );
              })}
            </div>
            <div className="theme-switch" role="group" aria-label={t('Language')}>
              {(['en', 'zh'] as Lang[]).map((opt) => (
                <button
                  key={opt}
                  type="button"
                  data-testid={`lang-btn-${opt}`}
                  className={lang === opt ? 'active' : ''}
                  aria-pressed={lang === opt}
                  title={opt === 'en' ? 'English' : '中文'}
                  onClick={() => setLang(opt)}
                >
                  {opt === 'en' ? 'EN' : '中'}
                </button>
              ))}
            </div>
          </div>
          <div className="sidebar-account-row">
            <div className="account-ident">
              <span className="avatar" aria-hidden="true">
                {user ? user.email.slice(0, 1) : <Icon name="key" size={15} />}
              </span>
              <div className="user-email" title={user?.email}>
                {user ? user.email : t('Signed in with a key')}
              </div>
            </div>
            <button type="button" data-testid="btn-logout" className="icon-btn" aria-label={t('Sign Out')} title={t('Sign Out')} onClick={() => void logout()}>
              <Icon name="signout" />
            </button>
          </div>
        </div>
      </aside>

      <main className="main-col">
        <div className="main-scroll">
        <div className="main-content">
          {banner && (
            <div className="alert alert-error" role="alert" data-testid="global-banner">
              <span>
                <strong>[{banner.status} {banner.type}]</strong> {banner.message}
              </span>
              <button type="button" className="btn btn-sm" onClick={clearBanner}>
                {t('Dismiss')}
              </button>
            </div>
          )}
          {children}
        </div>
        </div>
      </main>
    </div>
  );
};
