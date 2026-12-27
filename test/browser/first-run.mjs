// Follows docs/getting-started.md the way a new user does, in a real browser against a real controller and agent:
// sign in, see the node on the dashboard and the Nodes page, create a join token and read its install command,
// look through the Projects page, and walk the Kubernetes project up to the step before it builds. It runs twice,
// at a desktop width and at a phone width, and at both it fails on a page that scrolls sideways.
//
// It fails on: a console error, an uncaught page error, a failed request, an API answer of 400 or more, a step that
// does not show what the guide says it shows, and a page wider than the screen. It never presses "Build it".
//
// Needs the same setup as node-page.mjs (run.sh starts both). Settings from the environment: PI_URL,
// PI_ADMIN_PASSWORD, PI_NODE_NAME (the joined node's name, default browser-node), PI_BROWSER, PI_SCREENSHOT.

import { chromium } from "playwright-core";

const url = (process.env.PI_URL ?? "").replace(/\/$/, "");
const password = process.env.PI_ADMIN_PASSWORD ?? "";
const nodeName = process.env.PI_NODE_NAME ?? "browser-node";
if (!url || !password) {
  console.error("PI_URL and PI_ADMIN_PASSWORD are required");
  process.exit(2);
}

const problems = [];
const problem = (text) => {
  problems.push(text);
  console.error(`PROBLEM: ${text}`);
};

const browser = await chromium.launch({
  executablePath: process.env.PI_BROWSER || undefined,
  channel: process.env.PI_BROWSER ? undefined : "chrome",
  args: ["--no-proxy-server"],
});

async function walk(label, viewport, mobile) {
  console.log(`${label} (${viewport.width}x${viewport.height})`);
  const context = await browser.newContext({ ignoreHTTPSErrors: true, viewport, isMobile: mobile, hasTouch: mobile });
  const page = await context.newPage();
  page.setDefaultTimeout(20_000);
  const at = (what) => `${label}: ${what}`;
  // Pages are reached by clicking, as a person does: a full reload each time would trip the controller's rate limit.
  // A missing favicon is not something a person sees.
  const notIcon = (u) => !new URL(u).pathname.startsWith("/favicon");
  page.on("response", (r) => {
    if (r.status() >= 400 && notIcon(r.url())) problem(at(`${r.request().method()} ${new URL(r.url()).pathname} answered ${r.status()}`));
  });
  page.on("requestfailed", (r) => {
    const why = r.failure()?.errorText ?? "failed";
    if (why !== "net::ERR_ABORTED") problem(at(`${r.method()} ${new URL(r.url()).pathname} failed: ${why}`));
  });
  page.on("pageerror", (e) => problem(at(`uncaught error in the page: ${e.message}`)));
  page.on("console", (m) => {
    if (m.type() !== "error") return;
    if (m.text().startsWith("Failed to load resource") && m.location().url) return; // reported by the response handler
    problem(at(`console error: ${m.text()}`));
  });
  const noSidewaysScroll = async (where) => {
    const { sw, cw } = await page.evaluate(() => ({ sw: document.documentElement.scrollWidth, cw: document.documentElement.clientWidth }));
    if (sw > cw) problem(at(`${where} is ${sw}px wide on a ${cw}px screen`));
  };
  const step = (text) => console.log(`  - ${text}`);

  try {
    step("sign in");
    await page.goto(`${url}/`);
    await page.waitForURL(/\/login/);
    await noSidewaysScroll("the sign-in page");
    await page.fill("input[autocomplete=username]", "admin");
    await page.fill("input[type=password]", password);
    await page.click("button[type=submit]");
    await page.getByText("Your fleet").waitFor();
    await page.getByText(nodeName).first().waitFor();
    await noSidewaysScroll("the dashboard");

    step("a new install greets the person, since this machine is the only node and nothing is built yet");
    await page.getByText("Welcome to Pi Controller").waitFor();

    step("the Nodes page lists the node");
    await page.getByRole("link", { name: "Nodes", exact: true }).click();
    await page.locator(`a[href^="/nodes/"]:visible`, { hasText: nodeName }).first().waitFor();
    await noSidewaysScroll("the Nodes page");

    // Below the small breakpoint the table is a list of cards, so there is no row to click.
    const row = page.locator("tbody tr:visible", { hasText: nodeName }).first();
    if (await row.count()) {
      step("clicking anywhere on a node's row opens that node");
      await row.locator("td").last().click();
      await page.waitForURL(/\/nodes\/\d+/);
      await page.getByRole("link", { name: "Nodes", exact: true }).click();
      await page.locator(`a[href^="/nodes/"]:visible`, { hasText: nodeName }).first().waitFor();
    }

    step("create a join token and read the install command");
    await page.getByRole("link", { name: "Add node" }).click();
    await page.getByRole("button", { name: "Create token" }).click();
    const command = page.locator("pre, code", { hasText: "install.sh" }).first();
    await command.waitFor();
    const text = await command.innerText();
    for (const part of ["install.sh", "--server", "--token", "--pin"]) {
      if (!text.includes(part)) problem(at(`the install command has no ${part}: ${text.slice(0, 80)}`));
    }
    await noSidewaysScroll("the Add a node page");

    step("the Projects page offers the first projects");
    await page.getByRole("link", { name: "Projects", exact: true }).click();
    await page.getByText("Your first Kubernetes cluster").first().waitFor();
    await page.getByText("Blink an LED").first().waitFor();
    await noSidewaysScroll("the Projects page");

    step("walk the Kubernetes project up to the build");
    await page.getByRole("link", { name: /Your first Kubernetes cluster/ }).first().click();
    await page.getByRole("button", { name: /^One node/ }).click();
    const options = await page.locator("select option").allInnerTexts();
    const index = options.findIndex((o) => o.includes(nodeName));
    if (index < 1) problem(at(`the node is not offered for the control plane: ${options.join(" | ")}`));
    else await page.locator("select").selectOption({ index });
    await page.getByRole("button", { name: "Next" }).click();
    await page.getByRole("button", { name: "Build it" }).waitFor();
    await noSidewaysScroll("the Review step");
  } catch (e) {
    problem(at(`the test could not finish: ${e.message}`));
    await page.screenshot({ path: process.env.PI_SCREENSHOT || "browser-failure.png", fullPage: true }).catch(() => {});
  } finally {
    await context.close();
  }
}

try {
  await walk("desktop", { width: 1280, height: 800 }, false);
  await walk("phone", { width: 390, height: 844 }, true);
} finally {
  await browser.close();
}

if (problems.length > 0) {
  console.error(`\n${problems.length} problem(s)`);
  process.exit(1);
}
console.log("\nthe first-run path works against a real controller and agent");
