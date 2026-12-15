import { t } from './i18n';

export class SSEError extends Error {
  status?: number;

  constructor(message: string, status?: number) {
    super(message);
    this.status = status;
  }
}

export interface SSEMessage {
  id?: string;
  event: string;
  data: Record<string, unknown>;
}

export interface SSEOptions {
  apiBase?: string;
  groupId?: string;
  lastEventId?: string;
  onOpen?: () => void;
  onMessage: (msg: SSEMessage) => void;
  onError?: (err: Error) => void;
}

export function subscribeSessionStream(sessionId: string, opts: SSEOptions): () => void {
  const controller = new AbortController();
  const base = opts.apiBase || '/v1';
  const url = `${base}/sessions/${encodeURIComponent(sessionId)}/events/stream?event_deltas[]=agent.message&event_deltas[]=agent.thinking`;

  const run = async () => {
    const headers: Record<string, string> = {
      Accept: 'text/event-stream',
    };
    if (opts.groupId) {
      headers['X-Group-Id'] = opts.groupId;
    }
    if (opts.lastEventId) {
      headers['Last-Event-ID'] = opts.lastEventId;
    }

    const res = await fetch(url, {
      method: 'GET',
      headers,
      credentials: 'include',
      signal: controller.signal,
    });
    if (!res.ok || !res.body) {
      throw new SSEError(t('SSE stream failed ({status})', { status: res.status }), res.status);
    }
    opts.onOpen?.();

    const reader = res.body.getReader();
    const decoder = new TextDecoder();
    let buffer = '';

    let curEvent = '';
    let curId = '';
    let dataLines: string[] = [];

    const dispatch = () => {
      if (dataLines.length === 0 && !curEvent) {
        return;
      }
      const rawData = dataLines.join('\n');
      const evName = curEvent || 'message';
      const evId = curId || undefined;
      curEvent = '';
      curId = '';
      dataLines = [];
      if (evName === 'ping') {
        return;
      }
      try {
        const parsed = rawData ? (JSON.parse(rawData) as Record<string, unknown>) : {};
        opts.onMessage({ id: evId, event: evName, data: parsed });
      } catch {
        // Ignore malformed keepalive frames.
      }
    };

    while (!controller.signal.aborted) {
      const { value, done } = await reader.read();
      if (done) {
        break;
      }
      buffer += decoder.decode(value, { stream: true });
      let idx: number;
      while ((idx = buffer.indexOf('\n')) !== -1) {
        let line = buffer.slice(0, idx);
        buffer = buffer.slice(idx + 1);
        if (line.endsWith('\r')) {
          line = line.slice(0, -1);
        }
        if (line === '') {
          dispatch();
          continue;
        }
        if (line.startsWith(':')) {
          continue;
        }
        if (line.startsWith('id:')) {
          curId = line.slice(3).trim();
        } else if (line.startsWith('event:')) {
          curEvent = line.slice(6).trim();
        } else if (line.startsWith('data:')) {
          dataLines.push(line.slice(5).trimStart());
        }
      }
    }

    if (!controller.signal.aborted) {
      throw new SSEError('SSE stream closed cleanly by server');
    }
  };

  run().catch((err) => {
    if (!controller.signal.aborted) {
      opts.onError?.(err instanceof Error ? err : new SSEError(String(err)));
    }
  });

  return () => controller.abort();
}
