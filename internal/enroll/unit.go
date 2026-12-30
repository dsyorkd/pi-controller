package enroll

import "strings"

// ServiceSettings is the part of a node's systemd [Service] section that is the
// same for every kind of node (a plain node and a node that also serves the API).
// It is kept here once so the installer script served at /install.sh and
// `pi install-server` cannot drift apart. The unit's ExecStart and
// WorkingDirectory lines stay with each caller.
const ServiceSettings = `Restart=always
RestartSec=5
# When the service stops only the agent is told to exit. An installer it started
# (apt, dpkg, the K3s or Docker installer) is left to finish its step instead of
# being killed in the middle of a package; systemd kills what is left only after
# TimeoutStopSec, the same wait the agent allows an installer.
KillMode=mixed
TimeoutStopSec=1800
# On a small node (a Pi Zero 2 W has 512 MB) the kernel's out-of-memory killer picks
# an app or a build before it picks the agent that manages them. The agent is also
# asked to collect garbage early rather than grow, which costs nothing at its size.
OOMScoreAdjust=-500
Environment=GOMEMLIMIT=256MiB
# Root, because the agent drives GPIO hardware and installs K3s and apps. No
# ProtectSystem: installing software writes to /usr and /etc.
NoNewPrivileges=yes
ProtectHome=yes
PrivateTmp=yes
`

// serviceMarker stands in for ServiceSettings inside install.sh.
const serviceMarker = "@@SERVICE_SETTINGS@@\n"

// withServiceSettings fills the marker in a script with the shared settings.
func withServiceSettings(script []byte) []byte {
	return []byte(strings.Replace(string(script), serviceMarker, ServiceSettings, 1))
}
