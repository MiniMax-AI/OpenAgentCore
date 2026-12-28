// Copy buttons
for (const block of document.querySelectorAll('.code')) {
  const button = document.createElement('button');
  button.type = 'button';
  button.textContent = 'Copy';
  button.addEventListener('click', async () => {
    await navigator.clipboard.writeText(block.querySelector('code').textContent);
    button.textContent = 'Copied';
    setTimeout(() => { button.textContent = 'Copy'; }, 1600);
  });
  block.append(button);
}

// On a narrow screen the list of pages starts closed.
const narrow = matchMedia('(max-width: 960px)');
const fold = () => { document.querySelector('.pages details').open = !narrow.matches; };
narrow.addEventListener('change', fold);
fold();

// The section being read is marked in the list beside the text.
const sections = [...document.querySelectorAll('.sections a')].map((link) => ({ link, heading: document.getElementById(decodeURIComponent(link.hash.slice(1))) }));
let marked;
function mark() {
  let now = sections.findLast(({ heading }) => heading.getBoundingClientRect().top < innerHeight * 0.25);
  if (innerHeight + scrollY >= document.documentElement.scrollHeight - 2) now = sections.at(-1);
  if (now === marked) return;
  marked = now;
  let parent;
  for (const section of sections) {
    if (section.link.className === 'h2') parent = section;
    section.parent = parent;
    section.link.toggleAttribute('aria-current', section === now);
  }
  for (const { link, parent } of sections) link.classList.toggle('open', !!now && parent === now.parent);
  if (!now) return;
  // Only the list scrolls: scrollIntoView would also stop the page on its way to a heading.
  const list = now.link.parentElement, top = now.link.offsetTop;
  if (top < list.scrollTop + 60 || top > list.scrollTop + list.clientHeight - 80) list.scrollTop = top - list.clientHeight / 2;
}
if (sections.length) {
  addEventListener('scroll', mark, { passive: true });
  mark();
}

// Search
const dialog = document.getElementById('search');
const input = dialog.querySelector('input');
const results = dialog.querySelector('.results');
const opener = document.getElementById('search-open');
let index;
async function open() {
  dialog.showModal();
  input.select();
  index ??= await (await fetch('search.json')).json();
  find();
}
function find() {
  const words = input.value.toLowerCase().split(/\s+/).filter(Boolean);
  const has = (text, word) => text.toLowerCase().includes(word);
  const found = !words.length || !index ? [] : index
    .filter((s) => words.every((w) => has(`${s.page} ${s.heading} ${s.text}`, w)))
    .map((s) => ({ s, score: words.reduce((sum, w) => sum + 4 * has(s.heading, w) + 2 * has(s.page, w) + has(s.text, w), 0) }))
    .sort((a, b) => b.score - a.score).slice(0, 12);
  results.replaceChildren(...found.map(({ s }) => {
    const link = document.createElement('a');
    link.href = s.url;
    const name = document.createElement('strong');
    name.textContent = s.heading ? `${s.page}: ${s.heading}` : s.page;
    const at = Math.max(0, s.text.toLowerCase().indexOf(words[0]) - 40);
    const text = document.createElement('span');
    text.textContent = s.text.slice(at && s.text.indexOf(' ', at) + 1).slice(0, 160).replace(/(.{100}\S*) .*/, '$1 …');
    link.append(name, text);
    return link;
  }));
  if (words.length && index && !found.length) results.textContent = 'No results';
}
opener.hidden = false;
opener.addEventListener('click', open);
input.addEventListener('input', find);
input.addEventListener('keydown', (event) => { if (event.key === 'Enter') results.querySelector('a')?.click(); });
results.addEventListener('click', (event) => { if (event.target.closest('a')) dialog.close(); });
dialog.addEventListener('click', (event) => { if (event.target === dialog) dialog.close(); });
addEventListener('keydown', (event) => {
  if (dialog.open || event.target.closest('input, textarea')) return;
  if (event.key === '/' || (event.key === 'k' && (event.metaKey || event.ctrlKey))) {
    event.preventDefault();
    open();
  }
});
