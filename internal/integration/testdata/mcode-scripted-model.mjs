// A scripted model server for the mcode engine integration tests. It answers the Anthropic
// Messages API (streaming and not) and the OpenAI Chat Completions API from markers in the last
// user-authored text, so every run is fixed:
//   [remember:WORD]  -> text "Noted WORD."
//   [recall]         -> text naming the WORD of any earlier [remember:WORD] in the request, else NO_CONTEXT
//   [read:PATH]      -> one read-tool call on PATH
//   [write:PATH|TEXT]-> one write-tool call
//   [bash:CMD]       -> one bash-tool call
//   [grep:PAT]       -> one grep-tool call
//   [glob:PAT]       -> one glob-tool call
//   [edit:PATH|A|B]  -> one edit-tool call (replace A with B in PATH)
//   [task:AGENT|MODE|PROMPT] -> one task call (MODE bg or fg; {} in PROMPT stand for [])
//   [append:TEXT]    -> one task_append call to the last task ({} in TEXT stand for [])
//   [stop]           -> one task_stop call for the last task
//   <background-task-finished> -> one task_output call for each task it names
//   a tool result in the last message -> text "TOOL_RESULT <id> error=<bool>: <first 200 chars>"
//   anything else    -> text "OK"
// Usage: node mcode-scripted-model.mjs <port> [<logfile>]
import http from 'node:http';
import fs from 'node:fs';

const port = Number(process.argv[2] || 0);
const logFile = process.argv[3] || '';
let n = 0;
let flakyFired = false;
const log = (rec) => {
  if (logFile) fs.appendFileSync(logFile, JSON.stringify({ ts: new Date().toISOString(), ...rec }) + '\n');
};

const blocks = (c) => (typeof c === 'string' ? [{ type: 'text', text: c }] : Array.isArray(c) ? c : []);
const textOf = (c) => blocks(c).map((b) => (b?.type === 'text' ? String(b.text ?? '') : '')).join('');
const isReminder = (c) => {
  const bs = blocks(c);
  return bs.length > 0 && bs.every((b) => b?.type === 'text' && String(b.text ?? '').replace(/<system-reminder>[\s\S]*?<\/system-reminder>/g, '').trim() === '');
};

const usage = { input_tokens: 100, cache_read_input_tokens: 7, cache_creation_input_tokens: 3, output_tokens: 11 };
// The eight checkpoint sections the core's compaction asks for, text only.
const CHECKPOINT_SECTIONS = ['Goal', 'Constraints & Preferences', 'Completed Work', 'Current State', 'Blockers', 'Key Decisions', 'Pending User Asks', 'Critical Context & Relevant Files'];
const checkpointReply = () => CHECKPOINT_SECTIONS.map((s) => `## ${s}\n(none) CHECKPOINTMARK`).join('\n');
// The core's compaction request carries the checkpoint protocol in the system prompt and a final
// user message asking for the sections. Either marker identifies it.
function isCheckpoint(body, norm) {
  const sys = typeof body.system === 'string' ? body.system : (body.system ?? []).map((b) => b?.text ?? '').join('\n');
  if (sys.includes('<checkpoint-protocol>')) return true;
  return lastUserText(norm).includes('Checkpoint control: summarize');
}
const completionsUsage = { prompt_tokens: 110, completion_tokens: 11, total_tokens: 121, prompt_tokens_details: { cached_tokens: 7 } };

function findTool(tools, patterns) {
  for (const p of patterns) {
    const t = tools.find((x) => p.test(String(x.name)));
    if (t) return t;
  }
  return null;
}
function pathKey(tool) {
  const props = Object.keys(tool?.input_schema?.properties ?? tool?.parameters?.properties ?? {});
  return ['file_path', 'path', 'filePath', 'absolute_path', 'target_file'].find((k) => props.includes(k)) || props[0] || 'path';
}

// Normalise an Anthropic or OpenAI request body to { messages:[{role,content}], tools:[{name,input_schema}] }.
function normalize(body, isCompletions) {
  if (!isCompletions) {
    const tools = (body.tools ?? []).map((t) => ({ name: t.name, input_schema: t.input_schema }));
    return { messages: body.messages ?? [], tools };
  }
  const messages = [];
  for (const m of body.messages ?? []) {
    if (m?.role === 'tool') messages.push({ role: 'user', content: [{ type: 'tool_result', tool_use_id: m.tool_call_id, content: m.content }] });
    else if (m?.role === 'user') messages.push({ role: 'user', content: m.content });
    else if (m?.role === 'assistant') messages.push({ role: 'assistant', content: m.content });
  }
  const tools = (body.tools ?? []).map((t) => ({ name: t?.function?.name, input_schema: t?.function?.parameters }));
  return { messages, tools };
}

// The last user-authored (non-reminder) message's text, joined over its text blocks.
function lastUserText(req) {
  const msgs = req.messages ?? [];
  for (let i = msgs.length - 1; i >= 0; i -= 1) {
    if (msgs[i].role === 'user' && !isReminder(msgs[i].content)) {
      return blocks(msgs[i].content).map((b) => (b?.type === 'text' ? b.text : '')).join('\n');
    }
  }
  return '';
}

function choose(req) {
  const { messages: msgs, tools } = req;
  // [longturn:N]: call bash N times, counting the tool results so far, then answer. Exercises a
  // turn with many steps (no step cap).
  const ltMatch = /\[longturn:(\d+)\]/.exec(msgs.map((x) => textOf(x.content)).join('\n'));
  if (ltMatch) {
    const want = Number(ltMatch[1]);
    const done = msgs.flatMap((m) => blocks(m.content)).filter((b) => b?.type === 'tool_result').length;
    if (done >= want) return [{ type: 'text', text: `LONG_TURN_DONE:${done}` }];
    const t = findTool(tools, [/^bash$/i, /^shell$/i]);
    if (t) return [{ type: 'tool_use', id: `toolu_lt_${msgs.length}_${Math.random().toString(36).slice(2, 7)}`, name: t.name, input: { command: `printf step-${done + 1}`, description: 'longturn step' } }];
  }
  let last = null;
  for (let i = msgs.length - 1; i >= 0; i -= 1) {
    if (msgs[i].role === 'user' && !isReminder(msgs[i].content)) {
      last = msgs[i];
      break;
    }
  }
  const lastBlocks = blocks(last?.content);
  const results = lastBlocks.filter((b) => b?.type === 'tool_result');
  if (results.length > 0) {
    const parts = results.map((r) => `TOOL_RESULT ${r.tool_use_id} error=${r.is_error === true}: ${textOf(r.content).replace(/\s+/g, ' ').slice(0, 200)}`);
    return [{ type: 'text', text: parts.join('\n') }];
  }
  const userText = lastBlocks.map((b) => (b?.type === 'text' ? b.text : '')).join('\n');
  const id = () => `toolu_scripted_${n}_${Math.random().toString(36).slice(2, 8)}`;
  let m;
  // Sub-agents. The last task is the last task_id a tool result of the conversation named.
  const brackets = (x) => x.replace(/\{/g, '[').replace(/\}/g, ']');
  const lastTaskId = () => {
    const all = msgs.flatMap((x) => blocks(x.content)).filter((b) => b?.type === 'tool_result').map((b) => textOf(b.content)).join('\n');
    const ids = [...all.matchAll(/task_id="([^"]+)"/g)].map((x) => x[1]);
    return ids[ids.length - 1] ?? '';
  };
  if (userText.includes('<background-task-finished>')) {
    const t = findTool(tools, [/^task_output$/]);
    const ids = [...userText.matchAll(/<task task_id="([^"]+)"/g)].map((x) => x[1]);
    if (t && ids.length > 0) return ids.map((taskId) => ({ type: 'tool_use', id: id(), name: t.name, input: { task_id: taskId } }));
  }
  if ((m = /\[task:([^|\]]+)\|(bg|fg)\|([^\]]*)\]/.exec(userText))) {
    const t = findTool(tools, [/^task$/]);
    if (!t) return [{ type: 'text', text: 'NO_TASK_TOOL' }];
    return [{ type: 'tool_use', id: id(), name: t.name, input: { description: 'scripted task', prompt: brackets(m[3]), agent_name: m[1], run_in_background: m[2] === 'bg' } }];
  }
  if ((m = /\[append:([^\]]*)\]/.exec(userText))) {
    const t = findTool(tools, [/^task_append$/]);
    if (t) return [{ type: 'tool_use', id: id(), name: t.name, input: { task_id: lastTaskId(), content: brackets(m[1]) } }];
  }
  if (/\[stop\]/.test(userText)) {
    const t = findTool(tools, [/^task_stop$/]);
    if (t) return [{ type: 'tool_use', id: id(), name: t.name, input: { task_id: lastTaskId() } }];
  }
  if ((m = /\[read:([^\]]+)\]/.exec(userText))) {
    const t = findTool(tools, [/^read$/i, /^read_file$/i, /read/i]);
    if (t) return [{ type: 'text', text: 'Reading.' }, { type: 'tool_use', id: id(), name: t.name, input: { [pathKey(t)]: m[1] } }];
  }
  if ((m = /\[write:([^|\]]+)\|([^\]]*)\]/.exec(userText))) {
    const t = findTool(tools, [/^write$/i, /^write_file$/i]);
    if (t) return [{ type: 'tool_use', id: id(), name: t.name, input: { [pathKey(t)]: m[1], content: m[2] } }];
  }
  if ((m = /\[edit:([^|\]]+)\|([^|\]]*)\|([^\]]*)\]/.exec(userText))) {
    const t = findTool(tools, [/^edit$/i]);
    if (t) return [{ type: 'tool_use', id: id(), name: t.name, input: { [pathKey(t)]: m[1], old_string: m[2], new_string: m[3] } }];
  }
  if ((m = /\[bash:([^\]]+)\]/.exec(userText))) {
    const t = findTool(tools, [/^bash$/i, /^shell$/i]);
    if (t) return [{ type: 'tool_use', id: id(), name: t.name, input: { command: m[1], description: 'scripted command' } }];
  }
  if ((m = /\[grep:([^\]]+)\]/.exec(userText))) {
    const t = findTool(tools, [/^grep$/i]);
    if (t) return [{ type: 'tool_use', id: id(), name: t.name, input: { pattern: m[1] } }];
  }
  if ((m = /\[glob:([^\]]+)\]/.exec(userText))) {
    const t = findTool(tools, [/^glob$/i]);
    if (t) return [{ type: 'tool_use', id: id(), name: t.name, input: { pattern: m[1] } }];
  }
  if ((m = /\[skill:([^\]]+)\]/.exec(userText))) {
    const t = findTool(tools, [/^skill$/i]);
    if (t) return [{ type: 'tool_use', id: id(), name: t.name, input: { name: m[1] } }];
  }
  if ((m = /\[fetch:([^\]]+)\]/.exec(userText))) {
    const t = findTool(tools, [/^web_fetch$/i]);
    if (t) return [{ type: 'tool_use', id: id(), name: t.name, input: { url: m[1] } }];
    return [{ type: 'text', text: 'NO_WEB_FETCH' }];
  }
  if (/\[toolsearch\]/.test(userText)) {
    const t = findTool(tools, [/^tool_search$/i]);
    if (t) return [{ type: 'tool_use', id: id(), name: t.name, input: { query: 'anything' } }];
    return [{ type: 'text', text: 'NO_TOOL_SEARCH' }];
  }
  if (/\[recall\]/.test(userText)) {
    const all = msgs.map((x) => textOf(x.content)).join('\n');
    const w = /\[remember:([^\]]+)\]/.exec(all);
    return [{ type: 'text', text: w ? `The codeword was ${w[1]}.` : 'NO_CONTEXT' }];
  }
  // [img]: report how many image blocks the request carried, so a test can tell an image model
  // (the image is inlined) from a text model (the core omits it), and the attachment paths the
  // message names, so a test can look for each file in the sandbox.
  if (/\[img\]/.test(userText)) {
    const images = msgs.flatMap((x) => blocks(x.content)).filter((b) => b?.type === 'image').length;
    const paths = [...userText.matchAll(/<attachment [^>]*path="([^"]+)"/g)].map((p) => p[1]);
    return [{ type: 'text', text: `IMAGES=${images} PATHS=${paths.join(',')}` }];
  }
  if (/\[maxtokens\]/.test(userText)) return [{ type: 'text', text: 'Reached the output limit.' }];
  if (/\[think\]/.test(userText)) return [{ type: 'text', text: 'Thought it through.' }];
  if ((m = /\[remember:([^\]]+)\]/.exec(userText))) return [{ type: 'text', text: `Noted ${m[1]}.` }];
  // [big:N] grows the context by replying with about N characters of varied filler (archived on
  // compaction, so it does not re-trigger the way a re-sent verbatim user message would). The
  // tokens differ so the core's repeated-text guard does not stop the stream.
  if ((m = /\[big:(\d+)\]/.exec(userText))) {
    const target = Number(m[1]);
    let text = '';
    for (let i = 0; text.length < target; i += 1) text += `line${i} alpha bravo charlie delta echo ${i * 7} ${i * 13}. `;
    return [{ type: 'text', text }];
  }
  return [{ type: 'text', text: 'OK' }];
}

function writeAnthropic(res, out, stream, opts = {}) {
  const toolUse = out.some((b) => b.type === 'tool_use');
  const stop = opts.maxtokens ? 'max_tokens' : toolUse ? 'tool_use' : 'end_turn';
  const base = { id: `msg_scripted_${n}`, type: 'message', role: 'assistant', model: 'scripted', stop_sequence: null };
  // A thinking block leads the content when the request asked the model to reason.
  const thinkingBlock = opts.think ? { type: 'thinking', thinking: `reasoning step ${n}`, signature: `sig-${n}` } : null;
  if (!stream) {
    res.writeHead(200, { 'content-type': 'application/json' });
    res.end(JSON.stringify({ ...base, content: thinkingBlock ? [thinkingBlock, ...out] : out, stop_reason: stop, usage }));
    return;
  }
  res.writeHead(200, { 'content-type': 'text/event-stream', 'cache-control': 'no-cache' });
  const emit = (ev) => res.write(`event: ${ev.type}\ndata: ${JSON.stringify(ev)}\n\n`);
  emit({ type: 'message_start', message: { ...base, content: [], stop_reason: null, usage: { ...usage, output_tokens: 1 } } });
  let i = 0;
  if (thinkingBlock) {
    emit({ type: 'content_block_start', index: i, content_block: { type: 'thinking', thinking: '' } });
    emit({ type: 'content_block_delta', index: i, delta: { type: 'thinking_delta', thinking: thinkingBlock.thinking } });
    emit({ type: 'content_block_delta', index: i, delta: { type: 'signature_delta', signature: thinkingBlock.signature } });
    emit({ type: 'content_block_stop', index: i });
    i += 1;
  }
  out.forEach((b) => {
    if (b.type === 'tool_use') {
      emit({ type: 'content_block_start', index: i, content_block: { type: 'tool_use', id: b.id, name: b.name, input: {} } });
      emit({ type: 'content_block_delta', index: i, delta: { type: 'input_json_delta', partial_json: JSON.stringify(b.input) } });
    } else {
      emit({ type: 'content_block_start', index: i, content_block: { type: 'text', text: '' } });
      emit({ type: 'content_block_delta', index: i, delta: { type: 'text_delta', text: b.text } });
    }
    emit({ type: 'content_block_stop', index: i });
    i += 1;
  });
  emit({ type: 'message_delta', delta: { stop_reason: stop, stop_sequence: null }, usage: { output_tokens: usage.output_tokens } });
  emit({ type: 'message_stop' });
  res.end();
}

function writeCompletions(res, out, stream, opts = {}) {
  const toolCalls = out.filter((b) => b.type === 'tool_use');
  const text = out.filter((b) => b.type === 'text').map((b) => b.text).join('');
  const reasoning = opts.think ? `reasoning step ${n}` : null;
  const finish = opts.maxtokens ? 'length' : toolCalls.length > 0 ? 'tool_calls' : 'stop';
  const message = {
    role: 'assistant',
    content: text || null,
    ...(reasoning ? { reasoning_content: reasoning } : {}),
    ...(toolCalls.length > 0
      ? { tool_calls: toolCalls.map((b, i) => ({ index: i, id: b.id, type: 'function', function: { name: b.name, arguments: JSON.stringify(b.input) } })) }
      : {}),
  };
  const base = { id: `cmpl_scripted_${n}`, object: 'chat.completion', created: Math.floor(Date.now() / 1000), model: 'scripted' };
  if (!stream) {
    res.writeHead(200, { 'content-type': 'application/json' });
    res.end(JSON.stringify({ ...base, choices: [{ index: 0, message, finish_reason: finish }], usage: completionsUsage }));
    return;
  }
  res.writeHead(200, { 'content-type': 'text/event-stream', 'cache-control': 'no-cache' });
  const chunk = (delta, finishReason) =>
    res.write(`data: ${JSON.stringify({ ...base, object: 'chat.completion.chunk', choices: [{ index: 0, delta, finish_reason: finishReason ?? null }] })}\n\n`);
  chunk({ role: 'assistant', content: '' }, null);
  if (reasoning) chunk({ reasoning_content: reasoning }, null);
  if (text) chunk({ content: text }, null);
  if (toolCalls.length > 0) {
    chunk({ tool_calls: toolCalls.map((b, i) => ({ index: i, id: b.id, type: 'function', function: { name: b.name, arguments: JSON.stringify(b.input) } })) }, null);
  }
  chunk({}, finish);
  res.write('data: [DONE]\n\n');
  res.end();
}

const server = http.createServer((req, res) => {
  const chunks = [];
  req.on('data', (c) => chunks.push(c));
  req.on('end', () => {
    const path = new URL(req.url ?? '/', 'http://x').pathname;
    if (req.method === 'GET') {
      const model = { type: 'model', id: 'scripted', display_name: 'Scripted', max_input_tokens: 200000, max_tokens: 8192 };
      const ok = path.endsWith('/models');
      res.writeHead(ok ? 200 : 404, { 'content-type': 'application/json' });
      res.end(JSON.stringify(ok ? { data: [model], object: 'list', has_more: false } : { error: 'not found' }));
      return;
    }
    let body = {};
    try {
      body = JSON.parse(Buffer.concat(chunks).toString('utf8'));
    } catch {
      /* keep empty */
    }
    n += 1;
    const completions = path.includes('chat/completions');
    const norm = normalize(body, completions);
    // [flaky]: the first physical request of the call is overloaded (HTTP 529), so the core retries
    // it. The retry (same user text) succeeds. One logical call, two physical requests.
    if (!flakyFired && lastUserText(norm).includes('[flaky]')) {
      flakyFired = true;
      log({ n, path, flaky: 'overloaded_529' });
      res.writeHead(529, { 'content-type': 'application/json' });
      res.end(JSON.stringify({ type: 'error', error: { type: 'overloaded_error', message: 'Overloaded' } }));
      return;
    }
    const out = isCheckpoint(body, norm) ? [{ type: 'text', text: checkpointReply() }] : choose(norm);
    const ut = lastUserText(norm);
    const opts = { think: /\[think\]/.test(ut), maxtokens: /\[maxtokens\]/.test(ut) };
    // The thinking parameter each protocol carries, and the model config's extra header, so a test
    // can assert what the adapter sent.
    const thinkingParam = completions
      ? (body.output_config?.effort ?? body.reasoning_effort ?? null)
      : (body.thinking ?? null);
    const sys = typeof body.system === 'string' ? body.system : (body.system ?? []).map((b) => b?.text ?? '').join('\n');
    log({
      n, path, stream: !!body.stream,
      apiKeyPresent: Boolean(req.headers['x-api-key'] || req.headers.authorization),
      tools: (body.tools ?? []).map((t) => t.name ?? t?.function?.name),
      thinking: thinkingParam ?? null,
      thinkingHeader: req.headers['x-thinking-probe'] ?? null,
      systemRole: completions ? (body.messages?.find((mm) => mm.role === 'system' || mm.role === 'developer')?.role ?? null) : null,
      availableSkills: /<available_skills>/.test(sys),
      systemHead: sys.slice(0, 600),
      // The tokens this request reports, so a parity run can sum the log against session usage.
      usage: { input_tokens: usage.input_tokens, output_tokens: usage.output_tokens },
      reply: out,
    });
    if (completions) writeCompletions(res, out, !!body.stream, opts);
    else writeAnthropic(res, out, !!body.stream, opts);
  });
});

server.listen(port, '127.0.0.1', () => {
  const addr = server.address();
  process.stdout.write(`SCRIPTED_MODEL_READY http://127.0.0.1:${addr.port}\n`);
});
