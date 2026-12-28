package handlers

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/dsyorkd/pi-controller/internal/api/middleware"
	"github.com/dsyorkd/pi-controller/internal/ca"
	"github.com/dsyorkd/pi-controller/internal/logger"
	"github.com/dsyorkd/pi-controller/internal/services"
)

const caRequestName = "Certificate request"

// CAHandler serves the fleet certificate authority: its public certificate and
// the queue of signing requests an admin approves or denies.
type CAHandler struct {
	svc    *services.CAService
	ui     *services.UICertService
	logger logger.Interface
}

// NewCAHandler creates the handler.
func NewCAHandler(svc *services.CAService, ui *services.UICertService, log logger.Interface) *CAHandler {
	return &CAHandler{svc: svc, ui: ui, logger: log.WithField("handler", "ca")}
}

func (h *CAHandler) ready(c *gin.Context) bool {
	if h.svc == nil {
		c.JSON(http.StatusNotImplemented, gin.H{"error": "Not Implemented", "message": "The certificate authority is unavailable"})
		return false
	}
	return true
}

// Info reports whether the CA exists and, if so, its fingerprint (public).
func (h *CAHandler) Info(c *gin.Context) {
	if !h.ready(c) {
		return
	}
	root, err := h.svc.PublicRoot()
	if err != nil {
		if services.IsNotFound(err) {
			c.JSON(http.StatusOK, gin.H{"exists": false})
			return
		}
		respondServiceError(c, h.logger, err, "CA", "Failed to load the CA")
		return
	}
	c.JSON(http.StatusOK, caInfo(root))
}

// nameLimits says which names the root may ever sign for: the same words the root's own certificate carries, so
// nothing here is private. A root made before name limits existed has none ("limited": false), which means a stolen key
// could impersonate any site to a device that trusts it.
type nameLimits struct {
	Limited bool     `json:"limited"`
	Domains []string `json:"domains"`
	Ranges  []string `json:"ranges"`
}

func caInfo(root *ca.CA) gin.H {
	k := root.Constraints()
	return gin.H{
		"exists":      true,
		"fingerprint": root.Fingerprint(),
		"name_limits": nameLimits{Limited: k.Limited(), Domains: k.Domains(), Ranges: k.Ranges()},
	}
}

// Certificate downloads the CA certificate (public: it holds no secret, and a
// person checks its fingerprint before trusting it). ?format= picks pem (the
// default), der, mobileconfig (iPhone, iPad, Mac) or chain (a CA file for
// services). While the root is being replaced, ?which=next is the new root,
// ?which=old the one it replaces and ?which=both is those two (pem and chain
// only: a .cer or a profile holds one).
func (h *CAHandler) Certificate(c *gin.Context) {
	if !h.ready(c) {
		return
	}
	format := c.DefaultQuery("format", "pem")
	dl, ok := ca.DownloadFor(format)
	if !ok {
		badRequest(c, "Unknown format: use pem, der, mobileconfig or chain")
		return
	}
	which := c.DefaultQuery("which", "current")
	if which != "current" && which != "next" && which != "old" && which != "both" {
		badRequest(c, "Unknown value for which: use current, next, old or both")
		return
	}
	if which == "both" && format != "pem" && format != "chain" {
		badRequest(c, "Both roots fit in one file only as pem or chain: download the others one at a time with which=current and which=next")
		return
	}
	root, err := h.svc.PublicRoot()
	if err != nil {
		respondServiceError(c, h.logger, err, "CA", "Failed to load the CA")
		return
	}
	body, filename := rootDownload(c, h, root, dl, which)
	if body == nil {
		return
	}
	c.Header("Content-Disposition", `attachment; filename="`+filename+`"`)
	c.Header("X-Content-Type-Options", "nosniff")
	c.Data(http.StatusOK, dl.ContentType, body)
}

// rootDownload picks the bytes and the file name for ?which=: current is the root that signs now, next the new root of
// a replacement, old the root it replaces, both those two. It answers the request itself and returns nil when it cannot
// give one. The files carry "-next", "-old" or "-both" so they never replace the current root's on a device.
func rootDownload(c *gin.Context, h *CAHandler, root *ca.CA, dl ca.Download, which string) ([]byte, string) {
	if which == "current" {
		body, _ := root.Bytes(dl.Format)
		return body, dl.Filename
	}
	oldRoot, newRoot, err := h.svc.ReplacementRoots()
	if err != nil {
		respondServiceError(c, h.logger, err, caReplaceNoun, "Failed to load the roots of the replacement")
		return nil, ""
	}
	stem, ext := strings.TrimSuffix(dl.Filename, filepath.Ext(dl.Filename)), filepath.Ext(dl.Filename)
	switch which {
	case "next":
		body, _ := newRoot.Bytes(dl.Format)
		return body, stem + "-next" + ext
	case "old":
		body, _ := oldRoot.Bytes(dl.Format)
		return body, stem + "-old" + ext
	}
	first, _ := oldRoot.Bytes(dl.Format)
	second, _ := newRoot.Bytes(dl.Format)
	return append(append(first, '\n'), second...), stem + "-both" + ext
}

// Init creates the CA when there is none (admin).
func (h *CAHandler) Init(c *gin.Context) {
	if !h.ready(c) {
		return
	}
	var body struct {
		Name string `json:"name"`
	}
	if !bindOptionalJSON(c, &body) {
		return
	}
	root, err := h.svc.Init(strings.TrimSpace(body.Name))
	if err != nil {
		respondServiceError(c, h.logger, err, "CA", "Failed to create the CA")
		return
	}
	c.JSON(http.StatusOK, caInfo(root))
}

// SubmitBody is the body for POST /ca/requests.
type SubmitBody struct {
	CSR   string   `json:"csr" binding:"required"`
	Label string   `json:"label"`
	Names []string `json:"names"`
	IPs   []string `json:"ips"`
	Usage string   `json:"usage"`
}

// Submit queues a signing request (admin).
func (h *CAHandler) Submit(c *gin.Context) {
	if !h.ready(c) {
		return
	}
	var body SubmitBody
	if err := c.ShouldBindJSON(&body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Bad Request", "message": err.Error()})
		return
	}
	r, err := h.svc.Submit([]byte(body.CSR), body.Label, body.Names, body.IPs, ca.Usage(body.Usage))
	if err != nil {
		respondServiceError(c, h.logger, err, caRequestName, "Failed to create the request")
		return
	}
	c.JSON(http.StatusCreated, r)
}

// List returns all requests, newest first (admin).
func (h *CAHandler) List(c *gin.Context) {
	if !h.ready(c) {
		return
	}
	rs, err := h.svc.Requests()
	if err != nil {
		respondServiceError(c, h.logger, err, caRequestName, "Failed to list requests")
		return
	}
	c.JSON(http.StatusOK, gin.H{"requests": rs})
}

// Get returns one request, with the certificate once approved (admin).
func (h *CAHandler) Get(c *gin.Context) {
	if !h.ready(c) {
		return
	}
	r, err := h.svc.Request(c.Param("id"))
	if err != nil {
		respondServiceError(c, h.logger, err, caRequestName, "Failed to read the request")
		return
	}
	c.JSON(http.StatusOK, r)
}

func decider(c *gin.Context) string {
	if v, ok := c.Get(middleware.UserIDKey); ok {
		return fmt.Sprint(v)
	}
	return "unknown"
}

// Approve signs a pending request (admin). The optional ttl_days sets its lifetime.
func (h *CAHandler) Approve(c *gin.Context) {
	if !h.ready(c) {
		return
	}
	var body struct {
		TTLDays int `json:"ttl_days"`
	}
	if !bindOptionalJSON(c, &body) {
		return
	}
	r, err := h.svc.Approve(c.Param("id"), decider(c), time.Duration(body.TTLDays)*24*time.Hour)
	if err != nil {
		respondServiceError(c, h.logger, err, caRequestName, "Failed to approve the request")
		return
	}
	c.JSON(http.StatusOK, r)
}

// Deny rejects a pending request (admin).
func (h *CAHandler) Deny(c *gin.Context) {
	if !h.ready(c) {
		return
	}
	var body struct {
		Reason string `json:"reason"`
	}
	if !bindOptionalJSON(c, &body) {
		return
	}
	r, err := h.svc.Deny(c.Param("id"), decider(c), body.Reason)
	if err != nil {
		respondServiceError(c, h.logger, err, caRequestName, "Failed to deny the request")
		return
	}
	c.JSON(http.StatusOK, r)
}

// UICertStatus reports where this node's web UI certificate stands (admin).
func (h *CAHandler) UICertStatus(c *gin.Context) {
	if !h.ready(c) || !h.uiReady(c) {
		return
	}
	st, err := h.ui.Sync()
	if err != nil {
		h.logger.WithError(err).Warn("Could not update the UI certificate")
	}
	c.JSON(http.StatusOK, st)
}

// UICertRequest asks the CA for a certificate for this node's web UI (admin).
// Approving the request in the queue installs it; the UI then serves it.
func (h *CAHandler) UICertRequest(c *gin.Context) {
	if !h.ready(c) || !h.uiReady(c) {
		return
	}
	r, warning, err := h.ui.RequestWithNote()
	if err != nil {
		respondServiceError(c, h.logger, err, caRequestName, "Failed to request a UI certificate")
		return
	}
	if warning != "" {
		h.logger.Warn(warning)
	}
	c.JSON(http.StatusCreated, struct {
		*ca.Request
		Warning string `json:"warning,omitempty"`
	}{r, warning})
}

func (h *CAHandler) uiReady(c *gin.Context) bool {
	if h.ui == nil {
		c.JSON(http.StatusNotImplemented, gin.H{"error": "Not Implemented", "message": "This node cannot serve a certificate from the CA"})
		return false
	}
	return true
}

// bindOptionalJSON reads a JSON body that may be left out. An empty body is fine; one that cannot be read is
// answered with 400, so a typo in a field is never taken for "use the default". It reports whether to go on.
func bindOptionalJSON(c *gin.Context, body any) bool {
	if err := c.ShouldBindJSON(body); err != nil && !errors.Is(err, io.EOF) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Bad Request", "message": "The request body is not valid JSON for this action"})
		return false
	}
	return true
}
