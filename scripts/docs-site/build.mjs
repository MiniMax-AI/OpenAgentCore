// Renders docs/*.md as the site's documentation pages: node build.mjs <site directory>
//
// docs/README.md is the home page, and its lists are the navigation: a heading per group, a
// link per page. The build fails on a page missing from it and on a link that leads nowhere.
import fs from "node:fs";
import path from "node:path";
import { fileURLToPath } from "node:url";
import MarkdownIt from "markdown-it";
import { createCssVariablesTheme, createHighlighter } from "shiki";

const here = path.dirname(fileURLToPath(import.meta.url));
const repo = path.resolve(here, "../..");
const docs = path.join(repo, "docs");
const site = path.resolve(process.argv[2] ?? "_site");
const github = "https://github.com/MiniMax-AI/OpenAgentCore";
const problems = [];

const theme = createCssVariablesTheme({ name: "site", variablePrefix: "--code-" });
const highlighter = await createHighlighter({ themes: [theme], langs: ["bash", "json", "dotenv"] });
const md = new MarkdownIt({
  linkify: true,
  highlight: (code, lang) => highlighter.codeToHtml(code.trimEnd(), { lang: lang || "text", theme: "site" }),
});
md.renderer.rules.table_open = () => '<div class="table"><table>\n';
md.renderer.rules.table_close = () => "</table></div>\n";
const fence = md.renderer.rules.fence;
md.renderer.rules.fence = (...args) => `<div class="code">${fence(...args)}</div>\n`;

const escape = md.utils.escapeHtml;
const plain = (inline) => inline.children.map((t) => (t.type === "softbreak" ? " " : t.type === "text" || t.type === "code_inline" ? t.content : "")).join("");
const output = (file) => (file === "README.md" ? "index.html" : file.replace(/\.md$/, ".html"));

function parse(file) {
  const tokens = md.parse(fs.readFileSync(path.join(docs, file), "utf8"), {});
  const page = { file, url: output(file), tokens, title: "", summary: "", sections: [], ids: new Set() };
  tokens.forEach((token, i) => {
    if (token.type === "heading_open") {
      const text = plain(tokens[i + 1]);
      // The anchors GitHub gives the same headings, so one link works in both places.
      const slug = text.toLowerCase().replace(/[^\p{L}\p{M}\p{N}_\- ]/gu, "").replaceAll(" ", "-");
      let id = slug;
      for (let n = 1; page.ids.has(id); n++) id = `${slug}-${n}`;
      page.ids.add(id);
      token.attrSet("id", id);
      page.sections.push({ level: Number(token.tag[1]), id, heading: text, html: md.renderer.renderInline(tokens[i + 1].children, md.options, {}), text: "" });
      page.title ||= text;
    } else if (page.sections.length && tokens[i - 1]?.type !== "heading_open") {
      const text = token.type === "inline" ? plain(token) : token.type === "fence" ? token.content : "";
      if (!page.summary && token.type === "inline") page.summary = text;
      if (text) page.sections.at(-1).text += `${text} `;
    }
  });
  return page;
}

const pages = new Map(fs.readdirSync(docs).filter((f) => f.endsWith(".md")).map((f) => [f, parse(f)]));

function relink(page) {
  for (const token of page.tokens.flatMap((t) => t.children ?? [])) {
    if (token.type !== "link_open") continue;
    const href = token.attrGet("href");
    if (/^[a-z]+:/.test(href)) continue;
    const [target, hash] = href.split("#");
    const file = target ? path.join(docs, target) : path.join(docs, page.file);
    const linked = path.dirname(file) === docs && pages.get(path.basename(file));
    if (linked) {
      if (hash && !linked.ids.has(hash)) problems.push(`docs/${page.file}: no heading for ${href}`);
      token.attrSet("href", (target ? linked.url : "") + (hash ? `#${hash}` : ""));
    } else if (fs.existsSync(file)) {
      const kind = fs.statSync(file).isDirectory() ? "tree" : "blob";
      token.attrSet("href", `${github}/${kind}/main/${path.relative(repo, file)}${hash ? `#${hash}` : ""}`);
    } else problems.push(`docs/${page.file}: ${href} does not exist`);
  }
}

function navigation(home) {
  const groups = [];
  home.tokens.forEach((token, i) => {
    if (token.type === "heading_open" && token.tag === "h2") groups.push({ name: plain(home.tokens[i + 1]), pages: [] });
    const link = groups.length && token.children?.find((t) => t.type === "link_open");
    const page = link && pages.get(link.attrGet("href"));
    if (page) {
      page.name = token.children[token.children.indexOf(link) + 1].content;
      page.group = groups.length;
      groups.at(-1).pages.push(page);
    }
    // "[Install](install.md): set up …" reads as a name and a line under it.
    const about = link && token.children.findLast((t) => t.type === "text");
    if (about) about.content = about.content.replace(/^: (.)/, (_, first) => first.toUpperCase());
  });
  for (const page of pages.values()) if (page !== home && !page.group) problems.push(`docs/README.md: ${page.file} is not listed`);
  return groups;
}

const home = pages.get("README.md");
const groups = navigation(home);
const order = groups.flatMap((g) => g.pages);
for (const page of pages.values()) relink(page);

// The other pages of the site link here too.
for (const file of fs.readdirSync(site).filter((f) => f.endsWith(".html"))) {
  for (const [, name, hash] of fs.readFileSync(path.join(site, file), "utf8").matchAll(/href="\/?docs\/([^"#]*)(?:#([^"]*))?"/g)) {
    const page = [...pages.values()].find((p) => p.url === (name || "index.html"));
    if (!page || (hash && !page.ids.has(hash))) problems.push(`website/${file}: docs/${name}${hash ? `#${hash}` : ""} does not exist`);
  }
}
if (problems.length) {
  console.error(problems.join("\n"));
  process.exit(1);
}

const template = fs.readFileSync(path.join(here, "page.html"), "utf8");
const link = (page, current, text = page.name) => `<a href="${page.url}"${page === current ? ' aria-current="page"' : ""}>${escape(text)}</a>`;
function render(page) {
  const sections = page.sections.slice(1).filter((s) => s.level <= 3);
  const at = order.indexOf(page);
  const values = {
    title: escape(page === home ? "Documentation: OpenAgentCore" : `${page.title}: OpenAgentCore`),
    summary: escape(page.summary),
    url: page === home ? "" : page.url,
    file: page.file,
    group: String(page.group ?? 0),
    current: escape(page === home ? "Documentation" : page.name),
    pages: groups.map((g) => `<h2>${escape(g.name)}</h2>\n<ul>${g.pages.map((p) => `<li>${link(p, page)}</li>`).join("")}</ul>`).join("\n"),
    sections: page === home ? "" : sections.map((s) => `<a class="h${s.level}" href="#${s.id}">${s.html}</a>`).join("\n"),
    heading: page.sections[0].html,
    body: md.renderer.render(page.tokens.slice(3), md.options, {}),
    turn: page === home ? "" : [at > 0 && ["prev", order[at - 1]], order[at + 1] && ["next", order[at + 1]]]
      .filter(Boolean).map(([rel, p]) => `<a rel="${rel}" href="${p.url}">${escape(p.name)}</a>`).join(""),
  };
  return template.replace(/\{\{(\w+)\}\}/g, (_, key) => values[key]);
}

const out = path.join(site, "docs");
fs.mkdirSync(out, { recursive: true });
for (const page of pages.values()) fs.writeFileSync(path.join(out, page.url), render(page));
for (const file of ["docs.css", "docs.js"]) fs.copyFileSync(path.join(here, file), path.join(out, file));
fs.writeFileSync(path.join(out, "search.json"), JSON.stringify(order.flatMap((page) =>
  page.sections.map((s) => ({ url: page.url + (s.level > 1 ? `#${s.id}` : ""), page: page.name, heading: s.level > 1 ? s.heading : "", text: s.text.trim() })))));
console.log(`${pages.size} pages in ${out}`);
