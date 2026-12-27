// Follows docs/ca.md's quick start in a real browser against a real controller and agent: sign in, create the
// certificate authority on the Certificates page, and look at what a newcomer sees straight after (this is where the
// page once crashed, because the list of issued certificates was null), ask every node what trusting the CA would
// change, issue a certificate for a service and see it in the expiry list, then open the public /trust page at a
// phone's width and check its QR code loads.
//
// It never applies the trust change to the node, so nothing on this machine changes. It fails on: a console error, an
// uncaught page error, a failed request, an API answer of 400 or more, the page's "This page hit a problem" box, a step
// that does not show what the guide says, and a page wider than the screen.
//
// Needs the same setup as node-page.mjs (run.sh starts it). Settings from the environment: PI_URL, PI_ADMIN_PASSWORD,
// PI_NODE_NAME (the joined node's name, default browser-node), PI_BROWSER, PI_SCREENSHOT.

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
const step = (text) => console.log(`  - ${text}`);

const browser = await chromium.launch({
  executablePath: process.env.PI_BROWSER || undefined,
  channel: process.env.PI_BROWSER ? undefined : "chrome",
  args: ["--no-proxy-server"],
});

let expectRefusal = false; // set while the test asks for a certificate it expects to be refused

function watch(page, label) {
  const at = (what) => `${label}: ${what}`;
  const notIcon = (u) => !new URL(u).pathname.startsWith("/favicon");
  page.on("response", (r) => {
    if (expectRefusal && r.status() === 400 && new URL(r.url()).pathname === "/api/v1/ca/issue") return;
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
  return at;
}

async function noSidewaysScroll(page, at, where) {
  const { sw, cw } = await page.evaluate(() => ({ sw: document.documentElement.scrollWidth, cw: document.documentElement.clientWidth }));
  if (sw > cw) problem(at(`${where} is ${sw}px wide on a ${cw}px screen`));
}

async function noErrorBox(page, at, where) {
  if (await page.getByText("This page hit a problem").count()) problem(at(`${where} shows the error box`));
}

let fingerprint = "";
const context = await browser.newContext({ ignoreHTTPSErrors: true, viewport: { width: 1280, height: 900 } });
const page = await context.newPage();
page.setDefaultTimeout(20_000);
const at = watch(page, "desktop");
try {
  step("sign in");
  await page.goto(`${url}/`);
  await page.waitForURL(/\/login/);
  await page.fill("input[autocomplete=username]", "admin");
  await page.fill("input[type=password]", password);
  await page.click("button[type=submit]");
  await page.getByText("Your fleet").waitFor();

  step("create the certificate authority and see the page that follows");
  // Reached by the sidebar link, as a person does: a full reload would sign the page out.
  await page.getByRole("link", { name: "Certificates", exact: true }).click();
  await page.getByRole("button", { name: "Create certificate authority" }).click();
  await page.getByText("Ready.").waitFor();
  await page.getByText("Issue a certificate for a service").waitFor();
  await page.getByText("No certificates yet.").first().waitFor();
  await noErrorBox(page, at, "the Certificates page after the authority is created");
  fingerprint = (await page.locator("p.font-mono").first().innerText()).trim();
  if (!/^([0-9A-F]{2}:){31}[0-9A-F]{2}$/.test(fingerprint)) problem(at(`the fingerprint does not look like one: ${fingerprint}`));
  await noSidewaysScroll(page, at, "the Certificates page");

  step("every node is asked what trusting the CA would change, and nothing is applied");
  await page.getByRole("button", { name: /^Review \d+ nodes?$/ }).click();
  const row = page.locator("li", { hasText: nodeName }).first();
  await row.waitFor();
  const said = await row.innerText();
  if (!/will trust the CA/.test(said)) problem(at(`${nodeName} is not offered the trust change: ${said.replace(/\n/g, " ")}`));

  step("issue a certificate for a service and see it in the expiry list");
  await page.locator("select").selectOption("grafana");
  await page.getByPlaceholder("pve.home.arpa").fill("grafana.home.arpa");
  await page.getByRole("button", { name: "Issue certificate" }).click();
  await page.getByRole("button", { name: "Private key" }).waitFor();
  await page.getByRole("button", { name: "Full chain" }).waitFor();
  await page.getByText(/days left/).first().waitFor();
  await noErrorBox(page, at, "the Certificates page after a certificate is issued");

  step("a name outside the root's limits is refused with a reason");
  expectRefusal = true;
  await page.getByPlaceholder("pve.home.arpa").fill("grafana.example.com");
  await page.getByRole("button", { name: "Issue certificate" }).click();
  await page.getByText(/outside what this fleet's root may sign/).waitFor();
  expectRefusal = false;
} catch (e) {
  problem(at(`the test could not finish: ${e.message}`));
  await page.screenshot({ path: process.env.PI_SCREENSHOT || "browser-failure.png", fullPage: true }).catch(() => {});
} finally {
  await context.close();
}

step("the public /trust page at a phone's width shows the same fingerprint and a QR code that loads");
const phone = await browser.newContext({ ignoreHTTPSErrors: true, viewport: { width: 390, height: 844 }, isMobile: true, hasTouch: true });
const p2 = await phone.newPage();
p2.setDefaultTimeout(20_000);
const at2 = watch(p2, "phone");
try {
  await p2.goto(`${url}/trust`);
  await p2.getByText("Trust Pi Controller").waitFor();
  const body = await p2.locator("body").innerText();
  if (fingerprint && !body.includes(fingerprint)) problem(at2("the /trust page does not show the authority's fingerprint"));
  for (const label of ["Download profile", "Download .cer", "Download .crt"]) {
    if (!(await p2.getByRole("link", { name: label }).count())) problem(at2(`the /trust page has no "${label}" link`));
  }
  const loaded = await p2.locator("img[alt^='QR code']").evaluate((img) => img.complete && img.naturalWidth > 0);
  if (!loaded) problem(at2("the QR code did not load"));
  await noSidewaysScroll(p2, at2, "the /trust page");
} catch (e) {
  problem(at2(`the test could not finish: ${e.message}`));
} finally {
  await phone.close();
  await browser.close();
}

if (problems.length > 0) {
  console.error(`\n${problems.length} problem(s)`);
  process.exit(1);
}
console.log("\nthe certificate authority path works against a real controller and agent");
