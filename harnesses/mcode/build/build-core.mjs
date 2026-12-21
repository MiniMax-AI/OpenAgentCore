// External build of the MiniMax Code engine core (@mavis/harness) from an unmodified public
// checkout. It uses the same esbuild settings the repository's own scripts/build.mjs applies to
// the CLI (workspace packages resolved to their checked-in sources, ESM, node22, the repository's
// module-location banner and defines, the same external native modules, the QuickJS worker as its
// own entry with its wasm beside it). Nothing in the checkout is written except node_modules from
// the install done before this runs. The core is used unmodified: no source edit, no output rewrite.
//
// Output: <out-dir>/ with harness.mjs (the core as one ESM module), quickjs-worker.js,
// emscripten-module.wasm and photon_rs_bg.wasm, plus metafile.json.
//
// With a lock file it then asserts every built artifact's sha256 equals the recorded one and the
// checkout's tag commit matches, failing the build on any mismatch. phase A showed the build
// reproducible (same hashes from a fresh directory).
//
// The workspace-source resolver below is copied from scripts/build.mjs of minimax-code (MIT).
// Usage: node build-core.mjs <repo-root> <out-dir> [<lock-file>]
import { createRequire } from 'node:module';
import { createHash } from 'node:crypto';
import { execFileSync } from 'node:child_process';
import fs from 'node:fs';
import path from 'node:path';
import { pathToFileURL } from 'node:url';

const [repoArg, outArg, lockArg] = process.argv.slice(2);
if (!repoArg || !outArg) {
  console.error('usage: node build-core.mjs <repo-root> <out-dir> [<lock-file>]');
  process.exit(2);
}
const root = path.resolve(repoArg);
const out = path.resolve(outArg);
const repoRequire = createRequire(path.join(root, 'package.json'));
const { build } = await import(pathToFileURL(repoRequire.resolve('esbuild')).href);
const { readExtraction } = await import(pathToFileURL(path.join(root, 'scripts/lib/release-metadata.mjs')).href);
const { createTuiBundleModuleLocationConfig } = await import(pathToFileURL(path.join(root, 'scripts/lib/tui-npm-bundle-profile.mjs')).href);
const { cliExternalModules } = await import(pathToFileURL(path.join(root, 'scripts/lib/cli-release.mjs')).href);

const metadata = readExtraction(root);
const packages = new Map(
  metadata.packageRoots.map((directory) => {
    const manifest = JSON.parse(fs.readFileSync(path.join(root, directory, 'package.json'), 'utf8'));
    return [manifest.name, { directory, manifest }];
  }),
);
const sourcePlugin = {
  name: 'standalone-workspace-sources',
  setup(bundler) {
    bundler.onResolve({ filter: /^[^./]/ }, ({ path: specifier }) => {
      const parts = specifier.split('/');
      const name = specifier.startsWith('@') ? parts.slice(0, 2).join('/') : parts[0];
      const pkg = packages.get(name);
      if (!pkg) return undefined;
      const subpath = specifier === name ? '.' : `.${specifier.slice(name.length)}`;
      const exports = pkg.manifest.exports;
      const exported = exports?.[subpath] ?? (subpath === '.' ? exports : undefined);
      const target =
        (typeof exported === 'string' ? exported : (exported?.types ?? exported?.import ?? exported?.default)) ??
        (subpath === '.' ? pkg.manifest.types : undefined);
      if (typeof target !== 'string' || !target.startsWith('./')) throw new Error(`Unmapped workspace export: ${specifier}`);
      const source = target.replace(/^\.\/dist\//, './src/').replace(/\.d\.ts$/, '.ts').replace(/\.js$/, '.ts');
      const directory = path.join(root, pkg.directory);
      const resolved = path.resolve(directory, source);
      if (path.relative(directory, resolved).startsWith('..') || !fs.existsSync(resolved)) {
        throw new Error(`Missing workspace source: ${specifier}`);
      }
      return { path: resolved };
    });
  },
};
const location = createTuiBundleModuleLocationConfig();
const common = {
  absWorkingDir: root,
  external: cliExternalModules,
  bundle: true,
  splitting: false,
  format: 'esm',
  platform: 'node',
  minifyIdentifiers: true,
  minifyWhitespace: true,
  target: 'node22',
  banner: { js: location.banner },
  plugins: [sourcePlugin],
  metafile: true,
  nodePaths: [path.join(root, 'node_modules')],
  define: {
    ...location.define,
    __CLI_VERSION__: JSON.stringify('0.8.5'),
    __CLI_CHANNEL__: '"source"',
    __IS_NPM_BUILD__: 'true',
    __BUILD_PROFILE__: '"tui"',
    __TUI_BUILD_ENV__: '"prod"',
    __TUI_BUILD_VARIANT__: '"standard"',
    __TUI_NPM_DIST_TAG__: '"latest"',
  },
  logLevel: 'warning',
};
const worker = path.join(root, 'packages/harness/src/agent-host/runner/ptc/quickjs-worker.ts');
const quickJsRequire = createRequire(createRequire(path.join(root, 'packages/local-runtime-v2/package.json')).resolve('quickjs-emscripten'));
const wasm = quickJsRequire.resolve('@jitl/quickjs-wasmfile-release-sync/wasm');
// pi-coding-agent's image helper reads photon_rs_bg.wasm from beside the bundle when it first resizes an image.
const photon = createRequire(path.join(root, 'third_party/pi-mono/packages/coding-agent/package.json')).resolve('@silvia-odwyer/photon-node/photon_rs_bg.wasm');

// Package the same role directory, prompts and tool lists as the locked checkout.
// A task child doesn't need the desktop runtime or its local agent store.
const { SUBAGENT_ROLES } = repoRequire('./packages/shared/src/subagent-roles.ts');
const { parse } = repoRequire('yaml');
const taskRoles = Object.entries(SUBAGENT_ROLES).map(([name, { whenToUse }]) => {
  const dir = path.join(root, 'packages/local-runtime-v2/assets/agents', name);
  const system = fs.readFileSync(path.join(dir, 'system-prompt.md.hbs'), 'utf8');
  const { tools } = parse(fs.readFileSync(path.join(dir, 'agent.md'), 'utf8').split(/^---$/m)[1]);
  if (!Array.isArray(tools) || !system.trim() || system.includes('{{')) throw new Error(`Unsupported task role: ${name}`);
  return { name, description: whenToUse, system, tools };
});

// The harness entry is a file this script writes to a temp dir that re-exports the core's own
// index plus its skill, web_fetch and task tools and the background-task delivery prompt, so all
// ship in one module graph with one copy of the module state the catalog window keeps. Nothing in
// the checkout is edited; the entry only re-exports the checkout's unmodified sources. The
// re-exports are absent from the harness index, so bundling them here adds them without a second
// bundle.
const entryDir = fs.mkdtempSync(path.join(process.env.TMPDIR || '/tmp', 'mcode-core-entry-'));
const harnessEntry = path.join(entryDir, 'harness-entry.ts');
fs.writeFileSync(
  harnessEntry,
  [
    `export * from ${JSON.stringify(path.join(root, 'packages/harness/src/index.ts'))};`,
    `export const taskRoles = ${JSON.stringify(taskRoles)};`,
    `export { LocalSkillTool } from ${JSON.stringify(path.join(root, 'packages/agent-tools/src/desktop/local-skill.ts'))};`,
    `export { LocalTodoWriteTool } from ${JSON.stringify(path.join(root, 'packages/agent-tools/src/desktop/local-todowrite.ts'))};`,
    `export { LocalWebFetchTool } from ${JSON.stringify(path.join(root, 'packages/agent-tools/src/desktop/local-webfetch.ts'))};`,
    `export { toRuntimeTool } from ${JSON.stringify(path.join(root, 'packages/agent-core/src/tools/bind.ts'))};`,
    `export { LocalTaskTool } from ${JSON.stringify(path.join(root, 'packages/agent-tools/src/desktop/local-task.ts'))};`,
    `export { LocalTaskAppendTool } from ${JSON.stringify(path.join(root, 'packages/agent-tools/src/desktop/local-task-append.ts'))};`,
    `export { LocalTaskQueryTool, LocalTaskOutputTool, LocalTaskStopTool } from ${JSON.stringify(path.join(root, 'packages/agent-tools/src/desktop/local-task-control.ts'))};`,
    `export { buildBackgroundTaskDeliveryPrompt } from ${JSON.stringify(path.join(root, 'packages/local-runtime/src/background-task/conversation-delivery.ts'))};`,
    '',
  ].join('\n'),
);

fs.rmSync(out, { recursive: true, force: true });
fs.mkdirSync(out, { recursive: true });
const t0 = Date.now();
const result = await build({
  ...common,
  entryPoints: { harness: harnessEntry, 'quickjs-worker': worker },
  outdir: out,
  entryNames: '[name]',
  outExtension: { '.js': '.mjs' },
});
fs.rmSync(entryDir, { recursive: true, force: true });
// run_code resolves `./quickjs-worker.js` beside the caller; keep that exact file name.
fs.renameSync(path.join(out, 'quickjs-worker.mjs'), path.join(out, 'quickjs-worker.js'));
fs.copyFileSync(wasm, path.join(out, 'emscripten-module.wasm'));
fs.copyFileSync(photon, path.join(out, 'photon_rs_bg.wasm'));
fs.writeFileSync(path.join(out, 'metafile.json'), JSON.stringify(result.metafile));

const files = {};
for (const f of fs.readdirSync(out)) {
  if (f === 'metafile.json') continue;
  const buf = fs.readFileSync(path.join(out, f));
  files[f] = { bytes: buf.length, sha256: createHash('sha256').update(buf).digest('hex') };
}
const report = { ms: Date.now() - t0, files, inputs: Object.keys(result.metafile.inputs).length };
console.log(JSON.stringify(report, null, 2));

if (lockArg) {
  const lock = JSON.parse(fs.readFileSync(path.resolve(lockArg), 'utf8'));
  const problems = [];
  try {
    const head = execFileSync('git', ['-C', root, 'rev-parse', 'HEAD'], { encoding: 'utf8', stdio: ['ignore', 'pipe', 'ignore'] }).trim();
    if (lock.commit && head && head !== lock.commit) {
      problems.push(`checkout is at ${head}, lock says ${lock.commit}`);
    }
  } catch {
    // A tar export has no git metadata; the Dockerfile verifies the archive sha256 instead.
  }
  const names = new Set([...Object.keys(lock.files ?? {}), ...Object.keys(files)]);
  for (const name of [...names].sort()) {
    const want = lock.files?.[name];
    const got = files[name]?.sha256;
    if (!want) problems.push(`built ${name} is not in the lock`);
    else if (!got) problems.push(`lock lists ${name} but the build did not produce it`);
    else if (want !== got) problems.push(`${name}: built ${got}, lock ${want}`);
  }
  if (problems.length > 0) {
    console.error('FAIL: the built core does not match core.lock.json:');
    for (const p of problems) console.error(`  - ${p}`);
    process.exit(1);
  }
  console.error('OK: the built core matches core.lock.json');
}
