'use strict';
// The only bridge the remote node UI gets. It lets the page hand a kubeconfig
// to the app, which asks the user before touching ~/.kube/config.
const { contextBridge, ipcRenderer } = require('electron');

contextBridge.exposeInMainWorld('piDesktop', {
  isDesktop: true,
  installKubeconfig: (clusterName, kubeconfig) => ipcRenderer.invoke('kubeconfig:install', clusterName, kubeconfig),
});
