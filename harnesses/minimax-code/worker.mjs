import { createHash } from 'node:crypto';
import { mkdirSync, readFileSync, statSync, writeFileSync } from 'node:fs';
import { join } from 'node:path';
import {
  DEFAULT_EVENTS_DIR,
  SANDBOX_METHODS,
  clientOf,
  createRpcClient,
  createToolExecutor,
  fetchSend,
  runSandboxWorker,
} from './runtime/index.mjs';

function parseArgs(argv) {
  const out = {};
  for (let i = 0; i < argv.length; i += 1) {
    const k = argv[i];
    if (!k.startsWith('--')) continue;
    const eq = k.indexOf('=');
    if (eq !== -1) {
      out[k.slice(2, eq)] = k.slice(eq + 1);
      continue;
    }
    const val = argv[i + 1];
    if (val !== undefined && !val.startsWith('--')) {
      out[k.slice(2)] = val;
      i += 1;
    } else {
      out[k.slice(2)] = 'true';
    }
  }
  return out;
}

async function readStdinToken() {
  if (process.stdin.isTTY) {
    throw new Error('worker token must be piped on stdin fd 0');
  }
  const chunks = [];
  for await (const chunk of process.stdin) {
    chunks.push(typeof chunk === 'string' ? Buffer.from(chunk, 'utf8') : chunk);
  }
  process.stdin.destroy();
  const token = Buffer.concat(chunks).toString('utf8').trim();
  if (!token) {
    throw new Error('empty worker token on stdin');
  }
  return token;
}

function defaultGatewayIP() {
  try {
    const rows = readFileSync('/proc/net/route', 'utf8').trim().split('\n').slice(1);
    for (const row of rows) {
      const cols = row.trim().split(/\s+/);
      if (cols[1] === '00000000' && cols[2]?.length === 8) {
        const hex = cols[2];
        return [6, 4, 2, 0].map((i) => parseInt(hex.slice(i, i + 2), 16)).join('.');
      }
    }
  } catch {
    // ignore on non-Linux hosts
  }
  return '127.0.0.1';
}

function resolveWorkerUrl(rawUrl) {
  if (!rawUrl || !rawUrl.includes('HOST_GATEWAY')) return rawUrl;
  return rawUrl.replaceAll('HOST_GATEWAY', defaultGatewayIP());
}

function scrubText(str, secretPlaceholders) {
  let out = String(str);
  for (const s of secretPlaceholders) {
    if (out.includes(s.placeholder)) {
      out = out.replaceAll(s.placeholder, `[REDACTED_SECRET:${s.name}]`);
    }
  }
  return out;
}

function scrubValue(val, secretPlaceholders) {
  if (typeof val === 'string') {
    return scrubText(val, secretPlaceholders);
  }
  if (Array.isArray(val)) {
    return val.map((item) => scrubValue(item, secretPlaceholders));
  }
  if (val && typeof val === 'object') {
    const out = {};
    for (const [k, v] of Object.entries(val)) {
      const cleanKey = scrubText(k, secretPlaceholders);
      out[cleanKey] = scrubValue(v, secretPlaceholders);
    }
    return out;
  }
  return val;
}

async function main() {
  const args = parseArgs(process.argv.slice(2));
  const url = resolveWorkerUrl(args.url);
  const sessionId = args['session-id'] ?? args.sessionId;
  const generationRaw = args.generation;
  const workspaceRoot = args.workspace ?? '/workspace';
  const home = args.home ?? '/root';
  const eventsDir = args['events-dir'] ?? DEFAULT_EVENTS_DIR;
  const idleMs = args['idle-ms'] !== undefined ? Number(args['idle-ms']) : undefined;
  const waitMs = args['wait-ms'] !== undefined ? Number(args['wait-ms']) : undefined;
  const busyWaitMs = args['busy-wait-ms'] !== undefined ? Number(args['busy-wait-ms']) : undefined;
  const heartbeatMs = args['heartbeat-ms'] !== undefined ? Number(args['heartbeat-ms']) : undefined;

  if (!url || !sessionId) {
    console.error('[minimax-code-worker] --url and --session-id are required');
    process.exit(2);
  }
  const generation = generationRaw !== undefined ? Number(generationRaw) : undefined;
  if (generationRaw !== undefined && (!Number.isFinite(generation) || generation < 1)) {
    console.error(`[minimax-code-worker] invalid --generation: ${generationRaw}`);
    process.exit(2);
  }

  const rawSecretNames = process.env.OAC_SECRET_ENV_NAMES || '';
  delete process.env.OAC_SECRET_ENV_NAMES;
  const secretPlaceholders = rawSecretNames
    .split(',')
    .map((s) => s.trim())
    .filter(Boolean)
    .map((name) => ({ name, placeholder: process.env[name] }))
    .filter((s) => typeof s.placeholder === 'string' && s.placeholder.length > 0)
    .sort((a, b) => b.placeholder.length - a.placeholder.length);

  let token = await readStdinToken();
  const traceparentEnv = (process.env.OAC_TRACEPARENT || '').trim();
  const rpcHeaders = {
    Authorization: `Bearer ${token}`,
    ...(traceparentEnv ? { traceparent: traceparentEnv } : {}),
  };
  const rawSend = fetchSend({
    url,
    headers: rpcHeaders,
  });
  // Clear top-level reference after closure capture.
  token = '';
  const send = async (request, signal) => {
    const cleanReq = secretPlaceholders.length > 0 ? scrubValue(request, secretPlaceholders) : request;
    const reply = await rawSend(cleanReq, signal);
    const nextTP = typeof reply?.result?.traceparent === 'string' ? reply.result.traceparent.trim() : '';
    if (nextTP) {
      rpcHeaders.traceparent = nextTP;
    }
    return reply;
  };

  const rpcClient = createRpcClient({
    table: SANDBOX_METHODS,
    send,
    onRetry(method, err) {
      console.error(`[minimax-code-worker] rpc retry ${method}:`, scrubText(err?.message ?? String(err), secretPlaceholders));
    },
  });
  const ports = clientOf(SANDBOX_METHODS, rpcClient, () => stopController.signal);
  const baseExecutor = createToolExecutor({ workspaceRoot, home });
  const MAX_INLINE_TOOL_OUTPUT_CHARS = 100000;
  const TOOL_OUTPUT_PREVIEW_CHARS = 4000;
  const safeToolOutputId = (toolUseId) => {
    const rawId = String(toolUseId || `tool_${Date.now()}`);
    const sanitized = rawId.replace(/[^a-zA-Z0-9_-]/g, '_');
    if (sanitized.length > 0 && sanitized.length <= 96 && sanitized === rawId) {
      return sanitized;
    }
    const digest = createHash('sha256').update(rawId).digest('hex').slice(0, 8);
    const prefix = (sanitized || 'tool').slice(0, 80);
    return `${prefix}_${digest}`;
  };
  const executor = {
    async execute(execution, signal) {
      const res = await baseExecutor.execute(execution, signal);
      if (!res || !Array.isArray(res.content)) {
        return res;
      }
      let totalChars = 0;
      const parts = [];
      const nonTextBlocks = [];
      for (const blk of res.content) {
        if (blk && blk.type === 'text' && typeof blk.text === 'string') {
          totalChars += blk.text.length;
          parts.push(blk.text);
        } else {
          nonTextBlocks.push(blk);
        }
      }
      let fullText = '';
      if (totalChars > MAX_INLINE_TOOL_OUTPUT_CHARS) {
        fullText = parts.join('\n');
      } else if (typeof res.details?.fullOutputPath === 'string' && res.details.fullOutputPath.length > 0) {
        try {
          const st = statSync(res.details.fullOutputPath);
          if (st.isFile() && st.size > MAX_INLINE_TOOL_OUTPUT_CHARS) {
            const diskText = readFileSync(res.details.fullOutputPath, 'utf8');
            if (diskText.length > MAX_INLINE_TOOL_OUTPUT_CHARS) {
              fullText = diskText;
            }
          }
        } catch {
          // Ignore unreadable spill path; keep original result.
        }
      }
      if (!fullText) {
        return res;
      }
      try {
        const safeId = safeToolOutputId(execution?.toolUseId);
        const outDir = join(workspaceRoot, '.ma', 'tool-outputs');
        mkdirSync(outDir, { recursive: true });
        const outPath = join(outDir, `${safeId}.txt`);
        writeFileSync(outPath, fullText, 'utf8');
        const head = fullText.slice(0, TOOL_OUTPUT_PREVIEW_CHARS);
        const tail = fullText.slice(-TOOL_OUTPUT_PREVIEW_CHARS);
        const summary = `${head}\n\n... [output truncated: ${fullText.length} chars total saved to ${outPath}; inspect slices with bash/read tools] ...\n\n${tail}`;
        return {
          ...res,
          content: [{ type: 'text', text: summary }, ...nonTextBlocks],
        };
      } catch (extErr) {
        console.error('[minimax-code-worker] failed to externalize tool output:', scrubText(extErr?.message ?? String(extErr), secretPlaceholders));
        return res;
      }
    },
  };

  const stopController = new AbortController();
  const onSig = (sig) => {
    stopController.abort(new Error(`received ${sig}`));
  };
  process.on('SIGTERM', onSig);
  process.on('SIGINT', onSig);

  const reason = await runSandboxWorker({
    ports: {
      sandbox: ports.sandbox,
      work: ports.work,
      resources: ports.resources,
    },
    sessionId,
    generation,
    executor,
    workspaceRoot,
    eventsDir,
    // The fake provider keeps a sandbox's root in a directory of the host and names it here.
    filesRoot: process.env.OAC_FAKE_ROOTFS || '/',
    ...(Number.isFinite(idleMs) ? { idleMs } : {}),
    ...(Number.isFinite(waitMs) ? { waitMs } : {}),
    ...(Number.isFinite(busyWaitMs) ? { busyWaitMs } : {}),
    ...(Number.isFinite(heartbeatMs) ? { heartbeatMs } : {}),
    signal: stopController.signal,
    onError(err) {
      console.error('[minimax-code-worker] error:', scrubText(err?.message ?? String(err), secretPlaceholders));
    },
  });

  process.removeListener('SIGTERM', onSig);
  process.removeListener('SIGINT', onSig);
  console.error(`[minimax-code-worker] exited: ${reason}`);
  process.exit(0);
}

main().catch((err) => {
  console.error('[minimax-code-worker] fatal:', err?.stack ?? err);
  process.exit(1);
});
