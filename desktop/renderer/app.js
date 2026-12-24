'use strict';
const list = document.getElementById('list');
const empty = document.getElementById('empty');
const errorEl = document.getElementById('error');

function showError(message) {
  errorEl.textContent = message ?? '';
  errorEl.hidden = !message;
}

async function run(fn) {
  showError('');
  try {
    return await fn();
  } catch (err) {
    showError(String(err.message ?? err).replace(/^Error invoking remote method '[^']+': (Error: )?/, ''));
    return undefined;
  }
}

function button(label, onClick, cls) {
  const b = document.createElement('button');
  b.textContent = label;
  if (cls) b.className = cls;
  b.addEventListener('click', onClick);
  return b;
}

async function connect(id) {
  const res = await run(() => window.piDesktop.connect(id));
  if (res && !res.ok) showError(res.error);
}

function row(c) {
  const li = document.createElement('li');
  li.className = 'item';
  const info = document.createElement('div');
  info.className = 'info';
  const name = document.createElement('div');
  name.className = 'name';
  name.textContent = c.name;
  const url = document.createElement('div');
  url.className = 'url';
  url.textContent = c.url;
  info.append(name, url);
  info.addEventListener('click', () => connect(c.id));
  li.append(info);
  if (c.url.startsWith('http:')) {
    const warn = document.createElement('span');
    warn.className = 'badge warn';
    warn.textContent = 'not encrypted';
    li.append(warn);
  }
  if (c.pinnedFingerprint) {
    const badge = document.createElement('span');
    badge.className = 'badge';
    badge.textContent = 'certificate trusted';
    li.append(badge, button('Forget cert', async () => { await run(() => window.piDesktop.forgetCertificate(c.id)); await render(); }, 'ghost'));
  }
  li.append(
    button('Connect', () => connect(c.id)),
    button('Remove', async () => { await run(() => window.piDesktop.remove(c.id)); await render(); }, 'ghost'),
  );
  return li;
}

async function render() {
  const items = (await run(() => window.piDesktop.list())) ?? [];
  list.replaceChildren(...items.map(row));
  empty.hidden = items.length > 0;
}

const found = document.getElementById('found');
const none = document.getElementById('none');
const findBtn = document.getElementById('find');

function foundRow(n) {
  const li = document.createElement('li');
  li.className = 'item';
  const info = document.createElement('div');
  info.className = 'info';
  const name = document.createElement('div');
  name.className = 'name';
  name.textContent = n.name;
  const url = document.createElement('div');
  url.className = 'url';
  url.textContent = (n.version ? `${n.url} · ${n.version}` : n.url) + ' · unverified, announced on the network';
  info.append(name, url);
  li.append(info, button('Add', async () => {
    if (await run(() => window.piDesktop.add(n.name, n.url))) {
      li.remove();
      await render();
    }
  }));
  return li;
}

const dnsDomain = document.getElementById('dns-domain');
const dnsHint = document.getElementById('dns-hint');
async function loadDiscoverySettings() {
  const s = (await run(() => window.piDesktop.settings())) ?? {};
  dnsDomain.value = s.dnsDomain ?? '';
  dnsHint.textContent = s.searchDomain
    ? `Also browses DNS for nodes. Leave blank to use this network's domain (${s.searchDomain}).`
    : 'Also browses DNS for nodes, so you can find ones on other networks. Enter the domain your fleet uses, for example lab.home.';
}
void loadDiscoverySettings();
dnsDomain.addEventListener('change', () => void run(() => window.piDesktop.setDnsDomain(dnsDomain.value)));

findBtn.addEventListener('click', async () => {
  findBtn.disabled = true;
  findBtn.textContent = 'Looking…';
  const nodes = (await run(() => window.piDesktop.discover())) ?? [];
  found.replaceChildren(...nodes.map(foundRow));
  none.hidden = nodes.length > 0;
  findBtn.disabled = false;
  findBtn.textContent = 'Find nodes on this network';
});

document.getElementById('add').addEventListener('submit', async (e) => {
  e.preventDefault();
  const name = document.getElementById('name');
  const address = document.getElementById('address');
  const added = await run(() => window.piDesktop.add(name.value, address.value));
  if (added) {
    name.value = '';
    address.value = '';
    await render();
  }
});

render().catch((err) => showError(err.message));
