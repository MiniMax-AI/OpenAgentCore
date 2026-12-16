import React, { useCallback, useEffect, useState } from 'react';
import { t } from './core/i18n';
import { AccountPage } from './modules/account/AccountPage';
import { AgentDetailPage } from './modules/agents/AgentDetailPage';
import { AgentFormPage } from './modules/agents/AgentFormPage';
import { AgentsPage } from './modules/agents/AgentsPage';
import { AutomationDetailPage } from './modules/automations/AutomationDetailPage';
import { AutomationFormPage } from './modules/automations/AutomationFormPage';
import { AutomationsPage } from './modules/automations/AutomationsPage';
import { AuthProvider, useAuth } from './modules/auth/AuthContext';
import { LoginPage } from './modules/auth/LoginPage';
import { EdgeDispatchersPage } from './modules/edge/EdgeDispatchersPage';
import { EnvironmentDetailPage } from './modules/environments/EnvironmentDetailPage';
import { EnvironmentFormPage } from './modules/environments/EnvironmentFormPage';
import { EnvironmentsPage } from './modules/environments/EnvironmentsPage';
import { ConsoleShell } from './modules/layout/ConsoleShell';
import { ModelsPage } from './modules/models/ModelsPage';
import { SessionDetailPage } from './modules/sessions/SessionDetailPage';
import { FilesPage } from './modules/files/FilesPage';
import { SessionFormPage } from './modules/sessions/SessionFormPage';
import { SessionsPage } from './modules/sessions/SessionsPage';
import { TemplateDetailPage } from './modules/templates/TemplateDetailPage';
import { TemplatesPage } from './modules/templates/TemplatesPage';
import { GetStartedPage } from './modules/start/GetStartedPage';
import { TracesPage } from './modules/traces/TracesPage';
import { ClusterPage } from './modules/cluster/ClusterPage';
import { ConnectPage } from './modules/connect/ConnectPage';
import { SkillDetailPage } from './modules/skills/SkillDetailPage';
import { SkillsPage } from './modules/skills/SkillsPage';
import { MemoryStoreDetailPage } from './modules/memory/MemoryStoreDetailPage';
import { MemoryStoresPage } from './modules/memory/MemoryStoresPage';
import { UsagePage } from './modules/usage/UsagePage';
import { CredentialDetailPage } from './modules/vaults/CredentialDetailPage';
import { CredentialFormPage, OAuthConnectPage } from './modules/vaults/CredentialFormPage';
import { VaultDetailPage } from './modules/vaults/VaultDetailPage';
import { VaultsPage } from './modules/vaults/VaultsPage';
import { WebhooksPage } from './modules/webhooks/WebhooksPage';
import { WorkspacesPage } from './modules/workspaces/WorkspacesPage';

const BASE_PATH = '/ma';

// Pages about the installation. A user who follows a link to one is told why it is not theirs.
const ADMIN_ROUTES = ['/cluster', '/edge', '/models', '/spaces', '/account'];
// A user's pages: what their workspace holds, and what its sessions did.
const USER_ROUTES = ['/templates', '/agents', '/automations', '/skills', '/files', '/vaults', '/memory-stores', '/environments', '/webhooks', '/sessions', '/traces', '/usage'];
// Lists whose objects have a form of their own page.
const FORM_ROUTES = ['/agents', '/environments', '/sessions', '/vaults', '/automations'];

function normalizeSubpath(pathname: string): string {
  const sub = pathname.startsWith(BASE_PATH) ? pathname.slice(BASE_PATH.length) : pathname;
  if (!sub) return '/';
  return sub.startsWith('/') ? sub : '/' + sub;
}

const AppRouter: React.FC<{
  route: string;
  navigate: (subpath: string, replace?: boolean) => void;
}> = ({ route, navigate }) => {
  const { loading, signedIn, user, isAdmin, config, api, currentGroupId } = useAuth();

  const routePath = route.split('?')[0];
  // /agents, /agents/new, /agents/{id}, /agents/{id}/edit: the list, and the pages of one object.
  const [section = '', ...rest] = routePath.split('/').filter(Boolean).map((part) => {
    try {
      return decodeURIComponent(part);
    } catch {
      return part;
    }
  });
  const base = '/' + section;
  // An administrator starts on Sessions, a user on Agents. A user who follows a link to a
  // page they do not have lands on Agents too.
  const home = isAdmin ? '/sessions' : '/agents';
  const known = isAdmin || ADMIN_ROUTES.includes(routePath) || USER_ROUTES.includes(base);
  // Creating and changing are an administrator's: a user who follows a link to a form gets
  // the page that shows the same object, or its list.
  const last = rest[rest.length - 1];
  const formOf = FORM_ROUTES.includes(base) && (last === 'new' || last === 'edit' || last === 'connect');
  // .../{id}/edit shows {id}; .../new and .../connect show what they would have added to.
  const above = rest.slice(0, rest[rest.length - 2] === 'credentials' ? -2 : -1);
  const readInstead = !isAdmin && formOf ? [base, ...above.map(encodeURIComponent)].join('/') : '';

  useEffect(() => {
    if (loading) return;
    if (!signedIn && route !== '/login') {
      navigate('/login', true);
    } else if (signedIn && (route === '/login' || routePath === '/' || !known)) {
      navigate(home, true);
    } else if (signedIn && readInstead) {
      navigate(readInstead, true);
    }
  }, [loading, signedIn, route, routePath, known, home, readInstead, navigate]);

  // A workspace with no sessions opens on the setup steps instead of an empty table. This
  // happens once per workspace and browser session, so Sessions stays reachable afterwards.
  useEffect(() => {
    if (loading || !signedIn || !isAdmin || route !== '/sessions') return;
    const key = `oac.start.${currentGroupId}`;
    try {
      if (window.sessionStorage.getItem(key)) return;
      window.sessionStorage.setItem(key, '1');
    } catch {
      return;
    }
    let on = true;
    api.listSessions(false, undefined, 1).then(
      (res) => on && (res.data || []).length === 0 && navigate('/quick-start', true),
      () => undefined,
    );
    return () => {
      on = false;
    };
  }, [loading, signedIn, isAdmin, route, currentGroupId, api, navigate]);

  if (loading) {
    return <div className="empty-state">{t('Loading...')}</div>;
  }

  if (!signedIn || route === '/login') {
    return <LoginPage />;
  }
  if (routePath === '/' || !known || readInstead) {
    return null;
  }

  let content: React.ReactNode;
  if (!isAdmin && ADMIN_ROUTES.includes(routePath)) {
    content = (
      <div className="empty-state" data-testid="admin-only">
        {t('Administrators only.')}
      </div>
    );
  } else if (base === '/sessions' && rest[0] === 'new') {
    content = <SessionFormPage navigate={navigate} />;
  } else if (base === '/sessions' && rest.length > 0) {
    content = <SessionDetailPage sessionId={rest[0]} navigate={navigate} />;
  } else if (routePath === '/quick-start') {
    content = <GetStartedPage navigate={navigate} />;
  } else if (routePath === '/traces') {
    content = <TracesPage route={route} navigate={navigate} />;
  } else if (routePath === '/cluster') {
    content = <ClusterPage route={route} navigate={navigate} />;
  } else if (base === '/automations' && config.automations_enabled !== false) {
    content =
      rest.length === 0 ? <AutomationsPage navigate={navigate} />
      : rest[0] === 'new' ? <AutomationFormPage navigate={navigate} />
      : rest[1] === 'edit' ? <AutomationFormPage key={rest[0]} automationId={rest[0]} navigate={navigate} />
      : <AutomationDetailPage key={rest[0]} automationId={rest[0]} runs={rest[1] === 'runs'} navigate={navigate} />;
  } else if (base === '/agents') {
    content =
      rest.length === 0 ? <AgentsPage navigate={navigate} />
      : rest[0] === 'new' ? <AgentFormPage navigate={navigate} />
      : rest[1] === 'edit' ? <AgentFormPage key={rest[0]} agentId={rest[0]} navigate={navigate} />
      : <AgentDetailPage key={rest[0]} agentId={rest[0]} navigate={navigate} />;
  } else if (base === '/templates') {
    content = rest.length === 0 ? <TemplatesPage navigate={navigate} /> : <TemplateDetailPage key={rest[0]} templateId={rest[0]} navigate={navigate} />;
  } else if (base === '/skills') {
    content = rest.length === 0 ? <SkillsPage navigate={navigate} /> : <SkillDetailPage key={rest[0]} skillId={rest[0]} navigate={navigate} />;
  } else if (routePath === '/files') {
    content = <FilesPage />;
  } else if (base === '/vaults') {
    content =
      rest.length === 0 ? <VaultsPage navigate={navigate} />
      : rest[1] !== 'credentials' || !rest[2] ? <VaultDetailPage key={rest[0]} vaultId={rest[0]} navigate={navigate} />
      : rest[2] === 'new' ? <CredentialFormPage vaultId={rest[0]} navigate={navigate} />
      : rest[2] === 'connect' ? <OAuthConnectPage vaultId={rest[0]} fromCredId={new URLSearchParams(route.split('?')[1] || '').get('from') || undefined} navigate={navigate} />
      : <CredentialDetailPage key={rest[2]} vaultId={rest[0]} credId={rest[2]} navigate={navigate} />;
  } else if (base === '/memory-stores') {
    content = rest.length === 0 ? <MemoryStoresPage navigate={navigate} /> : <MemoryStoreDetailPage key={rest[0]} storeId={rest[0]} navigate={navigate} />;
  } else if (base === '/environments') {
    content =
      rest.length === 0 ? <EnvironmentsPage navigate={navigate} />
      : rest[0] === 'new' ? <EnvironmentFormPage navigate={navigate} />
      : rest[1] === 'edit' ? <EnvironmentFormPage key={rest[0]} envId={rest[0]} navigate={navigate} />
      : <EnvironmentDetailPage key={rest[0]} envId={rest[0]} builds={rest[1] === 'builds'} navigate={navigate} />;
  } else if (routePath === '/edge') {
    content = <EdgeDispatchersPage />;
  } else if (routePath === '/webhooks') {
    content = <WebhooksPage />;
  } else if (routePath === '/models') {
    content = <ModelsPage />;
  } else if (routePath === '/usage') {
    content = <UsagePage navigate={navigate} />;
  } else if (routePath === '/spaces') {
    content = <WorkspacesPage />;
  } else if (routePath === '/account' && user) {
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

  // A connect link is for whoever holds it: it opens without the Console and its sign-in.
  if (route.startsWith('/connect/')) {
    return <ConnectPage token={route.split('?')[0].slice('/connect/'.length)} />;
  }

  return (
    <AuthProvider onNavigate={(sub) => navigate(sub, true)}>
      <AppRouter route={route} navigate={navigate} />
    </AuthProvider>
  );
};
