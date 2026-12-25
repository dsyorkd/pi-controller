package handlers

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/dsyorkd/pi-controller/internal/enroll"
	"github.com/dsyorkd/pi-controller/internal/logger"
)

// downloadTimeout replaces the server's short write timeout for binary
// downloads, which can be slow over a node's Wi-Fi.
const downloadTimeout = 15 * time.Minute

const (
	// sumsFile is the checksum list (the output of sha256sum) an operator may keep beside the binaries.
	sumsFile = "SHA256SUMS"
	// DigestHeader carries the SHA-256 of the binary being served, in hex.
	DigestHeader = "X-Pi-Sha256"
	digestSuffix = ".sha256"
)

// InstallHandler serves the install script and the node binaries. Both are
// public: neither contains a secret.
type InstallHandler struct {
	binaryDir string
	logger    logger.Interface

	mu      sync.Mutex
	digests map[string]cachedDigest
}

// cachedDigest remembers a file's digest until the file changes.
type cachedDigest struct {
	size    int64
	modTime time.Time
	sum     string
}

// NewInstallHandler creates an install handler serving binaries from binaryDir.
func NewInstallHandler(binaryDir string, logger logger.Interface) *InstallHandler {
	return &InstallHandler{binaryDir: binaryDir, logger: logger.WithField("handler", "install")}
}

// Script serves the installer.
func (h *InstallHandler) Script(c *gin.Context) {
	c.Data(http.StatusOK, "text/x-shellscript; charset=utf-8", enroll.Script)
}

// Binary serves the pi binary named pi-linux-<arch>, or, with ".sha256" added to
// the name, its SHA-256 as one line of sha256sum output. Every binary response
// carries its digest in DigestHeader. When binary_dir holds a SHA256SUMS file, a
// binary that is not listed there, or does not match, is not served.
//
// The digest comes from the same controller as the binary, so it guards against a
// damaged or partial download, not against a controller someone has taken over.
func (h *InstallHandler) Binary(c *gin.Context) {
	requested := c.Param("name")
	digestOnly := strings.HasSuffix(requested, digestSuffix)
	requested = strings.TrimSuffix(requested, digestSuffix)
	// Only the fixed names are used to build a path, never the request's text.
	var name, arch string
	for _, a := range enroll.Arches {
		if requested == "pi-linux-"+a {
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
	// One open file gives both the digest and the bytes sent, so they cannot come from two different files
	f, err := os.Open(path)
	if err != nil {
		h.logger.WithError(err).Error("Could not read the node binary")
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Internal Server Error", "message": "could not read " + name})
		return
	}
	defer f.Close()
	sum, info, err := h.digest(path, f)
	if err != nil {
		h.logger.WithError(err).Error("Could not read the node binary")
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Internal Server Error", "message": "could not read " + name})
		return
	}
	if msg := h.checkSums(path, name, sum); msg != "" {
		h.logger.WithFields(map[string]interface{}{"binary": name, "binary_dir": h.binaryDir}).Error(msg)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Internal Server Error", "message": msg})
		return
	}
	c.Header(DigestHeader, sum)
	if digestOnly {
		c.String(http.StatusOK, "%s  %s\n", sum, name)
		return
	}
	if err := http.NewResponseController(c.Writer).SetWriteDeadline(time.Now().Add(downloadTimeout)); err != nil {
		h.logger.WithError(err).Debug("Could not extend the download deadline")
	}
	c.Header("Content-Disposition", `attachment; filename="`+name+`"`)
	http.ServeContent(c.Writer, c.Request, name, info.ModTime(), f)
}

// digest returns the SHA-256 of the open file in hex and its info, reading the file again only when it changed.
// The file is left at its start.
func (h *InstallHandler) digest(path string, f *os.File) (string, os.FileInfo, error) {
	info, err := f.Stat()
	if err != nil {
		return "", nil, err
	}
	h.mu.Lock()
	cached, ok := h.digests[path]
	h.mu.Unlock()
	if ok && cached.size == info.Size() && cached.modTime.Equal(info.ModTime()) {
		return cached.sum, info, nil
	}
	hash := sha256.New()
	if _, err := io.Copy(hash, f); err != nil {
		return "", nil, err
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return "", nil, err
	}
	sum := hex.EncodeToString(hash.Sum(nil))
	h.mu.Lock()
	if h.digests == nil {
		h.digests = map[string]cachedDigest{}
	}
	h.digests[path] = cachedDigest{size: info.Size(), modTime: info.ModTime(), sum: sum}
	h.mu.Unlock()
	return sum, info, nil
}

// checkSums compares a binary from binary_dir with the SHA256SUMS file beside it.
// It returns the reason not to serve the binary, or "" to go ahead. Without that
// file, or for the controller's own executable, the binary is served as before
// and the log says it is unverified.
func (h *InstallHandler) checkSums(path, name, sum string) string {
	if h.binaryDir == "" || filepath.Dir(path) != filepath.Clean(h.binaryDir) {
		h.logger.WithField("binary", name).Warn("Serving the controller's own binary; it is not checked against a checksum list")
		return ""
	}
	listed, err := readSums(filepath.Join(h.binaryDir, sumsFile))
	if os.IsNotExist(err) {
		h.logger.WithField("binary", name).Warn("No " + sumsFile + " in binary_dir; serving " + name + " unverified")
		return ""
	}
	if err != nil {
		return fmt.Sprintf("could not read %s in binary_dir (%v); %s was not served", sumsFile, err, name)
	}
	want, ok := listed[name]
	if !ok {
		return fmt.Sprintf("%s in binary_dir has no entry for %s; add it or remove the file. %s was not served", sumsFile, name, name)
	}
	if want != sum {
		return fmt.Sprintf("%s does not match %s in binary_dir (file is %s, list says %s); it was not served", name, sumsFile, sum, want)
	}
	return ""
}

// readSums parses sha256sum output: "<hex>  <name>" or "<hex> *<name>" per line.
func readSums(path string) (map[string]string, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	sums := map[string]string{}
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) != 2 || len(fields[0]) != sha256.Size*2 {
			return nil, fmt.Errorf("line %q is not sha256sum output", line)
		}
		if _, err := hex.DecodeString(fields[0]); err != nil {
			return nil, fmt.Errorf("line %q is not sha256sum output", line)
		}
		sums[filepath.Base(strings.TrimPrefix(fields[1], "*"))] = strings.ToLower(fields[0])
	}
	return sums, sc.Err()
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
