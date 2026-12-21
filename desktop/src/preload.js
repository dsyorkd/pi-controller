'use strict';
const { contextBridge, ipcRenderer } = require('electron');

contextBridge.exposeInMainWorld('piDesktop', {
  list: () => ipcRenderer.invoke('connections:list'),
  add: (name, address) => ipcRenderer.invoke('connections:add', name, address),
  rename: (id, name) => ipcRenderer.invoke('connections:rename', id, name),
  remove: (id) => ipcRenderer.invoke('connections:remove', id),
  forgetCertificate: (id) => ipcRenderer.invoke('connections:forget-certificate', id),
  discover: () => ipcRenderer.invoke('nodes:discover'),
  settings: () => ipcRenderer.invoke('settings:get'),
  setDnsDomain: (domain) => ipcRenderer.invoke('settings:set-dns-domain', domain),
  connect: (id) => ipcRenderer.invoke('connections:connect', id),
});
