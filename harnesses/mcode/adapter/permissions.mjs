// The permission port: decisions.check is the agent's per-tool policy (the same policy OAC uses to
// set evaluated_permission), and approval.request is the ask path (U8). For an allow tool the core
// calls execute directly; for an ask tool the core calls approval.request first, which records the
// ask and waits for the user's confirmation on the session before the tool runs.
import { TASK_TOOL_NAMES } from './subagents.mjs';

// What the agent's toolset entry says of one tool: whether the agent has it and whether a call
// runs at once (allow), waits for the user (ask), or is refused (deny). Ported from builtin's
// toolsetPermission so the mcode engine reads the agent's policy the same way.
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
  return toolsetPermission(tools.find((t) => t?.type === 'agent_toolset_20260401'), name, 'allow');
}

export function evaluateMcpToolPermission(agent, serverName, name) {
  const tools = Array.isArray(agent?.tools) ? agent.tools : [];
  return toolsetPermission(tools.find((t) => t?.type === 'mcp_toolset' && t.mcp_server_name === serverName), name, 'ask');
}

export function createPermissions(drive, agent, approval) {
  return {
    decisions: {
      check: async (input) => {
        // `skill` is the core's own tool, not an agent toolset entry, so it always runs; the
        // toolset's default (which may be always_ask) does not gate it.
        if (input.toolName === 'skill') {
          return { behavior: 'allow', reason: 'the skill tool is always available' };
        }
        // The task tools hand work to the agent's callable agents, which ask for their own tools;
        // delegating grants nothing, so it is not asked about.
        if (TASK_TOOL_NAMES.has(input.toolName)) {
          return { behavior: 'allow', reason: 'delegation runs under the callable agent\'s own policy' };
        }
        // A custom tool is the agent's own entry, not the toolset's; its call waits for the
        // caller's result, so it is not asked about.
        if (drive.clientTools?.has(input.toolName)) {
          return { behavior: 'allow', reason: 'the caller runs this tool' };
        }
        const server = drive.mcpServerOf?.get(input.toolName);
        const { perm } = server !== undefined ? evaluateMcpToolPermission(agent, server, input.toolName) : evaluateToolPermission(agent, input.toolName);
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
