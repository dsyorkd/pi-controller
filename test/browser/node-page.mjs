// Opens a node's page in a real browser, goes through every tab of its System view and makes one harmless change
// through the page (a hosts-file line), then checks the change on the node itself and takes it away again.
//
// It fails on: a console error, an uncaught page error, a failed request, an API answer of 400 or more, a tab that
// shows an error box or never stops loading, and a change that does not show up on the node (or does not go away).
//
// Needs a running controller with the web UI embedded and an agent that has joined it: run.sh sets that up. Settings
// come from the environment:
//   PI_URL               the controller, such as https://127.0.0.1:18080 (a self-signed certificate is accepted)
//   PI_ADMIN_PASSWORD    the admin's password
//   PI_NODE_ID           the node's id (default 1)
//   PI_HOSTS_FILE        the node's hosts file, read to check the change (default /etc/hosts)
//   PI_BROWSER           path to a Chrome or Chromium binary (default: the installed Google Chrome)
//   PI_DEBUG             set it to print every API answer the page gets
//   PI_SCREENSHOT        where to save a screenshot if the test fails

import { readFileSync } from "node:fs";
import { chromium } from "playwright-core";

const url = (process.env.PI_URL ?? "").replace(/\/$/, "");
const password = process.env.PI_ADMIN_PASSWORD ?? "";
const nodeId = process.env.PI_NODE_ID ?? "1";
const hostsFile = process.env.PI_HOSTS_FILE ?? "/etc/hosts";
if (!url || !password) {
  console.error("PI_URL and PI_ADMIN_PASSWORD are required");
  process.exit(2);
}

// Answers the page is allowed to get that are not a fault. Each one needs a reason.
const expected = [
  {
    // The page asks for the newest change on the node; a node nobody has changed yet answers 404, and it reads that as
    // "none yet". The browser logs any 404 as a console error, so both the answer and that log line are let through.
    method: "GET",
    path: new RegExp(`^/api/v1/nodes/${nodeId}/system/changes/latest$`),
    status: 404,
  },
];

const problems = [];
const problem = (text) => {
  problems.push(text);
  console.error(`PROBLEM: ${text}`);
};
const isExpected = (method, rawUrl, status) => {
  const u = new URL(rawUrl);
  return expected.some((e) => e.method === method && e.status === status && e.path.test(u.pathname));
};

const browser = await chromium.launch({
  executablePath: process.env.PI_BROWSER || undefined,
  channel: process.env.PI_BROWSER ? undefined : "chrome",
  args: ["--no-proxy-server"],
});
const page = await (await browser.newContext({ ignoreHTTPSErrors: true })).newPage();
page.setDefaultTimeout(20_000);

page.on("response", (r) => {
  const status = r.status();
  if (process.env.PI_DEBUG && r.url().includes("/api/")) console.log("  [api]", status, r.request().method(), new URL(r.url()).pathname);
  if (status < 400) return;
  const method = r.request().method();
  if (isExpected(method, r.url(), status)) return;
  problem(`${method} ${new URL(r.url()).pathname} answered ${status}`);
});
page.on("requestfailed", (r) => {
  const why = r.failure()?.errorText ?? "failed";
  // A request the page itself cancelled (a tab was left while it was loading) is not a fault.
  if (why === "net::ERR_ABORTED") return;
  problem(`${r.method()} ${new URL(r.url()).pathname} failed: ${why}`);
});
page.on("pageerror", (e) => problem(`uncaught error in the page: ${e.message}`));
page.on("console", (m) => {
  if (m.type() !== "error") return;
  // The browser's own line for an answer of 400 or more; the response handler above already judged that answer.
  if (m.text().startsWith("Failed to load resource") && m.location().url) return;
  problem(`console error: ${m.text()}`);
});

const step = (text) => console.log(`- ${text}`);

try {
  step("sign in");
  await page.goto(`${url}/`);
  await page.fill("input[autocomplete=username]", "admin");
  await page.fill("input[type=password]", password);
  await page.click("button[type=submit]");
  await page.getByRole("link", { name: "Nodes", exact: true }).click();
  await page.locator(`a[href="/nodes/${nodeId}"]:visible`).first().click();

  step("open the node's System view");
  await page.getByRole("button", { name: "System", exact: true }).click();
  const sections = page.locator('nav[aria-label="System sections"]');
  await sections.waitFor();
  const names = await sections.locator("button").allInnerTexts();
  if (names.length < 5) problem(`only ${names.length} sections in the System view: ${names.join(", ")}`);

  for (const name of names) {
    await sections.locator("button", { hasText: name }).first().click();
    await page.waitForLoadState("networkidle");
    // The spinner is gone and no error box is showing. Warnings also use role=alert, so only the red ones count.
    await page.locator('[aria-label="Loading"]').waitFor({ state: "detached" }).catch(() => problem(`${name}: still loading`));
    const boxes = await page.locator('[role=alert][class*="text-rose-"]').allInnerTexts();
    for (const b of boxes) problem(`${name}: shows an error: ${b.trim()}`);
    console.log(`  ${name}: ok`);
  }

  const line = "192.0.2.77 browser-test.invalid";
  const onNode = () => readFileSync(hostsFile, "utf8").split("\n").some((l) => l.startsWith(line) && l.includes("# pi-controller"));

  step("add a hosts line through the page");
  await sections.locator("button", { hasText: "Names" }).click();
  await page.getByLabel("Address").fill("192.0.2.77");
  await page.getByLabel("Names", { exact: true }).fill("browser-test.invalid");
  await page.getByRole("button", { name: "Review" }).click();
  const review = page.getByRole("group", { name: "Review the change" });
  await review.getByRole("button", { name: "Apply" }).click();
  await page.getByText("it was kept.", { exact: false }).waitFor();
  if (!onNode()) problem(`the page said the line was kept, but ${hostsFile} does not have it`);

  step("take it away again");
  await page.getByRole("listitem").filter({ hasText: "browser-test.invalid" }).getByRole("button", { name: "Remove" }).click();
  await page.getByRole("group", { name: "Review the change" }).getByRole("button", { name: "Apply" }).click();
  await page.getByText(/confirmed/).first().waitFor();
  await page.waitForLoadState("networkidle");
  if (onNode()) problem(`the line is still in ${hostsFile} after Remove`);
} catch (e) {
  problem(`the test could not finish: ${e.message}`);
  await page.screenshot({ path: process.env.PI_SCREENSHOT || "browser-failure.png", fullPage: true }).catch(() => {});
} finally {
  await browser.close();
}

if (problems.length > 0) {
  console.error(`\n${problems.length} problem(s)`);
  process.exit(1);
}
console.log("\nthe node page works against a real controller and agent");
