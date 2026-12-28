import { join } from "node:path";
import { expect, test, type APIResponse, type Page, type Request, type Response } from "@playwright/test";
import type { MaintenancePlan } from "../contracts/maintenance";
import type { MonitoringBackground } from "../contracts/monitoring";
import { participantsOutputs } from "../contracts/participants";
import { fixtureBearer, fixtureKey, startServices } from "./services";

const account = "Browser account";
const member = "Browser member";
const otherMember = "Unshared member";
const pool = "Browser pool";
const ordinary = "browser_reader";
const afterExport = "after_export";

type Services = Awaited<ReturnType<typeof startServices>>;
let app: Services;

const button = (page: Page, name: string) => page.getByRole("button", { name, exact: true });
const tab = (page: Page, name: string) => page.getByRole("tab", { name, exact: true });
const row = (page: Page, name: string) => page.getByRole("row").filter({ has: page.getByText(name, { exact: true }) });

async function json<T>(response: APIResponse | Response): Promise<T> {
  expect(response.status(), new URL(response.url()).pathname).toBe(200);
  return response.json();
}

async function fixtureRead<T>(path: string): Promise<T> {
  const response = await fetch(app.fixtureOrigin + "/api/v1/admin/" + path, {
    headers: { "x-api-key": fixtureKey }, signal: AbortSignal.timeout(5000),
  });
  expect(response.status, path).toBe(200);
  return response.json() as Promise<T>;
}

async function login(page: Page, name: string, password: string, entry = "/login") {
  await page.goto(app.origin + entry);
  await page.getByLabel("用户名", { exact: true }).fill(name);
  await page.getByLabel("密码", { exact: true }).fill(password);
  const [response] = await Promise.all([
    page.waitForResponse(value => value.url().endsWith("/api/v1/auth/login") && value.request().method() === "POST"),
    button(page, "登录").click(),
  ]);
  expect(response.status(), "Login response").toBe(200);
}

async function firstLogin(page: Page) {
  await login(page, "admin", app.initialPassword);
  await expect(page).toHaveURL(/\/change-password$/);
  await page.goto(app.origin + "/console/connection");
  await expect(page).toHaveURL(/\/change-password$/);
  expect((await page.request.get(app.origin + "/api/v1/connection")).status()).toBe(403);
  await page.getByLabel(/当前密码/).fill(app.initialPassword);
  await page.getByLabel("新密码", { exact: true }).fill(app.adminPassword);
  await page.getByLabel(/^确认新密码/).fill(app.adminPassword);
  await button(page, "修改密码").click();
  await expect(page).toHaveURL(/\/login$/);
  await login(page, "admin", app.adminPassword);
  await expect(page).toHaveURL(/\/console$/);
}

async function setSchedule(page: Page, enabled: boolean) {
  const collection = tab(page, "采集设置");
  await expect(async () => {
    await collection.click();
    await expect(collection).toHaveAttribute("aria-selected", "true", { timeout: 1000 });
  }).toPass({ timeout: 10_000 });
  const schedule = page.getByRole("switch", { name: "定时采集", exact: true });
  const usage = page.getByRole("switch", { name: /^定时采集用量/ });
  const save = button(page, "保存");
  await expect(save).toBeEnabled();
  const toggleSchedule = await schedule.getAttribute("aria-checked") !== String(enabled);
  const toggleUsage = await usage.getAttribute("aria-checked") === "true";
  if (toggleSchedule) await schedule.click();
  if (toggleUsage) await usage.click();
  if (toggleSchedule || toggleUsage) {
    const [saved] = await Promise.all([
      page.waitForResponse(response => response.url().endsWith("/api/v1/monitoring/config/update") && response.request().method() === "POST"),
      save.click(),
    ]);
    expect(saved.status()).toBe(200);
    await expect(save).toBeEnabled();
  }
  await expect(schedule).toHaveAttribute("aria-checked", String(enabled));
  await expect(usage).toHaveAttribute("aria-checked", "false");
  const policy = await json<object>(await page.request.get(app.origin + "/api/v1/monitoring/config"));
  expect(policy).toMatchObject({ enabled, usage_enabled: false });
}

async function memberForm(page: Page, name: string, email: string) {
  await button(page, "新建参与者").click();
  const dialog = page.getByRole("dialog");
  await dialog.getByLabel("名称", { exact: true }).fill(name);
  await dialog.getByRole("button", { name: email }).click();
  await dialog.getByRole("button", { name: "保存", exact: true }).click();
  await expect(dialog).toBeHidden();
  await expect(row(page, name)).toBeVisible();
}

async function userForm(page: Page, username: string) {
  await button(page, "新建用户").click();
  const dialog = page.getByRole("dialog");
  await dialog.getByLabel("用户名", { exact: true }).fill(username);
  await dialog.getByLabel(/^初始密码/).fill(app.userPassword);
  return dialog;
}

function dates(date: string) {
  const start = new Date(date.slice(0, 10) + "T00:00:00Z");
  const end = new Date(start.getTime() + 86_400_000);
  return { start_at: start.toISOString(), end_at: end.toISOString() };
}

async function collectDay(page: Page, date: string) {
  await tab(page, "消费归属").click();
  await page.getByLabel("消费账号").selectOption({ label: account });
  const range = dates(date);
  for (const [label, value] of [["消费开始（含）", range.start_at], ["消费结束（不含）", range.end_at]]) {
    await button(page, label + "：高级时间设置").click();
    await page.getByRole("textbox", { name: label }).fill(value);
  }
  await button(page, "查询消费").click();
  await button(page, "立即采集").click();
  return range;
}

async function download(page: Page, trigger: () => Promise<void>, filename: string) {
  const [file] = await Promise.all([page.waitForEvent("download", { timeout: 30_000 }), trigger()]);
  expect(file.suggestedFilename()).toMatch(/\.spbak$/);
  await file.saveAs(join(app.work, filename));
}

test.beforeEach(async () => { app = await startServices(); });
test.afterEach(async ({}, info) => {
  if (!app) return;
  try {
    if (info.status !== info.expectedStatus) {
      await info.attach("service diagnostics", { body: app.logs(), contentType: "text/plain" });
    }
  } finally {
    await app.stop();
  }
});

function watchErrors(target: Page, errors: string[], restoring = () => false) {
  target.on("console", message => {
    if (message.type() !== "error") return;
    const url = message.location().url;
    const text = message.text();
    const pathname = new URL(target.url()).pathname;
    if (url === app.origin + "/api/v1/auth/session" && text.includes("status of 401 (Unauthorized)") &&
        (pathname === "/login" || pathname === "/change-password" || restoring())) return;
    errors.push(url + " " + text);
  });
  target.on("pageerror", error => errors.push(target.url() + " " + error.message));
}

test("重新读取授权后显示授权状态并与导航共用一次读取", async ({ page }) => {
  await firstLogin(page);
  await page.goto(app.origin + "/console/connection");
  await tab(page, "能力检查").click();
  const status = page.getByText("紧急禁写", { exact: true });
  await expect(status).toBeVisible();

  const reload = button(page, "重新读取授权");
  const reads: string[] = [];
  page.on("request", request => {
    const path = new URL(request.url()).pathname;
    if (path.startsWith("/api/v1/connection")) reads.push(request.method() + " " + path);
  });
  await reload.click();
  await expect(reload).toBeEnabled();
  await expect(page.getByText("读取失败", { exact: true })).toHaveCount(0);
  await expect(status).toBeVisible();
  expect(reads.sort()).toEqual(["GET /api/v1/connection", "GET /api/v1/connection/write-grants"]);

  await page.route(app.origin + "/api/v1/connection/write-grants", route => route.abort("failed"), { times: 1 });
  await reload.click();
  const unavailable = page.getByText("未读到授权，请重新读取授权。", { exact: true });
  await expect(unavailable).toBeVisible();
  await expect(status).toBeHidden();
  await reload.click();
  await expect(status).toBeVisible();
  await expect(unavailable).toBeHidden();
});

test("采集设置切换标签保留输入，主动重读才恢复保存值", async ({ page }) => {
  await firstLogin(page);
  await page.goto(app.origin + "/console/connection");
  const collection = tab(page, "采集设置");
  await collection.click();
  const frequency = page.getByLabel("常规频率（分钟）");
  await expect(frequency).toBeEnabled();
  const saved = await frequency.inputValue();
  await frequency.fill("17");
  await collection.click();
  await expect(frequency).toBeEnabled();
  await expect.soft(frequency).toHaveValue("17");
  await frequency.fill("18");
  await tab(page, "系统设置").click();
  await collection.click();
  await expect(frequency).toBeEnabled();
  await expect(frequency).toHaveValue("18");
  await tab(page, "能力检查").click();
  await button(page, "重新读取授权").click();
  await expect(button(page, "重新读取授权")).toBeEnabled();
  await collection.click();
  await expect(frequency).toBeEnabled();
  await expect(frequency).toHaveValue("18");
  await button(page, "重读").click();
  await expect(frequency).toHaveValue(saved);
});

test("只读请求中断时说明读取失败，避免误报写入结果未知", async ({ page }) => {
  await prepareBrowserWeeklyWallet(page);
  const main = page.getByRole("main");
  for (const [screen, path] of [
    ["estimates", "estimates/current"], ["temporary", "temporary/allowances/history"],
    ["temporary", "temporary/history"], ["api-keys", "api-keys/list"],
    ["maintenance", "maintenance/plans"], ["security", "security/login-audit"],
    ["help", "help/catalog"], ["backup", "backups/list"],
  ]) {
    const url = app.origin + "/api/v1/" + path;
    await page.route(url, route => route.abort("failed"), { times: 1 });
    const failed = page.waitForEvent("requestfailed", request => request.url() === url);
    await page.goto(app.origin + "/console/" + screen);
    await failed;
    await expect.soft(main.getByText(/读取失败/).first(), path).toBeVisible({ timeout: 2500 });
    await expect.soft(main, path).not.toContainText("核对原操作", { timeout: 500 });
  }
});

test("观测记录和账号暂停读取中断后可以原地重读", async ({ page }) => {
  await firstLogin(page);
  for (const [screen, path] of [
    ["observations", "observations/list-usage"], ["dispatch", "dispatch/list"], ["dispatch", "dispatch/control"],
  ]) {
    const url = app.origin + "/api/v1/" + path;
    await page.route(url, route => route.abort("failed"), { times: 1 });
    await page.goto(app.origin + "/console/" + screen);
    const retry = button(page, "重读");
    await expect(retry, path).toBeVisible();
    const response = page.waitForResponse(url);
    await retry.click();
    expect((await response).ok()).toBe(true);
    await expect(retry).toBeHidden();
    await expect(page.getByRole("main")).not.toContainText("读取失败");
  }
});

test("临时放宽可以清空并重选唯一来源池，储备断网后可重读", async ({ page }) => {
  await prepareBrowserWeeklyWallet(page);
  await page.goto(app.origin + "/console/balances");
  await button(page, "批量临时放宽").click();
  const dialog = page.getByRole("dialog");
  const pool = dialog.getByLabel("来源池");
  const reserve = dialog.getByLabel("池安全储备（%）");
  await expect(reserve).toBeVisible();
  const id = await pool.inputValue();
  await pool.selectOption("");
  await expect(pool).toHaveValue("");
  await expect(reserve).toBeHidden();
  await page.route(app.origin + "/api/v1/temporary/allowances/reserve", route => route.abort("failed"), { times: 1 });
  await pool.selectOption(id);
  await expect(dialog).toContainText("读取失败");
  await button(page, "选择整池").click();
  await dialog.getByLabel("每人申请额").fill("11");
  await expect(button(page, "预览放宽")).toBeDisabled();
  await button(page, "重读池储备").click();
  await expect(reserve).toBeVisible();
  await expect(dialog).not.toContainText("读取失败");
  await expect(button(page, "预览放宽")).toBeEnabled();
});

test("余额详情和调整记录中断只提示读取失败", async ({ page }) => {
  await prepareBrowserWeeklyWallet(page);
  await page.goto(app.origin + "/console/balances");
  const participant = page.getByText(member, { exact: true }).first();
  await expect(participant).toBeVisible();
  await page.route(app.origin + "/api/v1/wallets/get", route => route.abort("failed"), { times: 1 });
  await participant.click();
  const main = page.getByRole("main");
  await expect.soft(main).toContainText("读取失败", { timeout: 2500 });
  await expect.soft(main).not.toContainText("核对原操作", { timeout: 500 });
  await page.route(app.origin + "/api/v1/wallet-applications/list", route => route.abort("failed"));
  await tab(page, "调整记录").click();
  await expect(main.getByRole("table")).toContainText("读取失败");
  await expect(main).not.toContainText("核对原操作");
});

test("recorded usage reaches the browser within budget at production fixture size", async ({ page }, info) => {
  test.skip(process.env.SUB_POOL_E2E_PERFORMANCE !== "1", "requires the seven million fact fixture");
  test.setTimeout(15 * 60_000);
  await firstLogin(page);
  const session = (await page.context().cookies(app.origin)).find(cookie => cookie.name === "sub_pool_dev_session");
  expect(session).toBeDefined();
  if (!session) throw new Error("Missing isolated Playwright session");

  const day = new Date(Date.now() - 2 * 86_400_000).toISOString().slice(0, 10);
  await app.seedRecordedUsage(session.value, day);
  await page.clock.setFixedTime(new Date(`${day}T00:15:00Z`));

  const samples: { label: string; ready_ms: number; requests: number; request_ms: number; go_ms: number | null; bytes: number; decode_ms: number; validate_ms: number; encode_ms: number }[] = [];
  const detailSamples: { label: string; ready_ms: number; requests: number }[] = [];
  const recorded = "/api/v1/participants/usage/recorded";
  const requests: Request[] = [];
  const collect = (request: Request) => {
    const path = new URL(request.url()).pathname;
    if (path.startsWith("/api/v1/participants/usage/") || path.startsWith("/api/v1/usage/")) requests.push(request);
  };
  const waitRecorded = () => page.waitForResponse(value => value.url().endsWith(recorded) && value.request().method() === "POST");
  const getUsage = async (label: string, action: () => Promise<unknown>) => {
    const before = requests.length;
    const response = waitRecorded();
    const started = performance.now();
    const [read] = await Promise.all([response, action()]);
    expect(read.status(), read.ok() ? label : `${label} ${await read.text()}`).toBe(200);
    await page.getByText("6899980", { exact: true }).waitFor({ state: "visible" });
    await page.getByRole("img", { name: "趋势图" }).waitFor({ state: "visible" });
    const ready = performance.now() - started;
    const body = await read.text();
    const beforeDecode = performance.now(), payload: unknown = JSON.parse(body), afterDecode = performance.now();
    const result = participantsOutputs.recorded.parse(payload), afterValidate = performance.now();
    const bytes = Buffer.byteLength(JSON.stringify(result)), afterEncode = performance.now();
    expect(result.view?.summary.request_count).toBe("6899980");
    expect(result.view?.records).toHaveLength(100);
    expect(result.participant_breakdown).toHaveLength(50);
    const timing = read.request().timing();
    const id = read.headers()["x-request-id"];
    const goLine = id && app.logs().split("\n").findLast(line => line.includes('"msg":"http request"') && line.includes(`"request_id":"${id}"`));
    const goDuration = goLine ? /"duration_ms":(\d+)/.exec(goLine)?.[1] : undefined;
    samples.push({ label, ready_ms: Math.round(ready), requests: requests.length - before, request_ms: timing.responseEnd,
      go_ms: goDuration === undefined ? null : Number(goDuration), bytes,
      decode_ms: afterDecode - beforeDecode, validate_ms: afterValidate - afterDecode, encode_ms: afterEncode - afterValidate });
    return result;
  };
  page.on("request", collect);
  try {
    await getUsage("UTC default 14 days", () => page.goto(app.origin + "/console/usage", { waitUntil: "domcontentloaded" }));
    await getUsage("UTC 7 days", () => page.getByText("7 天", { exact: true }).click());
    await getUsage("UTC 14 days", () => page.getByText("14 天", { exact: true }).click());
    const settings = await json<{ revision: string }>(await page.request.get(app.origin + "/api/v1/settings"));
    await json(await page.request.post(app.origin + "/api/v1/settings/update", {
      headers: { Origin: app.origin }, data: { revision: settings.revision, timezone: "Asia/Taipei" },
    }));
    await getUsage("Asia/Taipei default 14 days", () => page.reload({ waitUntil: "domcontentloaded" }));
    const first = await getUsage("Asia/Taipei 7 days", () => page.getByText("7 天", { exact: true }).click());
    const firstView = first.view;
    if (!firstView?.next_after || !firstView.records[0]) throw new Error("Missing first detail page or cursor");
    const detailRows = page.getByRole("main").locator("tbody time");
    const factTitle = (id: string) => new RegExp(`日志 #${id}(?: · |$)`);
    const firstTitle = factTitle(firstView.records[0].fact.id);

    const beforeTab = requests.length, tabStarted = performance.now();
    await tab(page, "费用明细").click();
    await expect(detailRows).toHaveCount(100);
    await expect(detailRows.first()).toBeVisible();
    await expect(detailRows.first()).toHaveAttribute("title", firstTitle);
    detailSamples.push({ label: "detail tab", ready_ms: Math.round(performance.now() - tabStarted), requests: requests.length - beforeTab });

    const beforePage = requests.length, response = waitRecorded(), pageStarted = performance.now();
    const [read] = await Promise.all([response, button(page, "下一页").click()]);
    await expect(detailRows.first()).not.toHaveAttribute("title", firstTitle);
    await expect(detailRows).toHaveCount(100);
    await expect(detailRows.first()).toBeVisible();
    detailSamples.push({ label: "detail continuation", ready_ms: Math.round(performance.now() - pageStarted), requests: requests.length - beforePage });

    const second = participantsOutputs.recorded.parse(await json<unknown>(read));
    const secondFact = second.view?.records[0];
    if (!secondFact) throw new Error("Missing second detail page");
    await expect(detailRows.first()).toHaveAttribute("title", factTitle(secondFact.fact.id));
    expect(read.request().postDataJSON()).toMatchObject({ after: firstView.next_after, basis: first.basis });
    expect(second.basis).toBe(first.basis);
    expect(second.view?.summary).toEqual(firstView.summary);
    const firstKeys = new Set(firstView.records.map(row => `${row.capture_id}.${row.fact.id}`));
    expect(second.view?.records.some(row => firstKeys.has(`${row.capture_id}.${row.fact.id}`))).toBe(false);
    expect(detailSamples.map(sample => sample.requests)).toEqual([0, 1]);
  } finally {
    page.off("request", collect);
    console.log("Recorded usage timings %s", JSON.stringify(samples));
    await info.attach("recorded usage timings", { body: JSON.stringify(samples, null, 2), contentType: "application/json" });
    await info.attach("recorded usage detail timings", { body: JSON.stringify(detailSamples, null, 2), contentType: "application/json" });
  }
  for (const sample of samples) {
    expect(sample.requests, sample.label).toBeGreaterThanOrEqual(1);
    expect(sample.requests, sample.label).toBeLessThanOrEqual(2);
    expect(sample.ready_ms, sample.label).toBeLessThanOrEqual(1000);
  }
});

test("setup, usage, attribution, wallets, access and console navigation", async ({ page, browser }) => {
  const errors: string[] = [];
  watchErrors(page, errors);
  const readerContext = await browser.newContext({ timezoneId: "UTC" });
  const reader = await readerContext.newPage();
  watchErrors(reader, errors);
  const open = (path: string) => page.goto(app.origin + path);

  try {
    await test.step("AC1 first login and password change", async () => {
      await firstLogin(page);
      await expect(page.getByText("保存时区", { exact: true })).toBeVisible();
      await open("/console/estimates");
      await expect(page.getByText("暂无账号", { exact: true })).toBeVisible();
      await page.getByRole("link", { name: "去连接", exact: true }).click();
      await expect(page).toHaveURL(app.origin + "/console/connection");
    });

    await test.step("AC2 connection, account adoption and scheduled observation", async () => {
      const backgroundPath = "**/api/v1/monitoring/background";
      let release!: () => void;
      const waiting = new Promise<void>(resolve => { release = resolve; });
      await page.route(backgroundPath, async route => { await waiting; await route.continue(); }, { times: 1 });
      try {
        await open("/console/connection");
        await expect(tab(page, "采集设置")).toBeDisabled({ timeout: 3_000 });
      } finally {
        release();
      }
      await expect(tab(page, "采集设置")).toBeEnabled();
      await tab(page, "系统设置").press("Enter");
      await expect(tab(page, "系统设置")).toHaveAttribute("aria-selected", "true");
      await tab(page, "Sub2API 连接").click();
      await page.getByLabel(/服务地址/).fill(app.fixtureOrigin);
      await page.getByPlaceholder("输入管理凭据").fill(fixtureKey);
      await button(page, "保存").click();
      await expect(page.getByText("已配置", { exact: true })).toBeVisible();
      await button(page, "重读").click();
      const [tested] = await Promise.all([
        page.waitForResponse(response => response.url().endsWith("/api/v1/connection/test") && response.request().method() === "POST"),
        button(page, "测试连接").click(),
      ]);
      expect(tested.status()).toBe(200);
      expect(await tested.json()).toMatchObject({ version: "0.2.24", run_mode: "standard", saved: true });
      await expect(page.getByRole("listitem").filter({ hasText: /部署版本.*0\.2\.24/ })).toBeVisible();
      await expect(page.getByText(/版本.*未经验证/)).toHaveCount(0);
      await test.step("F-9 capability table discloses technical evidence only on demand", async () => {
        await tab(page, "能力检查").click();
        const table = page.getByRole("table");
        await expect(table.getByRole("columnheader")).toHaveText(["能力", "状态", "说明"]);
        for (const id of ["health", "version.read", "run_mode"]) {
          await expect(table.getByText(id, { exact: true })).toBeHidden();
        }
        const service = table.getByRole("row").filter({ hasText: "服务可达" });
        await expect(service.getByRole("cell", { name: "读取已验证", exact: true })).toBeVisible();
        const details = service.locator("summary");
        const id = service.getByText("health", { exact: true });
        const http = service.getByText(/HTTP 200/);
        await expect(http).toBeHidden();
        await expect(details).toHaveText("详情");
        await details.press("Enter");
        await expect(id).toBeVisible();
        await expect(http).toBeVisible();
        await details.press("Enter");
        await expect(id).toBeHidden();

        const viewport = page.viewportSize();
        await page.setViewportSize({ width: 390, height: 844 });
        await details.click();
        await expect(id).toBeVisible();
        expect(await page.evaluate(() => document.documentElement.scrollWidth)).toBeLessThanOrEqual(390);
        await details.click();
        await expect(id).toBeHidden();
        if (viewport) await page.setViewportSize(viewport);
      });
      await setSchedule(page, false);
      await tab(page, "账号纳管").click();
      await button(page, "纳管").click();
      const dialog = page.getByRole("dialog");
      await dialog.getByRole("textbox").fill(account);
      const adopt = dialog.getByRole("button", { name: "纳管", exact: true });
      await test.step("纳管检查繁忙时拦截连点，保留名称并允许重试", async () => {
        const path = "**/api/v1/accounts/adopt";
        let calls = 0, release!: () => void;
        const waiting = new Promise<void>(resolve => { release = resolve; });
        await page.route(path, async route => {
          calls++;
          await waiting;
          await route.fulfill({ json: {
            account: null, connection_revision: route.request().postDataJSON().connection_revision,
            read: { id: "accounts.read", state: "failed", reason: "UPSTREAM_BUDGET_UNAVAILABLE", http_status: null, latency_ms: null },
          } });
        });
        try {
          await adopt.dblclick();
          await expect(adopt).toBeDisabled();
          release();
          await expect(dialog).toContainText("暂时无法检查请求限额");
          await expect(dialog.getByRole("textbox")).toHaveValue(account);
          await expect(adopt).toBeEnabled();
          expect(calls).toBe(1);
        } finally {
          release();
          await page.unroute(path);
        }
      });
      await adopt.press("Enter");
      await expect(dialog).toBeHidden();
      await expect(page.getByRole("switch", { name: account + "的本地监控" })).toHaveAttribute("aria-checked", "true");
      await test.step("首次纳管默认启用并呈现后台任务真实状态", async () => {
        const background = async () => json<MonitoringBackground>(await page.request.get(app.origin + "/api/v1/monitoring/background"));
        await expect.poll(async () => {
          const current = await background();
          return {
            config: current.config, notice: current.notice,
            collection: current.tasks.collection.last_run_at !== null,
            usage: current.tasks.usage.last_run_at !== null,
          };
        }, { timeout: 30_000 }).toMatchObject({
          config: { enabled: true, usage_enabled: true, interval_seconds: 60, usage_interval_seconds: 60 },
          notice: "defaults_enabled", collection: true, usage: true,
        });
        await tab(page, "采集设置").click();
        await expect(page.getByRole("switch", { name: "定时采集", exact: true })).toHaveAttribute("aria-checked", "true");
        await expect(page.getByRole("switch", { name: /^定时采集用量/ })).toHaveAttribute("aria-checked", "true");
        const table = page.getByRole("table").filter({ has: page.getByRole("columnheader", { name: "最近运行" }) });
        await expect(table.getByRole("columnheader")).toHaveText(["任务", "最近运行", "下次计划", "最近错误"]);
        for (const name of ["采集", "用量", "钱包采样", "估算", "发放"]) {
          await expect(table.getByRole("cell", { name, exact: true })).toBeVisible();
        }
        const banner = page.getByText(/首次纳管后已开启定时采集与用量采集/);
        await expect(banner).toBeVisible();
        const frequency = page.getByLabel("常规频率（分钟）");
        await expect(frequency).toHaveValue("1");
        await frequency.fill("2.5");
        await button(page, "预览一分钟方案").click();
        await expect(button(page, "应用并保存")).toBeVisible();
        await button(page, "取消").click();
        await expect(frequency).toHaveValue("2.5");
        expect((await background()).config.interval_seconds).toBe(60);
        const viewport = page.viewportSize();
        await page.setViewportSize({ width: 390, height: 844 });
        expect(await page.evaluate(() => document.documentElement.scrollWidth)).toBeLessThanOrEqual(390);
        if (viewport) await page.setViewportSize(viewport);
        await button(page, "知道了").click();
        await expect(banner).toBeHidden();
        expect((await background()).notice).toBeNull();
        await button(page, "保存").click();
        await expect.poll(async () => (await background()).config.interval_seconds).toBe(150);
        await button(page, "预览一分钟方案").click();
        await button(page, "应用并保存").click();
        await expect.poll(async () => (await background()).config).toMatchObject({ interval_seconds: 60, usage_interval_seconds: 60 });
        await button(page, "重读").click();
        await expect(button(page, "保存")).toBeEnabled();
        await expect(banner).toBeHidden();
      });
      await setSchedule(page, true);
      await expect(async () => {
        await open("/console/observations");
        await expect(row(page, account).getByRole("cell", { name: "25%", exact: true }).first()).toBeVisible({ timeout: 2500 });
      }).toPass({ timeout: 30_000 });
    });

    await test.step("F-16 navigation follows current source grants and offers opening conditions", async () => {
      const nav = page.getByRole("navigation", { name: "主导航", exact: true });
      const features = [
        { label: "分组计价", grant: "计价" },
        { label: "账号暂停", grant: "调度" },
      ];
      const featureLink = (label: string) => nav.getByRole("link", { name: label, exact: true });
      await open("/console");
      for (const feature of features) {
        const link = featureLink(feature.label);
        await expect(link).toHaveAccessibleDescription("未开放");
        await link.click();
        await expect(page.getByRole("heading", { name: "开放条件", exact: true })).toBeVisible();
        await expect(page.getByText("在能力检查开启" + feature.grant + "授权。", { exact: true })).toBeVisible();
      }
      await page.getByRole("link", { name: "去连接", exact: true }).click();
      await expect(button(page, "测试连接")).toBeEnabled();
      await tab(page, "能力检查").click();
      for (const feature of features) {
        const link = featureLink(feature.label);
        await button(page, "开启" + feature.grant + "授权").click();
        const dialog = page.getByRole("dialog");
        await dialog.getByLabel("本人密码", { exact: true }).fill(app.adminPassword);
        await dialog.getByRole("button", { name: "确认开启", exact: true }).click();
        await expect(dialog).toBeHidden();
        await expect(link).toHaveText(feature.label);
        const other = features.find(item => item !== feature);
        if (other) await expect(featureLink(other.label)).toHaveAccessibleDescription("未开放");
        await button(page, "撤销" + feature.grant + "授权").click();
        await dialog.getByLabel("本人密码", { exact: true }).fill(app.adminPassword);
        await dialog.getByRole("button", { name: "确认撤销", exact: true }).click();
        await expect(dialog).toBeHidden();
        await expect(link).toHaveAccessibleDescription("未开放");
      }
      const viewport = page.viewportSize();
      await page.setViewportSize({ width: 390, height: 844 });
      await button(page, "打开菜单").click();
      for (const feature of features) await expect(featureLink(feature.label)).toHaveAccessibleDescription("未开放");
      await featureLink("账号暂停").click();
      await expect(page.getByRole("heading", { name: "开放条件", exact: true })).toBeVisible();
      expect(await page.evaluate(() => document.documentElement.scrollWidth)).toBeLessThanOrEqual(390);
      if (viewport) await page.setViewportSize(viewport);
    });

    await test.step("F-E1 an uncertain grant reply keeps the warning and rereads without replay", async () => {
      await open("/console/connection");
      await expect(button(page, "测试连接")).toBeEnabled();
      await tab(page, "能力检查").click();
      const updatePath = "**/api/v1/connection/write-grants/update";
      let writes = 0, receivedStatus = 0;
      await page.route(updatePath, async route => {
        writes++;
        const response = await route.fetch();
        receivedStatus = response.status();
        await route.fulfill({ response, json: {} });
      });
      const dialog = page.getByRole("dialog");
      try {
        await button(page, "开启计价授权").click();
        await dialog.getByLabel("本人密码", { exact: true }).fill(app.adminPassword);
        await dialog.getByRole("button", { name: "确认开启", exact: true }).click();
        await expect(dialog).toBeHidden();
        await expect(page.getByText(/结果待核对/)).toBeVisible();
        await expect(button(page, "撤销计价授权")).toBeEnabled();
        expect(receivedStatus).toBe(200);
        expect(writes).toBe(1);
      } finally {
        await page.unroute(updatePath);
      }
      await button(page, "撤销计价授权").click();
      await dialog.getByLabel("本人密码", { exact: true }).fill(app.adminPassword);
      await dialog.getByRole("button", { name: "确认撤销", exact: true }).click();
      await expect(dialog).toBeHidden();
      await expect(button(page, "开启计价授权")).toBeEnabled();
    });

    await test.step("AC3 collect a closed day and display the two usage entries", async () => {
      const history = await fixtureRead<{ data: { items: { id: number; created_at: string }[] } }>("usage?account_id=1");
      expect(history.data.items.map(item => item.id).sort()).toEqual([1, 2]);
      await open("/console/pools");
      await collectDay(page, history.data.items[0].created_at);
      await expect(page.getByRole("listitem").filter({ hasText: /采集完成 · 2 \/ 2 条/ })).toBeVisible();
      await open("/console/usage");
      await tab(page, "费用明细").click();
      for (const id of [1, 2]) {
        const entry = page.getByRole("row").filter({ has: page.locator("time[title*='日志 #" + id + "']") });
        await expect(entry.getByRole("cell", { name: /^0\.10?$/ })).toBeVisible();
        await expect(entry.getByRole("cell", { name: /^0\.20?$/ })).toBeVisible();
      }
    });

    await test.step("unknown charge status is accessible by mouse, keyboard and touch", async () => {
      const unknownCharge = (target: Page) => target.getByRole("row").nth(1).getByRole("cell").last().getByRole("button", { name: "未知" });
      const unknown = unknownCharge(page);
      await expect(unknown).toHaveAccessibleDescription("日志缺少扣费确认");
      const hint = page.locator(`[id=${JSON.stringify(await unknown.getAttribute("aria-describedby"))}]`);
      await unknown.hover();
      await expect(hint).toHaveClass(/\bfixed\b/);
      await page.mouse.move(0, 0);
      await expect(hint).toHaveClass("sr-only");
      await unknown.focus();
      await expect(hint).toHaveClass(/\bfixed\b/);
      await unknown.press("Escape");
      await expect(hint).toHaveClass("sr-only");
      await unknown.press("Enter");
      await expect(hint).toHaveClass(/\bfixed\b/);

      const touch = await browser.newContext({
        storageState: await page.context().storageState(), viewport: { width: 390, height: 844 }, hasTouch: true, isMobile: true, timezoneId: "UTC",
      });
      try {
        const phone = await touch.newPage();
        await phone.goto(app.origin + "/console/usage");
        await tab(phone, "费用明细").tap();
        const trigger = unknownCharge(phone);
        await trigger.tap();
        const tip = phone.locator(`[id=${JSON.stringify(await trigger.getAttribute("aria-describedby"))}]`);
        await expect(tip).toHaveClass(/\bfixed\b/);
        const bounds = await tip.boundingBox();
        expect(bounds).not.toBeNull();
        expect(bounds!.x).toBeGreaterThanOrEqual(0);
        expect(bounds!.x + bounds!.width).toBeLessThanOrEqual(390);
        await phone.getByRole("heading", { name: "用量与费用" }).tap();
        await expect(tip).toHaveClass("sr-only");
      } finally { await touch.close(); }
    });

    await test.step("AC4 bind a participant, record pool shares and attribute new usage", async () => {
      await open("/console/pools");
      await tab(page, "参与者").click();
      await memberForm(page, member, "fixture@example.invalid");
      await memberForm(page, otherMember, "second@example.invalid");
      await tab(page, "额度池与份额").click();
      await button(page, "新建额度池").click();
      const dialog = page.getByRole("dialog");
      await dialog.getByLabel("池名称", { exact: true }).fill(pool);
      await dialog.getByRole("checkbox", { name: /^Browser account · 1$/ }).check();
      await dialog.getByRole("spinbutton", { name: member + " 份额" }).fill("100");
      const [saved] = await Promise.all([
        page.waitForResponse(response => response.url().endsWith("/api/v1/pools/create") && response.request().method() === "POST"),
        button(page, "创建额度池").click(),
      ]);
      expect(saved.status()).toBe(200);
      const contract = await saved.json() as { effective_at: string; participants: { name: string; share_percent: string }[] };
      expect(contract.participants).toEqual(expect.arrayContaining([expect.objectContaining({ name: member, share_percent: "100" })]));
      await expect(dialog).toBeHidden();
      await tab(page, "分配依据历史").click();
      await expect(row(page, pool)).toContainText(member + " 100%");
      const at = await app.recordUsage();
      expect(Date.parse(at)).toBeGreaterThanOrEqual(Date.parse(contract.effective_at));
      const range = await collectDay(page, at);
      await expect(row(page, member).getByRole("cell", { name: /^0\.10?$/ }).first()).toBeVisible({ timeout: 30_000 });

      const accountId = await page.getByLabel("消费账号").inputValue();
      const recorded = await json<{ view: { records: { fact: { id: string; created_at: string }; attribution: { participant_name: string; basis: string } }[] } | null }>(
        await page.request.post(app.origin + "/api/v1/participants/usage/recorded", {
          headers: { origin: app.origin },
          data: { ...range, account_ids: [accountId], participant_id: "", after: "0", limit: 100, grain: "day", model: "", api_key_id: "", basis: "" },
        }),
      );
      const fact = recorded.view?.records.find(item => item.fact.id === "3");
      expect(fact?.attribution).toMatchObject({ participant_name: member, basis: "local_binding_at_log_time" });
      expect(Date.parse(fact!.fact.created_at)).toBeGreaterThanOrEqual(Date.parse(contract.effective_at));
    });

    await test.step("AC5 read balance, authorize wallet writes and confirm one adjustment", async () => {
      await open("/console/balances");
      const wallet = row(page, member);
      const status = page.getByRole("status", { name: "余额调整状态" });
      await expect(wallet.getByRole("cell", { name: /^100(?:\.00?)?$/ })).toBeVisible();
      const grants = await json<{ grants: Array<{ capability: string; grant: object | null }> }>(
        await page.request.get(app.origin + "/api/v1/connection/write-grants"),
      );
      expect(grants.grants.find(item => item.capability === "wallet")?.grant).toBeNull();
      await expect(page.getByRole("main").getByRole("checkbox")).toHaveCount(0);
      await wallet.getByText(member, { exact: true }).click();
      await expect(page.getByRole("region",{name:"额度组成"}).getByText(pool+" · "+account)).toBeVisible();
      const [refreshed] = await Promise.all([
        page.waitForResponse(response => response.url().endsWith("/api/v1/wallets/refresh")),
        button(page, "刷新钱包读数").click(),
      ]);
      expect(refreshed.status()).toBe(200);
      await expect(wallet.getByRole("cell", { name: /^100(?:\.00?)?$/ })).toBeVisible();
      await expect(wallet.getByRole("cell", { name: /^0(?:\.0+)?$/ })).toBeVisible();
      await expect(wallet.locator("time")).toHaveAttribute("title", /本地消费来源资料不足/);

      await open("/console/connection");
      await expect(button(page, "测试连接")).toBeEnabled();
      await tab(page, "能力检查").click();
      await button(page, "开启钱包授权").click();
      await page.getByLabel("本人密码", { exact: true }).fill(app.adminPassword);
      await button(page, "确认开启").click();
      await expect(button(page, "撤销钱包授权")).toBeVisible();

      await open("/console/balances");
      await expect(status).toHaveText("可发起");
      await expect(page.getByText("暂不可写入 · 余额调整", { exact: true })).toHaveCount(0);
      await wallet.getByTitle("对当前 Sub2API 用户提交原生余额调整").click();
      const dialog = page.getByRole("dialog");
      await expect(dialog.getByText(/调整该用户钱包.*调整记录/)).toBeVisible();
      await dialog.getByLabel(/^增减额/).fill("1.251");
      await expect(dialog.getByRole("alert")).toHaveText("请将增减额改为最多两位小数。");
      await dialog.getByRole("checkbox", { name: "确认金额及用户" }).check();
      await expect(button(page, "确认调整")).toBeDisabled();
      await dialog.getByLabel(/^增减额/).fill("1.25");
      await expect(dialog.getByText("本次调整 1.25", { exact: true })).toBeVisible();
      await dialog.getByRole("checkbox", { name: "确认金额及用户" }).check();
      await button(page, "确认调整").click();
      await expect(dialog.getByText(/已确认流水 #1及余额/)).toBeVisible();
      await expect(dialog.getByText("101.25", { exact: true })).toBeVisible();
      const ledger = await fixtureRead<{ data: { total: number; items: { value: number }[] } }>("users/21/balance-history?page=1&page_size=10");
      expect(ledger.data.total).toBe(1);
      expect(ledger.data.items[0].value).toBe(1.25);
    });

    await test.step("weekly recommendation, cycle review, and original reclaim evidence", async () => {
      await open("/console/balances");
      const wallet = row(page, member), dialog = page.getByRole("dialog");
      const path = /\/api\/v1\/pools\/(?:get|weekly-wallet(?:\/(?:apply|configure|resolve-cycle|recommendation(?:\/recalculate)?))?)$/;
      const poolID = Buffer.alloc(16, 1).toString("base64url"), accountID = Buffer.alloc(16, 2).toString("base64url"), signed = "a".repeat(64);
      const period = new Date(Date.now() + 3600000).toISOString();
      const start = new Date(Date.now() - 3600000).toISOString();
      const plan = { gross: "125", spent: "5", opening_debt: "0", debt: "0", balance_before: "101.25",
        target: "120", contract_id: "1", estimate_id: "1", share_percent: "100" };
      const contribution = { pool_id: poolID, account_id: accountID, name: account, phase: "settlement",
        period_start: start, period_end: period, contract_id: "1", estimate_id: "1", share_percent: "100",
        gross: "18.75", prior_issued: "0", amount: "18.75", debt: "0", tail: "0", offsets: [],
        usage: { observed_at: start, rows: 10, unattributed_rows: 0, cost_issue_rows: 0 } };
      const issuance = { amount: "18.75", outstanding_debt: "0", balance: "101.25", frozen: "0", contributions: [contribution] };
      const requests: string[] = [], applications: unknown[] = [];
      const cycle = { pool_id: poolID, account_id: accountID, period_start: start, period_end: period };
      const oldStart = "2026-12-02T10:18:00Z", oldEnd = "2026-12-09T10:18:00Z";
      const currentStart = "2026-12-03T07:27:31Z", currentEnd = "2026-12-10T07:27:31Z";
      const cycleBasis = "b".repeat(64);
      const reviewedIssuance = { ...issuance, amount: "365.7", contributions: [{
        ...contribution, period_start: currentStart, period_end: currentEnd, anchor_end: oldEnd,
        cycle_resolution: cycleBasis, share_percent: "50", gross: "681.37",
        prior_issued: "315.67", advance_origin: "issuance:13:0", amount: "365.7",
      }] };
      const conflict = () => ({
        previous: { ...cycle, period_start: oldStart, period_end: oldEnd },
        current: { ...cycle, period_start: currentStart, period_end: currentEnd },
        previous_origin: "issuance:13:0", participant_id: memberID, basis: cycleBasis,
        previous_observation: { observation_id: "7", source_at: "2026-12-02T10:19:00Z", used_percent: "0" },
        current_observation: { observation_id: "8", source_at: "2026-12-05T08:47:40Z", used_percent: "28" },
      });
      const reclaimReceipt = (id: string, before: string, recovered: string, amount: string, target: string) => ({
        id, phase: "reclaim", period_end: period, recorded_at: period, name: member, participant_id: memberID,
        application_id: id, state: "applied",
        issuance: { balance: before, frozen: "0", amount: "0", outstanding_debt: "0", contributions: [], delta: "-" + amount, target,
          reclaim: { balance_before: before, protected: "0", usage_cutoff: period, amount, cycles: [], pools: [poolID], conservative: false,
            credits: [{ origin: "issuance:13:0", cycle, issued: "50", spent: "14.39", recovered,
              limit: recovered === "0" ? "35.61" : "15.61", captures: ["2026-12-09:capture:5"], complete: true }],
            recoveries: [{ origin: "issuance:13:0", cycle, amount }] },
        },
      });
      let waiting = true, queued = false, basis: string | null = null, memberID = "";
      let pendingReview = false, reviewed = false;
      const queueRecalculation = async () => {
        // The dialog shows the local queue flag before its first read-back reaches the fixture.
        const pending = page.waitForResponse(r => queued && r.url().endsWith("/weekly-wallet/recommendation"));
        await button(page, "重新计算").click();
        expect(await json(await pending)).toMatchObject({ recalculation_queued: true });
        await expect(dialog.getByText("重算已排队。")).toBeVisible();
      };
      await page.route(path, async route => {
        const action = new URL(route.request().url()).pathname.split("/").at(-1);
        if (!action) throw new Error("Missing weekly wallet action");
        if (action === "get") {
          await route.fulfill({ json: {
            id: "1", pool_id: poolID, revision: "1", name: pool, enabled: true, source_id: poolID, connection_revision: "1",
            effective_at: period, ended_at: null, current_revision: "1", is_current: true, source_current: true, visibility: "all_members",
            accounts: [{ id: accountID, revision: "1", name: account, source_id: poolID, upstream_id: "1", identity_current: true }],
            participants: [], unallocated_percent: "100",
          } });
          return;
        }
        requests.push(action);
        if (action === "recommendation") {
          memberID = route.request().postDataJSON().id;
          const state = pendingReview ? "cycle_conflict" : waiting ? "waiting_estimate" : applications.length ? "settled" : "ready";
          const reference = waiting || pendingReview ? { amount: pendingReview ? "681.37" : "80", accounts: [{
            pool_id: poolID, account_id: accountID, name: account, share_percent: "40",
            amount: pendingReview ? "681.37" : "80", basis_at: pendingReview ? conflict().current_observation.source_at : "2026-11-25T03:36:55Z",
            used_percent: pendingReview ? "28" : "56", samples: pendingReview ? 3 : 2, reason: pendingReview ? "ready" : "collecting_samples",
          }] } : undefined;
          const proposal = state === "ready"
            ? reviewed ? { basis, period_end: currentEnd, delta: "365.7", issuance: reviewedIssuance }
              : { basis, period_end: period, delta: "18.75", ...(basis ? { issuance } : { plan }) }
            : null;
          await route.fulfill({ json: { participant_id: memberID, pool: { id: poolID, name: pool }, state, recalculation_queued: queued,
            reference, proposal, issues: pendingReview ? [{ pool_id: poolID, account_id: accountID, reason: "cycle_conflict", cycle_conflict: conflict() }] : undefined } });
        } else if (action === "recalculate") {
          expect(route.request().postDataJSON()).toEqual({ id: memberID });
          queued = true;
          await route.fulfill({ json: { participant_id: memberID, requested_at: new Date().toISOString() } });
        } else if (action === "apply") {
          applications.push(route.request().postDataJSON());
          await route.fulfill({ json: { id: "1", participant_id: memberID, name: member, phase: "settlement",
            period_end: currentEnd, recorded_at: new Date().toISOString(), application_id: "1", state: "applied",
            issuance: { ...reviewedIssuance, contributions: [{ ...reviewedIssuance.contributions[0], estimate_id: "2", usage: { ...contribution.usage, rows: 11 } }] } } });
        } else if (action === "weekly-wallet") {
          await route.fulfill({ json: { pool_id: poolID, pool_revision: "1", revision: "1", enabled: false, auto_allocate: false,
            state: "disabled", entries: [], cycle_conflicts: pendingReview ? [conflict()] : undefined,
            issuances: reviewed ? [reclaimReceipt("15", "415.61", "20", "15.61", "400"), reclaimReceipt("14", "435.61", "0", "20", "415.61")] : undefined } });
        } else if (action === "resolve-cycle") {
          const input = { pool_id: poolID, account_id: accountID, participant_id: memberID, decision: "same_cycle", basis: cycleBasis };
          expect(route.request().postDataJSON()).toEqual(input);
          pendingReview = false;
          reviewed = true;
          await route.fulfill({ json: input });
        } else {
          await route.abort();
        }
      });
      try {
        await wallet.getByRole("button", { name: "周额度建议", exact: true }).click();
        await expect(dialog.getByRole("columnheader", { name: "参考周额度" })).toBeVisible();
        await expect(dialog.getByRole("cell", { name: "80.00", exact: true })).toBeVisible();
        await expect(dialog.getByRole("cell", { name: "2/3", exact: true })).toBeVisible();
        await expect(dialog.locator('time[datetime="2026-11-25T03:36:55Z"]')).toBeVisible();
        await expect(dialog.getByText("样本不足")).toBeVisible();
        await expect(button(page, "应用建议余额")).toHaveCount(0);
        await queueRecalculation();
        await expect(dialog.getByRole("columnheader", { name: "参考周额度" })).toBeVisible();
        await expect(button(page, "重新计算")).toBeDisabled();
        waiting = false;
        queued = false;
        await button(page, "读取结果").click();
        await expect(dialog.getByText(/余额 101\.25 → 120/)).toBeVisible();
        await expect(dialog.getByRole("columnheader", { name: "参考周额度" })).toHaveCount(0);
        await expect(button(page, "应用建议余额")).toHaveCount(0);
        await expect(button(page, "保存设置")).toHaveCount(0);
        expect(requests).toEqual(["recommendation", "recalculate", "recommendation", "recommendation"]);
        await dialog.getByRole("button", { name: "关闭", exact: true }).click();

        pendingReview = true;
        await wallet.getByRole("button", { name: "周额度建议", exact: true }).click();
        await expect(dialog.getByText(/账本周期/)).toBeVisible();
        await expect(dialog.locator(`time[datetime="${oldEnd}"]`)).toBeVisible();
        await expect(dialog.locator(`time[datetime="${currentEnd}"]`)).toBeVisible();
        await expect(dialog.getByRole("cell", { name: "681.37", exact: true })).toBeVisible();
        await expect(dialog.getByText("已达标", { exact: true })).toBeVisible();
        await expect(button(page, "确认发放")).toHaveCount(0);
        await dialog.getByRole("button", { name: "关闭", exact: true }).click();
        await tab(page, "自动调整").click();
        await wallet.getByRole("button", { name: "周额度设置", exact: true }).click();
        await expect(button(page, "确认独立重置")).toBeDisabled();
        await button(page, "确认同一周期").click();
        await expect(dialog.getByText(/已保存周期核对/)).toBeVisible();
        await expect(button(page, "确认同一周期")).toHaveCount(0);
        await dialog.getByRole("button", { name: "关闭", exact: true }).click();

        await open("/console/balances");
        basis = signed;
        await wallet.getByText(member, { exact: true }).click();
        await dialog.getByRole("button", { name: "周额度建议", exact: true }).click();
        await queueRecalculation();
        queued = false;
        await button(page, "读取结果").click();
        const apply = button(page, "确认发放");
        await expect(apply).toBeDisabled();
        await expect(dialog.getByText(/本次发放 365\.70/)).toBeVisible();
        await dialog.getByRole("checkbox", { name: "确认专用钱包" }).check();
        await apply.click();
        await expect(dialog.getByText(/正式结算已确认/)).toBeVisible();
        expect(applications).toEqual([{ pool_id: poolID, participant_id: memberID, basis: signed }]);
        expect(requests.filter(action => action === "resolve-cycle")).toHaveLength(1);
        await dialog.getByRole("button", { name: "关闭", exact: true }).click();

        await tab(page, "自动调整").click();
        await wallet.getByRole("button", { name: "周额度设置", exact: true }).click();
        await expect(dialog.getByRole("checkbox", { name: "开启半额预发", exact: true })).not.toBeChecked();
        await expect(button(page, "保存设置")).toBeEnabled();
        await expect(apply).toHaveCount(0);
        expect(requests.at(-1)).toBe("weekly-wallet");
        expect(requests).not.toContain("configure");
        for (const [id, recovered, amount] of [["14", "0.00", "20.00"], ["15", "20.00", "15.61"]]) {
          const entry = dialog.getByRole("row").filter({ hasText: "余额调整 #" + id });
          await entry.getByRole("button", { name: "查看分账", exact: true }).click();
          const credit = dialog.getByRole("row").filter({ hasText: "发放 #13" });
          for (const value of ["50.00", "14.39", recovered, amount]) {
            await expect(credit.getByRole("cell", { name: value, exact: true }).first()).toBeVisible();
          }
          await expect(dialog.getByText(/账目 #/)).toHaveText("账目 #" + id + " · 已确认");
        }
        await dialog.getByRole("button", { name: "关闭", exact: true }).click();
      } finally {
        await page.unroute(path);
      }
    });

    await test.step("AC6 grant a subset and verify ordinary-user data and route access", async () => {
      await open("/console/users");
      const dialog = await userForm(page, ordinary);
      await tab(page, "功能权限").click();
      await dialog.getByRole("checkbox", { name: "账号与额度", exact: true }).check();
      await dialog.getByRole("checkbox", { name: "参与者与额度池", exact: true }).check();
      await dialog.getByRole("checkbox", { name: "余额建议与调整", exact: true }).check();
      await dialog.getByRole("checkbox", { name: "分组计价", exact: true }).check();
      await dialog.getByRole("checkbox", { name: "通知", exact: true }).check();
      await tab(page, "数据范围").click();
      await dialog.getByRole("checkbox", { name: account, exact: true }).check();
      await dialog.getByRole("checkbox", { name: member, exact: true }).check();
      await dialog.getByRole("button", { name: "保存", exact: true }).click();
      await expect(dialog).toBeHidden();
      await expect(row(page, ordinary)).toBeVisible();

      const administratorReads: string[] = [];
      reader.on("request", request => {
        const path = new URL(request.url()).pathname;
        if (path === "/api/v1/connection" || path === "/api/v1/connection/write-grants") administratorReads.push(path);
      });
      await login(reader, ordinary, app.userPassword);
      await expect(reader).toHaveURL(/\/console$/);
      const nav = reader.getByRole("navigation", { name: "主导航" });
      await nav.getByRole("link", { name: "参与者与额度池", exact: true }).click();
      await tab(reader, "参与者").click();
      await expect(row(reader, member)).toBeVisible();
      await expect(row(reader, otherMember)).toHaveCount(0);
      await expect(nav.getByRole("link", { name: "连接与采集" })).toHaveCount(0);
      const pricingLink = nav.getByRole("link", { name: "分组计价", exact: true });
      await expect(pricingLink).toHaveAccessibleDescription("未开放");
      await pricingLink.click();
      await expect(reader.getByRole("heading", { name: "开放条件", exact: true })).toBeVisible();
      expect(administratorReads).toEqual([]);
      await reader.goto(app.origin + "/console/connection");
      await expect(reader.getByText("无访问权限", { exact: true })).toBeVisible();
      expect((await reader.request.get(app.origin + "/api/v1/connection")).status()).toBe(403);
    });

    await test.step("F-8 wallet details refresh after authorization changes", async () => {
      const drawer = reader.getByRole("dialog");
      const openWallet = () => row(reader, member).getByText(member, { exact: true }).click();
      await reader.goto(app.origin + "/console/balances");
      await tab(reader,"调整记录").click();
      await expect(button(reader,"历史对账")).toHaveCount(0);
      expect((await reader.request.post(app.origin+"/api/v1/wallet-applications/history", {
        headers:{origin:app.origin}, data:{participant_id:"",pool_id:"",start_at:"",end_at:"",after:"",limit:20},
      })).status()).toBe(403);
      await reader.reload();
      await openWallet();
      await expect(drawer.getByText(/最近确认 #/)).toBeVisible();
      await expect(drawer.getByRole("region",{name:"额度组成"}).getByText(pool+" · "+account)).toBeVisible();
      expect((await reader.request.post(app.origin+"/api/v1/console/operations",{headers:{origin:app.origin},data:{state:"open",limit:10,after:""}})).status()).toBe(403);
      await expect(drawer.getByText(account, { exact: true })).toHaveCount(0);
      await expect(reader.getByRole("status", { name: "余额调整状态" })).toHaveCount(0);

      await row(page, ordinary).getByRole("button", { name: "编辑", exact: true }).click();
      const editor = page.getByRole("dialog");
      await tab(page, "功能权限").click();
      await editor.getByRole("checkbox", { name: "账号与额度", exact: true }).uncheck();
      await editor.getByRole("button", { name: "保存", exact: true }).click();
      await expect(editor).toBeHidden();
      await reader.evaluate(() => window.dispatchEvent(new StorageEvent("storage", { key: "sp.auth.invalidate", newValue: "refresh:f8" })));
      await expect(drawer).toBeHidden();
      await openWallet();
      await expect(drawer.getByText(/最近确认 #/)).toBeVisible();
      await expect(drawer.getByText("暂无可见的额度来源。")).toBeVisible();
      await expect(drawer.getByText(pool+" · "+account)).toHaveCount(0);
      await expect(drawer.getByText(account, { exact: true })).toHaveCount(0);
    });

    await test.step("F-6 filter notifications by authorized names and an exact time range", async () => {
      const accountReads: string[] = [];
      reader.on("request", request => {
        if (new URL(request.url()).pathname === "/api/v1/accounts/list") accountReads.push(request.method());
      });
      await reader.goto(app.origin + "/console/notifications");
      const readerMembers = reader.getByLabel("通知参与者", { exact: true });
      await expect(readerMembers.getByRole("option", { name: member, exact: true })).toHaveCount(1);
      await expect(readerMembers.getByRole("option", { name: otherMember, exact: true })).toHaveCount(0);
      await reader.getByLabel("对象类型", { exact: true }).selectOption("account");
      await expect(reader.getByLabel("通知相关对象", { exact: true })).toBeDisabled();
      expect(accountReads).toEqual([]);

      await page.setViewportSize({ width: 1280, height: 860 });
      await open("/console/notifications");
      await tab(page, "通知记录").click();
      const kindOptions = page.getByLabel("通知类型", { exact: true }).locator("option");
      await expect(kindOptions).toHaveText(["全部", "测试邮件", "余额低", "钱包建议变化", "估算变化", "采集失败", "运营异常"]);
      const start = page.getByLabel("开始（含）", { exact: true });
      const end = page.getByLabel("结束（不含）", { exact: true });
      await expect(start).toHaveAttribute("type", "datetime-local");
      await expect(end).toHaveAttribute("type", "datetime-local");
      const tops = await Promise.all([page.getByLabel("通知类型", { exact: true }), start, end]
        .map(field => field.evaluate(element => element.getBoundingClientRect().top)));
      expect(Math.max(...tops) - Math.min(...tops)).toBeLessThanOrEqual(1);

      const [participantID] = await page.getByLabel("通知参与者", { exact: true }).selectOption({ label: member });
      await page.getByLabel("对象类型", { exact: true }).selectOption("account");
      const [accountID] = await page.getByLabel("通知相关对象", { exact: true }).selectOption({ label: account });
      await button(page, "开始（含）：高级时间设置").click();
      await button(page, "结束（不含）：高级时间设置").click();
      await expect(start).toHaveAccessibleDescription("精确 UTC · 例 2026-11-20T14:23:00Z");
      const startAt = "2026-11-23T00:00:00.123456789Z", endAt = "2026-11-24T00:00:00.987654321Z";
      await start.fill(startAt);
      const matchingRead = page.waitForResponse(response => {
        const request = response.request();
        if (!response.url().endsWith("/api/v1/notifications/list") || request.method() !== "POST") return false;
        const filter = request.postDataJSON();
        return filter?.participant_id === participantID && filter.subject_type === "account" && filter.subject_id === accountID
          && filter.start_at === startAt && filter.end_at === endAt;
      });
      await end.fill(endAt);
      expect((await matchingRead).status()).toBe(200);
      await button(page, "开始（含）：使用日期选择").click();
      await expect(start).toHaveAttribute("type", "datetime-local");
      await button(page, "开始（含）：高级时间设置").click();
      await expect(start).toHaveValue(startAt);
      await page.setViewportSize({ width: 390, height: 860 });
      await expect.poll(() => page.evaluate(() => document.documentElement.scrollWidth)).toBeLessThanOrEqual(390);
    });

    await test.step("F-E1 cancels a pool editor read when leaving the page", async () => {
      await page.setViewportSize({ width: 1280, height: 860 });
      await open("/console/pools");
      await tab(page, "参与者").click();
      const path = "**/api/v1/participants/get";
      let received = 0;
      let releaseRead: () => void = () => {};
      const delivery = new Promise<void>(resolve => { releaseRead = resolve; });
      await page.route(path, async route => {
        const response = await route.fetch();
        received = response.status();
        await delivery;
        await route.fulfill({ response });
      }, { times: 1 });
      try {
        await row(page, otherMember).getByRole("button", { name: "编辑", exact: true }).click();
        await expect.poll(() => received).toBe(200);
        await expect(page.getByText("读取编辑资料…", { exact: true })).toBeVisible();
        const cancelled = page.waitForEvent("requestfailed", {
          predicate: request => request.url().endsWith("/api/v1/participants/get"),
          timeout: 10_000,
        });
        await page.getByRole("navigation", { name: "主导航" }).getByRole("link", { name: "账号与额度", exact: true }).click();
        await expect(page).toHaveURL(/\/console\/accounts$/);
        expect((await cancelled).failure()?.errorText).toContain("ERR_ABORTED");
        releaseRead();
        await expect(page.getByRole("dialog")).toHaveCount(0);
      } finally {
        releaseRead();
        await page.unroute(path);
      }
    });

    await test.step("F-E1 an unverified participant exit is reconciled without another write", async () => {
      await open("/console/pools");
      await tab(page, "参与者").click();
      const dialog = page.getByRole("dialog");
      const path = /\/api\/v1\/participants\/exit(?:-result)?$/;
      let writes = 0, reads = 0, writeStatus = 0;
      await page.route(path, async route => {
        const response = await route.fetch();
        if (route.request().url().endsWith("/exit-result")) {
          reads++;
          if (reads === 1) {
            await route.fulfill({ response, json: {} });
            return;
          }
        } else {
          writes++;
          writeStatus = response.status();
        }
        await route.fulfill({ response });
      });
      try {
        await row(page, otherMember).getByRole("button", { name: "退出", exact: true }).click();
        await dialog.getByRole("button", { name: "确认退出", exact: true }).click();
        await expect(dialog.getByText(/退出待核对/)).toBeVisible();
        await dialog.getByRole("button", { name: "取消", exact: true }).click();
        await expect(dialog).toBeHidden();
        await expect(button(page, "新建参与者")).toBeDisabled();
        await button(page, "重读").click();
        await dialog.getByRole("button", { name: "核对退出结果", exact: true }).click();
        await expect(dialog).toBeHidden();
        await expect(row(page, otherMember)).toContainText("已停用");
        await expect(button(page, "新建参与者")).toBeEnabled();
        expect({ writeStatus, writes, reads }).toEqual({ writeStatus: 200, writes: 1, reads: 2 });
      } finally {
        await page.unroute(path);
      }
    });

    await test.step("F-E1 an old participant catalog cannot restore a revoked view", async () => {
      await reader.goto(app.origin + "/console/pools");
      await tab(reader, "参与者").click();
      await expect(row(reader, member)).toBeVisible();

      const path = "**/api/v1/participants/list";
      let received = 0;
      let releaseRead: () => void = () => {};
      const delivery = new Promise<void>(resolve => { releaseRead = resolve; });
      await reader.route(path, async route => {
        const response = await route.fetch();
        received = response.status();
        await delivery;
        await route.fulfill({ response });
      }, { times: 1 });
      try {
        await reader.evaluate(() => {
          const now = Date.now;
          Date.now = () => now() + 31_000;
          try { window.dispatchEvent(new Event("focus")); }
          finally { Date.now = now; }
        });
        await expect.poll(() => received).toBe(200);
        await open("/console/users");
        await row(page, ordinary).getByRole("button", { name: "编辑", exact: true }).click();
        const editor = page.getByRole("dialog");
        await tab(page, "功能权限").click();
        await editor.getByRole("checkbox", { name: "参与者与额度池", exact: true }).uncheck();
        await editor.getByRole("button", { name: "保存", exact: true }).click();
        await expect(editor).toBeHidden();
        await reader.evaluate(() => window.dispatchEvent(new StorageEvent("storage", { key: "sp.auth.invalidate", newValue: "refresh:fe1-pools" })));
        await expect(reader.getByText("无访问权限", { exact: true })).toBeVisible();
        releaseRead();
        await expect(reader.getByRole("navigation", { name: "主导航" }).getByRole("link", { name: "参与者与额度池", exact: true })).toHaveCount(0);
        await expect(row(reader, member)).toHaveCount(0);
      } finally {
        releaseRead();
        await reader.unroute(path);
      }
    });

    await test.step("AC8 console links, 390px and browser errors", async () => {
      const links = [
        ["", "概览"], ["/accounts", "账号与额度"], ["/usage", "用量与费用"], ["/observations", "观测记录"],
        ["/estimates", "容量估算"], ["/pools", "参与者与额度池"], ["/balances", "余额建议与调整"],
        ["/pricing", "分组计价"], ["/dispatch", "账号暂停"], ["/connection", "连接与采集"],
        ["/notifications", "通知"], ["/users", "用户与权限"], ["/security", "登录与审计"],
        ["/api-keys", "API Key"], ["/maintenance", "历史维护"], ["/backup", "备份与恢复"], ["/help", "帮助与公告"],
      ];
      const nav = page.getByRole("navigation", { name: "主导航" });
      const main = page.getByRole("main");
      const heading = main.getByRole("heading", { level: 1 });
      const temporaryLink = main.locator('a[href="/console/temporary"]');
      const assertPage = async (path: string, width: number, previousHeading: string) => {
        await expect(page).toHaveURL(app.origin + "/console" + path);
        await expect(heading).toBeVisible();
        await expect(heading).not.toHaveText(previousHeading);
        await expect(main).not.toContainText("S2A-");
        expect(await main.innerText()).not.toMatch(/\b(?:actual_cost|frozen_balance|api-keys-v1|CAS|algorithm_version|epoch|revision)\b|算法版本/);
        const intro = heading.locator("..").locator(":scope > p");
        if (await intro.count()) {
          expect(await intro.evaluate(element => {
            const range = document.createRange();
            range.selectNodeContents(element);
            return new Set(Array.from(range.getClientRects(), rect => Math.round(rect.top))).size;
          }), path + " header description").toBeLessThanOrEqual(1);
        }
        if (width === 390) {
          await expect.poll(() => page.evaluate(() => Math.max(document.documentElement.scrollWidth, document.body.scrollWidth)), {
            message: "Document width at " + path,
          }).toBeLessThanOrEqual(width);
        }
      };
      for (const width of [1280, 390]) {
        await page.setViewportSize({ width, height: 860 });
        for (const [path, label] of links) {
          const previous = await heading.innerText();
          if (width === 390) await button(page, "打开菜单").click();
          if (path === "") await expect(nav.getByRole("link", { name: "临时放宽", exact: true })).toBeVisible();
          await nav.getByRole("link", { name: label, exact: true }).click();
          await assertPage(path, width, previous);
          if (path === "") await expect(temporaryLink).toHaveCount(0);
        }
        const previous = await heading.innerText();
        await page.getByRole("banner").getByRole("button", { name: /^A(?: admin)?$/ }).click();
        await page.getByRole("link", { name: "个人设置", exact: true }).click();
        await assertPage("/profile", width, previous);

        const profileHeading = await heading.innerText();
        await open("/console/temporary");
        await assertPage("/temporary", width, profileHeading);
        await expect(main.getByText("暂无轮次。", { exact: true })).toBeVisible();
        await expect(button(page, "启用前核验")).toHaveCount(0);
        await expect(tab(page, "当前轮次")).toHaveCount(0);
        await main.getByRole("link", { name: "了解更多", exact: true }).click();
        await expect(page.getByRole("button", { name: /^临时放宽 / })).toBeVisible();
      }
      expect(errors.map(app.redact)).toEqual([]);
    });

    await test.step("F-12 help avoids demo requests from the legacy tab URL", async () => {
      const demoRequests: string[] = [];
      page.on("request", request => {
        if (new URL(request.url()).pathname === "/api/v1/demo/scenario") demoRequests.push(request.method());
      });
      await open("/console/help?tab=demo");
      await expect(page.getByRole("tab", { name: "使用说明", selected: true })).toBeVisible();
      await expect(tab(page, "演示模式")).toHaveCount(0);
      await expect(page.getByRole("button", { name: /^临时放宽 / })).toBeVisible();
      expect(demoRequests).toEqual([]);
    });

    await test.step("临时放宽历史使用真实只读接口，旧操作拒绝", async () => {
      await page.setViewportSize({ width: 1280, height: 860 });
      const paths: string[] = [];
      page.on("request", request => {
        const path = new URL(request.url()).pathname;
        if (path.startsWith("/api/v1/temporary/") && !path.startsWith("/api/v1/temporary/allowances/")) paths.push(path);
      });
      await open("/console");
      const historyLink = page.getByRole("navigation", { name: "主导航" }).getByRole("link", { name: "临时放宽", exact: true });
      await expect(historyLink).toBeVisible();
      await test.step("F-4 participant balances fit their content on desktop and mobile", async () => {
        const balanceCard = page.locator("section").filter({ has: page.getByRole("heading", { name: "参与者余额", exact: true }) });
        await expect(balanceCard.getByText(member, { exact: true })).toBeVisible();
        const measure = () => balanceCard.evaluate(card => {
          const body = card.lastElementChild;
          const neighbor = card.nextElementSibling;
          if (!body || !neighbor) throw new Error("Missing overview card layout");
          const bounds = card.getBoundingClientRect();
          const side = neighbor.getBoundingClientRect();
          return {
            top: bounds.top, bottom: bounds.bottom,
            gap: Math.abs(bounds.bottom - body.getBoundingClientRect().bottom),
            neighborTop: side.top, neighborBottom: side.bottom,
          };
        });
        const desktop = await measure();
        expect(desktop.neighborTop).toBeCloseTo(desktop.top);
        expect(desktop.gap).toBeLessThanOrEqual(2);
        expect(desktop.neighborBottom).toBeGreaterThan(desktop.bottom);
        await page.setViewportSize({ width: 390, height: 860 });
        const mobile = await measure();
        expect(mobile.neighborTop).toBeGreaterThan(mobile.bottom);
        expect(mobile.gap).toBeLessThanOrEqual(2);
        await page.setViewportSize({ width: 1280, height: 860 });
      });
      await historyLink.click();
      await expect(page.getByRole("heading", { level: 1, name: "临时放宽" })).toBeVisible();
      await expect(page.getByText("旧版模拟历史 · 只读")).toBeVisible();
      await expect(page.getByText("暂无轮次。", { exact: true })).toBeVisible();
      expect(paths).toEqual(["/api/v1/temporary/history"]);
      const response = await page.request.post(app.origin + "/api/v1/temporary/start", { data: {}, headers: { Origin: app.origin } });
      expect(response.status()).toBe(404);
    });

    await test.step("3.2 help links open the relevant guide", async () => {
      for (const [path, guide, title] of [
        ["usage", "usage", "用量采集与费用口径"],
        ["estimates", "estimates", "七天估算与费用依据"],
        ["balances", "wallets", "钱包、余额调整与周额度"],
      ]) {
        await open("/console/" + path);
        await page.getByRole("link", { name: "了解更多", exact: true }).click();
        await expect(page).toHaveURL(app.origin + "/console/help?guide=" + guide);
        await expect(page.getByRole("heading", { name: title, exact: true })).toBeVisible();
      }
    });

    await test.step("F-E3 connection displays a correlated deployment hint", async () => {
      const id = "e".repeat(32);
      await page.route("**/api/v1/connection", route => route.fulfill({
        status: 502, headers: { "X-Request-ID": id },
        json: {
          defined: false, code: "CONTRACT_MISMATCH", status: 502,
          message: `前后端版本不一致，请检查部署。 请求编号 ${id}`,
          data: { route: "/api/v1/connection", expected_version: "connection-v2", request_id: id },
        },
      }));
      await open("/console/connection");
      await expect(page.getByText(/前后端版本不一致，请检查部署。/)).toContainText(`请求编号 ${id}`);
      await page.unroute("**/api/v1/connection");
    });

    await test.step("F-7 filter in the saved statistics timezone using the visible example", async () => {
      const settingsURL = app.origin + "/api/v1/settings";
      const { revision } = await json<{ revision: string }>(await page.request.get(settingsURL));
      const timezone = "America/New_York";
      const saved = await json<{ timezone: string }>(await page.request.post(settingsURL + "/update", {
        headers: { origin: app.origin }, data: { revision, timezone },
      }));
      expect(saved.timezone).toBe(timezone);
      await reader.goto(app.origin + "/console/notifications");
      const start = reader.getByLabel("开始（含）", { exact: true });
      const end = reader.getByLabel("结束（不含）", { exact: true });
      const example = `统计时区 ${timezone} · 例 2026-11-20 14:23:00`;
      await expect(reader.getByText(example, { exact: true }).first()).toBeVisible();
      await expect(start).toHaveAccessibleDescription(example);
      await expect(button(reader, "开始（含）：高级时间设置")).toHaveText("高级");
      for (const wallTime of ["2026-03-08T02:30", "2026-11-01T01:30"]) {
        await start.fill(wallTime);
        await expect(start).toHaveAttribute("aria-invalid", "true");
      }
      await start.fill("2026-11-24T14:23:01");
      const filtered = reader.waitForResponse(response => {
        const request = response.request();
        if (!response.url().endsWith("/api/v1/notifications/list") || request.method() !== "POST") return false;
        const filter = request.postDataJSON();
        return filter?.start_at === "2026-11-24T19:23:01.000Z" && filter.end_at === "2026-11-24T19:24:02.000Z";
      });
      await end.fill("2026-11-24T14:24:02");
      expect((await filtered).status()).toBe(200);
    });

    await test.step("F-5 overview formats usage times and wraps long subtitles in both mobile columns", async () => {
      await page.setViewportSize({ width: 390, height: 860 });
      const [response] = await Promise.all([
        page.waitForResponse(value => value.url() === app.origin + "/api/v1/participants/usage/recorded" && value.request().method() === "POST"),
        open("/console"),
      ]);
      expect(response.status()).toBe(200);
      const { view } = await response.json() as { view: { start_at: string; end_at: string; history: { timezone: string } } | null };
      if (!view) throw new Error("The overview fixture has no recorded usage interval");
      expect(view.history.timezone).toBe("America/New_York");
      const format = new Intl.DateTimeFormat("zh-CN", {
        timeZone: view.history.timezone, dateStyle: "short", timeStyle: "medium", hourCycle: "h23",
      });
      const card = page.getByText("未归属费用", { exact: true }).locator("xpath=..");
      await expect(card.locator(":scope > div").last()).toContainText(
        `${format.format(new Date(view.start_at))} 至 ${format.format(new Date(view.end_at))}`,
      );
      const layout = await card.evaluate((left, text) => {
        const right = left.nextElementSibling, leftSubtitle = left.lastElementChild, rightSubtitle = right?.lastElementChild;
        if (!right || !leftSubtitle || !rightSubtitle) throw new Error("Expected two adjacent statistic cards with subtitles");
        const subtitles = [leftSubtitle, rightSubtitle];
        const probes = subtitles.map(subtitle => subtitle.appendChild(document.createTextNode(" " + text)));
        try {
          const a = left.getBoundingClientRect(), b = right.getBoundingClientRect();
          return {
            twoColumns: Math.abs(a.top - b.top) <= 1 && a.right <= b.left,
            wrapped: probes.every(probe => {
              const range = document.createRange();
              range.selectNodeContents(probe);
              return range.getClientRects().length > 1;
            }),
            fits: [left, right, ...subtitles].every(element => element.scrollWidth <= element.clientWidth),
            documentWidth: document.documentElement.scrollWidth,
          };
        } finally {
          for (const probe of probes) probe.remove();
        }
      }, "W".repeat(40));
      expect(layout).toMatchObject({ twoColumns: true, wrapped: true, fits: true });
      expect(layout.documentWidth).toBeLessThanOrEqual(390);
    });

    await test.step("P8–P9 overview, usage and connection load within the request budgets", async () => {
      const calls: string[] = [];
      const track = (request: Request) => {
        const url = new URL(request.url());
        if (url.origin === app.origin && (url.pathname.startsWith("/api/v1/") || url.pathname === "/health")) calls.push(url.pathname);
      };
      const recorded = "/api/v1/participants/usage/recorded";
      const overview = "/api/v1/console/overview";
      const wait = (path: string) => page.waitForResponse(response => response.url() === app.origin + path && response.ok());
      const stats: Record<string, { paths: string[]; elapsed_ms: number }> = {};
      page.on("request", track);
      try {
        let started = performance.now();
        const allowAccess = Promise.withResolvers<void>();
        const accessURL = app.origin + "/api/v1/access";
        await page.route(accessURL, async route => {
          await allowAccess.promise;
          await route.continue();
        });
        try {
          await Promise.all([
            wait(overview), wait(recorded), open("/console"),
            wait("/api/v1/settings").then(() => {
              expect(calls).not.toContain(overview);
              allowAccess.resolve();
            }),
          ]);
        } finally {
          allowAccess.resolve();
          await page.unroute(accessURL);
        }
        await expect(page.getByText(/读取于/)).toBeVisible();
        await expect(page.getByText("确认读数", { exact: true })).toBeVisible();
        stats.overview = { paths: calls.slice(), elapsed_ms: performance.now() - started };
        expect(stats.overview.paths).toContain(overview);
        expect(stats.overview.paths.length).toBeLessThanOrEqual(8);

        const focus = () => page.evaluate(() => {
          const now = Date.now;
          Date.now = () => now() + 31_000;
          try {
            window.dispatchEvent(new Event("focus"));
            document.dispatchEvent(new Event("visibilitychange"));
            window.dispatchEvent(new Event("focus"));
          } finally { Date.now = now; }
        });
        calls.length = 0;
        started = performance.now();
        await Promise.all([wait(overview), wait(recorded), focus()]);
        await focus();
        await page.waitForTimeout(150);
        stats.focus = { paths: calls.slice(), elapsed_ms: performance.now() - started };
        expect(calls.filter(path => path === overview)).toHaveLength(1);
        expect(calls.filter(path => path === "/api/v1/auth/session")).toHaveLength(1);

        calls.length = 0;
        started = performance.now();
        await Promise.all([wait(recorded), open("/console/usage")]);
        await expect(page.getByText("用量与费用", { exact: true }).last()).toBeVisible();
        stats.usage = { paths: calls.slice(), elapsed_ms: performance.now() - started };
        expect(calls.filter(path => path.startsWith("/api/v1/participants/usage/") || path.startsWith("/api/v1/usage/"))).toEqual([recorded]);

        calls.length = 0;
        started = performance.now();
        await Promise.all([
          wait("/api/v1/settings"), wait("/api/v1/connection"), wait("/api/v1/connection/write-grants"), open("/console/connection"),
        ]);
        await expect(page.getByRole("heading", { name: "连接与采集" })).toBeVisible();
        stats.connection = { paths: calls.slice(), elapsed_ms: performance.now() - started };
        for (const path of ["/api/v1/settings", "/api/v1/connection", "/api/v1/connection/write-grants"]) {
          expect(calls.filter(value => value === path), path).toHaveLength(1);
        }
      } finally {
        page.off("request", track);
        await test.info().attach("console request budgets", { body: JSON.stringify(stats, null, 2), contentType: "application/json" });
      }
    });

    await test.step("F-13 console tables share the saved zone, compact text and exact timestamp", async () => {
      const zone = "America/New_York";
      const full = new Intl.DateTimeFormat("zh-CN", { timeZone: zone, dateStyle: "short", timeStyle: "medium", hourCycle: "h23" });
      const checkTable = async () => {
        const stamp = page.getByRole("main").locator("table time").first();
        await expect(stamp).toHaveText(/^\d{2}-\d{2} \d{2}:\d{2}$/);
        const raw = await stamp.getAttribute("datetime");
        if (!raw) throw new Error("Missing original table timestamp");
        expect(raw).toMatch(/^\d{4}-\d{2}-\d{2}T.*Z$/);
        expect((await stamp.getAttribute("title"))?.split("\n").slice(0, 2)).toEqual([`${full.format(new Date(raw))} · ${zone}`, raw]);
        const headerZone = page.getByText(`统计时区：${zone}`, { exact: true });
        await expect(headerZone).toHaveCount(1);
        await expect(page.getByRole("banner").getByText(`统计时区：${zone}`, { exact: true })).toBeVisible();
      };
      await open("/console/usage");
      await tab(page, "费用明细").click();
      await checkTable();
      await page.setViewportSize({ width: 1280, height: 860 });
      await open("/console/security");
      await checkTable();
    });
  } finally {
    await readerContext.close();
  }
});

test("AC7 export, restore the saved data and sign in again", async ({ page, browser }) => {
  const errors: string[] = [];
  let invalidatingSessions = false;
  watchErrors(page, errors, () => invalidatingSessions);
  const readerContext = await browser.newContext();
  const reader = await readerContext.newPage();
  watchErrors(reader, errors, () => invalidatingSessions);
  const open = (path: string) => page.goto(app.origin + path);

  try {
    // Start with a quiet database that has both an administrator and a distinct active reader.
    await firstLogin(page);
    await open("/console/users");
    await (await userForm(page, ordinary)).getByRole("button", { name: "保存", exact: true }).click();
    await expect(row(page, ordinary)).toBeVisible();
    await login(reader, ordinary, app.userPassword);
    await expect(reader).toHaveURL(/\/console$/);

    await open("/console/backup");
    const include = page.getByRole("switch", { name: /含加密凭据/ });
    await expect(button(page, "立即备份")).toBeEnabled();
    if (await include.getAttribute("aria-checked") === "false") await include.click();
    await download(page, () => button(page, "立即备份").click(), "original.spbak");

    await open("/console/users");
    const user = await userForm(page, afterExport);
    await user.getByRole("button", { name: "保存", exact: true }).click();
    await expect(user).toBeHidden();
    await expect(row(page, afterExport)).toBeVisible();

    await open("/console/backup");
    await expect(button(page, "立即备份")).toBeEnabled();
    await page.locator('input[type="file"]').setInputFiles(join(app.work, "original.spbak"));
    await button(page, "预检").click();
    const before = page.getByRole("row").filter({ hasText: "恢复前" });
    await download(page, () => before.getByRole("button", { name: "下载", exact: true }).click(), "before.spbak");
    await button(page, "恢复").click();
    const restore = page.getByRole("dialog");
    await restore.getByRole("checkbox", { name: "已保存副本" }).check();
    await restore.getByLabel(/请输入.*恢复备份/).fill("恢复备份");
    invalidatingSessions = true;
    const [applied] = await Promise.all([
      page.waitForResponse(response => response.url().includes("/api/v1/backups/") &&
        response.url().endsWith("/apply") && response.request().method() === "POST"),
      button(page, "开始恢复").click(),
    ]);
    const { state, reason, code } = await applied.json();
    expect(state, reason || code).toBe("applied");
    await expect(page).toHaveURL(/\/login\?restore=/, { timeout: 30_000 });
    expect((await reader.request.get(app.origin + "/api/v1/access")).status()).toBe(401);
    await login(page, "admin", app.adminPassword, new URL(page.url()).pathname + new URL(page.url()).search);
    await expect(page.getByText(/已恢复 .+ 的快照 · \d+ 行/)).toBeVisible();
    invalidatingSessions = false;
    await open("/console/users");
    await expect(row(page, ordinary)).toBeVisible();
    await expect(row(page, afterExport)).toHaveCount(0);
    expect(errors.map(app.redact)).toEqual([]);
  } finally {
    await readerContext.close();
  }
});

test("原生观测可从控制台重建索引并回读计划", async ({ page }) => {
  const post = async <T>(route: string, data: object) => json<T>(await page.request.post(
    app.origin + "/api/v1/" + route, { headers: { origin: app.origin }, data },
  ));
  const responseFor = (route: string) => page.waitForResponse(response =>
    response.url().endsWith("/api/v1/" + route) && response.request().method() === "POST");
  await app.browserEvent({ kind: "reset_weekly_data" });
  await firstLogin(page);
  const config = await json<{ revision: string }>(await page.request.get(app.origin + "/api/v1/connection"));
  const { configuration } = await post<{ configuration: { revision: string; source_id: string } }>("connection/save", {
    revision: config.revision, base_url: app.fixtureOrigin, credential_action: "replace", credential: fixtureKey, confirmation: "",
  });
  const { saved_at: _, ...policy } = await json<Record<string, unknown>>(await page.request.get(app.origin + "/api/v1/monitoring/config"));
  await post("monitoring/config/update", { ...policy, enabled: false, usage_enabled: false });
  const source = { source_id: configuration.source_id, connection_revision: configuration.revision };
  const { account: adopted } = await post<{ account: { id: string } }>("accounts/adopt", {
    ...source, upstream_id: "1", name: account, monitoring: true, source_mode: "passive",
  });
  const at = Date.now() - 3000, from = new Date(at - 60_000).toISOString();
  await app.browserEvent({
    kind: "observe", used_percent: 20, at: new Date(at).toISOString(), reset_at: new Date(at + 3_600_000).toISOString(),
  });
  const run = await post<{ id: string }>("monitoring/collect", { ...source, all: false, account_ids: [adopted.id] });
  await expect.poll(() => post("monitoring/runs/get", { id: run.id, after: "0", limit: 10 }), { timeout: 20_000 })
    .toMatchObject({ jobs: [expect.objectContaining({ state: "succeeded", reason: "VERIFIED_PASSIVE_SNAPSHOT" })] });
  const history = await post("estimates/history", { account_id: adopted.id, after: "0", limit: 1, window_kind: "all", period_end_at: "" });
  expect(history).toMatchObject({ account_id: adopted.id, records: [] });
  const until = new Date().toISOString();

  await page.goto(app.origin + "/console/maintenance");
  await button(page, "新建预检").click();
  const dialog = page.getByRole("dialog");
  await dialog.getByRole("combobox").filter({ has: page.locator('option[value="rebuild"]') }).selectOption("rebuild");
  await dialog.getByRole("combobox").filter({ has: page.locator("option").filter({ hasText: account }) }).selectOption(adopted.id);
  for (const [label, value] of [["开始（含）", from], ["结束（不含）", until]]) {
    await dialog.getByRole("button", { name: label + "：高级时间设置", exact: true }).click();
    await dialog.getByLabel(label, { exact: true }).fill(value);
  }
  const [preview] = await Promise.all([responseFor("maintenance/preflight"), button(page, "开始预检").click()]);
  expect(preview.request().postDataJSON()).toEqual({ account_id: adopted.id, from, until, kind: "rebuild", rules_version: "native-period-index-v1" });
  const plan = await json<MaintenancePlan>(preview);
  expect(plan).toMatchObject({ state: "ready", validity: "valid", kind: "rebuild", rules_version: "native-period-index-v1", result_id: null });
  expect(plan.preview.periods.length).toBeGreaterThan(0);
  expect(plan.preview.financial).toBeUndefined();
  const drawer = page.getByRole("dialog").filter({
    has: page.getByRole("heading", { name: `维护计划 ${plan.id}`, exact: true }),
  });
  await drawer.getByRole("checkbox", { name: "确认重建。", exact: true }).check();
  const [apply] = await Promise.all([responseFor("maintenance/apply"), button(page, "应用计划").click()]);
  expect(apply.request().postDataJSON()).toEqual({ id: plan.id, basis: plan.basis.fingerprint, confirmation: true });
  expect(await json(apply)).toMatchObject({ id: plan.id, state: "queued" });
  await expect(drawer.getByText("已应用", { exact: true })).toBeVisible({ timeout: 30_000 });

  await page.goto(app.origin + "/console/maintenance");
  const [opened] = await Promise.all([responseFor("maintenance/plan"), row(page, plan.id).click()]);
  expect(opened.request().postDataJSON()).toEqual({ id: plan.id });
  const readback = await json<MaintenancePlan>(opened);
  expect(readback).toMatchObject({ id: plan.id, rules_version: plan.rules_version, state: "applied", result_id: plan.id });
  expect(readback.basis).toEqual(plan.basis);
  expect(readback.preview).toEqual(plan.preview);
  await expect(drawer.locator('[title="native-period-index-v1"]')).toBeVisible();
});

async function prepareBrowserWeeklyWallet(page: Page) {
  return test.step("通过控制台接入来源、纳管、绑定参与者并授权", async () => {
    await app.browserEvent({ kind: "reset_weekly_data" });
    await firstLogin(page);
    await page.goto(app.origin + "/console/connection");
    await page.getByLabel(/服务地址/).fill(app.fixtureOrigin);
    await page.getByPlaceholder("输入管理凭据").fill(fixtureKey);
    await button(page, "保存").click();
    await expect(page.getByText("已配置", { exact: true })).toBeVisible();
    await button(page, "重读").click();
    const [diagnosis] = await Promise.all([
      page.waitForResponse(response => response.url().endsWith("/api/v1/connection/test") && response.request().method() === "POST"),
      button(page, "测试连接").click(),
    ]);
    expect(await json(diagnosis)).toMatchObject({ version: "0.2.24", run_mode: "standard", saved: true });
    await tab(page, "能力检查").click();
    await button(page, "开启钱包授权").click();
    await expect(page.getByRole("dialog").getByText("已核验运行模式及充值返利设置。")).toBeVisible();
    await page.getByLabel("本人密码", { exact: true }).fill(app.adminPassword);
    await button(page, "确认开启").click();
    await expect(button(page, "撤销钱包授权")).toBeVisible();
    await setSchedule(page, false);
    // This fixture supplies the initial quota observation after adoption.
    const [paused] = await Promise.all([
      page.waitForResponse(response => response.url().endsWith("/api/v1/monitoring/config/update") && response.request().method() === "POST"),
      button(page, "保存").click(),
    ]);
    expect(await json(paused)).toMatchObject({ enabled: false, usage_enabled: false });
    await expect(button(page, "保存")).toBeEnabled();
    await tab(page, "账号纳管").click();
    await button(page, "纳管").click();
    const dialog = page.getByRole("dialog");
    await dialog.getByRole("textbox").fill(account);
    await dialog.getByRole("button", { name: /保存|确认|纳管/ }).click();
    await expect(dialog).toBeHidden();

    await page.goto(app.origin + "/console/pools");
    await tab(page, "参与者").click();
    await memberForm(page, member, "fixture@example.invalid");
    await tab(page, "额度池与份额").click();
    await button(page, "新建额度池").click();
    await dialog.getByLabel("池名称", { exact: true }).fill(pool);
    await dialog.getByRole("checkbox", { name: /^Browser account · 1$/ }).check();
    await dialog.getByRole("spinbutton", { name: member + " 份额" }).fill("40");
    const [saved] = await Promise.all([
      page.waitForResponse(response => response.url().endsWith("/api/v1/pools/create") && response.request().method() === "POST"),
      button(page, "创建额度池").click(),
    ]);
    return json<{ id: string; pool_id: string; source_id: string; connection_revision: string;
      accounts: { id: string }[]; participants: { id: string; share_percent: string }[] }>(saved);
  });
}

test("临时放宽保存原单、续期、断线核对和提前结束", async ({ page, context }) => {
  test.setTimeout(240_000);
  const contract = await prepareBrowserWeeklyWallet(page);
  const accountId = contract.accounts[0]!.id, connectionRevision = contract.connection_revision;
  const post = async <T>(route: string, data: object) => json<T>(await page.request.post(
    app.origin + "/api/v1/" + route, { headers: { origin: app.origin }, data },
  ));
  const estimate = () => post<{ native_weekly: {
    observation: { used_percent: string } | null;
    latest: { id: string; connection_revision: string; observation: { observation_id: string } } | null;
  } | null }>(
    "estimates/current", { account_id: accountId },
  );
  const observe = (usedPercent: number, at: number, resetAt: number, cost = false) => app.browserEvent({
    kind: "observe", used_percent: usedPercent, at: new Date(at).toISOString(), reset_at: new Date(resetAt).toISOString(),
    ...(cost ? { total_cost: 4, actual_cost: 2.4 } : {}),
  });
  const collect = async (usedPercent: number, at: number, resetAt: number, cost = false) => {
    await observe(usedPercent, at, resetAt, cost);
    await app.advanceCollectionCooldown(accountId);
    const { id } = await post<{ id: string }>("monitoring/collect", {
      source_id: contract.source_id, connection_revision: connectionRevision, all: false, account_ids: [accountId],
    });
    await expect.poll(async () => {
      const run = await post<{ jobs: Array<{ state: string; reason: string }> }>("monitoring/runs/get", { id, after: "0", limit: 10 });
      const job = run.jobs[0];
      if (job?.state === "succeeded" && job.reason === "VERIFIED_PASSIVE_SNAPSHOT") return true;
      if (job?.reason !== "ALREADY_RUNNING" && job?.reason !== "COOLDOWN") return false;
      const current = await post<{ snapshot: { source_at: string; connection_revision: string } | null }>("monitoring/accounts/get", { id: accountId });
      return !!current.snapshot && current.snapshot.connection_revision === connectionRevision &&
        Date.parse(current.snapshot.source_at) === at;
    }, {
      message: "passive observation " + usedPercent + "%", timeout: 20_000,
    }).toBe(true);
  };
  const at = Date.now() - 60000, reset = at + 6 * 3600000;
  await observe(0,at-30000,reset);
  const { saved_at, ...cfg } = await json<Record<string, unknown>>(await page.request.get(app.origin + "/api/v1/monitoring/config"));
  await post("monitoring/config/update", { ...cfg, enabled: true, usage_enabled: false });
  await expect.poll(async () => (await estimate()).native_weekly?.observation?.used_percent, { timeout: 20000 }).toBe("0");
  for (const [i,percent] of [8,16,24].entries()) await collect(percent,at-(2-i)*10000,reset,true);
  await expect.poll(estimate,{ timeout:40000 }).toMatchObject({ native_weekly: { state:"ready" } });
  const { saved_at: _, ...latest } = await json<Record<string,unknown>>(await page.request.get(app.origin + "/api/v1/monitoring/config"));
  await post("monitoring/config/update",{ ...latest, usage_enabled:true });
  // Publishing the first full day invalidates the earlier scoped wallet estimate.
  await expect.poll(async () => {
    const response = await page.request.post(app.origin+"/api/v1/temporary/allowances/preview", {
      headers: { origin:app.origin }, data: { input:{
        pool:{ id:contract.pool_id, revision:"1" }, mode:"amount", source:"shared", donor:"", cross_period:false, strategy:"share", until:null,
        members:[{id:contract.participants[0]!.id,amount:"3"}],
      } },
    });
    const result = await response.json();
    return response.ok() ? result.capacity[0].risk ?? "ready" : result;
  },{timeout:40000}).toBe("ready");
  await page.goto(app.origin+"/console/pools");
  await tab(page,"额度池与份额").click();
  await button(page,"临时放宽").click();
  const dialog=page.getByRole("dialog");
  await expect(dialog.getByLabel("池安全储备（%）")).toHaveValue("10");
  await dialog.getByLabel("池安全储备（%）").fill("15");
  await expect(dialog.getByLabel("资金来源").locator("option[value=overdraft]")).toHaveCount(1);
  await button(page,"保存池储备").click();
  await expect(dialog.getByText(/当前 15%/)).toBeVisible();
  await button(page,"选择整池").click();
  await dialog.getByLabel("每人申请额").fill("3");
  const [preview] = await Promise.all([page.waitForResponse(r=>r.url().endsWith("/allowances/preview")),button(page,"预览放宽").click()]);
  expect(await json(preview)).toMatchObject({lines:[{committed:"3"}]});
  await expect(button(page,"确认放宽")).toBeDisabled();
  await dialog.getByRole("checkbox",{name:/我确认上述金额/}).check();
  const risk = dialog.getByRole("checkbox",{name:/估算过期或样本不足/});
  if (await risk.count()) {
    await expect(button(page,"确认放宽")).toBeDisabled();
    await risk.check();
  }
  await expect(button(page,"确认放宽")).toBeEnabled();
  const [response]=await Promise.all([page.waitForResponse(r=>r.url().endsWith("/allowances/create")),button(page,"确认放宽").click()]);
  const {id}=await json<{id:string}>(response);
  expect(await post("temporary/allowances/history",{after:"",limit:25})).toMatchObject({rounds:[{id}]});
  await dialog.getByRole("link",{name:/查看轮次/}).click();
  await expect(page.getByText("旧版模拟历史 · 只读")).toBeVisible();
  await expect(page.getByText("3 / 3",{exact:true})).toBeVisible({timeout:35000});
  await context.setOffline(true);
  await button(page,"重读放宽记录").click();
  await context.setOffline(false);
  await page.reload();
  await expect(page.getByText("3 / 3",{exact:true})).toBeVisible();
  await expect(button(page,"续期")).toBeEnabled({timeout:30000});
  const [renew]=await Promise.all([page.waitForResponse(r=>r.url().endsWith("/allowances/renew")),button(page,"续期").click()]);
  expect(await json(renew)).toMatchObject({id,revision:"2",lines:[{issued:"3"}]});
  await button(page,"提前结束").click();
  const [stop]=await Promise.all([page.waitForResponse(r=>r.url().endsWith("/allowances/end")),button(page,"确认停止续发并结清").click()]);
  expect(await json(stop)).toMatchObject({id,stopped:true});
  await expect.poll(async()=>post("temporary/allowances/get",{id}),{timeout:60000}).toMatchObject({state:"settled",lines:[{issued:"3",recovered:"3",operations:[{kind:"issue",state:"applied"},{kind:"recover",state:"applied"}]}]});
  await button(page,"重读放宽记录").click();
  await expect(page.getByText("0 / 3",{exact:true})).toBeVisible();
  await page.goto(app.origin+"/console/balances?history_pool="+contract.pool_id);
  await expect(dialog.getByText("历史对账",{exact:true})).toBeVisible();
  await expect(dialog.getByRole("combobox",{name:"额度池",exact:true})).toHaveValue(contract.pool_id);
  await expect(dialog.locator("summary").filter({hasText:/已核实到账/})).toHaveCount(2);
  await dialog.locator("summary").filter({hasText:/原净变动 -3/}).click();
  await expect(dialog.getByRole("link",{name:/核对原操作/})).toBeVisible();
  await page.setViewportSize({width:390,height:844});
  expect(await page.evaluate(()=>document.documentElement.scrollWidth)).toBeLessThanOrEqual(390);
  await page.setViewportSize({width:1360,height:920});
  await app.seedOperationHistory();
  const history = await post<{entries:{kind:string;application_id:string;start_at:string;end_at:string}[]}>("console/operations",{state:"resolved",after:"",limit:100});
  const receipt = history.entries.find(r=>r.kind==="wallet")!;
  const visit = async () => {
    await page.goto(app.origin+"/console");
    await button(page,"处理记录").click();
    await expect(button(page,"补采缺口").first()).toBeVisible();
  };
  await visit();
  await button(page,"同步此账号").first().click();
  await expect(page.getByRole("combobox",{name:"纳管账号",exact:true})).toHaveValue(accountId);
  await visit();
  const [day] = await Promise.all([page.waitForRequest(r=>r.url().endsWith("/usage/days/status")),button(page,"补采缺口").first().click()]);
  expect(day.postDataJSON()).toMatchObject({id:accountId,start_at:receipt.start_at.replace("Z",".000Z"),end_at:receipt.end_at.replace("Z",".000Z")});
  await visit();
  const [memberRead]=await Promise.all([page.waitForRequest(r=>r.url().endsWith("/weekly-wallet/recommendation")),button(page,"核对发放").first().click()]);
  expect(memberRead.postDataJSON()).toMatchObject({id:contract.participants[0]!.id});
  for(const label of ["核对周期","查看校准依据"]){
    await visit();
    await button(page,label).first().click();
    await expect(dialog.getByText("周额度发放 · "+contract.pool_id)).toBeVisible();
    await expect(button(page,"校准预演")).toBeVisible();
  }
  await visit();
  await page.getByRole("link",{name:"查看轮次及返还"}).first().click();
  await expect(page.getByRole("combobox",{name:"放宽轮次",exact:true})).toHaveValue(id);
  await visit();
  await page.getByRole("link",{name:"只读核对原单"}).first().click();
  await expect(page).toHaveURL(app.origin+"/console/balances?operation="+receipt.application_id);
  await expect(dialog.getByText(/应用请求记录/)).toBeVisible();
  await visit();
  await page.getByRole("link",{name:"查看后台任务"}).first().click();
  await expect(page.getByText("用量 · 待核对")).toBeVisible();
  await page.goto(app.origin+"/console/notifications");
  await tab(page,"通知种类").click();
  await expect(page.getByRole("switch",{name:"钱包结果未知邮件"})).toHaveAttribute("aria-checked","false");
  await page.getByRole("switch",{name:"钱包结果未知恢复提醒"}).click();
  await page.getByLabel("钱包结果未知去重窗口").selectOption("14400");
  const [saved]=await Promise.all([page.waitForResponse(r=>r.url().endsWith("/notifications/config/update")),button(page,"保存").click()]);
  expect(await json(saved)).toMatchObject({alerts_active:false,alerts:expect.arrayContaining([expect.objectContaining({kind:"wallet",mail:false,recovery:true,dedupe_seconds:14400})])});
  await visit();
  await expect(row(page,"钱包结果未知").first().getByText("恢复提醒")).toBeVisible();
});

test("管理员手动发放可预发、定额、追加和重开原单", async ({ page, context }) => {
  const c = await prepareBrowserWeeklyWallet(page);
  const now = Date.now();
  await app.browserEvent({ kind: "observe", used_percent: 8, at: new Date(now - 1000).toISOString(), reset_at: new Date(now + 3600_000).toISOString() });
  const post = async <T>(route: string, data: object) => json<T>(await page.request.post(
    app.origin + "/api/v1/" + route, { data, headers: { origin: app.origin } }));
  const { saved_at, ...cfg } = await json<Record<string, unknown>>(await page.request.get(app.origin + "/api/v1/monitoring/config"));
  await post("monitoring/config/update", { ...cfg, enabled: true, usage_enabled: true });
  await expect.poll(async () => (await post<{ snapshot: unknown }>("monitoring/accounts/get", { id: c.accounts[0]!.id })).snapshot,
    { timeout: 20000 }).not.toBeNull();
  const dialog = page.getByRole("dialog");
  const confirm = async (expected: string) => {
    for (let attempt = 0; attempt < 3; attempt++) {
      await expect(dialog.getByText("净变动 " + expected, { exact: true })).toBeVisible();
      const [response] = await Promise.all([
        page.waitForResponse(r => r.url().endsWith("/manual-issuance/apply")),
        button(page, "确认发放 1 人").click(),
      ]);
      const result = await json<{ state: string }>(response);
      if (result.state !== "not_dispatched") break;
      // The background worker can finish the missing usage coverage during confirmation.
      await button(page, "仅重新预览此人").click();
    }
    await expect(dialog.getByText("已确认", { exact: true })).toBeVisible();
    await expect(dialog.getByRole("link", { name: /核对原操作/ })).toBeVisible();
  };
  await test.step("跨页选择与筛选不改变确认名单", async () => {
    const membersRoute = "**/api/v1/pools/members", planRoute = "**/api/v1/pools/manual-issuance/plan";
    const ids = Array.from({ length: 12 }, (_, index) => Buffer.alloc(16, index + 10).toString("base64url"));
    await page.route(membersRoute, async route => {
      const response = await route.fetch();
      const body = await response.json();
      const extra = ids.map((id, index) => ({ ...body.participants[0], id, name: "Test member " + (index + 1),
        binding_id: String(100 + index), share_percent: "1" }));
      await route.fulfill({ response, json: { ...body, participants: [...body.participants, ...extra], unallocated_percent: "48" } });
    });
    await page.route(planRoute, route => route.fulfill({ status: 409, json: {} }));
    try {
      await button(page, "手动发放").click();
      await dialog.getByRole("checkbox", { name: /^Browser member/ }).check();
      await dialog.getByRole("button", { name: "下一页", exact: true }).click();
      await dialog.getByRole("checkbox", { name: /^Test member 10 / }).check();
      await dialog.getByLabel("筛选参与者").fill("Test member 12");
      await dialog.getByRole("button", { name: /全选搜索结果/ }).click();
      await expect(dialog.getByText("参与者 · 已选 3 人")).toBeVisible();
      await dialog.getByLabel("每人本次增加额").fill("1");
      const [request] = await Promise.all([page.waitForRequest(planRoute), button(page, "预览发放").click()]);
      expect(request.postDataJSON().members).toEqual([c.participants[0]!.id, ids[9], ids[11]].map(id => ({ id })));
      await expect(button(page, "预览发放")).toBeEnabled();
      await page.keyboard.press("Escape");
    } finally {
      await page.unroute(membersRoute);
      await page.unroute(planRoute);
    }
  });
  await button(page, "手动发放").click();
  await dialog.getByRole("button", { name: /选择整池/ }).click();
  await expect(dialog.getByText(/没有上周已确认的正式额度/)).toBeVisible();
  await expect(dialog.locator('option[value="previous"]')).toBeDisabled();
  await expect(dialog.locator('option[value="amount"]')).toBeEnabled();
  await dialog.getByLabel("每人本次增加额").fill("20");
  await dialog.getByLabel(/备注/).fill("首次补给");
  await button(page, "预览发放").click();
  await confirm("20.00");
  await page.keyboard.press("Escape");
  await tab(page, "参与者").click();
  await button(page, "手动发放").click();
  await expect(button(page, "预览发放")).toBeDisabled();
  await dialog.getByRole("checkbox", { name: /Browser pool/ }).check();
  await dialog.getByLabel("处理方式").selectOption("fixed");
  await dialog.getByLabel("每人本周目标额").fill("80");
  await expect(async () => {
    if (await dialog.getByRole("button", { name: "返回修改" }).isVisible()) await button(page, "返回修改").click();
    await button(page, "预览发放").click();
    await expect(dialog.getByText("净变动 60.00", { exact: true })).toBeVisible({ timeout: 3000 });
  }).toPass({ timeout: 45000, intervals: [1000, 2000] });
  await confirm("60.00");
  await page.goto(app.origin + "/console/balances");
  await button(page, "手动发放").click();
  await dialog.getByRole("checkbox", { name: /Browser pool/ }).check();
  await dialog.getByLabel("发放阶段").selectOption("after");
  await dialog.getByLabel("每人本次增加额").fill("20");
  await button(page, "预览发放").click();
  await confirm("20.00");
  await page.reload();
  await button(page, "批量手动发放").click();
  await dialog.getByText("查找历史批次").click();
  await button(page, "读取批次").click();
  const [receipt] = await Promise.all([context.waitForEvent("page"), dialog.getByRole("link", { name: /核对原操作/ }).click()]);
  await expect(receipt.getByRole("dialog").getByText(/应用请求记录/)).toBeVisible();
  expect((await fixtureRead<{ data: { balance: number } }>("users/21")).data.balance).toBe(100);
  await expect(receipt.getByRole("dialog").getByText(/已查 .* 页/)).toBeVisible();
  await receipt.close();
  await app.seedReconciliation("excess");
  // Only a usage snapshot taken after the credit can prove an unused balance.
  const cutoff = Date.now(), midnight = Math.floor(cutoff / 86400000) * 86400000;
  const id = c.accounts[0]!.id;
  const { account, connection_revision } = await post<{account:{revision:string};connection_revision:string}>("accounts/get",{id});
  const usage = { id,revision:account.revision,connection_revision,source_id:c.source_id,
    start_at:new Date(midnight).toISOString(),end_at:new Date(midnight+86400000).toISOString() };
  await post("usage/days/queue",{...usage,immediate:true});
  await expect.poll(async () => {
    const { days } = await post<{days:{covered_through?:string}[]}>("usage/days/status",usage);
    return Date.parse(days[0]?.covered_through ?? "");
  },{timeout:35000}).toBeGreaterThanOrEqual(cutoff);
  await page.goto(app.origin+"/console/balances");
  await tab(page,"调整记录").click();
  await button(page,"历史对账").click();
  await dialog.getByRole("combobox",{name:"参与者",exact:true}).selectOption(c.participants[0]!.id);
  await dialog.getByRole("combobox",{name:"额度池",exact:true}).selectOption(c.pool_id);
  await button(page,"查询对账记录").click();
  const excess = dialog.locator("details").filter({hasText:/多发，待核实/});
  await excess.locator("summary").first().click();
  await excess.getByLabel("回收金额").fill("8");
  await excess.getByLabel("处理原因").fill("核实多发");
  const [preview] = await Promise.all([page.waitForResponse(r=>r.url().endsWith("/correction-preview")),button(page,"预览回收").click()]);
  expect(await json(preview)).toMatchObject({kind:"recover",limit:"8",amount:"8"});
  await expect(button(page,"确认回收")).toBeDisabled();
  await dialog.getByRole("checkbox",{name:"单独确认从原钱包扣减 8"}).check();
  const [corrected] = await Promise.all([page.waitForResponse(r=>r.url().endsWith("/correct")),button(page,"确认回收").click()]);
  expect(await json(corrected)).toMatchObject({state:"applied",amount:"8"});
  await expect(dialog.getByText(/回收 8 · 已完成/).first()).toBeVisible();
  await app.seedReconciliation("unsplit");
  await button(page,"查询对账记录").click();
  const old = dialog.locator("details").filter({hasText:/缺少分账证据/});
  await old.locator("summary").first().click();
  await expect(old.getByText(/缺少分账证据/).first()).toBeVisible();
  await expect(old.getByRole("button")).toHaveCount(0);
  expect((await fixtureRead<{ data: { balance: number } }>("users/21")).data.balance).toBe(92);
});

test("立即同步分项显示，可见页面更新且旧钱包预览失效", async ({ page, context }) => {
  const c = await prepareBrowserWeeklyWallet(page);
  const at = Date.now();
  await app.browserEvent({ kind: "observe", used_percent: 37, at: new Date(at).toISOString(), reset_at: new Date(at + 3600_000).toISOString() });
  await page.goto(app.origin + "/console");
  let queued = false;
  await page.route("**/api/v1/usage/days/queue", async route => {
    queued = true;
    await route.continue();
  });
  await page.route("**/api/v1/usage/days/status", async route => {
    if (!queued) return route.continue();
    return route.fulfill({ json: { days: [{ day: new Date().toISOString().slice(0, 10), state: "waiting", reason: "UPSTREAM_ERROR",
      records: "0", total: null, next_attempt_at: new Date(Date.now() + 60_000).toISOString(), completed_at: null }] } });
  });
  await button(page, "立即同步").click();
  const dialog = page.getByRole("dialog");
  await dialog.getByLabel("纳管账号").selectOption(c.accounts[0]!.id);
  await dialog.getByLabel("钱包成员").selectOption(c.participants[0]!.id);
  await button(page, "开始同步").click();
  await expect(dialog.getByText(/用量有缺口.*UPSTREAM_ERROR.*重试/)).toBeVisible();
  await expect(dialog.getByText(/已确认 /)).toBeVisible();
  await expect(dialog.getByText(/已采集 /)).toBeVisible();
  await page.keyboard.press("Escape");
  await expect(page.getByText("37% 已用", { exact: true })).toBeVisible();

  const wallet = await context.newPage();
  await wallet.goto(app.origin + "/console/balances");
  await wallet.getByTitle("对当前 Sub2API 用户提交原生余额调整").click();
  const form = wallet.getByRole("dialog");
  await form.getByLabel(/^增减额/).fill("1.25");
  await form.getByRole("checkbox", { name: "确认金额及用户" }).check();
  await expect(button(wallet, "确认调整")).toBeEnabled();
  const visibility = (state: string) => wallet.evaluate(value => {
    Object.defineProperty(document, "visibilityState", { configurable: true, value });
    document.dispatchEvent(new Event("visibilitychange"));
  }, state);
  await visibility("hidden");
  await button(page, "立即同步").click();
  await dialog.getByLabel("纳管账号").selectOption("");
  await button(page, "开始同步").click();
  await expect(dialog.getByText(/已确认 /)).toBeVisible();
  await visibility("visible");
  await expect(button(wallet, "确认调整")).toBeDisabled();
  await expect(form.getByLabel(/^增减额/)).toHaveValue("1.25");
  await expect(form.getByText(/钱包读数或操作权限已变/)).toBeVisible();
  await wallet.close();
});

test("周额度原生链路从可信估算到次周预发", async ({ page }) => {
  test.setTimeout(240_000);

  const post = async <T>(route: string, data: object) => json<T>(await page.request.post(
    app.origin + "/api/v1/" + route, { headers: { origin: app.origin }, data },
  ));
  const contract = await prepareBrowserWeeklyWallet(page);
  await test.step("账号详情读取已保存的状态，立即刷新单独请求", async () => {
    const reads: string[] = [];
    const record = (request: { url(): string }) => {
      const route = new URL(request.url()).pathname;
      if (route === "/api/v1/accounts/refresh" || route === "/api/v1/dispatch/account") reads.push(route);
    };
    page.on("request", record);
    try {
      await page.goto(app.origin + "/console/accounts");
      await page.getByText(account, { exact: true }).click();
      const drawer = page.getByRole("dialog");
      await expect(drawer.getByText("观测时间", { exact: true })).toBeVisible();
      expect(reads).toEqual([]);
      const [result] = await Promise.all([
        page.waitForResponse(response => response.url().endsWith("/api/v1/accounts/refresh")),
        drawer.getByRole("button", { name: "立即刷新", exact: true }).click(),
      ]);
      expect(result.status()).toBe(200);
      expect(reads).toEqual(["/api/v1/accounts/refresh"]);
    } finally {
      page.off("request", record);
    }
  });
  const accountId = contract.accounts[0].id;
  const participantId = contract.participants[0].id;
  expect(contract.participants[0].share_percent).toBe("40");

  let connectionRevision = contract.connection_revision;
  const status = () => post<{ revision: string; pool_revision: string; entries: unknown[]; issuances?: unknown[] }>(
    "pools/weekly-wallet", { id: contract.pool_id },
  );
  const configure = async (autoAllocate: boolean) => {
    const { revision, pool_revision } = await status();
    expect(await post("pools/weekly-wallet/configure", {
      id: contract.pool_id, revision, pool_revision, enabled: true, auto_allocate: autoAllocate, calibrate_balance: false,
    })).toMatchObject({ state: "enabled", auto_allocate: autoAllocate });
  };
  const estimate = () => post<{ native_weekly: {
    observation: { used_percent: string } | null;
    latest: { id: string; connection_revision: string; observation: { observation_id: string } } | null;
  } | null }>(
    "estimates/current", { account_id: accountId },
  );
  const recommendation = () => post("pools/weekly-wallet/recommendation", { id: participantId });
  const recalculate = async (expected: object) => {
    const wallet = await post<{ participant_revision: string; binding_id: string; source_id: string; connection_revision: string; latest_read: { id: string } | null }>(
      "wallets/get", { participant_id: participantId },
    );
    await post("wallets/refresh", {
      participant_id: participantId, participant_revision: wallet.participant_revision, binding_id: wallet.binding_id,
      source_id: wallet.source_id, connection_revision: wallet.connection_revision, latest_id: wallet.latest_read?.id ?? "0",
    });
    const receipt = await post<{ requested_at: string }>("pools/weekly-wallet/recommendation/recalculate", { id: participantId });
    await expect.poll(recommendation, { timeout: 12_000 }).toMatchObject({ recalculation_queued: false, ...expected });
    expect(receipt.requested_at).toEqual(expect.any(String));
  };
  const user = async () => (await fixtureRead<{ data: { balance: number; frozen_balance: number } }>("users/21")).data;
  const ledger = async () => (await fixtureRead<{ data: { items: { value: number; notes: string }[] } }>(
    "users/21/balance-history?page=1&page_size=20",
  )).data.items;
  const adjustFixtureBalance = async (operation: "add" | "subtract", balance: number, notes: string) => {
    const result = await fetch(app.fixtureOrigin + "/api/v1/admin/users/21/balance", {
      method: "POST", signal: AbortSignal.timeout(5000),
      headers: { "X-API-Key": fixtureKey, "Content-Type": "application/json" },
      body: JSON.stringify({ operation, balance, notes }),
    });
    expect(result.status, notes).toBe(200);
  };
  const observe = (usedPercent: number, at: number, resetAt: number, cost = false) => app.browserEvent({
    kind: "observe", used_percent: usedPercent, at: new Date(at).toISOString(), reset_at: new Date(resetAt).toISOString(),
    ...(cost ? { total_cost: 4, actual_cost: 2.4 } : {}),
  });
  const collect = async (usedPercent: number, at: number, resetAt: number, cost = false) => {
    await observe(usedPercent, at, resetAt, cost);
    await app.advanceCollectionCooldown(accountId);
    const { id } = await post<{ id: string }>("monitoring/collect", {
      source_id: contract.source_id, connection_revision: connectionRevision, all: false, account_ids: [accountId],
    });
    await expect.poll(async () => {
      const run = await post<{ jobs: Array<{ state: string; reason: string }> }>("monitoring/runs/get", { id, after: "0", limit: 10 });
      const job = run.jobs[0];
      if (job?.state === "succeeded" && job.reason === "VERIFIED_PASSIVE_SNAPSHOT") return true;
      if (job?.reason !== "ALREADY_RUNNING" && job?.reason !== "COOLDOWN") return false;
      const current = await post<{ snapshot: { source_at: string; connection_revision: string } | null }>("monitoring/accounts/get", { id: accountId });
      return !!current.snapshot && current.snapshot.connection_revision === connectionRevision &&
        Date.parse(current.snapshot.source_at) === at;
    }, {
      message: "passive observation " + usedPercent + "%", timeout: 20_000,
    }).toBe(true);
  };
  const trusted = async () => {
    // Read the identifier from the verified response. During credential rotation a new
    // daily capture can start requalification between two separate requests.
    let checked!: Awaited<ReturnType<typeof estimate>>;
    await expect.poll(async () => {
      checked = await estimate();
      return checked;
    }, { timeout: 40_000 }).toMatchObject({
      native_weekly: {
        state: "ready",
        latest: {
          id: expect.any(String),
          capacity: { numerator: "50", denominator: "1" },
          cumulative: {
            confidence: "trusted",
            checkpoints: ["8", "16", "24"].map(used_percent => ({ observation: { used_percent } })),
          },
        },
        allocation: { pool_id: contract.pool_id, contract_id: contract.id, members: [
          { participant_id: participantId, share_percent: "40", capacity: { numerator: "20", denominator: "1" } },
        ] },
      },
    });
    return checked.native_weekly?.latest;
  };
  const applied = (phase: string, amount: string) => expect.poll(async () => (await status()).issuances, {
    message: "confirmed weekly wallet " + phase, timeout: 40_000,
  }).toEqual(expect.arrayContaining([expect.objectContaining({
    phase, state: "applied", application_id: expect.any(String), issuance: expect.objectContaining({ amount }),
  })]));

  await configure(false);
  await test.step("监控停用时重算明确拒绝", async () => {
    await page.goto(app.origin + "/console/balances");
    await row(page, member).getByRole("button", { name: "周额度建议", exact: true }).click();
    const dialog = page.getByRole("dialog");
    const retry = dialog.getByRole("button", { name: "重新计算", exact: true });
    const [response] = await Promise.all([
      page.waitForResponse(result => result.url().endsWith("/weekly-wallet/recommendation/recalculate")),
      retry.click(),
    ]);
    expect(response.status()).toBe(409);
    await expect(dialog.getByText("定时采集已关闭，请先开启定时采集。")).toBeVisible();
    await expect(retry).toBeEnabled();
    await expect(dialog.getByText("重算已排队。")).toHaveCount(0);
  });
  await page.goto(app.origin + "/console/connection");
  const now = Date.now();
  const publishedAt = now - 150_000;
  const reset = now + 100_000;
  const nextReset = reset + 7 * 86_400_000;

  await test.step("冻结时建立并验证可信估算", async () => {
    await observe(0, publishedAt - 30_000, reset);
    await app.browserEvent({ kind: "freeze", frozen_balance: 1 });
    await setSchedule(page, true);
    await expect.poll(async () => (await estimate()).native_weekly?.observation?.used_percent, { timeout: 20_000 }).toBe("0");
    for (const [index, percent] of [8, 16, 24].entries()) {
      await collect(percent, publishedAt - (2 - index) * 10_000, reset, true);
    }
    await trusted();
    expect(await user()).toMatchObject({ balance: 0, frozen_balance: 1 });
    await recalculate({
      state: "ready", proposal: { delta: "12", issuance: { balance: "0", frozen: "1" } },
    });
    expect(await ledger()).toHaveLength(0);
  });

  await test.step("C1 同址保存与凭据轮换保留估算、合同和发放设置", async () => {
    const original = await trusted();
    expect(original?.id).toEqual(expect.any(String));
    expect(original?.observation.observation_id).toEqual(expect.any(String));
    const grants = async () => (await json<{ grants: { capability: string; grant: { id: string } | null }[] }>(
      await page.request.get(app.origin + "/api/v1/connection/write-grants"),
    )).grants.find(row => row.capability === "wallet")?.grant?.id;
    const originalGrant = await grants();
    expect(originalGrant).toEqual(expect.any(String));
    const originalControl = await status();
    for (const [credential_action, credential] of [["keep", ""], ["replace", fixtureBearer]]) {
      const saved = await post<{ source_changed: boolean; configuration: { source_id: string; revision: string } }>("connection/save", {
        revision: connectionRevision, base_url: app.fixtureOrigin,
        credential_action, credential, confirmation: "",
      });
      expect(saved).toMatchObject({ source_changed: false, configuration: { source_id: contract.source_id } });
      expect(saved.configuration.revision).not.toBe(connectionRevision);
      connectionRevision = saved.configuration.revision;
      expect(await status()).toMatchObject({
        state: "enabled", enabled: true, auto_allocate: false,
        revision: originalControl.revision, pool_revision: originalControl.pool_revision,
      });
      expect(await grants()).toBe(originalGrant);
      await collect(24, publishedAt, reset);
      expect(await trusted()).toMatchObject({
        id: original?.id, connection_revision: original?.connection_revision, observation: original?.observation,
      });
    }
  });

  await test.step("首周容量校验最多两位小数", async () => {
    await page.goto(app.origin + "/console/pools");
    await tab(page, "额度池与份额").click();
    await button(page, "周额度发放").click();
    const dialog = page.getByRole("dialog");
    const capacity = dialog.getByLabel(/首周容量/);
    await capacity.fill("30.833");
    await expect(dialog.getByRole("alert")).toHaveText("首周容量最多保留两位小数。");
    await expect(dialog.getByRole("button", { name: "保存设置", exact: true })).toBeDisabled();
    await capacity.clear();
    const [saved] = await Promise.all([
      page.waitForResponse(response => response.url().endsWith("/api/v1/pools/weekly-wallet/configure") && response.request().method() === "POST"),
      dialog.getByRole("button", { name: "保存设置", exact: true }).click(),
    ]);
    expect(await json(saved)).toMatchObject({ state: "enabled", enabled: true, auto_allocate: false });
    expect(await ledger()).toHaveLength(0);
  });

  await test.step("同周回落和闲置后继续显示可信容量与份额", async () => {
    const published = await trusted();
    await collect(23.9, publishedAt + 1000, reset);
    expect(await trusted()).toMatchObject({ id: published?.id });
    const { saved_at: _, ...config } = await json<Record<string, unknown>>(await page.request.get(app.origin + "/api/v1/monitoring/config"));
    await post("monitoring/config/update", {
      ...config, interval_seconds: 60, stale_after_seconds: 60, near_reset_interval_seconds: 60,
    });
    await expect.poll(estimate, { timeout: 8_000 }).toMatchObject({ native_weekly: {
      state: "source_stale", observation: { used_percent: "24" }, latest: { id: published?.id }, remaining: null,
      allocation: { members: [{ participant_id: participantId, remaining: null }], reserve: { remaining: null } },
    } });
    await page.goto(app.origin + "/console/estimates");
    await expect(page.getByText("观测已过期", { exact: true })).toBeVisible();
    await expect(page.getByText("50.00", { exact: true })).toBeVisible();
    await expect(page.getByText("待更新", { exact: true })).toBeVisible();
    await button(page, "详情").click();
    const share = page.getByRole("dialog").getByRole("row").filter({ has: page.getByText(member, { exact: true }) });
    await expect(share.getByText("20.00", { exact: true })).toBeVisible();
    await expect(share.getByText("待更新", { exact: true })).toBeVisible();
  });

  await test.step("余额冻结期间自动发放并核对丢失响应的流水", async () => {
    await app.browserEvent({ kind: "lose_balance_reply" });
    await configure(true);
    await applied("settlement", "12");
    expect(await user()).toMatchObject({ balance: 12, frozen_balance: 1 });
    expect(await ledger()).toEqual([expect.objectContaining({ value: 12, notes: expect.any(String) })]);
    await app.browserEvent({ kind: "freeze", frozen_balance: 0 });
  });

  await test.step("新鲜平值观测恢复剩余量", async () => {
    await collect(24, Date.now() - 1000, reset);
    await trusted();
    await page.goto(app.origin + "/console/estimates");
    await expect(page.getByText("38.00", { exact: true })).toBeVisible();
  });

  await test.step("保留上周确认记录并在真实周期切换后预发", async () => {
    await configure(false);
    await adjustFixtureBalance("subtract", 12, "C10 previous-week consumption");
    await expect.poll(Date.now, { timeout: 115_000 }).toBeGreaterThan(reset + 1000);
    await collect(0, reset + 100, nextReset);
    await applied("advance", "6");
    expect(await user()).toMatchObject({ balance: 6 });
    // The next three expenses occur after the advance is confirmed.
    await collect(8, Date.now(), nextReset, true);
    await adjustFixtureBalance("add", 5, "C10 external top-up");
    expect(await user()).toMatchObject({ balance: 11 });
    const history = await ledger();
    expect(history.map(item => item.value).sort((a, b) => a - b)).toEqual([-12, 5, 6, 12]);
    expect(new Set(history.map(item => item.notes)).size).toBe(4);
    expect((await status()).issuances).toHaveLength(2);
  });

  await test.step("C6 外部充值、退款和扣费后仍按本周期额度补发", async () => {
    for (const percent of [16, 24]) {
      await collect(percent, Date.now(), nextReset, true);
    }
    await trusted();
    await recalculate({
      state: "ready", proposal: { delta: "4.8", issuance: { balance: "11", contributions: [{
        prior_issued: "6", gross: "12", amount: "4.8",
        settlement: { spent: "7.2", advance_spent: "6", advance_remaining: "0", historical_offset: "0" },
      }] } },
    });
    await page.goto(app.origin + "/console/balances");
    const dialog = page.getByRole("dialog");
    await row(page, member).getByRole("button", { name: "周额度建议", exact: true }).click();
    await expect(dialog.getByText(/本次发放 4\.80 · 当前余额 11\.00/)).toBeVisible();
    const submit = dialog.getByRole("button", { name: "确认发放", exact: true });
    const confirm = dialog.getByRole("checkbox", { name: "确认专用钱包" });
    const applyPath = "**/api/v1/pools/weekly-wallet/apply";
    let blockedApplies = 0;
    await page.route(applyPath, async route => {
      const reason = ++blockedApplies === 1 ? "AFFILIATE_REBATE_ACTIVE" : "BASIS_CHANGED";
      await route.fulfill({ status: 409, json: {
        defined: true, code: "WEEKLY_ISSUANCE_BLOCKED", status: 409,
        message: "Request could not be completed.", data: { retry_at: null, reason },
      } });
    });
    await confirm.check();
    await submit.click();
    await expect(dialog.getByText("Sub2API 已开启管理员充值返利，暂无法发放。")).toBeVisible();
    await expect(dialog.getByText(/本次发放 4\.80 · 当前余额 11\.00/)).toBeVisible();
    await expect(dialog.getByRole("button", { name: "重新计算", exact: true })).toBeEnabled();
    await expect(confirm).toHaveCount(0);
    await expect(submit).toHaveCount(0);
    expect(blockedApplies).toBe(1);
    await dialog.getByRole("button", { name: "读取结果", exact: true }).click();
    await expect(confirm).not.toBeChecked();
    await confirm.check();
    await Promise.all([
      page.waitForResponse(r => r.url().endsWith("/api/v1/pools/weekly-wallet/recommendation") && r.ok()),
      submit.click(),
    ]);
    await expect(dialog.getByText("建议已变化，请核对新方案后重新确认。")).toBeVisible();
    await expect(dialog.getByText(/本次发放 4\.80 · 当前余额 11\.00/)).toBeVisible();
    await expect(submit).toHaveCount(0);
    await expect(dialog.getByRole("button", { name: "重新计算", exact: true })).toBeEnabled();
    expect(blockedApplies).toBe(2);
    expect(await user()).toMatchObject({ balance: 11 });
    await page.unroute(applyPath);
    await page.goto(app.origin + "/console/balances");
    await row(page, member).getByRole("button", { name: "周额度建议", exact: true }).click();
    await adjustFixtureBalance("add", 2, "C10 external refund");
    await adjustFixtureBalance("subtract", 1, "C10 external consumption");
    await dialog.getByRole("checkbox", { name: "确认专用钱包" }).check();
    const [response] = await Promise.all([
      page.waitForResponse(r => r.url().endsWith("/api/v1/pools/weekly-wallet/apply") && r.request().method() === "POST"),
      dialog.getByRole("button", { name: "确认发放", exact: true }).click(),
    ]);
    expect(await json(response)).toMatchObject({ state: "applied", issuance: { amount: "4.8", balance: "12" } });
    await expect(dialog.getByText(/正式结算已确认/)).toBeVisible();
    expect(await user()).toMatchObject({ balance: 16.8 });
    const history = await ledger();
    expect(history.filter(item => item.notes.startsWith("sub-pool-wallet-")).map(item => item.value).sort((a, b) => a - b)).toEqual([4.8, 6, 12]);
    expect(new Set(history.map(item => item.notes)).size).toBe(history.length);
  });
  await test.step("C2 单次读数回落仍保留可信容量", async () => {
    await collect(23.9, Date.now(), nextReset);
    expect(await estimate()).toMatchObject({
      native_weekly: { state: "ready", latest: { cumulative: { confidence: "trusted" } } },
    });
  });
  await test.step("排队后只读轮询，到期和关闭后停止", async () => {
    const view = await page.context().newPage();
    try {
      const baseline = await recommendation() as object;
      let enqueues = 0, reads = 0, readsThisQueue = 0;
      await view.clock.install();
      await view.route("**/api/v1/pools/weekly-wallet/recommendation", route => {
        reads++;
        const queued = enqueues === 1 ? ++readsThisQueue === 1 : enqueues > 1;
        return route.fulfill({ json: { ...baseline, recalculation_queued: queued } });
      });
      await view.route("**/api/v1/pools/weekly-wallet/recommendation/recalculate", route => {
        enqueues++;
        readsThisQueue = 0;
        return route.fulfill({ json: { participant_id: participantId, requested_at: new Date().toISOString() } });
      });
      await view.goto(app.origin + "/console/balances");
      await row(view, member).getByRole("button", { name: "周额度建议", exact: true }).click();
      const dialog = view.getByRole("dialog");
      const retry = dialog.getByRole("button", { name: "重新计算", exact: true });
      await expect.poll(() => reads).toBe(1);
      await retry.click();
      await expect(dialog.getByText("重算已排队。")).toBeVisible();
      await expect.poll(() => readsThisQueue).toBe(1);
      await view.clock.fastForward(4_000);
      await expect(retry).toBeEnabled();
      expect(enqueues).toBe(1);
      expect(readsThisQueue).toBe(2);

      await retry.click();
      await expect(dialog.getByText("重算已排队。")).toBeVisible();
      await view.clock.fastForward(120_000);
      await expect(dialog.getByText(/后台暂未处理重算/)).toBeVisible();
      await expect(retry).toBeEnabled();
      const expired = reads;
      await view.clock.fastForward(8_000);
      expect(reads).toBe(expired);
      expect(enqueues).toBe(2);

      await retry.click();
      await expect(dialog.getByText("重算已排队。")).toBeVisible();
      await dialog.getByRole("button", { name: "关闭", exact: true }).click();
      await expect(dialog).toBeHidden();
      const closed = reads;
      await view.clock.fastForward(8_000);
      expect(reads).toBe(closed);
      expect(enqueues).toBe(3);
    } finally {
      await view.close();
    }
  });
  await test.step("C6 启用余额校准后保留外部充值与无法归属余额", async () => {
    const previous = await ledger();
    await page.goto(app.origin + "/console/pools");
    await tab(page, "额度池与份额").click();
    await button(page, "周额度发放").click();
    const dialog = page.getByRole("dialog");
    await expect(dialog.getByText(/保留外部充值及无法归属的余额/)).toBeVisible();
    await dialog.getByRole("checkbox", { name: "开启半额预发" }).uncheck();
    await dialog.getByRole("checkbox", { name: "按应有余额校准" }).check();
    const save = dialog.getByRole("button", { name: "保存设置", exact: true });
    await expect(save).toBeDisabled();
    await dialog.getByRole("button", { name: "校准预演", exact: true }).click();
    await expect(dialog.getByRole("columnheader", { name: "回收", exact: true })).toBeVisible();
    await expect(dialog.getByRole("row").filter({ has: page.getByText(member, { exact: true }) }).first()).toBeVisible();
    expect(await ledger()).toEqual(previous);
    const [saved] = await Promise.all([
      page.waitForResponse(r => r.url().endsWith("/api/v1/pools/weekly-wallet/configure") && r.request().method() === "POST"),
      save.click(),
    ]);
    expect(await json(saved)).toMatchObject({ calibrate_balance: true, enabled: false, auto_allocate: false });
    await adjustFixtureBalance("add", 5, "C6 top-up with calibration enabled");
    await recalculate({ state: "not_due", proposal: null });
    await page.goto(app.origin + "/console/balances");
    await row(page, member).getByRole("button", { name: "周额度建议", exact: true }).click();
    await expect(dialog.getByRole("button", { name: "回收过期余额", exact: true })).toHaveCount(0);
    expect(await user()).toMatchObject({ balance: 21.8 });
    expect(await ledger()).toEqual([expect.objectContaining({ value: 5, notes: "C6 top-up with calibration enabled" }), ...previous]);
  });
});

test("正式结算回收预发超额并核对次周实际超用", async ({ page }) => {
  test.setTimeout(240_000);
  const contract = await prepareBrowserWeeklyWallet(page);
  const accountId = contract.accounts[0].id, participantId = contract.participants[0].id;
  const post = async <T>(route: string, data: object) => json<T>(await page.request.post(
    app.origin + "/api/v1/" + route, { headers: { origin: app.origin }, data },
  ));
  type Issued = {
    id: string; state: string; phase: string; application_id: string;
    recorded_at: string; issuance: { amount: string };
  };
  const status = () => post<{ revision: string; pool_revision: string; issuances: Issued[] }>("pools/weekly-wallet", { id: contract.pool_id });
  const configure = async (calibrate_balance: boolean) => {
    const { revision, pool_revision } = await status();
    expect(await post("pools/weekly-wallet/configure", {
      id: contract.pool_id, revision, pool_revision, enabled: true, auto_allocate: false, calibrate_balance,
      first_week_capacity: { [accountId]: "600" },
    })).toMatchObject({ enabled: true, auto_allocate: false, calibrate_balance });
  };
  const observe = async (used_percent: number, at: number, reset: number, actual_cost?: number) => {
    await app.browserEvent({ kind: "observe", used_percent, at: new Date(at).toISOString(), reset_at: new Date(reset).toISOString(),
      ...(actual_cost === undefined ? {} : { total_cost: actual_cost, actual_cost }) });
  };
  const collect = async (percent: number, at: number, reset: number, cost?: number) => {
    await observe(percent, at, reset, cost);
    await app.advanceCollectionCooldown(accountId);
    await post("monitoring/collect", { source_id: contract.source_id, connection_revision: contract.connection_revision, all: false, account_ids: [accountId] });
    await expect.poll(async () => {
      const evidence = await post<{ native_weekly: { observation: { used_percent: string; source_at: string } | null } | null }>(
        "estimates/current", { account_id: accountId });
      return evidence.native_weekly?.observation?.used_percent;
    }, { timeout: 18_000 }).toBe(String(percent));
  };
  const queueUsage = async (start_at: string, end: number) => {
    const { account, connection_revision } = await post<{ account: { revision: string }; connection_revision: string }>(
      "accounts/get", { id: accountId },
    );
    return post("usage/days/queue", { id: accountId, revision: account.revision, source_id: contract.source_id,
      connection_revision, start_at, end_at: new Date(end).toISOString() });
  };
  const recommendation = () => post<{ recalculation_queued: boolean; proposal: { delta: string } | null }>(
    "pools/weekly-wallet/recommendation", { id: participantId },
  );
  const recalculate = async (expected: { state: string; proposal: { delta: string; [field: string]: unknown } }) => {
    const wallet = await post<{ participant_revision: string; binding_id: string; source_id: string; connection_revision: string; latest_read: { id: string } | null }>(
      "wallets/get", { participant_id: participantId });
    await post("wallets/refresh", {
      participant_id: participantId, participant_revision: wallet.participant_revision, binding_id: wallet.binding_id,
      source_id: wallet.source_id, connection_revision: wallet.connection_revision, latest_id: wallet.latest_read?.id ?? "0",
    });
    await post("pools/weekly-wallet/recommendation/recalculate", { id: participantId });
    await expect.poll(async () => {
      const current = await recommendation();
      if (!current.recalculation_queued && current.proposal?.delta !== expected.proposal.delta) {
        await post("pools/weekly-wallet/recommendation/recalculate", { id: participantId });
      }
      return current;
    }, { timeout: 25_000, intervals: [1000, 2000] }).toMatchObject({ recalculation_queued: false, ...expected });
  };

  await configure(false);
  const now = Date.now(), reset = now + 105_000, week = 7 * 86_400_000;
  await observe(0, now - 120_000, reset);
  await page.goto(app.origin + "/console/connection");
  await setSchedule(page, true);
  const advance = await test.step("按 240 的成员容量预发 120", async () => {
    await expect.poll(async () => (await status()).issuances, { timeout: 35_000 }).toEqual(expect.arrayContaining([
      expect.objectContaining({ phase: "advance", state: "applied", issuance: expect.objectContaining({ amount: "120" }) }),
    ]));
    return (await status()).issuances[0]!;
  });
  for (const [i, percent] of [8, 16, 24].entries()) {
    await collect(percent, now - (6 - i) * 10_000, reset, 20);
  }
  await expect.poll(() => post("estimates/current", { account_id: accountId }), { timeout: 35_000 }).toMatchObject({
    native_weekly: { state: "ready", latest: { cumulative: { confidence: "trusted" } } },
  });
  await app.browserEvent({ kind: "spend", actual_cost: 80 });
  await queueUsage(advance.recorded_at, Date.now());
  await recalculate({ state: "ready", proposal: { delta: "0", issuance: {
    contributions: [{ gross: "100", prior_issued: "120", advance_surplus: "20",
      settlement: { spent: "80", advance_spent: "80", advance_remaining: "40", historical_offset: "0" } }],
  } } });
  await page.goto(app.origin + "/console/balances");
  let dialog = page.getByRole("dialog");
  await row(page, member).getByRole("button", { name: "周额度建议", exact: true }).click();
  await expect(dialog.getByText("本期多发 20.00", { exact: true })).toBeVisible();
  await expect(dialog.getByText(/本期钱包已用 80\.00 · 其中预发已用 80\.00 · 预发剩余 40\.00 · 历史抵扣 0\.00/)).toBeVisible();
  await expect(dialog.getByText("本次回收 0.00 · 钱包净变动 0.00", { exact: true })).toBeVisible();
  await dialog.getByRole("button", { name: "关闭", exact: true }).click();

  const settled = await test.step("校准开启时手动回收 5，按原回执确认丢失的响应", async () => {
    await configure(true);
    await app.browserEvent({ kind: "freeze", frozen_balance: 15 });
    await recalculate({ state: "ready", proposal: { delta: "-5", reclaim_confirmation: expect.any(String) } });
    await row(page, member).getByRole("button", { name: "周额度建议", exact: true }).click();
    dialog = page.getByRole("dialog");
    await expect(dialog.getByText("可回收 5.00", { exact: true })).toBeVisible();
    await expect(dialog.getByText(/钱包净变动 -5\.00/)).toBeVisible();
    const submit = dialog.getByRole("button", { name: "确认结算", exact: true });
    await expect(submit).toBeDisabled();
    await dialog.getByRole("checkbox", { name: "确认专用钱包" }).check();
    await app.browserEvent({ kind: "delay_balance_proof" });
    const [response] = await Promise.all([
      page.waitForResponse(r => r.url().endsWith("/api/v1/pools/weekly-wallet/apply") && r.request().method() === "POST"),
      submit.click(),
    ]);
    const receipt = await json<Issued>(response);
    if (receipt.state === "rejected") {
      const adjustment = await post<{ reason: string }>("wallet-applications/get", { id: receipt.application_id });
      throw new Error("正式回收未派发，回执原因 " + adjustment.reason);
    }
    expect(receipt).toMatchObject({
      phase: "settlement", state: "unknown", application_id: expect.any(String),
      issuance: { delta: "-5", reclaim: { amount: "5", recoveries: [{ origin: "issuance:" + advance.id + ":0", amount: "5" }] } },
    });
    await app.browserEvent({ kind: "release_balance_proof" });
    expect(await post("wallet-applications/reconcile", { id: receipt.application_id })).toMatchObject({ id: receipt.application_id, state: "applied" });
    return receipt;
  });
  await test.step("期末核实已用 115，下期 50 只抵扣 15 并发放 35", async () => {
    await app.browserEvent({ kind: "freeze", frozen_balance: 0 });
    await app.browserEvent({ kind: "spend", actual_cost: 35 });
    await expect.poll(Date.now, { timeout: 115_000 }).toBeGreaterThan(reset + 1000);
    await collect(0, reset + 100, reset + week);
    await expect.poll(async () => (await status()).issuances, { timeout: 40_000 }).toEqual(expect.arrayContaining([
      expect.objectContaining({ phase: "advance", state: "applied", issuance: expect.objectContaining({
        amount: "35", contributions: [expect.objectContaining({ gross: "50", offsets: [expect.objectContaining({
          origin: "issuance:" + settled.id + ":0", amount: "15", advance_usage: expect.objectContaining({
            advance_origin: "issuance:" + advance.id + ":0", ledger_id: expect.stringMatching(/^\d+$/),
            spent: "115", recovered: "5", captures: expect.arrayContaining([expect.stringContaining(":capture:")]),
          }),
        })] })],
      }) }),
    ]));
    const history = (await fixtureRead<{ data: { items: Array<{ value: number; notes: string }> } }>(
      "users/21/balance-history?page=1&page_size=20",
    )).data.items;
    expect(history.map(item => item.value).sort((a, b) => a - b)).toEqual([-5, 35, 120]);
    expect(new Set(history.map(item => item.notes)).size).toBe(3);
    const audit = await post<{entries:{id:string; state:string; net?:string; lines:{phase:string; principal?:string; paid?:string; remaining?:string; findings:string[]; action?:string; actual?:string}[]}[]}>(
      "wallet-applications/history", { participant_id:"",pool_id:"",start_at:"",end_at:"",after:"",limit:20 });
    expect(audit.entries.find(r => r.id === "debt:issuance:"+settled.id+":0")?.lines).toMatchObject([
      {phase:"debt", principal:"15", paid:"15", remaining:"0", findings:[]},
    ]);
    expect(audit.entries.filter(r => r.state === "confirmed").map(r => Number(r.net)).sort((a,b) => a-b)).toEqual([-5,35,120]);
    for (const row of audit.entries) {
      // Automatic preflight may lose a request slot. The failed intent stays visible after its confirmed replacement.
      if (row.state === "not_dispatched") {
        expect(row.net).toBe("0");
        expect(row.lines).toMatchObject([{phase:"advance",actual:"0",findings:["replaced"]}]);
      } else {
        expect(["confirmed","local"]).toContain(row.state);
        expect(row.lines.flatMap(l => l.findings)).toEqual([]);
      }
      expect(row.lines.some(l => l.action)).toBe(false);
    }
  });
});
