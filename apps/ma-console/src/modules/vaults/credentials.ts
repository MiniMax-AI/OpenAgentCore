import { t } from '../../core/i18n';
import type { VaultCredential } from '../../core/types';

export const CRED_TYPE_LABEL: Record<string, string> = {
  environment_variable: t('environment_variable'),
  static_bearer: t('static_bearer'),
  mcp_oauth: t('mcp_oauth'),
};
export const NET_LABEL: Record<string, string> = { limited: t('limited'), unrestricted: t('unrestricted') };

export const credName = (c: VaultCredential): string => c.display_name || c.auth.secret_name || c.id;

/** What a credential is for: the variable it fills, with its value or how far its secret may travel, or the server it signs in to. */
export const credTarget = (c: VaultCredential): string =>
  c.auth.type !== 'environment_variable'
    ? c.auth.mcp_server_url || '—'
    : c.auth.value != null
      ? `${c.auth.secret_name}=${c.auth.value}`
      : `${c.auth.secret_name} (${NET_LABEL[c.auth.networking?.type || 'limited'] ?? c.auth.networking?.type})`;
