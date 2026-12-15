import React, { createContext, useCallback, useContext, useEffect, useMemo, useRef, useState } from 'react';
import { ConsoleAPI } from '../../core/api';
import { DEFAULT_BOOTSTRAP, fetchBootstrapConfig } from '../../core/config';
import { ConsoleHTTPClient } from '../../core/http';
import { t } from '../../core/i18n';
import { APIRequestError, type BannerAlert, type BootstrapConfig, type GroupInfo, type UserInfo } from '../../core/types';

const GROUP_STORAGE_KEY = 'oac_console_group_id';

interface AuthContextValue {
  loading: boolean;
  switchingGroup: boolean;
  config: BootstrapConfig;
  user: UserInfo | null;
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
  const [user, setUser] = useState<UserInfo | null>(null);
  const [groups, setGroups] = useState<GroupInfo[]>([]);
  const [currentGroupId, setCurrentGroupId] = useState<string>(() => localStorage.getItem(GROUP_STORAGE_KEY) || '');
  const [currentRole, setCurrentRole] = useState<string>('member');
  const [workspaceEpoch, setWorkspaceEpoch] = useState(0);
  const [banner, setBanner] = useState<BannerAlert | null>(null);

  const groupIdRef = useRef(currentGroupId);
  groupIdRef.current = currentGroupId;

  const navigateRef = useRef(onNavigate);
  navigateRef.current = onNavigate;

  const clearGroupStorage = useCallback(() => {
    groupIdRef.current = '';
    setCurrentGroupId('');
    setCurrentRole('member');
    localStorage.removeItem(GROUP_STORAGE_KEY);
  }, []);

  const handleUnauthorized = useCallback(() => {
    clearGroupStorage();
    setUser(null);
    setGroups([]);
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
        setUser(res.user);
        setGroups(res.groups || []);
        const effectiveGroup = res.current_group_id || res.groups?.[0]?.group_id || '';
        setGroupSelection(effectiveGroup);
        setCurrentRole(res.role || 'member');
      } catch (err) {
        if (err instanceof APIRequestError && err.status === 401) {
          clearGroupStorage();
          setUser(null);
          setGroups([]);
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
        setUser(meRes.user);
        setGroups(meRes.groups || []);
        const gid = meRes.current_group_id || meRes.groups?.[0]?.group_id || '';
        setGroupSelection(gid);
        setCurrentRole(meRes.role || 'member');
      } catch {
        if (active) {
          clearGroupStorage();
          setUser(null);
          setGroups([]);
        }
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
    setUser(null);
    setGroups([]);
    setBanner(null);
    onNavigate('/login');
  }, [api, clearGroupStorage, onNavigate]);

  const value = useMemo<AuthContextValue>(
    () => ({
      loading,
      switchingGroup,
      config,
      user,
      groups,
      currentGroupId,
      currentRole,
      workspaceEpoch,
      banner,
      clearBanner: () => setBanner(null),
      api,
      refreshMe,
      switchGroup,
      logout,
      onUnauthorized: handleUnauthorized,
    }),
    [loading, switchingGroup, config, user, groups, currentGroupId, currentRole, workspaceEpoch, banner, api, refreshMe, switchGroup, logout, handleUnauthorized]
  );

  return <AuthContext.Provider value={value}>{children}</AuthContext.Provider>;
};

export function useAuth(): AuthContextValue {
  const ctx = useContext(AuthContext);
  if (!ctx) throw new Error('useAuth must be used inside AuthProvider');
  return ctx;
}
