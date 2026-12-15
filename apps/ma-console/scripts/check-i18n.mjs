// Lists every text passed to t() or tn() that has no Chinese translation, every
// translation no text uses, and every text two files translate differently.
//   node scripts/check-i18n.mjs
import { readFileSync, readdirSync, statSync } from 'node:fs';
import { join } from 'node:path';

const root = new URL('../src/', import.meta.url).pathname;
const walk = (dir) => readdirSync(dir).flatMap((name) => {
  const path = join(dir, name);
  return statSync(path).isDirectory() ? walk(path) : [path];
});
const unquote = (quote, body) => (quote === '`' ? body : body.replace(/\\(['"\\])/g, '$1').replace(/\\n/g, '\n'));

// The dictionary files are plain `'text': '译文',` or `Text: '译文',` lines.
const dict = new Map();
const problems = [];
for (const file of walk(join(root, 'i18n/zh')).filter((f) => !f.endsWith('index.ts'))) {
  const text = readFileSync(file, 'utf8');
  const entry = /^\s*(?:(['"])((?:\\.|(?!\1).)*)\1|([A-Za-z_]\w*))\s*:\s*(['"])((?:\\.|(?!\4).)*)\4,?\s*$/gm;
  for (const m of text.matchAll(entry)) {
    const key = m[3] ?? unquote(m[1], m[2]);
    const value = unquote(m[4], m[5]);
    if (dict.has(key) && dict.get(key).value !== value) {
      problems.push(`translated twice, differently: ${JSON.stringify(key)} in ${dict.get(key).file.slice(root.length)} and ${file.slice(root.length)}`);
    }
    dict.set(key, { value, file });
  }
}

const used = new Set();
const call = /\bt[n]?\(\s*(['"`])((?:\\.|(?!\1).)*)\1/g;
for (const file of walk(root).filter((f) => /\.tsx?$/.test(f) && !f.includes('/i18n/') && !f.endsWith('core/i18n.ts'))) {
  for (const m of readFileSync(file, 'utf8').matchAll(call)) {
    if (m[1] === '`' && m[2].includes('${')) continue; // a computed text, such as one the server wrote
    const key = unquote(m[1], m[2]);
    used.add(key);
    if (!dict.has(key)) problems.push(`no translation: ${JSON.stringify(key)} in ${file.slice(root.length)}`);
  }
}
for (const [key, { file }] of dict) {
  if (!used.has(key) && !file.endsWith('common.ts') && !file.endsWith('server.ts')) {
    problems.push(`not used: ${JSON.stringify(key)} in ${file.slice(root.length)}`);
  }
}

// server.ts repeats texts the server writes; one that the server no longer writes is stale.
const serverSource = readFileSync(new URL('../../../internal/store/work_queue.go', import.meta.url), 'utf8');
for (const m of readFileSync(join(root, 'i18n/zh/server.ts'), 'utf8').matchAll(/^\s*'((?:\\.|[^'])*)':\s*$/gm)) {
  if (!serverSource.includes(JSON.stringify(unquote("'", m[1])))) problems.push(`the server does not write this any more: ${JSON.stringify(m[1].slice(0, 60))}… in i18n/zh/server.ts`);
}

if (problems.length) {
  console.error(problems.join('\n'));
  console.error(`\n${problems.length} problem(s)`);
  process.exit(1);
}
console.log(`i18n: ${used.size} texts, all translated`);
