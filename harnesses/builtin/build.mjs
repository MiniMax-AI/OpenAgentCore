import { createRequire } from 'node:module';
import { createHash } from 'node:crypto';
import { existsSync, mkdirSync, readFileSync, writeFileSync } from 'node:fs';
import { dirname, join, resolve } from 'node:path';
import { fileURLToPath } from 'node:url';

const __dirname = dirname(fileURLToPath(import.meta.url));
const require = createRequire(import.meta.url);

function loadEsbuild() {
  if (process.env.ESBUILD_PATH === 'none' || process.env.ESBUILD_PATH === 'disabled') return null;
  const candidates = [
    process.env.ESBUILD_PATH,
    join(__dirname, 'node_modules', 'esbuild'),
    join(__dirname, '..', '..', 'apps', 'ma-console', 'node_modules', '.pnpm', 'node_modules', 'esbuild'),
    join(__dirname, '..', '..', 'apps', 'ma-console', 'node_modules', 'esbuild'),
  ].filter(Boolean);
  for (const c of candidates) {
    if (!existsSync(c)) continue;
    try {
      return require(c);
    } catch {
      // try next
    }
  }
  return null;
}

function buildStandalonePureNodeBundle() {
  const stripLocal = (src) =>
    src
      .replace(/^import\s+[\s\S]*?from\s+['"]\.\.?\/[^'"]+['"];?\n?/gm, '')
      .replace(/^import\s+[\s\S]*?from\s+['"]node:[^'"]+['"];?\n?/gm, '')
      .replace(/^export\s+function\s+/gm, 'function ')
      .replace(/^export\s+async\s+function\s+/gm, 'async function ')
      .replace(/^export\s+const\s+/gm, 'const ')
      .replace(/^export\s+class\s+/gm, 'class ')
      .replace(/^export\s+\{[^}]*\};?\n?/gm, '');

  const errorsSrc = stripLocal(readFileSync(join(__dirname, 'runtime', 'errors.mjs'), 'utf8'));
  const rpcSrc = stripLocal(readFileSync(join(__dirname, 'runtime', 'rpc.mjs'), 'utf8'));
  const rtWorkerSrc = stripLocal(readFileSync(join(__dirname, 'runtime', 'worker.mjs'), 'utf8'));
  const workerSrc = stripLocal(readFileSync(join(__dirname, 'worker.mjs'), 'utf8'));

  const nodeImports = [
    "import { randomUUID, createHash } from 'node:crypto';",
    "import { execFile, spawn } from 'node:child_process';",
    "import { appendFileSync, mkdirSync, readdirSync, readFileSync, renameSync, statSync, writeFileSync } from 'node:fs';",
    "import { dirname, isAbsolute, join, relative, resolve } from 'node:path';",
    "import { promisify } from 'node:util';",
  ].join('\n');

  return [
    '// Generated standalone Node ESM worker bundle (zero external npm dependencies)',
    nodeImports,
    '',
    errorsSrc,
    '',
    rpcSrc,
    '',
    rtWorkerSrc,
    '',
    workerSrc,
  ].join('\n');
}

const outDir = join(__dirname, 'dist');
mkdirSync(outDir, { recursive: true });
const outFile = join(outDir, 'worker.bundle.mjs');

const esbuild = loadEsbuild();
if (esbuild) {
  await esbuild.build({
    entryPoints: [join(__dirname, 'worker.mjs')],
    outfile: outFile,
    bundle: true,
    platform: 'node',
    target: 'node22',
    format: 'esm',
    sourcemap: false,
    legalComments: 'none',
    banner: {
      js: "import { createRequire as __oacCreateRequire } from 'node:module'; const require = __oacCreateRequire(import.meta.url);",
    },
    logLevel: 'info',
  });
} else {
  const bundled = buildStandalonePureNodeBundle();
  writeFileSync(outFile, bundled, 'utf8');
}

const raw = readFileSync(outFile, 'utf8');
const sha = createHash('sha256').update(readFileSync(outFile)).digest('hex');
writeFileSync(join(outDir, 'worker.bundle.sha256'), `${sha}\n`, 'utf8');
console.log(JSON.stringify({ outfile: resolve(outFile), bytes: Buffer.byteLength(raw), sha256: sha, mode: esbuild ? 'esbuild' : 'pure-node' }));
