function normalizeBaseUrl(raw) {
  return String(raw || '').replace(/\/+$/, '');
}

async function* iterSSE(bodyStream) {
  const decoder = new TextDecoder();
  let buf = '';
  let curEvent = '';
  let dataLines = [];

  const flush = () => {
    if (dataLines.length === 0 && !curEvent) return null;
    const ev = { event: curEvent || 'message', data: dataLines.join('\n') };
    curEvent = '';
    dataLines = [];
    return ev;
  };

  for await (const chunk of bodyStream) {
    buf += typeof chunk === 'string' ? chunk : decoder.decode(chunk, { stream: true });
    let idx;
    while ((idx = buf.indexOf('\n')) !== -1) {
      const line = buf.slice(0, idx).replace(/\r$/, '');
      buf = buf.slice(idx + 1);
      if (line === '') {
        const out = flush();
        if (out) yield out;
        continue;
      }
      if (line.startsWith(':')) continue;
      if (line.startsWith('event:')) {
        curEvent = line.slice(6).trim();
      } else if (line.startsWith('data:')) {
        dataLines.push(line.slice(5).trimStart());
      }
    }
  }
  const rest = buf.trim();
  if (rest) {
    if (rest.startsWith('data:')) dataLines.push(rest.slice(5).trimStart());
  }
  const tail = flush();
  if (tail) yield tail;
}

function classifyHttpError(status, bodyText) {
  let msg = `HTTP ${status}`;
  try {
    const parsed = JSON.parse(bodyText);
    if (parsed?.error?.message) msg = `${status}: ${parsed.error.message}`;
    else if (parsed?.message) msg = `${status}: ${parsed.message}`;
  } catch {
    if (bodyText) msg = `${status}: ${bodyText.slice(0, 300)}`;
  }
  const err = new Error(msg);
  err.statusCode = status;
  err.retryable = status === 408 || status === 429 || status >= 500;
  return err;
}

// A user message is a string when it is all text, and a list of parts when it has an image.
function userContent(parts) {
  return parts.every((p) => p.type === 'text') ? parts.map((p) => p.text).join('\n') : parts;
}

function toOpenAIMessages(systemPrompt, messages) {
  const out = [];
  if (systemPrompt) {
    out.push({ role: 'system', content: systemPrompt });
  }
  for (const m of messages || []) {
    if (m.role === 'user') {
      if (typeof m.content === 'string') {
        out.push({ role: 'user', content: m.content });
        continue;
      }
      const blocks = Array.isArray(m.content) ? m.content : [];
      const userParts = [];
      for (const b of blocks) {
        if (!b) continue;
        if (b.type === 'tool_result') {
          if (userParts.length > 0) {
            out.push({ role: 'user', content: userContent(userParts.splice(0)) });
          }
          let textOut = '';
          if (typeof b.content === 'string') textOut = b.content;
          else if (Array.isArray(b.content)) {
            textOut = b.content.map((p) => (typeof p?.text === 'string' ? p.text : JSON.stringify(p))).join('\n');
          } else if (b.content !== undefined) {
            textOut = JSON.stringify(b.content);
          }
          out.push({ role: 'tool', tool_call_id: b.tool_use_id, content: textOut });
        } else if (b.type === 'text') {
          userParts.push({ type: 'text', text: String(b.text ?? '') });
        } else if (b.type === 'image' && b.source?.type === 'base64') {
          userParts.push({ type: 'image_url', image_url: { url: `data:${b.source.media_type};base64,${b.source.data}` } });
        }
      }
      if (userParts.length > 0) {
        out.push({ role: 'user', content: userContent(userParts) });
      }
    } else if (m.role === 'assistant') {
      const blocks = Array.isArray(m.content) ? m.content : [];
      const texts = [];
      const toolCalls = [];
      for (const b of blocks) {
        if (!b) continue;
        if (b.type === 'text' && b.text) texts.push(b.text);
        else if (b.type === 'tool_use') {
          toolCalls.push({
            id: b.id,
            type: 'function',
            function: {
              name: b.name,
              arguments: JSON.stringify(b.input ?? {}),
            },
          });
        }
      }
      const msg = { role: 'assistant', content: texts.join('\n') || null };
      if (toolCalls.length > 0) msg.tool_calls = toolCalls;
      out.push(msg);
    }
  }
  return out;
}

function toOpenAITools(tools) {
  if (!Array.isArray(tools) || tools.length === 0) return undefined;
  return tools.map((t) => ({
    type: 'function',
    function: {
      name: t.name,
      description: t.description || '',
      parameters: t.input_schema || { type: 'object', properties: {} },
    },
  }));
}

// What one request used, in the four counts the server sums and prices: input tokens that
// were neither read from a cache nor written to it, output tokens, and the tokens read
// from and written to a cache. Reasoning tokens are output tokens on both protocols, so
// they are inside output_tokens and never added to it.
const noUsage = () => ({ input_tokens: 0, output_tokens: 0, cache_read_input_tokens: 0, cache_creation_input_tokens: 0 });

// Chat Completions counts the tokens read from a cache inside prompt_tokens, and has no
// count of tokens written to one.
function completionsUsage(u) {
  const cached = u.prompt_tokens_details?.cached_tokens ?? 0;
  return {
    input_tokens: Math.max(0, (u.prompt_tokens ?? 0) - cached),
    output_tokens: u.completion_tokens ?? 0,
    cache_read_input_tokens: cached,
    cache_creation_input_tokens: 0,
  };
}

// The Messages protocol sends these counts under the same names, as totals so far: the
// input side in message_start and the output count in message_delta, where some endpoints
// send the input side instead. A total never goes down, so the larger one is kept.
function takeMessagesUsage(usage, u) {
  for (const k of Object.keys(usage)) {
    if (typeof u?.[k] === 'number') usage[k] = Math.max(usage[k], u[k]);
  }
}

export function endpointLlm(cfg) {
  const baseUrl = normalizeBaseUrl(cfg?.baseUrl);
  const apiKey = cfg?.apiKey;
  const model = cfg?.model;
  if (!model) throw new Error('The model config names no model.');
  const api = cfg?.api || 'anthropic-messages';
  const maxTokens = Number(cfg?.maxTokens) > 0 ? Number(cfg.maxTokens) : 8192;
  const reasoning = cfg?.reasoning;

  return {
    api,
    model,
    async request(req, callbacks = {}) {
      const fetchFn = this.fetch || globalThis.fetch;
      const customHeaders = (this.headers && typeof this.headers === 'object') ? this.headers : {};
      const signal = req?.signal;

      if (api === 'openai-completions' || api === 'openai-chat') {
        const endpoint = baseUrl.endsWith('/v1')
          ? `${baseUrl}/chat/completions`
          : `${baseUrl}/v1/chat/completions`;
        const body = {
          model,
          stream: true,
          stream_options: { include_usage: true },
          max_tokens: maxTokens,
          messages: toOpenAIMessages(req.system, req.messages),
        };
        const oaiTools = toOpenAITools(req.tools);
        if (oaiTools) body.tools = oaiTools;

        const headers = {
          'content-type': 'application/json',
          accept: 'text/event-stream',
          ...(apiKey ? { authorization: `Bearer ${apiKey}` } : {}),
          ...customHeaders,
        };
        let res;
        try {
          res = await fetchFn(endpoint, {
            method: 'POST',
            headers,
            body: JSON.stringify(body),
            signal,
          });
        } catch (err) {
          if (signal?.aborted) throw err;
          err.retryable = true;
          throw err;
        }
        if (!res.ok) {
          throw classifyHttpError(res.status, await res.text().catch(() => ''));
        }

        const texts = [];
        const thinkings = [];
        const toolCalls = new Map();
        let stopReason = 'end_turn';
        let usage = noUsage();
        let respModel = model;

        for await (const frame of iterSSE(res.body)) {
          if (frame.data === '[DONE]') break;
          let obj;
          try {
            obj = JSON.parse(frame.data);
          } catch {
            continue;
          }
          if (obj.model) respModel = obj.model;
          if (obj.usage) usage = completionsUsage(obj.usage);
          const choice = obj.choices?.[0];
          if (!choice) continue;
          const delta = choice.delta || {};
          if (typeof delta.reasoning_content === 'string' && delta.reasoning_content.length > 0) {
            thinkings.push(delta.reasoning_content);
            callbacks.onThinkingDelta?.(delta.reasoning_content);
          }
          if (typeof delta.content === 'string' && delta.content.length > 0) {
            texts.push(delta.content);
            callbacks.onTextDelta?.(delta.content);
          }
          if (Array.isArray(delta.tool_calls)) {
            for (const tc of delta.tool_calls) {
              const idx = tc.index ?? 0;
              if (!toolCalls.has(idx)) {
                toolCalls.set(idx, { id: tc.id || `tc_${idx}`, name: tc.function?.name || '', args: '' });
              }
              const entry = toolCalls.get(idx);
              if (tc.id) entry.id = tc.id;
              if (tc.function?.name) entry.name = tc.function.name;
              if (typeof tc.function?.arguments === 'string') entry.args += tc.function.arguments;
            }
          }
          if (choice.finish_reason === 'tool_calls') stopReason = 'tool_use';
          else if (choice.finish_reason === 'length') stopReason = 'max_tokens';
        }

        const content = [];
        if (thinkings.length > 0) {
          content.push({ type: 'thinking', thinking: thinkings.join('') });
        }
        if (texts.length > 0) {
          content.push({ type: 'text', text: texts.join('') });
        }
        for (const [, tc] of [...toolCalls.entries()].sort((a, b) => a[0] - b[0])) {
          let inputObj = {};
          if (tc.args) {
            try {
              inputObj = JSON.parse(tc.args);
            } catch {
              inputObj = { raw: tc.args };
            }
          }
          content.push({ type: 'tool_use', id: tc.id, name: tc.name, input: inputObj });
        }
        return { model: respModel, content, stopReason, usage };
      }

      // Default: anthropic-messages SSE
      const endpoint = baseUrl.endsWith('/v1')
        ? `${baseUrl}/messages`
        : `${baseUrl}/v1/messages`;
      const body = {
        model,
        max_tokens: maxTokens,
        stream: true,
        messages: req.messages || [],
      };
      if (req.system) body.system = req.system;
      if (Array.isArray(req.tools) && req.tools.length > 0) body.tools = req.tools;
      if (reasoning || this.thinkingLevel) {
        const minimumBudget = 1024;
        const isDirectAnthropic = URL.canParse(endpoint)
          && new URL(endpoint).origin === 'https://api.anthropic.com';
        if (maxTokens <= minimumBudget && isDirectAnthropic) {
          const beta = new Headers(customHeaders).get('anthropic-beta');
          const interleaved = beta?.split(',').some((name) => name.trim() === 'interleaved-thinking-2025-05-14');
          if (!interleaved) {
            const err = new Error('Manual thinking requires max_tokens greater than 1024. Increase the model output limit or turn off thinking.');
            err.statusCode = 400;
            err.retryable = false;
            throw err;
          }
        }
        body.thinking = { type: 'enabled', budget_tokens: Math.min(4096, Math.max(minimumBudget, Math.floor(maxTokens / 2))) };
      }

      const headers = {
        'content-type': 'application/json',
        accept: 'text/event-stream',
        'anthropic-version': '2023-06-01',
        ...(apiKey ? { 'x-api-key': apiKey } : {}),
        ...customHeaders,
      };
      let res;
      try {
        res = await fetchFn(endpoint, {
          method: 'POST',
          headers,
          body: JSON.stringify(body),
          signal,
        });
      } catch (err) {
        if (signal?.aborted) throw err;
        err.retryable = true;
        throw err;
      }
      if (!res.ok) {
        throw classifyHttpError(res.status, await res.text().catch(() => ''));
      }

      const blocksByIndex = new Map();
      let stopReason = 'end_turn';
      const usage = noUsage();
      let respModel = model;

      for await (const frame of iterSSE(res.body)) {
        if (frame.data === '[DONE]') break;
        let obj;
        try {
          obj = JSON.parse(frame.data);
        } catch {
          continue;
        }
        const evType = obj.type || frame.event;
        if (evType === 'error') {
          const e = new Error(obj.error?.message || 'upstream SSE error');
          e.retryable = obj.error?.type === 'overloaded_error' || obj.error?.type === 'api_error';
          throw e;
        }
        if (evType === 'message_start' && obj.message) {
          if (obj.message.model) respModel = obj.message.model;
          takeMessagesUsage(usage, obj.message.usage);
        } else if (evType === 'content_block_start') {
          const idx = obj.index ?? 0;
          const blk = obj.content_block || { type: 'text', text: '' };
          if (blk.type === 'tool_use') {
            blocksByIndex.set(idx, { type: 'tool_use', id: blk.id, name: blk.name, input: blk.input || {}, _rawJson: '' });
          } else if (blk.type === 'thinking') {
            blocksByIndex.set(idx, { type: 'thinking', thinking: blk.thinking || '', signature: blk.signature || '' });
            if (blk.thinking) callbacks.onThinkingDelta?.(blk.thinking, idx);
          } else {
            blocksByIndex.set(idx, { type: 'text', text: blk.text || '' });
            if (blk.text) callbacks.onTextDelta?.(blk.text, idx);
          }
        } else if (evType === 'content_block_delta') {
          const idx = obj.index ?? 0;
          const cur = blocksByIndex.get(idx);
          const d = obj.delta || {};
          if (!cur) continue;
          if (d.type === 'text_delta' && typeof d.text === 'string') {
            cur.text = (cur.text || '') + d.text;
            callbacks.onTextDelta?.(d.text, idx);
          } else if (d.type === 'thinking_delta' && typeof d.thinking === 'string') {
            cur.thinking = (cur.thinking || '') + d.thinking;
            callbacks.onThinkingDelta?.(d.thinking, idx);
          } else if (d.type === 'signature_delta' && typeof d.signature === 'string') {
            cur.signature = (cur.signature || '') + d.signature;
          } else if (d.type === 'input_json_delta' && typeof d.partial_json === 'string') {
            cur._rawJson = (cur._rawJson || '') + d.partial_json;
          }
        } else if (evType === 'message_delta') {
          if (obj.delta?.stop_reason) stopReason = obj.delta.stop_reason;
          takeMessagesUsage(usage, obj.usage);
        }
      }

      const content = [];
      for (const [, blk] of [...blocksByIndex.entries()].sort((a, b) => a[0] - b[0])) {
        if (blk.type === 'tool_use') {
          let inputObj = blk.input || {};
          if (blk._rawJson) {
            try {
              inputObj = JSON.parse(blk._rawJson);
            } catch {
              inputObj = blk.input || {};
            }
          }
          content.push({ type: 'tool_use', id: blk.id, name: blk.name, input: inputObj });
        } else if (blk.type === 'thinking') {
          content.push({
            type: 'thinking',
            thinking: blk.thinking || '',
            ...(blk.signature ? { signature: blk.signature } : {}),
          });
        } else {
          content.push({ type: 'text', text: blk.text || '' });
        }
      }
      return { model: respModel, content, stopReason, usage };
    },
  };
}
