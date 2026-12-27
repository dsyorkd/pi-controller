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

import { allowed, failed, finish, launch, newPage, nodeName, noSidewaysScroll, problem, signIn, step, url } from "./harness.mjs";

const browser = await launch();

async function noErrorBox(page, at, where) {
  if (await page.getByText("This page hit a problem").count()) problem(at(`${where} shows the error box`));
}

let fingerprint = "";
const { context, page, at } = await newPage(browser, "desktop", { width: 1280, height: 900 });
try {
  step("sign in");
  await signIn(page);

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
  allowed.refusal = "/api/v1/ca/issue";
  await page.getByPlaceholder("pve.home.arpa").fill("grafana.example.com");
  await page.getByRole("button", { name: "Issue certificate" }).click();
  await page.getByText(/outside what this fleet's root may sign/).waitFor();
  allowed.refusal = "";
} catch (e) {
  await failed(page, at, e);
} finally {
  await context.close();
}

step("the public /trust page at a phone's width shows the same fingerprint and a QR code that loads");
const { context: phone, page: p2, at: at2 } = await newPage(browser, "phone", { width: 390, height: 844 }, true);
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
  await failed(p2, at2, e);
} finally {
  await phone.close();
  await browser.close();
}

finish("the certificate authority path works against a real controller and agent");
