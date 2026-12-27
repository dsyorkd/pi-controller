// What the three browser tests share: the settings from the environment, the list of problems, a browser that
// watches pages for faults (first-run.mjs and certificates.mjs), and the sign-in.

import { chromium } from "playwright-core";

export const url = (process.env.PI_URL ?? "").replace(/\/$/, "");
export const password = process.env.PI_ADMIN_PASSWORD ?? "";
export const nodeName = process.env.PI_NODE_NAME ?? "browser-node";
if (!url || !password) {
  console.error("PI_URL and PI_ADMIN_PASSWORD are required");
  process.exit(2);
}

const problems = [];
export const problem = (text) => {
  problems.push(text);
  console.error(`PROBLEM: ${text}`);
};
export const step = (text) => console.log(`  - ${text}`);

export const launch = () =>
  chromium.launch({
    executablePath: process.env.PI_BROWSER || undefined,
    channel: process.env.PI_BROWSER ? undefined : "chrome",
    args: ["--no-proxy-server"],
  });

export async function newPage(browser, label, viewport, mobile = false) {
  const context = await browser.newContext({ ignoreHTTPSErrors: true, viewport, isMobile: mobile, hasTouch: mobile });
  const page = await context.newPage();
  page.setDefaultTimeout(20_000);
  return { context, page, at: watch(page, label) };
}

// Reports an answer of 400 or more, a failed request, an uncaught error and a console error. A test that expects the
// controller to refuse something sets `allowed.refusal` to the path it expects to be refused with a 400.
export const allowed = { refusal: "" };

function watch(page, label) {
  const at = (what) => `${label}: ${what}`;
  const path = (u) => new URL(u).pathname;
  // A missing favicon is not something a person sees.
  const notIcon = (u) => !path(u).startsWith("/favicon");
  page.on("response", (r) => {
    // "No replacement of the root is under way" is the normal answer on a fresh install, not a failure.
    if (r.status() === 404 && r.request().method() === "GET" && path(r.url()) === "/api/v1/ca/replacement") return;
    if (allowed.refusal && r.status() === 400 && path(r.url()) === allowed.refusal) return;
    if (r.status() >= 400 && notIcon(r.url())) problem(at(`${r.request().method()} ${path(r.url())} answered ${r.status()}`));
  });
  page.on("requestfailed", (r) => {
    const why = r.failure()?.errorText ?? "failed";
    if (why !== "net::ERR_ABORTED") problem(at(`${r.method()} ${path(r.url())} failed: ${why}`));
  });
  page.on("pageerror", (e) => problem(at(`uncaught error in the page: ${e.message}`)));
  page.on("console", (m) => {
    if (m.type() !== "error") return;
    if (m.text().startsWith("Failed to load resource") && m.location().url) return; // reported by the response handler
    problem(at(`console error: ${m.text()}`));
  });
  return at;
}

export async function noSidewaysScroll(page, at, where) {
  const { sw, cw } = await page.evaluate(() => ({ sw: document.documentElement.scrollWidth, cw: document.documentElement.clientWidth }));
  if (sw > cw) problem(at(`${where} is ${sw}px wide on a ${cw}px screen`));
}

// Pages are reached by clicking after this, as a person does: a full reload would sign the page out and trip the
// controller's rate limit.
export async function signIn(page, afterLogin) {
  await page.goto(`${url}/`);
  await page.waitForURL(/\/login/);
  await afterLogin?.();
  await page.fill("input[autocomplete=username]", "admin");
  await page.fill("input[type=password]", password);
  await page.click("button[type=submit]");
  await page.getByText("Your fleet").waitFor();
}

export async function failed(page, at, e) {
  problem(at(`the test could not finish: ${e.message}`));
  await page.screenshot({ path: process.env.PI_SCREENSHOT || "browser-failure.png", fullPage: true }).catch(() => {});
}

export function finish(done) {
  if (problems.length > 0) {
    console.error(`\n${problems.length} problem(s)`);
    process.exit(1);
  }
  console.log(`\n${done}`);
}
