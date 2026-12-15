import { t } from '../../core/i18n';

// Server values shown as labels; a value not listed here is shown as it is.
export const STATUS_LABEL: Record<string, string> = {
  active: t('active##enabled'),
  paused: t('paused'),
  archived: t('archived'),
  pending: t('pending'),
  dispatching: t('dispatching'),
  succeeded: t('succeeded'),
  failed: t('failed'),
  skipped: t('skipped'),
};
export const OVERLAP_LABEL: Record<string, string> = { forbid: t('forbid'), allow: t('allow') };
export const TRIGGER_LABEL: Record<string, string> = { cron: t('cron'), manual: t('manual'), webhook: t('webhook'), channel: t('channel') };
export const WEBHOOK_STATUS_LABEL: Record<string, string> = { enabled: t('enabled'), disabled: t('disabled') };

export const statusPillClass = (st: string): string => {
  if (st === 'active' || st === 'succeeded') return 'pill-success';
  if (st === 'paused' || st === 'skipped' || st === 'pending' || st === 'dispatching') return 'pill-warn';
  if (st === 'archived') return 'pill-idle';
  return 'pill-terminated';
};

/**
 * A secret the server gives once, when an automation is saved. The form hands it to the
 * automation's page, which shows it one time; it is kept nowhere else.
 */
export interface OnceSecrets {
  automationId: string;
  trigger?: string;
  webhook?: { id: string; url: string; secret: string };
}
let held: OnceSecrets | null = null;
export const holdSecrets = (s: OnceSecrets): void => {
  held = s;
};
export const takeSecrets = (automationId: string): OnceSecrets | null => {
  const got = held && held.automationId === automationId ? held : null;
  held = null;
  return got;
};
