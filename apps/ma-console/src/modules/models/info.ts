import { useEffect, useState } from 'react';
import type { ConsoleAPI } from '../../core/api';
import { t } from '../../core/i18n';
import type { DiscoveredModel, ModelConfig, ModelInfo } from '../../core/types';

// The values of a model's record that the Console shows and edits, by their path in it.
// "efforts" is the thinking levels the model lists; "cost.*" are sent together.
export type InfoKind = 'text' | 'tokens' | 'price' | 'list' | 'flag';

export const INFO_FIELDS: Array<{ key: string; label: string; kind: InfoKind }> = [
  { key: 'name', label: t('Display name'), kind: 'text' },
  { key: 'family', label: t('Family'), kind: 'text' },
  { key: 'release_date', label: t('Released'), kind: 'text' },
  { key: 'knowledge', label: t('Knowledge cutoff'), kind: 'text' },
  { key: 'limit.context', label: t('Context'), kind: 'tokens' },
  { key: 'limit.output', label: t('Output'), kind: 'tokens' },
  { key: 'modalities.input', label: t('Input modalities'), kind: 'list' },
  { key: 'modalities.output', label: t('Output modalities'), kind: 'list' },
  { key: 'tool_call', label: t('Tool calling'), kind: 'flag' },
  { key: 'reasoning', label: t('Reasoning'), kind: 'flag' },
  { key: 'efforts', label: t('Thinking levels'), kind: 'list' },
  { key: 'cost.input', label: t('Input price'), kind: 'price' },
  { key: 'cost.output', label: t('Output price'), kind: 'price' },
  { key: 'cost.cache_read', label: t('Cache read price'), kind: 'price' },
  { key: 'cost.cache_write', label: t('Cache write price'), kind: 'price' },
];

/** The thinking levels a model lists, none when it lists none. */
export function efforts(info?: ModelInfo | null): string[] {
  return info?.reasoning_options?.find((o) => o.type === 'effort' && o.values?.length)?.values || [];
}

/** One value of a record as the text a field holds; '' while nobody has stated it. */
export function infoText(info: ModelInfo | null | undefined, key: string): string {
  let v: unknown = key === 'efforts' ? efforts(info) : info;
  if (key !== 'efforts') {
    for (const part of key.split('.')) v = v == null ? v : (v as Record<string, unknown>)[part];
  }
  if (v == null) return '';
  if (Array.isArray(v)) return v.join(', ');
  if (typeof v === 'boolean') return v ? 'yes' : 'no';
  return String(v);
}

export function infoTexts(info?: ModelInfo | null): Record<string, string> {
  return Object.fromEntries(INFO_FIELDS.map((f) => [f.key, infoText(info, f.key)]));
}

/**
 * The record's values to send: those the person changed, each null when emptied. The
 * prices of a cost go together, and so do a group's own values.
 */
export function infoPatch(texts: Record<string, string>, touched: Set<string>, stored?: ModelInfo | null): Record<string, unknown> | undefined {
  const patch: Record<string, unknown> = {};
  const group = (name: string) => (patch[name] ??= {}) as Record<string, unknown>;
  const value = (key: string, kind: InfoKind): unknown => {
    const text = (texts[key] || '').trim();
    if (!text) return null;
    if (kind === 'tokens' || kind === 'price') return Number(text);
    if (kind === 'list') return text.split(/[\s,]+/).filter(Boolean);
    if (kind === 'flag') return text === 'yes';
    return text;
  };
  for (const f of INFO_FIELDS) {
    if (!touched.has(f.key)) continue;
    const [head, field] = f.key.split('.');
    if (head === 'cost') {
      const price = (name: string) => value(`cost.${name}`, 'price');
      patch.cost = price('input') == null && price('output') == null ? null
        : { input: price('input'), output: price('output'), cache_read: price('cache_read'), cache_write: price('cache_write') };
    } else if (f.key === 'efforts') {
      const levels = value(f.key, 'list');
      const others = (stored?.reasoning_options || []).filter((o) => o.type !== 'effort');
      patch.reasoning_options = levels ? [{ type: 'effort', values: levels }, ...others] : others.length ? others : null;
    } else if (field) {
      group(head)[field] = value(f.key, f.kind);
    } else {
      patch[head] = value(f.key, f.kind);
    }
  }
  return Object.keys(patch).length ? patch : undefined;
}

export const tokenCount = (n?: number | null): string => (n == null ? '—' : n.toLocaleString('en-US'));

/** Input and output price per million tokens; a dash while the model has no price. */
export function priceText(info?: ModelInfo | null): string {
  return info?.cost ? `$${info.cost.input} / $${info.cost.output}` : '—';
}

/** The models the endpoint at an address lists, or why it lists none, asked for a moment after the address and key stop changing. */
export function useDiscovered(api: ConsoleAPI, providerType: ModelConfig['provider_type'], baseUrl: string, apiKey: string, on: boolean): { models: DiscoveredModel[]; reason?: string } {
  const [found, setFound] = useState<{ models: DiscoveredModel[]; reason?: string }>({ models: [] });
  useEffect(() => {
    setFound({ models: [] });
    const address = baseUrl.trim();
    if (!on || !/^https?:\/\/[^/\s]+/.test(address)) return undefined;
    let stale = false;
    const timer = window.setTimeout(() => {
      api.discoverModels({ provider_type: providerType, base_url: address, ...(apiKey.trim() ? { api_key: apiKey.trim() } : {}) })
        .then((res) => { if (!stale) setFound({ models: res.data || [], reason: res.reason }); })
        .catch(() => undefined); // an endpoint that lists nothing leaves the name to be typed
    }, 500);
    return () => { stale = true; window.clearTimeout(timer); };
  }, [api, providerType, baseUrl, apiKey, on]);
  return found;
}
