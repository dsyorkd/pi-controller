'use strict';
const path = require('node:path');
const { pathToFileURL } = require('node:url');
const { app, BrowserWindow, Menu, dialog, ipcMain, session, shell } = require('electron');
const { forgetCertificate, forgetOrigin } = require('./cleanup');
const { ConnectionStore, needsHttpWarning } = require('./connections');
const { describeInstall, installKubeconfig } = require('./kubeconfig');
const { discoverNodes } = require('./discovery');
const { discoverViaDns, systemSearchDomain } = require('./dnssd');
const { Settings } = require('./settings');
const { probeCertificate, pinnedDecision } = require('./tls');
const { sameOrigin, permissionAllowed } = require('./origin');

// Sent on every request to the connected node so the API can tell the desktop
// app from a browser. The app is a client only: it never registers as a node.
const CLIENT_TYPE_HEADER = 'X-Client-Type';
const CLIENT_TYPE = 'desktop';
const PARTITION = 'persist:pi-controller-nodes';
const LOCAL_PAGE = path.join(__dirname, '..', 'renderer', 'index.html');

let store;
let settings;
let win;
let active = null; // the connection currently shown, or null for the connection list

function nodeSession() {
  return session.fromPartition(PARTITION);
}

// -3 means "use Chromium's verdict"; 0 accepts. Only a pinned fingerprint overrides it.
function makeVerifyProc() {
  return (req, cb) => {
    if (req.verificationResult === 'OK') return cb(0);
    const fp = req.certificate?.fingerprint?.replace('sha256/', '');
    const hex = fp ? Buffer.from(fp, 'base64').toString('hex').toUpperCase().match(/.{2}/g)?.join(':') : '';
    cb(pinnedDecision(store.list(), req.hostname, hex) ? 0 : -3);
  };
}

function configureSession() {
  const ses = nodeSession();
  ses.webRequest.onBeforeSendHeaders((details, cb) => {
    const headers = { ...details.requestHeaders };
    if (active && sameOrigin(details.url, active.url)) headers[CLIENT_TYPE_HEADER] = CLIENT_TYPE;
    cb({ requestHeaders: headers });
  });
  // Pages served by nodes get no camera, location, notifications and so on.
  for (const s of [ses, session.defaultSession]) {
    s.setPermissionRequestHandler((_wc, permission, cb) => cb(permissionAllowed(permission)));
    s.setPermissionCheckHandler((_wc, permission) => permissionAllowed(permission));
    s.setDevicePermissionHandler(() => false);
  }
  ses.setCertificateVerifyProc(makeVerifyProc());
}

function createWindow() {
  win = new BrowserWindow({
    width: 1280,
    height: 860,
    minWidth: 480,
    backgroundColor: '#0b0d12',
    title: 'Pi Controller',
    webPreferences: localWebPrefs(),
  });
  lockToLocalPage(win);
  win.on('closed', () => { if (BrowserWindow.getAllWindows().length === 0) app.quit(); });
  showConnections();
}

function showConnections() {
  active = null;
  win.setTitle('Pi Controller');
  win.loadFile(LOCAL_PAGE, {});
}

// The connections window has the full bridge, so it never leaves its own page.
function lockToLocalPage(w) {
  w.webContents.on('will-navigate', (e) => e.preventDefault());
  w.webContents.on('will-redirect', (e) => e.preventDefault());
  w.webContents.setWindowOpenHandler(() => ({ action: 'deny' }));
}

function localWebPrefs() {
  return { preload: path.join(__dirname, 'preload.js'), sandbox: true, contextIsolation: true, nodeIntegration: false };
}

async function connect(id) {
  const conn = store.get(id);
  if (!conn) throw new Error('Unknown connection.');
  const url = new URL(conn.url);
  if (url.protocol === 'https:') await ensureTrusted(conn, url);
  else await confirmPlainHttp(conn);
  active = conn;
  store.touch(id);
  // The remote UI gets only the narrow bridge in preload-remote.js.
  const old = win;
  win = new BrowserWindow({
    ...old.getBounds(),
    backgroundColor: '#0b0d12',
    title: `Pi Controller: ${conn.name}`,
    webPreferences: { partition: PARTITION, preload: path.join(__dirname, 'preload-remote.js'), sandbox: true, contextIsolation: true, nodeIntegration: false },
  });
  win.webContents.setWindowOpenHandler(({ url: u }) => {
    if (/^https?:/.test(u)) shell.openExternal(u);
    return { action: 'deny' };
  });
  const keepInside = (e, to) => {
    if (sameOrigin(to, conn.url)) return;
    e.preventDefault();
    if (/^https?:/.test(to)) shell.openExternal(to);
  };
  win.webContents.on('will-navigate', keepInside);
  win.webContents.on('will-redirect', keepInside);
  win.webContents.on('did-fail-load', (_e, code, desc, failedUrl, isMain) => {
    if (isMain && code !== -3) showError(conn, desc);
  });
  win.on('closed', () => { if (BrowserWindow.getAllWindows().length === 0) app.quit(); });
  old.destroy();
  await win.loadURL(conn.url);
}

function showError(conn, desc) {
  dialog.showMessageBox(win, {
    type: 'error',
    message: `Could not reach ${conn.name}`,
    detail: `${conn.url}\n${desc}`,
    buttons: ['Back to connections'],
  }).then(() => backToConnections());
}

// Trust on first use: if the system rejects the certificate, show the
// fingerprint and let the user pin it. A changed pinned certificate is refused.
async function ensureTrusted(conn, url) {
  const port = Number(url.port) || 443;
  const { fingerprint256, trusted } = await probeCertificate(url.hostname, port);
  if (trusted) return;
  if (conn.pinnedFingerprint === fingerprint256) return;
  const changed = Boolean(conn.pinnedFingerprint);
  const { response } = await dialog.showMessageBox(win, {
    type: 'warning',
    message: changed ? 'This node\'s certificate has changed' : 'Trust this node\'s certificate?',
    detail: `${conn.url} uses a certificate your computer does not recognise (nodes use self-signed certificates by default).\n\nSHA-256 fingerprint:\n${fingerprint256}\n\n` +
      (changed ? 'It does not match the one you trusted before. Only continue if you reinstalled or reset this node.' : 'Compare it with the fingerprint on the node, then trust it to connect.'),
    buttons: ['Cancel', 'Trust and connect'],
    defaultId: 0,
    cancelId: 0,
  });
  if (response !== 1) throw new Error('Certificate not trusted.');
  store.pin(conn.id, fingerprint256);
}

// A plain http:// node that is not on this computer is asked about once: anyone
// on the network can read the password, and a spoofed announcement looks alike.
async function confirmPlainHttp(conn) {
  if (!needsHttpWarning(conn)) return;
  const { response } = await dialog.showMessageBox(win, {
    type: 'warning',
    message: 'This connection is not encrypted',
    detail: `${conn.url} uses plain http. Anyone on this network can read your password and what you do, and anyone could be pretending to be this node. Only continue if you trust this network and expect this address.`,
    buttons: ['Cancel', 'Connect anyway'],
    defaultId: 0,
    cancelId: 0,
  });
  if (response !== 1) throw new Error('Connection not encrypted; cancelled.');
  store.acceptHttp(conn.id);
}

function backToConnections() {
  const old = win;
  win = new BrowserWindow({
    ...old.getBounds(),
    backgroundColor: '#0b0d12',
    title: 'Pi Controller',
    webPreferences: localWebPrefs(),
  });
  lockToLocalPage(win);
  win.on('closed', () => { if (BrowserWindow.getAllWindows().length === 0) app.quit(); });
  old.destroy();
  showConnections();
}

// Only the main frame of the connected node may use the remote bridge.
function fromActiveNode(event) {
  const frame = event.senderFrame;
  return Boolean(active && frame && !frame.parent && sameOrigin(frame.url, active.url));
}

async function installKubeconfigFromUi(event, clusterName, kubeconfig) {
  if (!fromActiveNode(event)) throw new Error('Not allowed.');
  const name = String(clusterName ?? '').slice(0, 100);
  const plan = describeInstall(String(kubeconfig ?? ''), name);
  const replace = plan.replaces;
  const { response } = await dialog.showMessageBox(win, {
    type: replace ? 'warning' : 'question',
    message: replace ? `Replace the kubectl context "${plan.context}"?` : `Add "${name}" to your kubeconfig?`,
    detail: replace
      ? `The context ${plan.context} in ~/.kube/config points at ${plan.existingServer}. This node would make it point at ${plan.server} instead, and kubectl would then send commands and secrets there. Only replace it if that is the same cluster.`
      : `This adds the context ${plan.context}, which points at ${plan.server}, to ~/.kube/config. Your existing contexts are kept, and a backup of the original is saved next to it the first time.`,
    buttons: replace ? ['Cancel', 'Replace'] : ['Cancel', 'Add'],
    defaultId: replace ? 0 : 1,
    cancelId: 0,
  });
  if (response !== 1) return { ok: false, cancelled: true };
  const { file, context } = installKubeconfig(String(kubeconfig ?? ''), name);
  return { ok: true, file, context };
}

// The connections window's own page, and nothing else, may use the local bridge.
function fromLocalUi(event) {
  const frame = event.senderFrame;
  return Boolean(frame && !frame.parent && frame.url === pathToFileURL(LOCAL_PAGE).href);
}

// Wrap a handler so that it refuses callers other than the local page.
function local(handler) {
  return (event, ...args) => {
    if (!fromLocalUi(event)) throw new Error('Not allowed.');
    return handler(event, ...args);
  };
}

function registerIpc() {
  ipcMain.handle('kubeconfig:install', installKubeconfigFromUi);
  ipcMain.handle('connections:list', local(() => store.list()));
  ipcMain.handle('connections:add', local((_e, name, address) => store.add(name, address)));
  ipcMain.handle('connections:rename', local((_e, id, name) => store.rename(id, name)));
  ipcMain.handle('connections:remove', local(async (_e, id) => {
    const conn = store.get(id);
    store.remove(id);
    if (conn) await forgetOrigin(nodeSession(), conn.url);
  }));
  ipcMain.handle('connections:forget-certificate', local(async (_e, id) => {
    store.unpin(id);
    await forgetCertificate(nodeSession());
  }));
  ipcMain.handle('nodes:discover', local(async () => {
    const saved = new Set(store.list().map((c) => c.url));
    // mDNS finds nodes on this network; DNS-SD finds them across routed networks.
    const domain = settings.get().dnsDomain || systemSearchDomain();
    const [local, routed] = await Promise.all([discoverNodes(), domain ? discoverViaDns(domain) : []]);
    const all = new Map([...local, ...routed].map((n) => [n.url, n]));
    return [...all.values()].filter((n) => !saved.has(n.url));
  }));
  ipcMain.handle('settings:get', local(() => ({ ...settings.get(), searchDomain: systemSearchDomain() })));
  ipcMain.handle('settings:set-dns-domain', local((_e, domain) => settings.setDnsDomain(domain)));
  ipcMain.handle('connections:connect', local(async (_e, id) => {
    try {
      await connect(id);
      return { ok: true };
    } catch (err) {
      return { ok: false, error: err.message };
    }
  }));
}

function buildMenu() {
  const template = [
    { role: 'appMenu' },
    {
      label: 'Connection',
      submenu: [
        { label: 'Connections…', accelerator: 'CmdOrCtrl+Shift+C', click: () => backToConnections() },
        { label: 'Reload', accelerator: 'CmdOrCtrl+R', click: () => win?.webContents.reload() },
      ],
    },
    { role: 'editMenu' },
    { role: 'viewMenu' },
    { role: 'windowMenu' },
  ];
  Menu.setApplicationMenu(Menu.buildFromTemplate(template));
}

app.whenReady().then(() => {
  store = new ConnectionStore(path.join(app.getPath('userData'), 'connections.json'));
  settings = new Settings(path.join(app.getPath('userData'), 'discovery.json'));
  configureSession();
  registerIpc();
  buildMenu();
  createWindow();
  if (store.recoveredTo || store.saveBlocked) {
    dialog.showMessageBox(win, {
      type: 'warning',
      message: 'Your saved connections could not be read.',
      detail: store.recoveredTo
        ? `The file was kept as ${store.recoveredTo} and the list starts empty. Certificate pins in it were not loaded.`
        : 'The file could not be kept aside, so changes will not be saved until it is fixed or removed.',
    });
  }
  app.on('activate', () => { if (BrowserWindow.getAllWindows().length === 0) createWindow(); });
});

app.on('window-all-closed', () => app.quit());
