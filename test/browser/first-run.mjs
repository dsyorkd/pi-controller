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

import { failed, finish, launch, newPage, nodeName, noSidewaysScroll, problem, signIn, step } from "./harness.mjs";

const browser = await launch();

async function walk(label, viewport, mobile) {
  console.log(`${label} (${viewport.width}x${viewport.height})`);
  const { context, page, at } = await newPage(browser, label, viewport, mobile);
  const noScroll = (where) => noSidewaysScroll(page, at, where);

  try {
    step("sign in");
    await signIn(page, () => noScroll("the sign-in page"));
    await page.getByText(nodeName).first().waitFor();
    await noScroll("the dashboard");

    step("a new install greets the person, since this machine is the only node and nothing is built yet");
    await page.getByText("Welcome to Pi Controller").waitFor();

    step("the Nodes page lists the node");
    await page.getByRole("link", { name: "Nodes", exact: true }).click();
    await page.locator(`a[href^="/nodes/"]:visible`, { hasText: nodeName }).first().waitFor();
    await noScroll("the Nodes page");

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
    await noScroll("the Add a node page");

    step("the Projects page offers the first projects");
    await page.getByRole("link", { name: "Projects", exact: true }).click();
    await page.getByText("Your first Kubernetes cluster").first().waitFor();
    await page.getByText("Blink an LED").first().waitFor();
    await noScroll("the Projects page");

    step("walk the Kubernetes project up to the build");
    await page.getByRole("link", { name: /Your first Kubernetes cluster/ }).first().click();
    await page.getByRole("button", { name: /^One node/ }).click();
    const options = await page.locator("select option").allInnerTexts();
    const index = options.findIndex((o) => o.includes(nodeName));
    if (index < 1) problem(at(`the node is not offered for the control plane: ${options.join(" | ")}`));
    else await page.locator("select").selectOption({ index });
    await page.getByRole("button", { name: "Next" }).click();
    await page.getByRole("button", { name: "Build it" }).waitFor();
    await noScroll("the Review step");
  } catch (e) {
    await failed(page, at, e);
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

finish("the first-run path works against a real controller and agent");
