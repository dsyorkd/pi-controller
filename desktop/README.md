# Pi Controller desktop app

A thin desktop client for Pi Controller, in the spirit of Lens or Headlamp. It keeps a list of saved connections (a name and the address of any node that serves the UI), and shows that node's own web UI in a window. It holds no fleet state, stores no passwords, and never registers as a node.

- **Saved connections** live in `connections.json` in the app's data folder (mode 0600). Your login session is kept by the web UI per node, in the app's own browser storage.
- **Self-signed certificates:** nodes use self-signed certificates by default. On first connect the app shows the certificate's SHA-256 fingerprint and, if you trust it, pins it to that connection. A pinned certificate that later changes is refused until you confirm again. "Forget cert" removes the pin.
- **Find nodes:** "Find nodes on this network" browses mDNS for `_pi-controller._tcp` (what nodes advertise) and lists them to add.
- **kubectl access:** on a cluster's Explore page the UI shows "Add to ~/.kube/config" (desktop app only). After you confirm, the cluster's context (`pi-<cluster>`) is merged into `~/.kube/config`; existing contexts are kept, the current context is never changed, and a backup is saved the first time. Because the kubeconfig comes from a node, only the server, CA, token and client certificate fields are copied; anything that makes kubectl run a command or read a local file (`exec`, `auth-provider`, file paths) is refused, and the server must be https. The page gets only this one bridge, and only the connected node's main frame may call it.
- **Client type:** every request to the connected node carries `X-Client-Type: desktop` so the API can tell the app from a browser (reserved for desktop-only features such as writing a kubeconfig or discovering fleets on the network).
- Links to other sites open in your default browser.

## Develop

```sh
cd desktop
npm ci
npm start      # run the app
npm test       # connection store and certificate pin tests
npm run dist   # package for the current OS (macOS: dmg and zip)
```

The `Desktop app build` workflow (run it by hand, or push a `desktop-v*` tag) builds an unsigned macOS app for Apple silicon and Intel and uploads it as an artifact. The first launch of an unsigned app needs right-click, Open. Signing and notarising need an Apple developer certificate and are not set up yet.
