import React, { createContext, useCallback, useContext, useEffect, useMemo, useRef, useState } from 'react';
import { ConsoleAPI } from '../../core/api';
import { DEFAULT_BOOTSTRAP, fetchBootstrapConfig } from '../../core/config';
import { ConsoleHTTPClient } from '../../core/http';
import { t } from '../../core/i18n';
import { APIRequestError, type BannerAlert, type BootstrapConfig, type GroupInfo, type MeResponse, type UserInfo } from '../../core/types';

const GROUP_STORAGE_KEY = 'oac_console_group_id';

interface AuthContextValue {
  loading: boolean;
  switchingGroup: boolean;
  config: BootstrapConfig;
  signedIn: boolean;
  // The account, or null when signed in with a workspace's API key.
  user: UserInfo | null;
  // An administrator runs the installation and sees all of the Console; a user sees their workspace.
  isAdmin: boolean;
  // A user looks at what their workspace holds, stops it and removes it. Creating and
  // changing are for administrators here; the API makes no such difference.
  canEdit: boolean;
  adminGroupId: string;
  groups: GroupInfo[];
  currentGroupId: string;
  currentRole: string;
  workspaceEpoch: number;
  banner: BannerAlert | null;
  clearBanner: () => void;
  api: ConsoleAPI;
  refreshMe: (overrideGroupId?: string) => Promise<void>;
  switchGroup: (groupId: string) => Promise<void>;
  logout: () => Promise<void>;
  onUnauthorized: () => void;
}

const AuthContext = createContext<AuthContextValue | null>(null);

export const AuthProvider: React.FC<{
  children: React.ReactNode;
  onNavigate: (subpath: string) => void;
}> = ({ children, onNavigate }) => {
  const [loading, setLoading] = useState(true);
  const [switchingGroup, setSwitchingGroup] = useState(false);
  const [config, setConfig] = useState<BootstrapConfig>(DEFAULT_BOOTSTRAP);
  const [me, setMe] = useState<MeResponse | null>(null);
  const [currentGroupId, setCurrentGroupId] = useState<string>(() => localStorage.getItem(GROUP_STORAGE_KEY) || '');
  const [workspaceEpoch, setWorkspaceEpoch] = useState(0);
  const [banner, setBanner] = useState<BannerAlert | null>(null);

  const groupIdRef = useRef(currentGroupId);
  groupIdRef.current = currentGroupId;

  const navigateRef = useRef(onNavigate);
  navigateRef.current = onNavigate;

  const clearGroupStorage = useCallback(() => {
    groupIdRef.current = '';
    setCurrentGroupId('');
    setMe(null);
    localStorage.removeItem(GROUP_STORAGE_KEY);
  }, []);

  const handleUnauthorized = useCallback(() => {
    clearGroupStorage();
    navigateRef.current('/login');
  }, [clearGroupStorage]);

  const httpClient = useMemo(
    () =>
      new ConsoleHTTPClient({
        getGroupId: () => groupIdRef.current,
        onUnauthorized: handleUnauthorized,
        onBannerError: (alert) => {
          setBanner(alert);
        },
      }),
    [handleUnauthorized]
  );

  const api = useMemo(() => new ConsoleAPI(httpClient, config), [httpClient, config]);

  const setGroupSelection = useCallback((groupId: string) => {
    groupIdRef.current = groupId;
    setCurrentGroupId(groupId);
    if (groupId) {
      localStorage.setItem(GROUP_STORAGE_KEY, groupId);
    } else {
      localStorage.removeItem(GROUP_STORAGE_KEY);
    }
  }, []);

  const refreshMe = useCallback(
    async (overrideGroupId?: string) => {
      try {
        const res = await api.me(overrideGroupId);
        setMe(res);
        setGroupSelection(res.current_group_id || res.groups?.[0]?.group_id || '');
      } catch (err) {
        if (err instanceof APIRequestError && err.status === 401) {
          clearGroupStorage();
          return;
        }
        throw err;
      }
    },
    [api, clearGroupStorage, setGroupSelection]
  );

  useEffect(() => {
    let active = true;
    (async () => {
      const boot = await fetchBootstrapConfig();
      if (!active) return;
      setConfig(boot);
      const client = new ConsoleHTTPClient({
        getGroupId: () => groupIdRef.current,
        onUnauthorized: () => {},
        onBannerError: () => {},
      });
      const bootApi = new ConsoleAPI(client, boot);
      if (!boot.authenticated) {
        if (active) {
          clearGroupStorage();
          setLoading(false);
        }
        return;
      }
      try {
        let meRes;
        try {
          meRes = await bootApi.me();
        } catch {
          // If a stale X-Group-Id in localStorage fails verification, retry without X-Group-Id.
          if (!groupIdRef.current) throw new Error('me failed');
          clearGroupStorage();
          meRes = await bootApi.me();
        }
        if (!active) return;
        setMe(meRes);
        setGroupSelection(meRes.current_group_id || meRes.groups?.[0]?.group_id || '');
      } catch {
        if (active) clearGroupStorage();
      } finally {
        if (active) setLoading(false);
      }
    })();
    return () => {
      active = false;
    };
  }, [clearGroupStorage, setGroupSelection]);

  const switchGroup = useCallback(
    async (groupId: string) => {
      if (switchingGroup) return;
      setSwitchingGroup(true);
      setBanner(null);
      try {
        await refreshMe(groupId);
        // Leave per-workspace session detail routes cleanly so stale timelines and 404 SSE streams do not linger.
        const sub = window.location.pathname.replace(/^\/ma/, '');
        if (sub.startsWith('/sessions/') && sub.length > '/sessions/'.length) {
          navigateRef.current('/sessions');
        }
        setWorkspaceEpoch((e) => e + 1);
      } catch (err) {
        if (err instanceof APIRequestError) {
          setBanner({ status: err.status, type: err.errorType, message: err.message });
        } else {
          setBanner({ status: 0, type: 'network_error', message: t('Failed to switch workspace due to a network error.') });
        }
      } finally {
        setSwitchingGroup(false);
      }
    },
    [refreshMe, switchingGroup]
  );

  const logout = useCallback(async () => {
    try {
      await api.logout();
    } catch {
      // Ignore if session already expired.
    }
    clearGroupStorage();
    setBanner(null);
    onNavigate('/login');
  }, [api, clearGroupStorage, onNavigate]);

  const value = useMemo<AuthContextValue>(
    () => ({
      loading,
      switchingGroup,
      config,
      signedIn: me !== null,
      user: me?.user ?? null,
      isAdmin: me?.is_admin === true,
      canEdit: me?.is_admin === true,
      adminGroupId: me?.admin_group_id || '',
      groups: me?.groups || [],
      currentGroupId,
      currentRole: me?.role || 'member',
      workspaceEpoch,
      banner,
      clearBanner: () => setBanner(null),
      api,
      refreshMe,
      switchGroup,
      logout,
      onUnauthorized: handleUnauthorized,
    }),
    [loading, switchingGroup, config, me, currentGroupId, workspaceEpoch, banner, api, refreshMe, switchGroup, logout, handleUnauthorized]
  );

  return <AuthContext.Provider value={value}>{children}</AuthContext.Provider>;
};

export function useAuth(): AuthContextValue {
  const ctx = useContext(AuthContext);
  if (!ctx) throw new Error('useAuth must be used inside AuthProvider');
  return ctx;
}
