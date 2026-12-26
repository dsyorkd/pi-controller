# Getting started

From a blank machine to a first node and a first project. It takes about half an
hour, most of it waiting for K3s.

You need a Linux machine to run Pi Controller on (a Raspberry Pi 4 or 5, an old
laptop, a mini PC or a virtual machine all work) and, for the second step, a
second Linux machine to add to it. The first one can be the node too; the second
is more fun.

## 1. Build it

There is no published release yet, so you build `pi` yourself. You need Git, Go
(the version in `go.mod`), Make and Node.js 22.12 or later.

```sh
git clone https://github.com/dsyorkd/pi-controller.git
cd pi-controller
make ui          # builds the web UI so it can be bundled into the binary
make build-pi    # builds the one binary, build/pi-linux-<arch>
```

`make ui` and `make build-pi` are all you need for the server. Skip `make ui` and
the binary answers `/` with a note that the UI is missing.

## 2. Start the control plane

On the machine that will serve the UI, as root:

```sh
sudo build/pi-linux-amd64 install-server     # use the file you built
```

This copies `pi` to `/usr/local/bin`, writes `/etc/pi/pi.yaml`, and starts the
`pi-controller` service. It also makes the machine a node, so it shows up in the
UI right away. Check that it runs:

```sh
systemctl status pi-controller
```

The first start creates an `admin` account with a random password:

```sh
sudo cat /var/lib/pi/initial-admin-password
```

Open `https://<this machine>:8080` in a browser. The certificate is self-signed,
so the browser warns you; carry on (or install one from the fleet CA, see
[Certificate authority](ca.md)). Sign in as `admin`, then change the password and
delete the file.

## 3. Add your first node

Nodes download `pi` from the control plane, so build the binaries it serves and
tell it its own address.

On the control plane machine:

```sh
make build-node-binaries                       # writes data/binaries/pi-linux-{amd64,arm64,armv7}
sudo mkdir -p /var/lib/pi/binaries
sudo cp data/binaries/pi-linux-* /var/lib/pi/binaries/
```

Add the address nodes will reach it at to `/etc/pi/pi.yaml`, then restart:

```yaml
api:
  public_url: https://pi-controller.lan:8080     # or its IP address
```

```sh
sudo systemctl restart pi-controller
```

In the UI, open **Nodes**, then **Add a node**, and press **Create token**. Copy
the command it shows and paste it into a shell on the second machine. The token
works once and lasts an hour. In a minute the machine appears under **Nodes**,
and you can open its page to see its disks, services, network and more.

No shell on the node, such as a Raspberry Pi you flash an SD card for? See
[Adding nodes](adding-nodes.md#joining-from-an-sd-card-with-no-shell). If your
nodes sit on another network, see [Finding nodes through DNS](dns-sd.md).

## 4. Try a project

Open **Projects**. Under **Start here** pick one:

- **Your first Kubernetes cluster**: choose a layout, pick your nodes and watch K3s
  install across them. This is the best second step. It needs one node with 1 GB
  of memory or more.
- **Blink an LED**: needs a Raspberry Pi with an LED wired to a pin.
- **Pi-hole network ad blocker** and **Media and file server**: one or two nodes.

Each project walks you through it, and shows what it built. Remove it from the
same page when you are done.

## When something goes wrong

- The service logs: `journalctl -u pi-controller -f`.
- A node's agent logs: `journalctl -u pi-client -f` on that node.
- A node that will not join: check that its binary matches its CPU (arm64 for a
  64-bit Raspberry Pi OS, armv7 for a 32-bit one), and that it can reach the
  `public_url` you set.
- Locked out of the browser: `https://<host>:8080` is HTTPS only; plain `http://`
  answers with an error.

## Where next

- [What is tested where](tested-where.md): what has only been proven in CI, so you
  know what to try on a spare node first.
- [Upgrading](upgrading.md) and [Upgrading and removing nodes](agent-lifecycle.md).
- [System overview](overview.md) for how the pieces fit.
