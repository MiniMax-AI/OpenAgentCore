import { createElement, Fragment, type ReactNode } from 'react';
import zh from '../i18n/zh';

// The Console is written in English, and the English text is the key: t('Sessions') shows
// 会话 to a Chinese reader and 'Sessions' to everyone else, also when a text has no
// translation yet. Translations are in src/i18n/zh; scripts/check-i18n.mjs lists the missing.

export type Lang = 'en' | 'zh';

const STORE_KEY = 'oac.lang';

function detect(): Lang {
  try {
    const saved = localStorage.getItem(STORE_KEY);
    if (saved === 'en' || saved === 'zh') return saved;
  } catch {
    // storage is blocked; follow the browser
  }
  return (navigator.language || '').toLowerCase().startsWith('zh') ? 'zh' : 'en';
}

/** The language of this page load. Changing it reloads the page, so it never changes under a component. */
export const lang: Lang = detect();
document.documentElement.lang = lang === 'zh' ? 'zh-CN' : 'en';

export function setLang(next: Lang): void {
  if (next === lang) return;
  try {
    localStorage.setItem(STORE_KEY, next);
  } catch {
    // without storage the choice cannot outlive the reload
  }
  window.location.reload();
}

const dict: Record<string, string> = lang === 'zh' ? zh : {};

// A word that means different things in different places carries a note after ##, which is
// never shown: t('active##current') is 'active' in English and 当前 in Chinese.
function lookup(text: string): string {
  const found = dict[text];
  if (found !== undefined) return found;
  const note = text.indexOf('##');
  return note < 0 ? text : dict[text.slice(0, note)] ?? text.slice(0, note);
}

/** t('Deleted {n} files', { n }) — the text in the reader's language, with {names} filled in. */
export function t(text: string, vars?: Record<string, string | number>): string {
  const out = lookup(text);
  return vars ? out.replace(/\{(\w+)\}/g, (m, name: string) => (name in vars ? String(vars[name]) : m)) : out;
}

/** tn is t for a sentence with elements in it: tn('Set {key} in the settings file', { key: <code>OAC_SANDBOX</code> }). */
export function tn(text: string, parts: Record<string, ReactNode>): ReactNode {
  return lookup(text)
    .split(/\{(\w+)\}/)
    .map((piece, i) => createElement(Fragment, { key: i }, i % 2 === 1 && piece in parts ? parts[piece] : i % 2 === 1 ? `{${piece}}` : piece));
}
