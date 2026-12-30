// Opens the pages that manage a cluster, in a real browser against a real controller, a real agent and a real K3s:
// the cluster list (the whole card is the link), the explorer's Pods, Workloads, Nodes and All objects tabs (read a
// pod, a workload and a node, and open an object's YAML), the network map's cluster layer, and the node page's history
// charts. It changes nothing in the cluster: the YAML editor is opened and closed, never saved.
//
// It fails on: a console error, an uncaught page error, a failed request, an API answer of 400 or more, the page's
// "This page hit a problem" box, a page that does not show what it should, and a page wider than the screen.
//
// Needs the controller, the agent and the seeded cluster that run.sh sets up. Settings from the environment: PI_URL,
// PI_ADMIN_PASSWORD, PI_NODE_NAME (the node that is in the cluster, default browser-node), PI_CLUSTER (default
// browser-cluster), PI_CLUSTER_LIVE=0 to skip what needs a reachable cluster, PI_HISTORY_WAIT_SECONDS (how long to wait
// for the first history point, default 240), PI_BROWSER, PI_SCREENSHOT.

import { failed, finish, launch, newPage, nodeName, noSidewaysScroll, problem, signIn, step } from "./harness.mjs";

const clusterName = process.env.PI_CLUSTER ?? "browser-cluster";
const live = process.env.PI_CLUSTER_LIVE !== "0";
const historyWait = Number(process.env.PI_HISTORY_WAIT_SECONDS ?? "240") * 1000;

const browser = await launch();
const { page, at } = await newPage(browser, "desktop", { width: 1280, height: 900 });

async function noErrorBox(where) {
  if (await page.getByText("This page hit a problem").count()) problem(at(`${where} shows the error box`));
  await noSidewaysScroll(page, at, where);
}
const tab = (name) => page.getByRole("tab", { name, exact: true });

try {
  step("sign in");
  await signIn(page);

  step("the whole cluster card opens the cluster, not only its name");
  await page.getByRole("link", { name: "Clusters", exact: true }).click();
  const card = page.locator("li", { hasText: clusterName }).first();
  await card.waitFor();
  const box = await card.boundingBox();
  if (!box) throw new Error("the cluster card has no size");
  // The right-hand edge of the card is blank space beside the status badge; a click there must still go in.
  await card.click({ position: { x: box.width - 6, y: box.height / 2 } });
  await page.waitForURL(/\/clusters\/\d+$/);
  await page.getByText(clusterName).first().waitFor();
  await noErrorBox("the cluster page");

  step("explore it");
  await page.getByRole("link", { name: /Explore/ }).first().click();
  await page.waitForURL(/\/clusters\/\d+\/explore$/);
  await page.getByRole("heading", { name: `Explore ${clusterName}` }).waitFor();
  for (const t of ["Pods", "Workloads & services", "Nodes", "All objects", "Events"]) {
    if (!(await tab(t).count())) problem(at(`the explorer has no "${t}" tab`));
  }

  if (live) {
    step("read a pod");
    const podRow = page.getByRole("row").filter({ hasText: "coredns" }).first();
    await podRow.waitFor();
    const podName = (await podRow.getByRole("button").first().innerText()).trim();
    await podRow.getByRole("button", { name: podName, exact: true }).click();
    await page.getByText(`Pod kube-system/${podName}`).waitFor();
    await page.getByRole("region", { name: "Containers" }).waitFor();
    await page.getByRole("region", { name: "Events" }).waitFor();
    await noErrorBox("the pod details");
    await page.getByRole("button", { name: "Close", exact: true }).first().click();

    step("read a workload");
    await tab("Workloads & services").click();
    await page.getByRole("button", { name: "coredns", exact: true }).first().click();
    await page.getByRole("button", { name: "Close", exact: true }).first().waitFor();
    await noErrorBox("the workload details");

    step("the cluster's nodes, with what pods have asked for");
    await tab("Nodes").click();
    await page.getByText(nodeName, { exact: true }).first().waitFor();
    await page.getByText(/CPU requested/).first().waitFor();
    // This K3s runs without metrics-server, so live use is explained rather than shown.
    await page.getByText(/Live use is not available|CPU in use now/).first().waitFor();
    await page.getByRole("button", { name: /^Show \d+ pods$/ }).click();
    await page.getByRole("cell", { name: /coredns/ }).first().waitFor();
    await noErrorBox("the Nodes tab");

    step("browse any kind in All objects, and open one's YAML without saving it");
    await tab("All objects").click();
    const kind = page.getByLabel("Kind");
    await kind.selectOption({ label: "Deployment (apps)" });
    await page.getByRole("row").filter({ hasText: "coredns" }).first().waitFor();
    await page.getByRole("button", { name: "YAML of coredns" }).click();
    const yaml = page.getByLabel("Object YAML");
    await yaml.waitFor();
    const text = await yaml.inputValue();
    if (!/kind: Deployment/.test(text)) problem(at(`the YAML of coredns does not say it is a Deployment: ${text.slice(0, 80)}`));
    await page.getByRole("button", { name: "Close", exact: true }).first().click();
    await kind.selectOption({ label: "ConfigMap" });
    await page.getByRole("row").filter({ hasText: "coredns" }).first().waitFor();
    // A kind that is not namespaced says so.
    await kind.selectOption({ label: "Namespace" });
    await page.getByText("Not namespaced").waitFor();
    await page.getByRole("row").filter({ hasText: "kube-system" }).first().waitFor();
    await noErrorBox("All objects");
  }

  step("the network map shows the cluster layer");
  await page.getByRole("link", { name: "Network", exact: true }).click();
  await page.locator('svg[aria-label="Network map"]').waitFor();
  const layers = page.getByLabel("Layers");
  await layers.waitFor();
  await layers.getByRole("button", { name: "Clusters", exact: true }).waitFor();
  const band = page.locator('svg[aria-label="Network map"] text', { hasText: `${clusterName} ·` }).first();
  await band.waitFor();
  if (live) {
    await band.click();
    await page.getByRole("link", { name: "Open cluster" }).waitFor();
    // The cluster is read from Kubernetes, which may take a moment the first time.
    await page.getByText("Pod range").waitFor({ timeout: 60_000 });
    await page.getByText("Services", { exact: true }).first().waitFor();
    if (await page.getByText(/can't read it/).count()) problem(at("the map says it can't read the cluster"));
  }
  await noErrorBox("the network map");

  step("a node's history charts come from the controller, with no extra software");
  await page.getByRole("link", { name: "Nodes", exact: true }).click();
  await page.locator('a[href^="/nodes/"]:visible', { hasText: nodeName }).first().click();
  await page.getByText("Live metrics").first().waitFor();
  await page.getByRole("group", { name: "History range" }).waitFor();
  // The controller keeps one point a minute, so the first chart can take a couple of minutes on a fresh controller.
  await page.getByText(/^History since /).waitFor({ timeout: historyWait });
  // A chart needs two points, so the label says "collecting data" until the second one arrives.
  const cpu = page.getByRole("img", { name: /^CPU usage: latest / });
  await cpu.first().waitFor({ timeout: historyWait });
  for (const label of ["Memory usage", "Disk usage"]) {
    if (!(await page.getByRole("img", { name: new RegExp(`^${label}: `) }).count())) problem(at(`the node's history has no "${label}" chart`));
  }
  await page.getByRole("button", { name: "24 hours" }).click();
  await page.getByRole("button", { name: "24 hours" }).and(page.locator("[aria-pressed=true]")).waitFor();
  await noErrorBox("the node's history");
} catch (e) {
  await failed(page, at, e);
} finally {
  await browser.close();
}

finish("the cluster pages work against a real controller, agent and K3s");
