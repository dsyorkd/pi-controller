// The Updates page against a real controller, a real agent and a real K3s: plan an update of the cluster's one node,
// read what the plan says, start it, watch it finish, then stop a second one part way and roll that node back from the page. run.sh starts everything,
// gives the node one pending security update from a small local package archive, and afterwards checks on the machine
// that the package really moved to the new version and back, and that the node is schedulable again.
//
// It changes nothing outside the package the test made. It never allows a restart, so the machine is never restarted.
// It fails on: a console error, an uncaught page error, a failed request, an API answer of 400 or more, the page's "This
// page hit a problem" box, a step that does not show what the page promises, and a page wider than the screen.
//
// Settings from the environment: PI_URL, PI_ADMIN_PASSWORD, PI_NODE_NAME (the joined node, default browser-node),
// PI_CLUSTER (default browser-cluster), PI_PACKAGE (the package with a pending update), PI_PHASE (plan | update | rollback | undo, undo only when asked for;
// default all three, in that order, with the machine checked by run.sh between them), PI_BROWSER, PI_SCREENSHOT.

import { failed, finish, launch, newPage, nodeName, noSidewaysScroll, problem, signIn, step } from "./harness.mjs";

const cluster = process.env.PI_CLUSTER ?? "browser-cluster";
const pkg = process.env.PI_PACKAGE ?? "pictl-browser-demo";
const phase = process.env.PI_PHASE ?? "all";
const want = (p) => phase === "all" || phase === p;

const browser = await launch();
const { page, at } = await newPage(browser, "desktop", { width: 1280, height: 900 });

async function noErrorBox(where) {
  if (await page.getByText("This page hit a problem").count()) problem(at(`${where} shows the error box`));
}

// Starting an update changes the machine the agent runs on, so it is only started when the plan names the one demo package and
// nothing else. It throws (and so ends the test) rather than start something bigger than the test made.
async function planNamesOnlyTheDemoPackage() {
  const plan = page.getByLabel("The plan", { exact: true });
  await plan.waitFor();
  const said = (await plan.innerText()).replace(/\n/g, " ");
  const counts = [...said.matchAll(/upgrade (\d+) (?:security )?packages?/g)].map((m) => Number(m[1]));
  if (counts.length !== 1 || counts[0] !== 1) throw new Error(`the plan does not name exactly one package to upgrade, so Start is not pressed: "${said}"`);
  const row = plan.locator("ol > li", { hasText: nodeName }).first();
  const toggle = row.getByText(/Show the 1 package/);
  if (await toggle.count()) await toggle.click();
  const names = (await row.innerText()).replace(/\n/g, " ");
  if (!names.includes(pkg)) throw new Error(`the plan does not name ${pkg}, so Start is not pressed: "${names}"`);
  if (/K3s to v?\d/.test(said)) throw new Error(`the plan upgrades K3s, so Start is not pressed: "${said}"`);
}

try {
  step("sign in and open Updates from the sidebar");
  await signIn(page);
  await page.getByRole("link", { name: "Updates", exact: true }).click();
  await page.getByText("Plan an update").waitFor();

  if (want("plan")) {
    step("plan a security update: nothing restarts, one server is allowed");
    await page.getByLabel(/Restart a node when its updates need it/).uncheck();
    await page.getByLabel(/Allow a cluster with fewer than three servers/).check();
    await page.getByRole("button", { name: "Show the plan" }).click();
    const plan = page.getByLabel("The plan", { exact: true });
    await plan.waitFor();
    const row = plan.locator("ol > li", { hasText: nodeName }).first();
    await row.waitFor();
    const said = (await row.innerText()).replace(/\n/g, " ");
    if (!/upgrade 1 security package/.test(said)) problem(at(`the plan says "${said}" for ${nodeName}, not one security package`));
    if (/restart/.test(said)) problem(at(`the plan restarts ${nodeName} although restarts are not allowed: "${said}"`));
    await row.getByText(/Show the 1 package/).click();
    await row.getByText(pkg).waitFor();
    await noErrorBox("the plan");
    await noSidewaysScroll(page, at, "the Updates page with a plan");

    step("a changed choice drops the plan; showing it again brings it back");
    await page.getByLabel(/Restart a node when its updates need it/).check();
    await page.getByLabel("The plan", { exact: true }).waitFor({ state: "detached", timeout: 5_000 }).catch(() => problem(at("the plan stayed on screen after a choice it was made from changed")));
    await page.getByLabel(/Restart a node when its updates need it/).uncheck();
    await page.getByRole("button", { name: "Show the plan" }).click();
    await plan.locator("ol > li", { hasText: nodeName }).first().waitFor();
  }

  if (want("update")) {
    if (!want("plan")) {
      await page.getByLabel(/Restart a node when its updates need it/).uncheck();
      await page.getByLabel(/Allow a cluster with fewer than three servers/).check();
      await page.getByRole("button", { name: "Show the plan" }).click();
      await page.getByLabel("The plan", { exact: true }).locator("ol > li", { hasText: nodeName }).first().waitFor();
    }
    step("start it and watch it finish");
    // The controller runs on this machine, so the node is the one that serves this page: the plan asks for that to be confirmed.
    const serves = page.getByLabel(/One node serves this page/);
    if (await serves.count()) await serves.check();
    else problem(at("the plan does not ask about the node that serves the page, although the controller runs on it"));
    await planNamesOnlyTheDemoPackage();
    const start = page.getByRole("button", { name: "Start the rolling update" });
    if (await start.isDisabled()) problem(at(`Start is disabled: ${await page.getByText(/The plan still asks|Confirm /).first().innerText().catch(() => "no reason shown")}`));
    await start.click();
    await page.getByText(`Update of ${cluster}`).waitFor();
    await page.getByText("Done", { exact: true }).first().waitFor({ timeout: 240_000 });
    await noErrorBox("the finished update");
    if (await page.getByText("Paused", { exact: true }).count()) problem(at("the update paused: " + (await page.locator("[role=status], .text-amber-200").first().innerText().catch(() => ""))));
    await page.getByRole("button", { name: "Keep as it is" }).first().waitFor(); // a finished update still holds its restore point until it is let go
    await noSidewaysScroll(page, at, "the Updates page after the update");
  }

  if (want("rollback")) {
    step("let go of the finished update's restore point from the page");
    await page.getByRole("button", { name: "Keep as it is" }).first().click();
    await page.getByRole("alertdialog").getByRole("button", { name: /^Keep it/ }).click();
    await page.getByText("Let go (not rolled back)").first().waitFor();

    step("start another update, stop it once the node is changed, and roll the node back");
    await page.getByLabel(/Restart a node when its updates need it/).uncheck();
    await page.getByLabel(/Allow a cluster with fewer than three servers/).check();
    await page.getByRole("button", { name: "Show the plan" }).click();
    await page.getByLabel("The plan", { exact: true }).locator("ol > li", { hasText: nodeName }).first().waitFor();
    const serves = page.getByLabel(/One node serves this page/);
    if (await serves.count()) await serves.check();
    await planNamesOnlyTheDemoPackage();
    await page.getByRole("button", { name: "Start the rolling update" }).click();
    await page.getByText(`Update of ${cluster}`).waitFor();
    // The package is upgraded within seconds; the update then waits out its soak time, which is when it is stopped.
    const line = page.locator("li", { hasText: nodeName }).filter({ hasText: /Updating: (soak|watching that it stays healthy)/ });
    await line.first().waitFor({ timeout: 240_000 });
    await page.getByRole("button", { name: "Stop the update" }).first().click();
    await page.getByRole("alertdialog").getByRole("button", { name: "Stop the update" }).click();
    await page.getByText("Stopped", { exact: true }).first().waitFor({ timeout: 120_000 });
    await page.getByRole("button", { name: "Roll back" }).first().click();
    await page.getByRole("alertdialog").getByRole("button", { name: "Roll back" }).click();
    await page.getByText("Rolled back", { exact: true }).first().waitFor({ timeout: 240_000 });
    await noErrorBox("the rolled back update");
    await noSidewaysScroll(page, at, "the Updates page after the rollback");
  }


  if (phase === "undo") {
    step("roll a finished update back from the page: its restore point is still there");
    await page.getByText("Finished", { exact: true }).first().waitFor();
    await page.getByRole("button", { name: "Roll back" }).first().click();
    await page.getByRole("alertdialog").getByRole("button", { name: "Roll back" }).click();
    await page.getByText("Rolled back", { exact: true }).first().waitFor({ timeout: 240_000 });
    await noErrorBox("the rolled back finished update");
    await page.getByRole("button", { name: "Roll back" }).first().waitFor({ state: "detached", timeout: 15_000 })
      .catch(async () => problem(at("Roll back is still offered after the node was rolled back: " + (await page.locator("main").innerText().catch(() => "")).replace(/\n+/g, " | ").slice(0, 700))));
    await noSidewaysScroll(page, at, "the Updates page after rolling back a finished update");
  }
} catch (e) {
  await failed(page, at, e);
} finally {
  await browser.close();
}
finish("Updates page: planned, updated and rolled back a real node.");
