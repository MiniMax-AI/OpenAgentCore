import React, { useCallback, useEffect, useState } from 'react';
import { t } from './core/i18n';
import { AccountPage } from './modules/account/AccountPage';
import { AgentsPage } from './modules/agents/AgentsPage';
import { AutomationsPage } from './modules/automations/AutomationsPage';
import { AuthProvider, useAuth } from './modules/auth/AuthContext';
import { LoginPage } from './modules/auth/LoginPage';
import { EdgeDispatchersPage } from './modules/edge/EdgeDispatchersPage';
import { EnvironmentsPage } from './modules/environments/EnvironmentsPage';
import { ConsoleShell } from './modules/layout/ConsoleShell';
import { ModelsPage } from './modules/models/ModelsPage';
import { SessionDetailPage } from './modules/sessions/SessionDetailPage';
import { FilesPage } from './modules/files/FilesPage';
import { SessionsPage } from './modules/sessions/SessionsPage';
import { GetStartedPage } from './modules/start/GetStartedPage';
import { TracesPage } from './modules/traces/TracesPage';
import { ClusterPage } from './modules/cluster/ClusterPage';
import { SkillsPage } from './modules/skills/SkillsPage';
import { MemoryStoresPage } from './modules/memory/MemoryStoresPage';
import { UsagePage } from './modules/usage/UsagePage';
import { VaultsPage } from './modules/vaults/VaultsPage';
import { WebhooksPage } from './modules/webhooks/WebhooksPage';

const BASE_PATH = '/ma';

function normalizeSubpath(pathname: string): string {
  let sub = pathname.startsWith(BASE_PATH) ? pathname.slice(BASE_PATH.length) : pathname;
  if (!sub || sub === '/') {
    return '/sessions';
  }
  return sub.startsWith('/') ? sub : '/' + sub;
}

const AppRouter: React.FC<{
  route: string;
  navigate: (subpath: string, replace?: boolean) => void;
}> = ({ route, navigate }) => {
  const { loading, user, config, api, currentGroupId } = useAuth();

  useEffect(() => {
    if (loading) return;
    if (!user && route !== '/login') {
      navigate('/login', true);
    } else if (user && route === '/login') {
      navigate('/sessions', true);
    }
  }, [loading, user, route, navigate]);

  // A workspace with no sessions opens on the setup steps instead of an empty table. This
  // happens once per workspace and browser session, so Sessions stays reachable afterwards.
  useEffect(() => {
    if (loading || !user || route !== '/sessions') return;
    const key = `oac.start.${currentGroupId}`;
    try {
      if (window.sessionStorage.getItem(key)) return;
      window.sessionStorage.setItem(key, '1');
    } catch {
      return;
    }
    let on = true;
    api.listSessions(false, undefined, 1).then(
      (res) => on && (res.data || []).length === 0 && navigate('/start', true),
      () => undefined,
    );
    return () => {
      on = false;
    };
  }, [loading, user, route, currentGroupId, api, navigate]);

  if (loading) {
    return <div className="empty-state">{t('Loading OpenAgentCore Console...')}</div>;
  }

  if (!user || route === '/login') {
    return <LoginPage onAuthenticated={() => navigate('/sessions', true)} />;
  }

  const routePath = route.split('?')[0];
  let content: React.ReactNode;
  if (routePath.startsWith('/sessions/')) {
    const rawSid = routePath.slice('/sessions/'.length).split('/')[0];
    let sid = rawSid;
    try {
      sid = decodeURIComponent(rawSid);
    } catch {
      sid = rawSid;
    }
    content = <SessionDetailPage sessionId={sid} navigate={navigate} />;
  } else if (routePath === '/start') {
    content = <GetStartedPage navigate={navigate} />;
  } else if (routePath === '/traces') {
    content = <TracesPage route={route} navigate={navigate} />;
  } else if (routePath === '/cluster') {
    content = <ClusterPage route={route} navigate={navigate} />;
  } else if (routePath === '/automations' && config.automations_enabled !== false) {
    content = <AutomationsPage navigate={navigate} />;
  } else if (routePath === '/agents') {
    content = <AgentsPage />;
  } else if (routePath === '/skills') {
    content = <SkillsPage />;
  } else if (routePath === '/files') {
    content = <FilesPage />;
  } else if (routePath === '/vaults') {
    content = <VaultsPage />;
  } else if (routePath === '/memory') {
    content = <MemoryStoresPage />;
  } else if (routePath === '/environments') {
    content = <EnvironmentsPage />;
  } else if (routePath === '/edge') {
    content = <EdgeDispatchersPage />;
  } else if (routePath === '/webhooks') {
    content = <WebhooksPage />;
  } else if (routePath === '/models') {
    content = <ModelsPage />;
  } else if (routePath === '/usage') {
    content = <UsagePage navigate={navigate} />;
  } else if (routePath === '/account') {
    content = <AccountPage />;
  } else {
    content = <SessionsPage navigate={navigate} />;
  }

  return (
    <ConsoleShell route={route} navigate={navigate}>
      {content}
    </ConsoleShell>
  );
};

export const App: React.FC = () => {
  const [route, setRoute] = useState<string>(() => normalizeSubpath(window.location.pathname + window.location.search));

  useEffect(() => {
    const onPop = () => {
      setRoute(normalizeSubpath(window.location.pathname + window.location.search));
    };
    window.addEventListener('popstate', onPop);
    return () => window.removeEventListener('popstate', onPop);
  }, []);

  const navigate = useCallback((subpath: string, replace = false) => {
    const norm = normalizeSubpath(subpath);
    const full = `${BASE_PATH}${norm}`;
    if (window.location.pathname + window.location.search !== full) {
      if (replace) {
        window.history.replaceState(null, '', full);
      } else {
        window.history.pushState(null, '', full);
      }
    }
    setRoute(norm);
  }, []);

  return (
    <AuthProvider onNavigate={(sub) => navigate(sub, true)}>
      <AppRouter route={route} navigate={navigate} />
    </AuthProvider>
  );
};
