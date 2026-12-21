# Pi Controller desktop app

A thin desktop client for Pi Controller, in the spirit of Lens or Headlamp. It keeps a list of saved connections (a name and the address of any node that serves the UI), and shows that node's own web UI in a window. It holds no fleet state, stores no passwords, and never registers as a node.

- **Saved connections** live in `connections.json` in the app's data folder (mode 0600). Your login session is kept by the web UI per node, in the app's own browser storage.
- **Self-signed certificates:** nodes use self-signed certificates by default. On first connect the app shows the certificate's SHA-256 fingerprint and, if you trust it, pins it to that connection. A pinned certificate that later changes is refused until you confirm again. "Forget cert" removes the pin.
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

Packaging a signed macOS build needs an Apple developer certificate and is not set up yet.
