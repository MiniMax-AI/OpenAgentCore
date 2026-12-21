// Run from the repository root after build-core.sh. No model, MCP or sandbox requests.
import { execFileSync } from 'node:child_process';
import { createHash } from 'node:crypto';
import { createReadStream, readFileSync } from 'node:fs';
import { createRequire } from 'node:module';
import { resolve } from 'node:path';
import { createInterface } from 'node:readline';
import { createOpsCompute } from '../harnesses/mcode/adapter/compute.mjs';
import { newDrive } from '../harnesses/mcode/adapter/drive.mjs';
import { buildRunScope } from '../harnesses/mcode/adapter/scope.mjs';

const [checkout, tests] = process.argv.slice(2);
if (!checkout) throw new Error('usage: node scripts/report-mcode.mjs <checkout-dir> [go-test.jsonl]');
const lock = JSON.parse(readFileSync('harnesses/mcode/core.lock.json', 'utf8'));
const manifest = JSON.parse(readFileSync('harnesses/harnesses.json', 'utf8')).harnesses.find((h) => h.id === 'mcode');
const git = (...args) => execFileSync('git', ['-C', checkout, ...args], { encoding: 'utf8' }).trim();
if (git('rev-parse', 'HEAD') !== lock.commit || git('status', '--porcelain', '--untracked-files=no') ||
    createHash('sha256').update(readFileSync('harnesses/mcode/core/harness.mjs')).digest('hex') !== lock.files['harness.mjs']) {
  throw new Error('Build the locked M Code checkout without local source changes before comparing capabilities');
}
const upstream = createRequire(resolve(checkout, 'package.json'));
const config = upstream('./packages/config/src/agent-capabilities.ts');
const { SUBAGENT_ROLES } = upstream('./packages/shared/src/subagent-roles.ts');
const { BUILTIN_NAMESPACED_TOOL_NAMES } = upstream('./packages/agent-tools/src/shared/builtin-tool-namespaces.ts');
const H = await import('../harnesses/mcode/core/harness.mjs');

// Go emits an outcome for each subtest. Keep the M Code cases separate from
// other engines, and never turn a missing or interrupted run into a pass.
const outcomes = new Map();
let packageStatus = 'no package result';
if (tests) {
  const lines = createInterface({ input: createReadStream(tests), crlfDelay: Infinity });
  for await (const line of lines) {
    const { Package, Test, Action } = JSON.parse(line);
    if (!Package?.endsWith('/internal/integration')) continue;
    if (!Test) {
      if (Action === 'start') packageStatus = 'incomplete';
      if (['pass', 'fail', 'skip'].includes(Action)) packageStatus = Action;
      continue;
    }
    if (!/^(TestMcode\w+|Test\w+\/mcode)(\/|$)/.test(Test)) continue;
    if (Action === 'run') outcomes.set(Test, 'incomplete');
    if (['pass', 'fail', 'skip'].includes(Action)) outcomes.set(Test, Action);
  }
}

const drive = newDrive({ scope_id: 'report', session_id: 'report' });
drive.H = H;
drive.ports = { session: { getNetworking: async () => ({ type: 'unrestricted' }) } };
drive.skillRecords = [{ name: 'sample', skillMd: 'Example' }];
const agent = { name: 'report', tools: [{ type: 'agent_toolset_20260401' }] };
const { host } = buildRunScope({ H, drive, agent, facade: {}, compute: createOpsCompute(drive, 'unrestricted') });
const { tools } = await host.tools.contribute({});
const catalog = H.buildLocalTurnToolCatalog({
  sessionId: drive.coreSessionId, sources: H.withUserQuestionTools(tools), skillReceipts: H.createSkillReceiptStore(),
  llmModel: { provider: 'oac-model', id: 'report', contextWindow: 200000 },
});
const offered = catalog.tools.map((t) => t.def.name);
// Feature-owned tools are deliberately outside the individually configurable IDs.
const featureTools = {
  delegation: [H.LocalTaskTool, H.LocalTaskAppendTool].map((Tool) => H.toRuntimeTool(new Tool({})).def.name),
  webSearch: ['web_search'],
  mavis: ['mavis', ...BUILTIN_NAMESPACED_TOOL_NAMES],
};
const native = [...new Set([...config.AGENT_BUILTIN_TOOL_IDS, ...Object.values(featureTools).flat()])];
const task = catalog.tools.find((t) => t.def.name === 'task');
const taskFields = Object.keys(H.toRuntimeTool(new H.LocalTaskTool({})).def.schema.properties);
const list = (items) => [...items].sort().map((id) => '`' + id + '`').join(', ') || 'None';
console.log(`## MiniMax Code ${lock.tag} and OAC mcode ${manifest.version}

[Upstream configuration](https://${lock.repo}/blob/${lock.commit}/packages/config/src/agent-capabilities.ts) compared with a standard main agent, unrestricted networking, one mounted skill and no external servers.

| Tool catalog | IDs |
| --- | --- |
| Built-in IDs offered | ${list(config.AGENT_BUILTIN_TOOL_IDS.filter((id) => offered.includes(id)))} |
| Built-in IDs absent from this agent | ${list(config.AGENT_BUILTIN_TOOL_IDS.filter((id) => !offered.includes(id)))} |
| Other model-visible tools, including gateways | ${list(offered.filter((id) => !native.includes(id)))} |
| Optional Matrix tools absent from this agent | ${list(config.AGENT_BUILTIN_MCP_TOOL_IDS.filter((id) => !offered.includes(id)))} |

| Upstream feature | Offered | Absent |
| --- | --- | --- |
${Object.keys(config.resolveAgentCapabilities().features).map((feature) => {
    const ids = featureTools[feature];
    if (!ids) return `| ${feature} | Unmapped | Needs review |`;
    const missing = ids.filter((id) => !offered.includes(id));
    return `| ${feature} | ${list(ids.filter((id) => offered.includes(id)))} | ${missing.length > 10 ? missing.length + ' tools' : list(missing)} |`;
  }).join('\n')}

Upstream roles include ${list(Object.keys(SUBAGENT_ROLES))}. ${task
  ? 'Native task parameters omitted by this agent — ' + list(taskFields.filter((id) => !(id in task.def.schema.properties))) + '.'
  : 'This agent has no task tool.'}

OAC declares ${list(manifest.capabilities)}. Model protocols include ${list(manifest.model_protocols)}.

### Observed behavior

Integration package — **${packageStatus}**. The catalog measures visibility. The checks below include tests of intentional restrictions.`);
if (!outcomes.size) console.log('\nNo M Code integration results supplied.');
for (const state of ['fail', 'incomplete', 'skip', 'pass']) {
  const cases = [...outcomes].filter(([name, outcome]) =>
    outcome === state && (state !== 'pass' || /^(TestMcode\w+|Test\w+\/mcode)$/.test(name))).map(([name]) => name);
  if (cases.length) console.log(`\n- **${state} (${cases.length})** ${list(cases)}`);
}
