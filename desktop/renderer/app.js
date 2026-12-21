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
