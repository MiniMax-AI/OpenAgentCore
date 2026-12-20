import type { AgentToolDef, HarnessList } from '../../core/types';

// Only a build that supports approval policies can offer an ask/allow choice.
export function supportsToolPolicy(list: HarnessList | undefined, selection: string): boolean {
  const [id, version] = selection ? selection.split('@') : [list?.default_harness?.id, list?.default_harness?.version];
  const build = list?.data.find((h) => h.id === id && h.status === 'available' && (version ? h.version === version : h.default));
  return !!build && !build.capabilities.includes('bypass_permissions.v1');
}

export function mcpEnabled(set?: AgentToolDef): boolean {
  return !!set && (set.default_config?.enabled !== false || !!set.configs?.some((c) => c.enabled));
}
