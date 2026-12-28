# Local certificate authority

Pi Controller can run its own certificate authority, so nodes and services get
certificates you control, with no Let's Encrypt or DNS provider involved.

- The CA is created on demand (`POST /api/v1/ca`, admin) and lives in `<data_dir>/ca`
  (key mode 0600). It is an ECDSA P-256 root, valid for ten years.
- `GET /api/v1/ca` shows its fingerprint and `name_limits`: whether the root may only sign private and
  local names (`limited`, with the `domains` and `ranges`), or anything. A root made before limits existed
  says `limited: false`; if a key like that were stolen it could sign for any site, so replace it early.
  `GET /api/v1/ca/certificate` downloads the public certificate. Both are public; check the fingerprint before you trust it.
- A signing request (`POST /api/v1/ca/requests`, admin) carries a CSR plus the names
  and IPs wanted. **The CA signs only the names and IPs on the approved request**, never
  anything else in the CSR. An admin approves (`/approve`, optional `ttl_days`, 90 by
  default, 825 at most) or denies (`/deny`) it. The signed certificate is on the
  request once approved.
- Requests are shared settings, so they follow the fleet when replication is on.

## Quick start: trust your own CA at home

This is the whole path, and it was walked through on a fresh controller.

1. Open **Certificates** (the shield in the sidebar, or Nodes, then Certificates) and press **Create certificate authority**. Note the fingerprint.
2. On each phone or laptop, open `https://<your controller>/trust`, or scan the QR code from the Certificates page's `/trust` link. Check the fingerprint on the page against the one you noted, download the file for your device and install it. On an iPhone also switch it on under Settings, General, About, Certificate Trust Settings.
3. On the Certificates page, **Trust this authority on your nodes** previews what each ready node would change. Tick the box and apply. On a machine that is not a node, run `sudo pi ca trust --controller <url> --fingerprint <fingerprint>`.
4. For a service such as Grafana, use **Issue a certificate for a service**: pick the product, give it a name under `home.arpa` (or an address), and issue. Download the full chain and the key now; the key is not kept. Install them with the steps shown for the product, and restart it.
5. Anything that talks to that service must trust the CA too (steps 2 and 3). Check from a trusting machine: `curl https://grafana.home.arpa:3000` answers with no warning.
6. About a month before a certificate expires the list flags it. Press **Reissue**, issue again, and install the new files the same way.

If a name is refused, it is outside what the root may sign (see below): use a name under `home.arpa`, `lan`, `internal`, `local`, `localdomain`, `localhost` or `ts.net`, or an address in a private range.

## The /trust page

Every node that serves the UI also serves `/trust`, a page a phone or laptop opens to trust the CA. It needs no login, because the device has no account yet. It shows the CA's name, SHA-256 fingerprint and expiry, picks out the download that suits the device from its browser, and has a QR code of its own address so a phone can scan it from a laptop screen. Behind a proxy, set `api.public_url` and the QR code uses that address instead of the one the request came to.

It shows only what the CA's public certificate already says. It never reads or shows a private key, runs no scripts, and cannot be framed. Over plain HTTP the page itself could be swapped by someone on the network, so compare the fingerprint with the Certificates page before you install anything.

On the Certificates page, "Trust this authority on your nodes" asks every ready node what it would change, shows the answers, and only after a tick adds the CA to each node's trusted list through the same audited change as the node page.

## Downloading the CA for your devices

`GET /api/v1/ca/certificate?format=` (public, no login) offers the root certificate in the
forms devices ask for. Always compare the fingerprint with the one on the Certificates page
before you trust it.

| `format` | File | For |
| --- | --- | --- |
| `pem` (default) | `pi-controller-ca.crt` | Linux, Firefox, most tools, Android |
| `der` | `pi-controller-ca.cer` | Windows, macOS Keychain, Android |
| `mobileconfig` | `pi-controller-ca.mobileconfig` | iPhone, iPad, Mac: opens as a profile |
| `chain` | `pi-controller-ca-chain.pem` | the "CA file" setting of a service (Grafana, Prometheus, curl `--cacert`) |

The fleet has one root. Certificates from a cluster's intermediate carry that intermediate
with them, so the root is the whole chain a client needs. There is nothing to reach at check
time (no revocation server), so a device that trusts the root keeps working when any part of
your network, or the lab, is off.

**iPhone and iPad**: open the `.mobileconfig` download, then Settings, Profile Downloaded,
Install. Then the step people miss: Settings, General, About, Certificate Trust Settings, and
switch on "Pi Controller CA". The profile shows as "Not Verified" because it is not signed
by an Apple-known party; the fingerprint is how you know it is yours.

## Serving this node's UI with a CA certificate

`POST /api/v1/ca/ui-cert` (admin) files a request, using the same key as `tls_key_file` when that is an
ECDSA key (otherwise a new one), for its host name, `localhost`, its fleet-domain name (if DNS-SD is on) and its
addresses. Approve it in the queue and the UI starts serving it within a few seconds,
with no restart. Until then, and if the certificate expires, the configured
`tls_cert_file` keeps being served. `GET /api/v1/ca/ui-cert` shows `none`, `pending`,
`denied`, `installed` or `expired`.

Because the key stays the same, the public-key pin that nodes hold from their install command does
not change when the CA certificate takes over, or when you renew it. The install command shows the pin of
whichever certificate is being served.

The desktop app is different: it pins the certificate's SHA-256 fingerprint, which changes with every
new certificate. Pin the node again in the desktop app after the CA certificate takes over and after each renewal.
(If the fleet CA is in your system's trust store, the desktop app accepts the certificate without a pin.)

If the configured key is not an unencrypted ECDSA key (RSA, for example), a new key is made instead. The
request response and the controller log then carry a `warning`, and nodes installed earlier must be pinned again.

## Trusting the CA on a node

A new node trusts the fleet CA by itself when it joins (`pi join`, with a token or with `--request`), as long as the join
ran as root over https and was checked with `--pin` or `--ca-file`. The CA comes down the same checked connection the join
used, so no fingerprint is needed, and only when the CA is limited to certain names (every root made now is). A root that can sign for any name is left for you to trust on purpose with `pi ca trust --fingerprint`. With `--request` it happens only after an admin approves the node. It never happens over plain http (`--insecure`), without root (the node prints the
command to run instead), when the controller has no CA yet, or while a root replacement is under way (the node says so
and waits for you). `pi join --no-trust-ca` skips it, and `sudo pi ca untrust` takes it out. A node that has already
joined is not changed; use the Certificates page or the commands below.

```
sudo pi ca trust --controller https://pi-03:8080 --fingerprint AB:CD:...
sudo pi ca trust --controller https://pi-03:8080 --fingerprint <new root> --which next   # while a root is being replaced
sudo pi ca trust --remove <fingerprint of the old root>
sudo pi ca untrust
```

Each root is kept in its own file named by its fingerprint, so adding the new root never removes the old one, and a
node trusts both while a root is being replaced. `--remove` takes out only the certificate with that fingerprint, only
if `pi ca trust` added it, and fails if there is none, so a typo changes nothing. Remove the old root from a node only
after the replacement is retired or nothing on that node still uses certificates from it. `untrust` removes every
certificate `pi ca trust` added.

`trust` downloads the CA certificate and installs it only if it matches the fingerprint
from the Certificates page (the controller's own certificate may be self-signed, so the
fingerprint is what you trust). It supports Debian-style (`update-ca-certificates`) and
Red Hat-style (`update-ca-trust`) systems. It does nothing to other devices: install the
downloaded certificate on your laptop or phone yourself.

## Certificates for services on a K3s cluster

`POST /api/v1/clusters/{id}/ca` (admin; optional body `{"domains": ["apps.lab.home.arpa"]}`) gives a cluster certificates from the fleet CA:

1. The controller issues the cluster its **own intermediate CA**, signed by the root, and
   stores it in the cluster as the secret `cert-manager/pi-controller-ca`. **The root key
   never goes into a cluster**; if a cluster is lost, drop its intermediate and the rest of
   the fleet is unaffected.
   The intermediate is **confined**: critical name constraints allow only DNS names under
   the cluster's domains (default `<cluster name>.<fleet domain>`, never the fleet domain
   itself, so it cannot name a node), no IP addresses, no URI names, and it may only sign
   TLS server certificates, never client or node identities. A stolen cluster key, or
   anyone who can create `Certificate` resources against the issuer, can therefore only
   get certificates for those domains. Fleet node-to-node trust accepts only certificates
   the root signed directly, so a cluster CA cannot mint a node identity either.
2. It installs cert-manager through K3s's helm-controller.
3. Once cert-manager runs, `GET /api/v1/clusters/{id}/ca` (which you can poll) creates a
   `ClusterIssuer` named `pi-controller`. Use it from an Ingress with
   `cert-manager.io/cluster-issuer: pi-controller`, or from a `Certificate`.

`GET` answers `cert_manager` (`none`, `installing`, `deployed`, `failed`) and `issuer`
(`none`, `waiting`, `ready`). Leaf certificates renew on their own; the intermediate lasts
five years. A CA created before this feature has no room for intermediates and answers an
error: create a new one (nothing is signed with it yet).

K3s's own internal certificates are not touched.

## Certificates for services outside the fleet

Proxmox, TrueNAS, Grafana, Prometheus and other services can use certificates from this CA. On the Certificates page, "Issue a certificate for a service" takes a name (for example `pve.home.arpa`) and optionally an IP, and you pick how long it lasts (one year by default, 825 days at most). Because you ask for it while signed in as an admin, that is the approval. The same thing is `POST /api/v1/ca/issue`.

The controller makes the key and shows it **once**, with the certificate and a full chain (the certificate followed by the CA). It does not store the key or write it to a log; only the public certificate and the request are kept. Save it where you need it before you leave the page. If you would rather keep the key on the service, make a certificate request there and paste it instead; then only the certificate comes back.

The names must fit what the root may sign: a name under `local`, `lan`, `home.arpa`, `internal`, `localdomain`, `localhost` or `ts.net`, or an address in a private range. The list on the page shows each certificate's expiry and flags those with 30 days or less left. Renewing is issuing again with the same names and installing the new files the same way; there is nothing to reach out and renew automatically, and nothing here changes the service for you.

Install steps below come from each product's own documentation. They have not been run against real installs from here, so check them against your version.

- **Proxmox VE**: Node, System, Certificates, Upload Custom Certificate, then paste the key and the full chain. Or put them at `/etc/pve/local/pveproxy-ssl.key` and `/etc/pve/local/pveproxy-ssl.pem` and run `systemctl restart pveproxy`.
- **TrueNAS**: System, Certificates, Add, Import Certificate: paste the full chain and the key. Then System, General, GUI, and choose the certificate for the web interface.
- **Grafana**: in `grafana.ini` under `[server]` set `protocol = https`, `cert_file` to the full chain and `cert_key` to the key, then restart Grafana.
- **Prometheus**: in a web config file set `tls_server_config` with `cert_file` and `key_file`, and start Prometheus with `--web.config.file`. Anything that scrapes it over HTTPS uses the CA download as `tls_config.ca_file`.

Anything that calls these services (Grafana reaching Prometheus, a node reaching TrueNAS) must also trust the CA. See "Downloading the CA for your devices" above, and `pi ca trust` for Linux machines.

## Replacing the root (under way)

The root can be replaced, after its key was stolen or just because. This is the first part: a new root is made **beside** the
current one, handed out for devices to trust, and nothing is signed with it yet. It works on a controller that keeps its
root to itself; where a fleet shares the root (shared secrets or holder keys on) it answers 409, because that part is not built.

- `POST /api/v1/ca/replacement` (admin) starts it. `{"stolen": true}` is for a stolen key: it also invalidates every join
  token nobody has used yet, because whoever took the key may have read one. The new root has the same name limits as the
  current one, or the default limits when the current root has none; it is never wider.
- `GET /api/v1/ca/replacement` (admin) shows where it stands. `DELETE` drops the new root, while nothing has been signed with it.
- `GET /api/v1/ca/certificate?which=next` downloads the new root in any format (the files are named `-next` so they never
  replace the current one on a device); `which=both` gives both roots in one `pem` or `chain` file.

- `POST /api/v1/ca/replacement/switch` (admin) makes the new root the one that signs. From then on every certificate
  this controller signs comes from the new root; what the old root signed keeps verifying against the old root for as long
  as a device trusts it. `GET /api/v1/ca` and the `/trust` page show the new root. After a restart the new root still signs;
  if the record of the replacement cannot be read, or the controller is started with the fleet secret or holder keys on
  (replacing a shared root is not built yet), it refuses to sign rather than fall back to the old root, which after a theft
  is the stolen one. Switching makes every new certificate come from the new root, so a device or node that trusts only
  the old root will not accept them until it trusts the new one: add the new root everywhere first.
- `POST /api/v1/ca/replacement/switch-back` (admin) returns signing to the old root. It works in a planned
  replacement before the old root is retired, and never after a theft, because that key is not to be used again.
- `which=old` downloads the root being replaced, and `which=both` the old and the new in one `pem` or `chain` file
  (old first). `which=current` is whichever root signs now.

- `POST /api/v1/ca/replacement/retire` (admin) ends the replacement: the old root's key file is replaced and the new root takes
  its place in the data directory. The replacement is a file rename, not a secure wipe, so remnants of the old key may stay on
  the disk; after a theft assume the thief's copy is the one that matters and treat the disk like any other. It cannot be undone, so the body must carry the old root's fingerprint
  (`{"old_fingerprint": "..."}`) as proof you mean that one. It is refused while a cluster set up through this controller
  still holds an intermediate from the old root (moving those is not built yet), and also when a cluster cannot be reached,
  because it cannot then be shown to be free of it. With no such check wired in, it refuses. Do it only after every device and service trusts the new root and the
  certificates you care about have been issued again. If the controller stops in the middle, the next start finishes it.
  Afterwards a short record (who, when, both fingerprints, no key) is kept as `ca.replaced.<new fingerprint>`.

The same steps from a terminal on the controller (it asks for the admin password): `pi ca replace start [--stolen]`,
`status`, `switch`, `switch-back`, `abort` and `retire --old-fingerprint <fingerprint>`. Each prints where the
replacement stands and what to do next.

The new root's private key stays in the data directory (`ca/next`, mode 0600) until it is retired, then takes the old one's
place; no key is ever sent anywhere.
