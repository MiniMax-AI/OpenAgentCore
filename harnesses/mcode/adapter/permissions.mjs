// The permission port: decisions.check is the agent's per-tool policy (the same policy OAC uses to
// set evaluated_permission), and approval.request is the ask path (U8). For an allow tool the core
// calls execute directly; for an ask tool the core calls approval.request first, which records the
// ask and waits for the user's confirmation on the session before the tool runs.
export const TASK_TOOL_NAMES = new Set(['task', 'task_append', 'task_query', 'task_output', 'task_stop']);

function toolsetPermission(toolset, name, unstated) {
  if (!toolset) return { enabled: false, perm: 'deny' };
  let defaultPerm = unstated;
  const defaultEnabled = toolset.default_config?.enabled !== false;
  const pType = toolset.default_config?.permission_policy?.type;
  if (pType === 'always_ask') defaultPerm = 'ask';
  else if (pType === 'always_allow') defaultPerm = 'allow';
  const cfg = Array.isArray(toolset.configs) ? toolset.configs.find((c) => c?.name === name) : undefined;
  if (cfg) {
    if (cfg.enabled === false) return { enabled: false, perm: 'deny' };
    const cPerm = cfg.permission_policy?.type;
    if (cPerm === 'always_ask') return { enabled: true, perm: 'ask' };
    if (cPerm === 'always_allow') return { enabled: true, perm: 'allow' };
    return { enabled: cfg.enabled !== undefined ? Boolean(cfg.enabled) : defaultEnabled, perm: defaultPerm };
  }
  return { enabled: defaultEnabled, perm: defaultPerm };
}

export function evaluateToolPermission(agent, name) {
  const tools = Array.isArray(agent?.tools) ? agent.tools : [];
  const set = tools.find((t) => t?.type === 'agent_toolset_20260401');
  // A multiagent declaration is itself a grant, including on a coordinator with
  // no compute tools. Keep per-tool exclusions and approval policies in force.
  const task = TASK_TOOL_NAMES.has(name);
  if (task && (agent?.multiagent || tools.some((t) => t?.type === 'multiagent_20261001'))) {
    return toolsetPermission({ ...set, default_config: { ...set?.default_config, enabled: true } }, name, 'allow');
  }
  if ((task || name === 'todowrite') && set?.default_config?.enabled === false &&
      !set.configs?.some((c) => c.name === name && c.enabled === true)) {
    return { enabled: false, perm: 'deny' };
  }
  return toolsetPermission(set, name, 'allow');
}

export function evaluateMcpToolPermission(agent, serverName, name) {
  const tools = Array.isArray(agent?.tools) ? agent.tools : [];
  return toolsetPermission(tools.find((t) => t?.type === 'mcp_toolset' && t.mcp_server_name === serverName), name, 'ask');
}

export function createPermissions(drive, agent, approval) {
  return {
    decisions: {
      check: async (input) => {
        const server = drive.mcpServerOf?.get(input.toolName);
        if (server === undefined && input.toolName === 'skill') {
          return { behavior: 'allow', reason: 'the core reads the authorized catalog' };
        }
        const answerer = drive.answeredBy?.get(input.toolName);
        if (answerer === 'user') {
          return { behavior: 'allow', reason: 'the user answers this question' };
        }
        if (answerer === 'caller') {
          return { behavior: 'allow', reason: 'the caller runs this tool' };
        }
        const perm = input.toolName === 'tool_search' ? drive.searchPermission ?? 'deny'
          : server !== undefined ? evaluateMcpToolPermission(agent, server, input.toolName).perm : evaluateToolPermission(agent, input.toolName).perm;
        if (perm === 'ask') {
          return { behavior: 'ask', reason: `the agent policy asks for ${input.toolName}`, ruleContents: [input.toolName], ruleMatchers: [{ kind: 'tool' }] };
        }
        if (perm === 'deny') {
          return { behavior: 'deny', reason: `the agent policy denies ${input.toolName}` };
        }
        return { behavior: 'allow', reason: 'the agent policy allows' };
      },
    },
    approval,
  };
}
