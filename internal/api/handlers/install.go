package handlers

import (
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/dsyorkd/pi-controller/internal/enroll"
	"github.com/dsyorkd/pi-controller/internal/logger"
)

// downloadTimeout replaces the server's short write timeout for binary
// downloads, which can be slow over a node's Wi-Fi.
const downloadTimeout = 15 * time.Minute

// InstallHandler serves the install script and the node binaries. Both are
// public: neither contains a secret.
type InstallHandler struct {
	binaryDir string
	logger    logger.Interface
}

// NewInstallHandler creates an install handler serving binaries from binaryDir.
func NewInstallHandler(binaryDir string, logger logger.Interface) *InstallHandler {
	return &InstallHandler{binaryDir: binaryDir, logger: logger.WithField("handler", "install")}
}

// Script serves the installer.
func (h *InstallHandler) Script(c *gin.Context) {
	c.Data(http.StatusOK, "text/x-shellscript; charset=utf-8", enroll.Script)
}

// Binary serves the pi binary named pi-linux-<arch>.
func (h *InstallHandler) Binary(c *gin.Context) {
	// Only the fixed names are used to build a path, never the request's text.
	var name, arch string
	for _, a := range enroll.Arches {
		if c.Param("name") == "pi-linux-"+a {
			name, arch = "pi-linux-"+a, a
		}
	}
	if name == "" {
		c.JSON(http.StatusNotFound, gin.H{"error": "Not Found", "message": "unknown binary"})
		return
	}
	path := h.find(name, arch)
	if path == "" {
		h.logger.WithFields(map[string]interface{}{"binary": name, "binary_dir": h.binaryDir}).Warn("Node binary not available")
		c.JSON(http.StatusNotFound, gin.H{
			"error":   "Not Found",
			"message": "the control plane has no " + name + " binary; build it with 'make build-node-binaries' or copy it into api.binary_dir",
		})
		return
	}
	if err := http.NewResponseController(c.Writer).SetWriteDeadline(time.Now().Add(downloadTimeout)); err != nil {
		h.logger.WithError(err).Debug("Could not extend the download deadline")
	}
	c.FileAttachment(path, name)
}

// find returns the file to serve: one from binaryDir, or else this running
// binary when it already is pi for that platform.
func (h *InstallHandler) find(name, arch string) string {
	if h.binaryDir != "" {
		path := filepath.Join(h.binaryDir, name)
		if info, err := os.Stat(path); err == nil && info.Mode().IsRegular() {
			return path
		}
	}
	// GOARCH "arm" may have been built for an older CPU than armv7, so only
	// the unambiguous architectures are served this way.
	if runtime.GOOS == "linux" && runtime.GOARCH == arch {
		if exe, err := os.Executable(); err == nil && filepath.Base(exe) == "pi" {
			return exe
		}
	}
	return ""
}
