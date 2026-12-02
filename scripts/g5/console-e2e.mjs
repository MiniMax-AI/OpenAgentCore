import assert from "node:assert/strict";
import { randomBytes } from "node:crypto";
import fs from "node:fs";
import path from "node:path";
import { createRequire } from "node:module";

const require = createRequire(import.meta.url);
const playwrightModPath = process.env.PLAYWRIGHT_MODULE || "/tmp/pw-node/node_modules/playwright";
const { chromium } = require(playwrightModPath);

async function main() {
  const baseUrl = (process.env.OAC_BASE_URL ?? "http://127.0.0.1:18090").replace(/\/$/, "");
  const llmUrl = process.env.SCRIPTED_LLM_URL;
  const executablePath = process.env.PLAYWRIGHT_CHROMIUM_EXECUTABLE_PATH;
  const screenshotDir = process.env.G5_SCREENSHOT_DIR || "";
  assert.ok(llmUrl, "SCRIPTED_LLM_URL is required");
  if (screenshotDir) {
    fs.mkdirSync(screenshotDir, { recursive: true });
  }

  const browser = await chromium.launch({
    ...(executablePath ? { executablePath } : {}),
    headless: true,
    args: ["--no-sandbox", "--disable-dev-shm-usage"],
  });

  const nonce = randomBytes(4).toString("hex");
  const email = `g5-ui-${nonce}@example.test`;
  const password = `pw-${nonce}-1234`;
  const modelAlias = `scripted-g5-${nonce}`;
  const envLimitedName = `env-lim-${nonce}`;
  const envOpenName = `env-open-${nonce}`;
  const agentName = `g5-agent-${nonce}`;
  const wsTwoName = `Workspace-Two-${nonce}`;

  const pageErrors = [];
  const consoleErrors = [];
  const serverErrors = [];

  try {
    const context = await browser.newContext({ viewport: { width: 1366, height: 900 } });
    const page = await context.newPage();

    page.on("pageerror", (err) => pageErrors.push(err.message));
    page.on("requestfailed", (req) => {
      const txt = req.failure()?.errorText || "";
      if (!txt.includes("ERR_ABORTED")) serverErrors.push(`requestfailed ${req.url()} (${txt})`);
    });
    page.on("console", (msg) => {
      if (msg.type() === "error") consoleErrors.push(msg.text());
    });
    page.on("response", (res) => {
      if (res.status() >= 500) {
        serverErrors.push(`${res.status()} ${res.url()}`);
      }
    });

    const snap = async (name) => {
      if (screenshotDir) {
        await page.screenshot({ path: path.join(screenshotDir, `${name}.png`), fullPage: true });
      }
    };

    // 1. Root redirects to /ma/login; sign up cleanly.
    await page.goto(`${baseUrl}/`, { waitUntil: "networkidle" });
    await page.waitForURL(/\/ma\/login$/);
    await page.getByTestId("tab-signup").click();
    await page.getByTestId("auth-email").fill(email);
    await page.getByTestId("auth-password").fill(password);
    await snap("01-signup");
    await page.getByTestId("auth-submit").click();
    await page.waitForURL(/\/ma\/sessions$/);
    await page.getByTestId("workspace-selector").waitFor({ state: "visible" });

    // 2. Account: create second workspace, switch back & forth, create & verify & revoke API key.
    await page.getByTestId("nav-account").click();
    await page.getByTestId("workspace-name-input").fill(wsTwoName);
    await page.getByTestId("btn-create-workspace").click();
    await page.getByTestId("workspaces-table").getByText(wsTwoName).waitFor({ state: "visible" });

    const wsSelector = page.getByTestId("workspace-selector");
    const defaultOptionVal = await wsSelector.locator("option").first().getAttribute("value");
    assert.ok(defaultOptionVal, "expected default workspace option");
    await wsSelector.selectOption(defaultOptionVal);
    await page.getByTestId("active-group-id").filter({ hasText: defaultOptionVal }).waitFor({ state: "visible" });

    await page.getByTestId("apikey-name-input").fill(`e2e-key-${nonce}`);
    await page.getByTestId("btn-create-apikey").click();
    const keyBanner = page.getByTestId("created-api-key-value");
    await keyBanner.waitFor({ state: "visible" });
    const plainKey = (await keyBanner.textContent())?.trim() ?? "";
    assert.ok(plainKey.startsWith("oac_"), `expected oac_ key, got ${plainKey}`);

    const keyProbe = await fetch(`${baseUrl}/v1/agents`, { headers: { "x-api-key": plainKey } });
    assert.equal(keyProbe.status, 200, "created API key must authenticate against /v1/agents");

    const keyRow = page.getByTestId("apikeys-table").locator("tr", { hasText: `e2e-key-${nonce}` });
    await keyRow.getByRole("button", { name: "Revoke" }).click();
    await keyRow.getByText("revoked").waitFor({ state: "visible" });
    await snap("02-account-keys");

    // 3. Model Configs: create, edit keeping existing key, create & delete disposable.
    await page.getByTestId("nav-models").click();
    await page.getByTestId("btn-new-model").click();
    await page.getByTestId("mc-alias").fill(modelAlias);
    await page.getByTestId("mc-upstream").fill("scripted-sonnet");
    await page.getByTestId("mc-baseurl").fill(llmUrl);
    await page.getByTestId("mc-apikey").fill("sk-g5-ui");
    await page.getByTestId("mc-submit").click();
    await page.getByTestId(`model-row-${modelAlias}`).waitFor({ state: "visible" });

    await page.getByTestId(`btn-edit-model-${modelAlias}`).click();
    await page.getByTestId("mc-thinking").selectOption("high");
    await page.getByTestId("mc-submit").click();
    await page.getByTestId(`model-row-${modelAlias}`).getByText("high").waitFor({ state: "visible" });

    await page.getByTestId("btn-new-model").click();
    await page.getByTestId("mc-alias").fill(`del-${nonce}`);
    await page.getByTestId("mc-upstream").fill("scripted-sonnet");
    await page.getByTestId("mc-baseurl").fill(llmUrl);
    await page.getByTestId("mc-apikey").fill("sk-del");
    await page.getByTestId("mc-submit").click();
    await page.getByTestId(`model-row-del-${nonce}`).waitFor({ state: "visible" });
    await page.getByTestId(`btn-delete-model-del-${nonce}`).click();
    await page.getByTestId(`model-row-del-${nonce}`).waitFor({ state: "detached" });
    await snap("03-models");

    // 4. Environments: limited + archive + include_archived, plus unrestricted.
    await page.getByTestId("nav-environments").click();
    await page.getByTestId("btn-new-env").click();
    await page.getByTestId("env-name").fill(envLimitedName);
    await page.getByTestId("env-net-type").selectOption("limited");
    await page.getByTestId("env-allowed-hosts").fill("api.example.com");
    await page.getByTestId("env-submit").click();
    await page.getByTestId(`env-row-${envLimitedName}`).waitFor({ state: "visible" });

    await page.getByTestId(`btn-archive-env-${envLimitedName}`).click();
    await page.getByTestId(`env-row-${envLimitedName}`).waitFor({ state: "detached" });
    await page.getByTestId("env-include-archived").check();
    await page.getByTestId(`env-row-${envLimitedName}`).getByText("archived").waitFor({ state: "visible" });
    await page.getByTestId("env-include-archived").uncheck();

    await page.getByTestId("btn-new-env").click();
    await page.getByTestId("env-name").fill(envOpenName);
    await page.getByTestId("env-net-type").selectOption("unrestricted");
    await page.getByTestId("env-submit").click();
    await page.getByTestId(`env-row-${envOpenName}`).waitFor({ state: "visible" });
    await snap("04-environments");

    // 5. Agents: create v1 + update to v2.
    await page.getByTestId("nav-agents").click();
    await page.getByTestId("btn-new-agent").click();
    await page.getByTestId("agent-name").fill(agentName);
    await page.getByTestId("agent-model").fill(modelAlias);
    await page.getByTestId("agent-submit").click();
    await page.getByTestId(`agent-version-${agentName}`).filter({ hasText: "v1" }).waitFor({ state: "visible" });

    await page.getByTestId(`btn-edit-agent-${agentName}`).click();
    await page.getByTestId("agent-system").fill("Updated v2 system prompt.");
    await page.getByTestId("agent-submit").click();
    await page.getByTestId(`agent-version-${agentName}`).filter({ hasText: "v2" }).waitFor({ state: "visible" });
    await snap("05-agents");

    // 6. Sessions: create session -> live SSE bash -> plain multi-turn -> reload -> archive & delete.
    await page.getByTestId("nav-sessions").click();
    await page.getByTestId("btn-new-session").click();
    await page.getByTestId("session-title").fill(`G5 Live ${nonce}`);
    const agVal = await page.getByTestId("session-agent").locator("option", { hasText: agentName }).first().getAttribute("value");
    const envVal = await page.getByTestId("session-env").locator("option", { hasText: envOpenName }).first().getAttribute("value");
    await page.getByTestId("session-agent").selectOption(agVal);
    await page.getByTestId("session-env").selectOption(envVal);
    await page.getByTestId("session-submit").click();

    await page.waitForURL(/\/ma\/sessions\/[a-zA-Z0-9_-]+$/);
    const sessionUrl = page.url();
    const sessionId = sessionUrl.split("/").pop();
    await page.getByTestId("sse-status").filter({ hasText: "SSE live" }).waitFor({ state: "visible", timeout: 15_000 });

    // Turn 1: Bash execution inside MicroSandbox
    await page.getByTestId("session-composer").fill("[g4:bash:echo CONSOLE_E2E_OK]");
    await page.getByTestId("btn-send-message").click();
    await page.getByTestId("event-tool-result").filter({ hasText: "CONSOLE_E2E_OK" }).waitFor({ state: "visible", timeout: 45_000 });
    await page.getByTestId("event-agent-message").filter({ hasText: "CONSOLE_E2E_OK" }).waitFor({ state: "visible", timeout: 15_000 });
    await page.getByTestId("session-status-badge").filter({ hasText: "idle" }).waitFor({ state: "visible", timeout: 15_000 });

    // Turn 2: Plain multi-turn reply
    await page.getByTestId("session-composer").fill("[g4:plain] second turn check");
    await page.getByTestId("btn-send-message").click();
    await page.getByTestId("event-agent-message").filter({ hasText: "ACK_PLAIN [g4:plain] second turn check" }).waitFor({ state: "visible", timeout: 15_000 });
    await page.getByTestId("session-status-badge").filter({ hasText: "idle" }).waitFor({ state: "visible", timeout: 15_000 });
    await snap("06-session-chat");

    // Reload browser page and verify persisted timeline + SSE reconnect
    await page.reload({ waitUntil: "domcontentloaded" });
    await page.getByTestId("sse-status").filter({ hasText: "SSE live" }).waitFor({ state: "visible", timeout: 15_000 });
    await page.getByTestId("event-agent-message").filter({ hasText: "ACK_PLAIN [g4:plain] second turn check" }).waitFor({ state: "visible" });

    // Switch workspace while viewing /sessions/:id -> navigates cleanly to /sessions without stale timeline or 404 SSE loop.
    const secondWsVal = await page.getByTestId("workspace-selector").locator("option", { hasText: wsTwoName }).first().getAttribute("value");
    await page.getByTestId("workspace-selector").selectOption(secondWsVal);
    await page.waitForURL(/\/ma\/sessions$/);
    await page.getByTestId("workspace-selector").selectOption(defaultOptionVal);
    await page.getByTestId(`btn-open-session-${sessionId}`).click();
    await page.waitForURL(/\/ma\/sessions\/[a-zA-Z0-9_-]+$/);
    await page.getByTestId("sse-status").filter({ hasText: "SSE live" }).waitFor({ state: "visible", timeout: 15_000 });

    // Archive and delete session
    await page.getByTestId("btn-archive-current-session").click();
    await page.getByTestId("session-status-badge").filter({ hasText: "terminated" }).waitFor({ state: "visible", timeout: 10_000 });
    await page.getByTestId("btn-delete-current-session").click();
    await page.waitForURL(/\/ma\/sessions$/);
    await page.getByTestId(`session-row-${sessionId}`).waitFor({ state: "detached" });

    // 7. Logout & re-login persistence check.
    await page.getByTestId("btn-logout").click();
    await page.waitForURL(/\/ma\/login$/);
    await page.getByTestId("auth-email").fill(email);
    await page.getByTestId("auth-password").fill(password);
    await page.getByTestId("auth-submit").click();
    await page.waitForURL(/\/ma\/sessions$/);
    await page.getByTestId("nav-models").click();
    await page.getByTestId(`model-row-${modelAlias}`).waitFor({ state: "visible" });
    await snap("07-relogin-persisted");

    assert.deepEqual(pageErrors, [], `unexpected pageerror(s): ${pageErrors.join("; ")}`);
    assert.deepEqual(consoleErrors, [], `unexpected console.error(s): ${consoleErrors.join("; ")}`);
    assert.deepEqual(serverErrors, [], `unexpected 5xx response(s): ${serverErrors.join("; ")}`);

    console.log(JSON.stringify({
      ok: true,
      session_id: sessionId,
      model_alias: modelAlias,
      agent_name: agentName,
      pages_verified: ["login/signup", "account/groups/api_keys", "model_configs", "environments", "agents", "sessions/live_sse/chat/reload/archive/delete", "logout/relogin"],
      errors: 0,
    }, null, 2));
  } finally {
    await browser.close();
  }
}

main().catch((err) => {
  console.error(err);
  process.exit(1);
});
