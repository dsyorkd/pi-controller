# Local certificate authority

Pi Controller can run its own certificate authority, so nodes and services get
certificates you control, with no Let's Encrypt or DNS provider involved.

- The CA is created on demand (`POST /api/v1/ca`, admin) and lives in `<data_dir>/ca`
  (key mode 0600). It is an ECDSA P-256 root, valid for ten years.
- `GET /api/v1/ca` shows its fingerprint and `GET /api/v1/ca/certificate` downloads
  the public certificate. Both are public; check the fingerprint before you trust it.
- A signing request (`POST /api/v1/ca/requests`, admin) carries a CSR plus the names
  and IPs wanted. **The CA signs only the names and IPs on the approved request**, never
  anything else in the CSR. An admin approves (`/approve`, optional `ttl_days`, 90 by
  default, 825 at most) or denies (`/deny`) it. The signed certificate is on the
  request once approved.
- Requests are shared settings, so they follow the fleet when replication is on.

Not done yet: serving the UI with a CA certificate, installing the CA into node
trust stores, and certificates for services on K3s clusters.
