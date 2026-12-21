export const TASK_TOOL_NAMES = new Set(['task', 'task_append', 'task_query', 'task_output', 'task_stop']);

export function enabledIn(set, name, declared = false) {
  if (!set) return declared;
  const config = set.configs?.find((c) => c?.name === name);
  if (config?.enabled != null) return config.enabled;
  if (declared || set.default_config?.enabled !== false) return true;
  // Older agents could select a tool just by setting its policy. Native
  // delegation and todos always required an explicit opt-in on a closed set.
  if (set.type !== 'mcp_toolset' && (TASK_TOOL_NAMES.has(name) || name === 'todowrite')) return false;
  return Boolean(config?.permission_policy?.type);
}

export function toolEnabled(agent, name) {
  const tools = agent?.tools ?? [];
  // A coordinator may declare delegation without any compute tools.
  const declared = TASK_TOOL_NAMES.has(name) && Boolean(agent?.multiagent || tools.some((t) => t?.type === 'multiagent_20261001'));
  return enabledIn(tools.find((t) => t?.type === 'agent_toolset_20260401'), name, declared);
}

// M Code runs the enabled catalog in bypass mode. The core contributes
// tool_search itself, even on agents that do not have a toolset.
export function createPermissions(drive, agent) {
  return {
    decisions: {
      check: async ({ toolName }) => {
        const enabled = toolName === 'tool_search' ? drive.searchEnabled
          : drive.mcpServerOf?.has(toolName) || drive.answeredBy?.has(toolName) || toolName === 'skill' || toolEnabled(agent, toolName);
        return enabled
          ? { behavior: 'allow', permissionMode: 'bypassPermissions', reason: 'enabled tool' }
          : { behavior: 'deny', reason: 'tool is not enabled' };
      },
    },
  };
}
