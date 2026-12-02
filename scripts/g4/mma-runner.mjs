import path from "node:path";
import { pathToFileURL } from "node:url";

const mmaDir = process.env.MMA_DIR;
if (!mmaDir) throw new Error("MMA_DIR is required");
const bridgeUrl = (process.env.MSB_BRIDGE_URL ?? "http://127.0.0.1:18095").replace(/\/+$/, "");
const listenPort = Number(process.env.MMA_PORT ?? 18400);
const mysqlUrl = process.env.MMA_MYSQL_URL;
const scriptedUrl = process.env.SCRIPTED_LLM_URL;
const apiKey = process.env.MMA_API_KEY ?? "sk-ma-g4-bench";

async function bridgeCall(route, body) {
  const res = await fetch(`${bridgeUrl}${route}`, {
    method: "POST",
    headers: { "content-type": "application/json" },
    body: JSON.stringify(body ?? {}),
  });
  const data = await res.json();
  if (!res.ok) throw new Error(data.error ?? `bridge ${route} HTTP ${res.status}`);
  return data;
}

const { applyMigrations } = await import(pathToFileURL(path.join(mmaDir, "packages/store/src/mysql/index.ts")).href);
const { startServer } = await import(pathToFileURL(path.join(mmaDir, "apps/server/src/assemble.ts")).href);

await applyMigrations(mysqlUrl, path.join(mmaDir, "migrations/mysql"));

const sandboxProvider = {
  capabilities() {
    return {
      pause_resume: false,
      pause_retains_disk: true,
      snapshot: false,
      mount_subpath: false,
      egress_l7_injection: false,
    };
  },
  async create(spec, tags) {
    return bridgeCall("/create", {
      session_id: tags.session_id,
      generation: tags.generation,
      attempt: tags.attempt,
      network_mode: spec.network_mode ?? "closed",
    });
  },
  async findByTags(filter) {
    const res = await bridgeCall("/list", {});
    return (res.items ?? []).filter((item) => {
      if (filter.session_id !== undefined && item.tags?.session_id !== filter.session_id) return false;
      if (filter.generation !== undefined && item.tags?.generation !== filter.generation) return false;
      if (filter.attempt !== undefined && item.tags?.attempt !== filter.attempt) return false;
      return true;
    });
  },
  async get(providerInstanceRef) {
    const res = await bridgeCall("/get", { provider_instance_ref: providerInstanceRef });
    return res.found ? res.instance : null;
  },
  async destroy(providerInstanceRef, opts) {
    await bridgeCall("/destroy", {
      provider_instance_ref: providerInstanceRef,
      retain_workspace_volume: opts?.retainWorkspaceVolume ?? false,
    });
  },
  async bootstrapWorker(providerInstanceRef, bundle) {
    await bridgeCall("/bootstrap", {
      provider_instance_ref: providerInstanceRef,
      command: bundle.command,
      env: bundle.env,
    });
  },
};

const dbUrlObj = new URL(mysqlUrl);
const dbPassword = decodeURIComponent(dbUrlObj.password);
dbUrlObj.password = "";
const sanitizedDbUrl = dbUrlObj.toString();

const yaml = [
  "deployment:",
  "  mode: all-in-one",
  "  roles: [control-plane, runner, dispatcher]",
  "server:",
  `  addr: 0.0.0.0:${listenPort}`,
  "store:",
  "  backend: mysql",
  `  database_url: ${sanitizedDbUrl}`,
  "  pool_max_conns: 32",
  "auth:",
  "  use: builtin",
  "runner:",
  "  max_concurrent_turns: 16",
  "dispatcher:",
  "  transport: in-process",
  "  lifecycle:",
  "    idle_pause_after: 120s",
  "  provider:",
  "    use: docker",
  "",
].join("\n");

const srv = await startServer({
  yaml,
  env: {
    ...process.env,
    ...(dbPassword ? { MA_STORE__DATABASE_PASSWORD: dbPassword } : {}),
    MA_SERVER__API_KEY: apiKey,
    MA_SERVER__WORKER_TOKEN_SECRET: "g4-bench-mma-worker-secret",
    MA_INFERENCE__BASE_URL: scriptedUrl,
    MA_INFERENCE__API_KEY: "sk-scripted",
  },
  overrides: {
    sandboxProvider,
    workerCommand: ["node", "/opt/oac/worker.mjs"],
    workerControlPlaneUrl: `http://HOST_GATEWAY:${listenPort}`,
  },
  log: () => {},
});

console.log(JSON.stringify({ ready: true, url: `http://127.0.0.1:${listenPort}` }));

const shutdown = async () => {
  await srv.close();
  process.exit(0);
};
process.on("SIGTERM", shutdown);
process.on("SIGINT", shutdown);
