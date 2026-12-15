import { t } from './i18n';
import { APIRequestError, type BannerAlert } from './types';

export interface HTTPClientHooks {
  getGroupId: () => string;
  onUnauthorized: () => void;
  onBannerError: (alert: BannerAlert) => void;
}

export class ConsoleHTTPClient {
  private hooks: HTTPClientHooks;

  constructor(hooks: HTTPClientHooks) {
    this.hooks = hooks;
  }

  // The workspace the Console is in, for routes that name it in the path.
  groupId(): string {
    return this.hooks.getGroupId();
  }

  private buildHeaders(extra?: Record<string, string>): Record<string, string> {
    const headers: Record<string, string> = {};
    const groupId = this.hooks.getGroupId();
    if (groupId) {
      headers['X-Group-Id'] = groupId;
    }
    if (extra) {
      for (const [k, v] of Object.entries(extra)) {
        if (k.toLowerCase() === 'x-group-id') {
          delete headers['X-Group-Id'];
        }
        headers[k] = v;
      }
    }
    return headers;
  }

  private async throwResponseError(res: Response): Promise<never> {
    const text = await res.text();
    let parsed: Record<string, unknown> = {};
    if (text) {
      try {
        parsed = JSON.parse(text) as Record<string, unknown>;
      } catch {
        // Short plain text is a message; a proxy's HTML error page is not.
        const plain = text.trim();
        if (plain && plain.length <= 200 && !plain.startsWith('<')) parsed = { message: plain };
      }
    }
    const safeParsed = parsed && typeof parsed === 'object' ? parsed : {};
    const errObj =
      safeParsed.error && typeof safeParsed.error === 'object'
        ? (safeParsed.error as Record<string, unknown>)
        : safeParsed;
    const errType = String(errObj.type ?? 'api_error');
    const errMsg = String(errObj.message ?? t('Request failed ({status})', { status: res.status }));
    if (res.status === 401) {
      this.hooks.onUnauthorized();
    } else if (res.status === 403 || res.status === 402 || res.status === 429) {
      this.hooks.onBannerError({ status: res.status, type: errType, message: errMsg });
    }
    throw new APIRequestError(res.status, errType, errMsg);
  }

  private async parseJSONResponse<T>(res: Response): Promise<T> {
    if (!res.ok) {
      await this.throwResponseError(res);
    }
    const text = await res.text();
    if (!text) return {} as T;
    try {
      return JSON.parse(text) as T;
    } catch {
      throw new APIRequestError(res.status, 'invalid_response', t('Expected JSON response from API server.'));
    }
  }

  async request<T>(method: string, url: string, body?: unknown, extraHeaders?: Record<string, string>): Promise<T> {
    const extra: Record<string, string> = { ...(extraHeaders || {}) };
    if (body !== undefined) {
      extra['Content-Type'] = 'application/json';
    }
    const headers = this.buildHeaders(Object.keys(extra).length > 0 ? extra : undefined);
    const res = await fetch(url, {
      method,
      headers,
      body: body !== undefined ? JSON.stringify(body) : undefined,
      credentials: 'include',
    });
    return this.parseJSONResponse<T>(res);
  }

  async requestFormData<T>(method: string, url: string, formData: FormData): Promise<T> {
    const res = await fetch(url, {
      method,
      headers: this.buildHeaders(),
      body: formData,
      credentials: 'include',
    });
    return this.parseJSONResponse<T>(res);
  }

  async downloadBlob(url: string): Promise<Blob> {
    const res = await fetch(url, {
      method: 'GET',
      headers: this.buildHeaders(),
      credentials: 'include',
    });
    if (!res.ok) {
      await this.throwResponseError(res);
    }
    return res.blob();
  }
}
