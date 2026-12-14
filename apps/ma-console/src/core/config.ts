import type { BootstrapConfig } from './types';

export const DEFAULT_BOOTSTRAP: BootstrapConfig = {
  shell: 'standalone',
  base_path: '/ma',
  api_base: '/v1',
  console_api_base: '/v1/console',
  auth_mode: 'builtin',
  allow_signup: true,
  brand: 'OpenAgentCore',
  harnesses: [],
};

export async function fetchBootstrapConfig(): Promise<BootstrapConfig> {
  try {
    const res = await fetch('/v1/console/bootstrap', { credentials: 'include' });
    if (!res.ok) {
      return DEFAULT_BOOTSTRAP;
    }
    const data = (await res.json()) as Partial<BootstrapConfig>;
    return {
      ...DEFAULT_BOOTSTRAP,
      ...data,
      harnesses: Array.isArray(data.harnesses) ? data.harnesses : [],
    };
  } catch {
    // An unreachable server or a non-JSON reply ends in the sign-in page, not an endless loading screen.
    return DEFAULT_BOOTSTRAP;
  }
}
