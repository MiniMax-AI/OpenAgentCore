import { pathToFileURL } from "node:url";
import http from "node:http";

function blocksOf(content) {
  if (typeof content === "string") return [{ type: "text", text: content }];
  return Array.isArray(content) ? content : [];
}

function textOf(content) {
  return blocksOf(content)
    .map((b) => (b && b.type === "text" ? String(b.text ?? "") : ""))
    .join("");
}

// An image block of either protocol as its media type and size, or "".
function imageOf(block) {
  const url = /^data:([^;]+);base64,(.*)$/su.exec(block?.type === "image_url" ? String(block.image_url?.url ?? "") : "");
  const [mediaType, data] = url ? [url[1], url[2]] : block?.type === "image" ? [block.source?.media_type, block.source?.data] : [];
  return mediaType ? `${mediaType} of ${Buffer.from(String(data ?? ""), "base64").length} bytes` : "";
}

function isReminderOnly(content) {
  const blocks = blocksOf(content);
  return (
    blocks.length > 0 &&
    blocks.every((b) => b && b.type === "text" && String(b.text ?? "").trimStart().startsWith("<system-reminder>"))
  );
}

// What every request is said to have used: 10 input tokens sent new, 4 read from a cache
// and 2 written to it, 8 output tokens of which 3 were reasoning. Chat Completions counts
// the cached tokens inside prompt_tokens and has no count of cache writes.
const messagesUsage = { input_tokens: 10, cache_read_input_tokens: 4, cache_creation_input_tokens: 2, output_tokens: 8 };
const completionsUsage = {
  prompt_tokens: 14,
  completion_tokens: 8,
  total_tokens: 22,
  prompt_tokens_details: { cached_tokens: 4 },
  completion_tokens_details: { reasoning_tokens: 3 },
};

// A Chat Completions request in the shape chooseBlock reads.
function fromCompletions(reqBody) {
  const messages = [];
  for (const m of Array.isArray(reqBody.messages) ? reqBody.messages : []) {
    if (m?.role === "tool") messages.push({ role: "user", content: [{ type: "tool_result", content: m.content }] });
    else if (m?.role === "user") messages.push({ role: "user", content: m.content });
  }
  return { messages, tools: (reqBody.tools ?? []).map((t) => ({ name: t?.function?.name })) };
}

export function startScriptedLLM(options = {}) {
  let callCounter = 0;

  const chooseBlock = (reqBody) => {
    callCounter += 1;
    const msgs = Array.isArray(reqBody.messages) ? reqBody.messages : [];
    let lastNonReminder = [];
    let lastAt = -1;
    for (let i = msgs.length - 1; i >= 0; i -= 1) {
      if (!isReminderOnly(msgs[i]?.content)) {
        lastNonReminder = blocksOf(msgs[i]?.content);
        lastAt = i;
        break;
      }
    }
    // An engine may take a notice in as a user message of its own, right after the tool's result.
    // It asks for nothing, so the model answers that result, as it does for a notice that follows
    // the result in the same user turn.
    const before = lastAt > 0 ? msgs[lastAt - 1] : undefined;
    const noticeText = textOf(lastNonReminder);
    if (
      before?.role === "user" &&
      blocksOf(before.content).some((b) => b?.type === "tool_result") &&
      lastNonReminder.every((b) => b?.type === "text") &&
      !/`[^`]+`|\[g4:/u.test(noticeText)
    ) {
      lastNonReminder = blocksOf(before.content);
    }
    // A message the engine took in while a tool ran follows the tool's result in the same user
    // turn. The model answers it when it asks for a command. A notice taken in the same way,
    // such as the one that the sandbox was restarted, asks for nothing, and the model answers
    // the tool's result.
    const resultAt = lastNonReminder.findLastIndex((b) => b?.type === "tool_result");
    const takenIn = lastNonReminder.slice(resultAt + 1).filter((b) => b?.type === "text" && !isReminderOnly([b]) && /`[^`]+`/u.test(String(b.text ?? "")));
    if (resultAt >= 0 && takenIn.length === 0) {
      return {
        type: "text",
        text: `The command printed: ${textOf(lastNonReminder[resultAt].content).trim()}`,
      };
    }
    if (resultAt >= 0) lastNonReminder = takenIn;

    // An image is answered with what it is, which shows that it reached the model.
    const images = lastNonReminder.map(imageOf).filter(Boolean);
    if (images.length > 0) return { type: "text", text: `I was shown ${images.join(" and ")}.` };

    const userText = textOf(lastNonReminder).trim();
    if (userText.includes("[g4:plain]") || userText.includes("[g4:bench-plain:")) {
      return { type: "text", text: `ACK_PLAIN ${userText}` };
    }
    if (userText.includes("[g4:custom]")) {
      const customTool = (reqBody.tools ?? []).find((t) => t.name === "lookup_metric") ?? { name: "lookup_metric" };
      return {
        type: "tool_use",
        id: `toolu_g4_${callCounter}`,
        name: customTool.name,
        input: { metric: "latency_ms" },
      };
    }
    const backtick = /`([^`]+)`/u.exec(userText)?.[1];
    const bashTag = /\[g4:(?:bash|bench-bash):([^\]]+)\]/u.exec(userText)?.[1];
    let cmd = bashTag || backtick;
    if (!cmd) {
      if (userText.includes("[g4:slow-bash]")) {
        cmd = "sleep 60 && echo interrupted-too-late";
      } else {
        cmd = `echo ${JSON.stringify(userText.slice(0, 120))}`;
      }
    }
    const bashTool =
      (reqBody.tools ?? []).find((t) => String(t.name).toLowerCase() === "bash")?.name ?? "bash";
    return {
      type: "tool_use",
      id: `toolu_g4_${callCounter}`,
      name: bashTool,
      input: { command: cmd, description: "execute requested shell command" },
    };
  };

  const server = http.createServer((req, res) => {
    const chunks = [];
    req.on("data", (c) => chunks.push(c));
    req.on("end", () => {
      const urlPath = new URL(req.url ?? "/", "http://127.0.0.1").pathname;
      // The one model this server is, as its list of models and by name.
      const model = { type: "model", id: "scripted", display_name: "Scripted", max_input_tokens: 262144, max_tokens: 8192 };
      if (req.method === "GET" && (urlPath === "/v1/models" || urlPath === `/v1/models/${model.id}`)) {
        res.writeHead(200, { "content-type": "application/json" });
        res.end(JSON.stringify(urlPath === "/v1/models" ? { data: [model], has_more: false } : model));
        return;
      }
      const completions = urlPath === "/v1/chat/completions";
      if (req.method !== "POST" || (urlPath !== "/v1/messages" && !completions)) {
        res.writeHead(404, { "content-type": "application/json" });
        res.end(JSON.stringify({ type: "error", error: { type: "not_found_error", message: `${req.method} ${urlPath}` } }));
        return;
      }
      let reqBody = {};
      try {
        reqBody = JSON.parse(Buffer.concat(chunks).toString("utf8"));
      } catch {
        res.writeHead(400, { "content-type": "application/json" });
        res.end(JSON.stringify({ type: "error", error: { type: "invalid_request_error", message: "bad JSON" } }));
        return;
      }

      const block = chooseBlock(completions ? fromCompletions(reqBody) : reqBody);
      if (completions) {
        const head = { id: `chatcmpl_g4_${callCounter}`, model: reqBody.model ?? "scripted" };
        const message =
          block.type === "tool_use"
            ? { role: "assistant", content: null, tool_calls: [{ index: 0, id: block.id, type: "function", function: { name: block.name, arguments: JSON.stringify(block.input) } }] }
            : { role: "assistant", content: block.text };
        const finishReason = block.type === "tool_use" ? "tool_calls" : "stop";
        if (!reqBody.stream) {
          res.writeHead(200, { "content-type": "application/json" });
          res.end(JSON.stringify({ ...head, object: "chat.completion", choices: [{ index: 0, message, finish_reason: finishReason }], usage: completionsUsage }));
          return;
        }
        res.writeHead(200, { "content-type": "text/event-stream", "cache-control": "no-cache" });
        const chunk = (rest) => res.write(`data: ${JSON.stringify({ ...head, object: "chat.completion.chunk", ...rest })}\n\n`);
        chunk({ choices: [{ index: 0, delta: message, finish_reason: null }] });
        chunk({ choices: [{ index: 0, delta: {}, finish_reason: finishReason }] });
        // As the protocol has it: the usage chunk comes only when asked for, with no choices.
        if (reqBody.stream_options?.include_usage) chunk({ choices: [], usage: completionsUsage });
        res.end("data: [DONE]\n\n");
        return;
      }
      const stopReason = block.type === "tool_use" ? "tool_use" : "end_turn";
      const baseMsg = {
        id: `msg_g4_${callCounter}`,
        type: "message",
        role: "assistant",
        model: reqBody.model ?? "scripted-sonnet",
        stop_sequence: null,
        usage: messagesUsage,
      };

      if (!reqBody.stream) {
        res.writeHead(200, { "content-type": "application/json" });
        res.end(JSON.stringify({ ...baseMsg, content: [block], stop_reason: stopReason }));
        return;
      }

      res.writeHead(200, {
        "content-type": "text/event-stream",
        "cache-control": "no-cache",
      });
      const emit = (ev) => res.write(`event: ${ev.type}
data: ${JSON.stringify(ev)}

`);
      // As the protocol has it: the input side at the start, the output count at the end.
      emit({ type: "message_start", message: { ...baseMsg, content: [], stop_reason: null, usage: { ...messagesUsage, output_tokens: 1 } } });
      if (block.type === "tool_use") {
        emit({ type: "content_block_start", index: 0, content_block: { ...block, input: {} } });
        emit({
          type: "content_block_delta",
          index: 0,
          delta: { type: "input_json_delta", partial_json: JSON.stringify(block.input) },
        });
      } else {
        emit({ type: "content_block_start", index: 0, content_block: { type: "text", text: "" } });
        emit({ type: "content_block_delta", index: 0, delta: { type: "text_delta", text: block.text } });
      }
      emit({ type: "content_block_stop", index: 0 });
      emit({
        type: "message_delta",
        delta: { stop_reason: stopReason, stop_sequence: null },
        usage: { output_tokens: messagesUsage.output_tokens },
      });
      emit({ type: "message_stop" });
      res.end();
    });
  });

  const port = Number(options.port ?? 0);
  const host = options.host ?? "127.0.0.1";
  return new Promise((resolve, reject) => {
    server.once("error", reject);
    server.listen(port, host, () => {
      const addr = server.address();
      resolve({
        url: `http://${host}:${addr.port}`,
        port: addr.port,
        calls: () => callCounter,
        close: () =>
          new Promise((resClose) => {
            server.closeAllConnections();
            server.close(() => resClose());
          }),
      });
    });
  });
}

if (process.argv[1] && import.meta.url === pathToFileURL(process.argv[1]).href) {
  const srv = await startScriptedLLM({ port: Number(process.env.PORT ?? 0), host: process.env.HOST });
  console.log(JSON.stringify({ url: srv.url, port: srv.port }));
}
