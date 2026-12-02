import assert from "node:assert/strict";
import { randomBytes } from "node:crypto";
import path from "node:path";
import { pathToFileURL } from "node:url";

async function loadPlaywright() {
  const modPath = process.env.PLAYWRIGHT_MODULE || "/pw-node/node_modules/playwright";
  const resolved = modPath.endsWith(".mjs") || modPath.endsWith(".js")
    ? modPath
    : path.join(modPath, "index.mjs");
  return await import(pathToFileURL(resolved).href);
}

async function main() {
  const { chromium } = await loadPlaywright();
  const baseUrl = (process.env.OAC_BASE_URL ?? "http://127.0.0.1:18090").replace(/\/$/, "");
  const executablePath = process.env.PLAYWRIGHT_CHROMIUM_EXECUTABLE_PATH || undefined;

  const browser = await chromium.launch({
    ...(executablePath ? { executablePath } : {}),
    headless: true,
    args: ["--no-sandbox", "--disable-dev-shm-usage"],
  });

  const nonce = randomBytes(4).toString("hex");
  const email = `g6-ui-${nonce}@example.test`;
  const password = `pw-${nonce}-1234`;
  const skillSlug = `ui-check-${nonce}`;
  const vaultName = `UI Vault ${nonce}`;
  const uiSecretVal = `ui-secret-${nonce}`;
  const agentName = `ui-agent-${nonce}`;
  const sessTitle = `UI Session ${nonce}`;

  const pageErrors = [];
  const consoleErrors = [];
  const httpErrors = [];

  try {
    const context = await browser.newContext({ viewport: { width: 1366, height: 900 } });
    const page = await context.newPage();

    page.on("pageerror", (err) => pageErrors.push(err.message));
    page.on("requestfailed", (req) => {
      const txt = req.failure()?.errorText || "";
      if (!txt.includes("ERR_ABORTED")) httpErrors.push(`requestfailed ${req.url()} (${txt})`);
    });
    page.on("console", (msg) => {
      if (msg.type() === "error") consoleErrors.push(msg.text());
    });
    page.on("response", (res) => {
      if (res.status() >= 400) {
        httpErrors.push(`${res.status()} ${res.url()}`);
      }
    });

    // 1. Signup
    await page.goto(`${baseUrl}/`, { waitUntil: "networkidle" });
    await page.waitForURL(/\/ma\/login$/);
    await page.getByTestId("tab-signup").click();
    await page.getByTestId("auth-email").fill(email);
    await page.getByTestId("auth-password").fill(password);
    await page.getByTestId("auth-submit").click();
    await page.waitForURL(/\/ma\/sessions$/);

    // 2. Skills: create skill, publish v2, download zip, delete v1
    await page.getByTestId("nav-skills").click();
    await page.getByTestId("btn-new-skill").click();
    await page.getByTestId("skill-slug").fill(skillSlug);
    await page.getByTestId("skill-display-name").fill(`UI Skill ${nonce}`);
    await page.getByTestId("skill-md").fill(`---\nname: ${skillSlug}\ndescription: UI uploaded skill\n---\nSteps v1.`);
    await page.getByTestId("skill-submit").click();
    await page.getByTestId("skills-table").getByText(`UI Skill ${nonce}`).waitFor({ state: "visible" });

    await page.getByTestId("skills-table").locator("button", { hasText: "Versions" }).first().click();
    await page.getByTestId("btn-skill-upload-version").click();
    await page.getByRole("dialog", { name: "Skill Versions" }).getByText("v2").waitFor({ state: "visible" });
    const [zipDl] = await Promise.all([
      page.waitForEvent("download"),
      page.getByTestId("btn-skill-download-zip-2").click(),
    ]);
    assert.ok(zipDl.suggestedFilename().endsWith(".zip"));
    await page.getByTestId("btn-skill-delete-ver-1").click();
    await page.getByRole("dialog", { name: "Skill Versions" }).getByRole("button", { name: "Close" }).first().click();

    // 3. Files: upload file via setInputFiles & trigger download
    await page.getByTestId("nav-files").click();
    await page.getByTestId("btn-new-file").click();
    await page.getByTestId("file-upload-input").setInputFiles({
      name: `notes-${nonce}.txt`,
      mimeType: "text/plain",
      buffer: Buffer.from(`ui file payload ${nonce}`, "utf8"),
    });
    await page.getByTestId("file-submit").click();
    await page.getByTestId("files-table").getByText(`notes-${nonce}.txt`).waitFor({ state: "visible" });
    const [fileDl] = await Promise.all([
      page.waitForEvent("download"),
      page.locator('[data-testid^="btn-download-file-"]').first().click(),
    ]);
    assert.equal(fileDl.suggestedFilename(), `notes-${nonce}.txt`);

    // 4. Vaults: create vault & add environment_variable credential, assert secret not exposed, archive cred
    await page.getByTestId("nav-vaults").click();
    await page.getByTestId("btn-new-vault").click();
    await page.getByTestId("vault-display-name").fill(vaultName);
    await page.getByTestId("vault-submit").click();
    await page.getByTestId("vaults-table").getByText(vaultName).waitFor({ state: "visible" });

    await page.getByTestId("btn-new-cred").click();
    await page.getByTestId("cred-secret-name").fill("UI_TOKEN");
    await page.getByTestId("cred-secret-value").fill(uiSecretVal);
    await page.getByTestId("cred-submit").click();
    await page.getByTestId("creds-table").getByText("UI_TOKEN (limited)").waitFor({ state: "visible" });
    const bodyText = await page.locator("body").textContent();
    assert.ok(!bodyText?.includes(uiSecretVal), "Vault secret must NEVER render in UI DOM");
    await page.locator('[data-testid^="btn-archive-cred-"]').first().click();

    // 5. Environment + Agent with custom skill + Edit agent preserves pinned skill
    await page.getByTestId("nav-environments").click();
    await page.getByTestId("btn-new-env").click();
    await page.getByTestId("env-name").fill(`ui-env-${nonce}`);
    await page.getByTestId("env-submit").click();
    await page.getByTestId("environments-table").getByText(`ui-env-${nonce}`).waitFor({ state: "visible" });

    await page.getByTestId("nav-agents").click();
    await page.getByTestId("btn-new-agent").click();
    await page.getByTestId("agent-name").fill(agentName);
    await page.locator('[data-testid^="agent-skill-"]').first().check();
    await page.getByTestId("agent-submit").click();
    await page.getByTestId("agents-table").getByText(agentName).waitFor({ state: "visible" });

    // Edit Agent: confirm skill checkbox stays checked & pinned v2!
    await page.getByTestId(`btn-edit-agent-${agentName}`).click();
    assert.equal(await page.locator('[data-testid^="agent-skill-"]').first().isChecked(), true);
    await page.getByTestId("agent-submit").click();
    await page.getByTestId("agents-table").getByText("v2").waitFor({ state: "visible" });

    // 6. Session with mounted file + vault -> verify SessionDetailPage attachment badges & live SSE
    await page.getByTestId("nav-sessions").click();
    await page.getByTestId("btn-new-session").click();
    await page.getByTestId("session-title").fill(sessTitle);
    await page.locator('[data-testid^="session-file-"]').first().check();
    await page.locator('[data-testid^="session-vault-"]').first().check();
    await page.getByTestId("session-submit").click();
    await page.waitForURL(/\/ma\/sessions\/sess_/);
    await page.getByTestId("session-attachments").waitFor({ state: "visible" });
    await page.getByTestId("sse-status").getByText("SSE live").waitFor({ state: "visible" });

    assert.deepEqual(pageErrors, [], `pageErrors: ${pageErrors.join("; ")}`);
    assert.deepEqual(consoleErrors, [], `consoleErrors: ${consoleErrors.join("; ")}`);
    assert.deepEqual(httpErrors, [], `httpErrors: ${httpErrors.join("; ")}`);
    console.log("G6 Console Browser E2E PASSED (errors: 0)");
  } finally {
    await browser.close();
  }
}

main().catch((err) => {
  console.error(err);
  process.exit(1);
});
