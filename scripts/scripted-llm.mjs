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

function isReminderOnly(content) {
  const blocks = blocksOf(content);
  return (
    blocks.length > 0 &&
    blocks.every((b) => b && b.type === "text" && String(b.text ?? "").trimStart().startsWith("<system-reminder>"))
  );
}

export function startScriptedLLM(options = {}) {
  let callCounter = 0;

  const chooseBlock = (reqBody) => {
    callCounter += 1;
    const msgs = Array.isArray(reqBody.messages) ? reqBody.messages : [];
    let lastNonReminder = [];
    for (let i = msgs.length - 1; i >= 0; i -= 1) {
      if (!isReminderOnly(msgs[i]?.content)) {
        lastNonReminder = blocksOf(msgs[i]?.content);
        break;
      }
    }
    const lastToolResult = [...lastNonReminder].reverse().find((b) => b?.type === "tool_result");
    if (lastToolResult) {
      return {
        type: "text",
        text: `The command printed: ${textOf(lastToolResult.content).trim()}`,
      };
    }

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
      if (req.method !== "POST" || urlPath !== "/v1/messages") {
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

      const block = chooseBlock(reqBody);
      const stopReason = block.type === "tool_use" ? "tool_use" : "end_turn";
      const baseMsg = {
        id: `msg_g4_${callCounter}`,
        type: "message",
        role: "assistant",
        model: reqBody.model ?? "scripted-sonnet",
        stop_sequence: null,
        usage: { input_tokens: 10, output_tokens: 8 },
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
      emit({ type: "message_start", message: { ...baseMsg, content: [], stop_reason: null } });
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
        usage: { output_tokens: 8 },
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
