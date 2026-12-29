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
//   PI_EDIT_FILE         a text file under /srv that the node page opens and edits (default /srv/pictl-browser-test.txt); run.sh
//                        makes it, owned by the user running the test, so the test can also change it from outside
//   PI_BROWSER           path to a Chrome or Chromium binary (default: the installed Google Chrome)
//   PI_DEBUG             set it to print every API answer the page gets
//   PI_SCREENSHOT        where to save a screenshot if the test fails

import { readFileSync, writeFileSync } from "node:fs";
import { finish, launch, password, problem, url } from "./harness.mjs";

const nodeId = process.env.PI_NODE_ID ?? "1";
const editFile = process.env.PI_EDIT_FILE ?? "/srv/pictl-browser-test.txt";
const hostsFile = process.env.PI_HOSTS_FILE ?? "/etc/hosts";

const browser = await launch();
const page = await (await browser.newContext({ ignoreHTTPSErrors: true })).newPage();
page.setDefaultTimeout(20_000);

page.on("response", (r) => {
  const status = r.status();
  if (process.env.PI_DEBUG && r.url().includes("/api/")) console.log("  [api]", status, r.request().method(), new URL(r.url()).pathname);
  if (status < 400) return;
  const method = r.request().method();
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
  // The browser's own line for an answer of 400 or more; the response handler above has already reported that answer.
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
    // A section can show several spinners at once (the Updates section has three cards), so wait for none to be left.
    await page.waitForFunction(() => !document.querySelector('[aria-label="Loading"]'), null, { timeout: 30000 }).catch(() => problem(`${name}: still loading`));
    const boxes = await page.locator('[role=alert][class*="text-rose-"]').allInnerTexts();
    for (const b of boxes) problem(`${name}: shows an error: ${b.trim()}`);
    console.log(`  ${name}: ok`);
  }

  // The package versions and restore points card is read only here: saving a restore point would run the runner's package
  // manager against the network, which is proven with real apt and dnf in the real-tools job instead.
  step("open the package restore points card");
  await sections.locator("button", { hasText: "Updates" }).first().click();
  await page.getByText("Versions and restore points").first().waitFor({ timeout: 15000 }).catch(() => problem("Updates: the restore points card is missing"));
  await page.getByText("Restore points", { exact: true }).first().waitFor({ timeout: 15000 }).catch(() => problem("Updates: the restore points list is missing"));
  const saved = await page.getByRole("button", { name: "Save a restore point" }).count();
  const notAvailable = await page.getByText(/not available with|agent is too old|No supported package manager/).count();
  if (saved === 0 && notAvailable === 0) problem("Updates: the card offers neither saving a restore point nor says why it cannot");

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

  // The file editor: open a file, save it, save it again without reopening, then change it from outside between
  // opening and saving and check that the page refuses to overwrite it and keeps the person's text.
  const text = () => readFileSync(editFile, "utf8");
  const editor = page.getByLabel(`Edit ${editFile}`);
  const save = async (next, what) => {
    await editor.fill(next);
    await page.getByRole("button", { name: "Review the change" }).click();
    await page.getByRole("group", { name: "Review the change" }).getByRole("button", { name: "Apply" }).click();
    await page.getByText("it was kept.", { exact: false }).waitFor();
    if (text() !== next) problem(`${what}: the page said the file was kept, but ${editFile} holds ${JSON.stringify(text())}`);
  };

  step("open a file on the node and save it");
  await sections.locator("button", { hasText: "Files" }).click();
  const dirName = editFile.split("/").slice(0, -1).filter(Boolean);
  for (const d of dirName) await page.getByRole("button", { name: `${d}/`, exact: true }).click();
  await page.getByRole("button", { name: editFile.split("/").pop(), exact: true }).click();
  await page.getByText("first text", { exact: false }).waitFor();
  await page.getByRole("button", { name: "Edit this file" }).click();
  await save("second text\n", "first save");

  step("save it a second time without opening it again");
  await save("third text\n", "second save");

  step("change it from outside between opening and saving");
  await editor.fill("my text\n");
  writeFileSync(editFile, "outside text\n");
  await page.getByRole("button", { name: "Review the change" }).click();
  await page.getByText("changed since it was opened", { exact: false }).waitFor();
  if (text() !== "outside text\n") problem(`the page overwrote a file that was changed from outside: ${editFile} holds ${JSON.stringify(text())}`);
  if ((await editor.inputValue()) !== "my text\n") problem("the person's text was lost when the file turned out to have changed");
  if (await page.getByRole("group", { name: "Review the change" }).getByRole("button", { name: "Apply" }).isEnabled()) problem("Apply can be pressed for a file that changed since it was opened");
} catch (e) {
  problem(`the test could not finish: ${e.message}`);
  await page.screenshot({ path: process.env.PI_SCREENSHOT || "browser-failure.png", fullPage: true }).catch(() => {});
} finally {
  await browser.close();
}

finish("the node page works against a real controller and agent");
