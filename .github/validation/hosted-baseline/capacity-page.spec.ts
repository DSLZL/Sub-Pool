import { expect, test, type Page, type Request, type Response } from "@playwright/test";
import { estimatesOutputs } from "../../../contracts/estimates";
import { startServices } from "../../../e2e/services";

async function login(page: Page, origin: string, password: string) {
  await page.goto(origin + "/login");
  await page.getByLabel("用户名", { exact: true }).fill("admin");
  await page.getByLabel("密码", { exact: true }).fill(password);
  const [response] = await Promise.all([
    page.waitForResponse(value => value.url().endsWith("/api/v1/auth/login") && value.request().method() === "POST"),
    page.getByRole("button", { name: "登录", exact: true }).click(),
  ]);
  expect(response.status()).toBe(200);
}

test("capacity estimates render twenty observed accounts", async ({ page }) => {
  const app = await startServices();
  try {
    await login(page, app.origin, app.initialPassword);
    await expect(page).toHaveURL(/\/change-password$/);
    await page.getByLabel(/当前密码/).fill(app.initialPassword);
    await page.getByLabel("新密码", { exact: true }).fill(app.adminPassword);
    await page.getByLabel(/^确认新密码/).fill(app.adminPassword);
    await page.getByRole("button", { name: "修改密码", exact: true }).click();
    await expect(page).toHaveURL(/\/login$/);
    await login(page, app.origin, app.adminPassword);
    await expect(page).toHaveURL(/\/console$/);

    const session = (await page.context().cookies(app.origin)).find(cookie => cookie.name === "sub_pool_dev_session");
    if (!session) throw new Error("Missing isolated browser session");
    const day = new Date(Date.now() - 2 * 86_400_000).toISOString().slice(0, 10);
    await app.seedRecordedUsage(session.value, day);

    const responses: Response[] = [];
    const record = (response: Response) => {
      if (new URL(response.url()).pathname === "/api/v1/estimates/current") responses.push(response);
    };
    const requests: Request[] = [];
    const serverLogs = new Set<string>();
    const sample = (request: Request) => {
      const url = new URL(request.url());
      if (url.origin !== app.origin || !url.pathname.startsWith("/api/v1/")) return;
      requests.push(request);
      for (const line of app.logs().split("\n")) {
        if (line.includes('"msg":"http request"')) serverLogs.add(line);
      }
    };
    page.on("response", record);
    page.on("requestfinished", sample);
    const wallStart = Date.now();
    const started = performance.now();
    try {
      await page.goto(app.origin + "/console/estimates", { waitUntil: "domcontentloaded" });
      // Check each animation frame so assertion backoff is excluded from the timing.
      await page.waitForFunction(() => Array.from(document.querySelectorAll("h2"))
        .filter(heading => heading.getClientRects().length > 0 && /^Load account [0-9]+$/.test(heading.textContent ?? ""))
        .length === 20, undefined, { timeout: 12_000 });
    } finally {
      page.off("response", record);
      page.off("requestfinished", sample);
    }
    const readyMs = Math.round(performance.now() - started);
    await expect(page.getByRole("heading", { level: 2, name: /^Load account [0-9]+$/ })).toHaveCount(20);
    const timeline = await Promise.all(requests.map(async request => {
      const timing = request.timing();
      const response = await request.response();
      const id = response?.headers()["x-request-id"];
      const line = id && [...serverLogs].find(value => value.includes(`"request_id":"${id}"`));
      const server = line ? /"duration_ms":(\d+)/.exec(line)?.[1] : undefined;
      return {
        path: new URL(request.url()).pathname,
        start_ms: Math.round(timing.startTime - wallStart),
        finish_ms: Math.round(timing.startTime - wallStart + timing.responseEnd),
        go_ms: server === undefined ? null : Number(server),
      };
    }));
    console.log("Capacity page requests %s", JSON.stringify(timeline));
    const entries = await Promise.all(responses.map(async response => {
      expect(response.status()).toBe(200);
      return estimatesOutputs.current.parse(await response.json());
    }));
    expect(entries).toHaveLength(20);
    expect(new Set(entries.map(entry => entry.configuration.account_id)).size).toBe(20);
    const states = [...new Set(entries.map(entry => entry.native_weekly?.state))].sort();
    const observations = entries.filter(entry => entry.native_weekly?.observation != null).length;
    const smoke = process.env.PERF_BASELINE_SMOKE === "1";
    console.log("Capacity page timings %s", JSON.stringify({ ready_ms: readyMs, accounts: entries.length, requests: responses.length, observations, states, smoke }));
    expect(observations, "Accounts with a current quota observation").toBe(20);
    if (!smoke) expect(readyMs, "Twenty account capacity page budget").toBeLessThanOrEqual(500);
  } finally {
    await app.stop();
  }
});
