import { useEffect, useState } from 'react';
import { useAuth } from '../modules/auth/AuthContext';
import type { EnvironmentResources } from './types';

// An installation runs one kind of sandbox. What that kind cannot do is said in the form
// that offers it, instead of failing later when a session starts.
export interface SandboxInfo {
  provider: string;
  label: string;
  limitedNetworking: boolean;
  secretsStayOutside: boolean;
  // The most an environment may give a sandbox, which the installation's operator sets.
  maxResources?: EnvironmentResources;
}

const KINDS: Record<string, Omit<SandboxInfo, 'provider' | 'maxResources'>> = {
  docker: { label: 'Docker', limitedNetworking: false, secretsStayOutside: true },
  microsandbox: { label: 'MicroSandbox', limitedNetworking: true, secretsStayOutside: true },
  e2b: { label: 'E2B', limitedNetworking: true, secretsStayOutside: false },
};

function sandboxOf(provider: string, maxResources?: EnvironmentResources): SandboxInfo | null {
  if (!provider) return null;
  // A kind this Console does not know is assumed to do everything; the server still refuses what it cannot run.
  return { provider, maxResources, ...(KINDS[provider] || { label: provider, limitedNetworking: true, secretsStayOutside: true }) };
}

export function useSandbox(): SandboxInfo | null {
  const { api, workspaceEpoch } = useAuth();
  const [info, setInfo] = useState<SandboxInfo | null>(null);
  useEffect(() => {
    let live = true;
    api.getSandbox().then((s) => live && setInfo(sandboxOf(s.provider, s.max_resources))).catch(() => undefined);
    return () => { live = false; };
  }, [api, workspaceEpoch]);
  return info;
}
