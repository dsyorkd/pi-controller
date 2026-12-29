package handlers

import (
	"html/template"
	"net/http"
	"net/url"
	"regexp"
	"strings"

	qrcode "github.com/skip2/go-qrcode"

	"github.com/gin-gonic/gin"

	"github.com/dsyorkd/pi-controller/internal/logger"
	"github.com/dsyorkd/pi-controller/internal/services"
)

// TrustHandler serves the public page a person opens on a phone or laptop to trust
// the fleet CA. The page needs no login on purpose: the device has no account yet.
// It shows only what the CA's public certificate already says (its name, fingerprint
// and expiry) and links to the public downloads. It never reads, shows or accepts a key.
type TrustHandler struct {
	svc    *services.CAService
	public string // the configured public address, or "" to use the one the request came to
	logger logger.Interface
}

// NewTrustHandler creates the handler. publicURL is the address people reach this
// node at (api.public_url); the QR code uses it when set, which matters behind a
// proxy where the request's own Host is not what a phone should open.
func NewTrustHandler(svc *services.CAService, publicURL string, log logger.Interface) *TrustHandler {
	return &TrustHandler{svc: svc, public: strings.TrimRight(strings.TrimSpace(publicURL), "/"), logger: log.WithField("handler", "trust")}
}

// pageURL is the address the QR code opens: the configured public address when it
// is a plain http or https URL, otherwise this request's own address.
func (h *TrustHandler) pageURL(c *gin.Context) (string, bool) {
	if h.public != "" {
		if u, err := url.Parse(h.public); err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Host != "" && u.User == nil && hostOK.MatchString(u.Host) {
			return h.public + trustPath, true
		}
		h.logger.Warn("api.public_url is not a plain http or https address, so the trust page's QR code uses the request's own")
	}
	host := c.Request.Host
	if host == "" || len(host) > trustHostMax || !hostOK.MatchString(host) {
		return "", false
	}
	scheme := "http"
	if c.Request.TLS != nil {
		scheme = "https"
	}
	return scheme + "://" + host + trustPath, true
}

// The download formats the trust page links to (see ca.Downloads).
const (
	fmtApple = "mobileconfig"
	fmtDER   = "der"
	fmtPEM   = "pem"

	kindApple   = "apple"
	kindWindows = "windows"
	kindAndroid = "android"
	kindOther   = "other"
)

const (
	trustPath    = "/trust"
	trustQRPath  = "/trust/qr.png"
	trustQRSize  = 256
	trustHostMax = 253 + 6
)

// hostOK keeps a Host header that is not a plausible host:port out of the QR code.
var hostOK = regexp.MustCompile(`^[A-Za-z0-9.\-\[\]:]+$`)

// trustDevice is one kind of device and the download that suits it.
type trustDevice struct {
	Name, Format, Label, Steps string
	Kind                       string
	Recommended                bool
}

// trustDevices says what each kind of device needs. It reuses the downloads' formats.
func trustDevices(userAgent string) []trustDevice {
	best := recommendedFormat(userAgent)
	list := []trustDevice{
		{Name: "iPhone, iPad and Mac", Kind: kindApple, Format: fmtApple, Label: "Download profile",
			Steps: "Open the file, then Settings, Profile Downloaded, Install. On iPhone and iPad also switch the certificate on under Settings, General, About, Certificate Trust Settings. It says Not Verified because Apple has not signed it."},
		{Name: "Windows", Kind: kindWindows, Format: fmtDER, Label: "Download .cer",
			Steps: "Double-click the file, Install Certificate, Local Machine, then place it in Trusted Root Certification Authorities."},
		{Name: "Android", Kind: kindAndroid, Format: fmtDER, Label: "Download .cer",
			Steps: "Settings, Security, Encryption and credentials, Install a certificate, CA certificate. The path differs a little between phones."},
		{Name: "Linux and other tools", Kind: kindOther, Format: fmtPEM, Label: "Download .crt",
			Steps: "Copy the file to /usr/local/share/ca-certificates and run sudo update-ca-certificates. Firefox keeps its own list: Settings, Privacy and Security, View Certificates, Authorities, Import."},
	}
	for i := range list {
		list[i].Recommended = list[i].Kind == best
	}
	return list
}

// recommendedFormat guesses the kind of device from its User-Agent. It only
// highlights a card, so a wrong guess costs nothing.
func recommendedFormat(userAgent string) string {
	ua := strings.ToLower(userAgent)
	switch {
	case strings.Contains(ua, "iphone"), strings.Contains(ua, "ipad"), strings.Contains(ua, "macintosh"), strings.Contains(ua, "mac os"):
		return kindApple
	case strings.Contains(ua, "android"):
		return kindAndroid
	case strings.Contains(ua, "windows"):
		return kindWindows
	}
	return kindOther
}

var trustPage = template.Must(template.New("trust").Parse(`<!doctype html>
<html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1">
<title>Trust Pi Controller</title>
<style>
body{margin:0;background:#0b1020;color:#e2e8f0;font:16px/1.5 system-ui,sans-serif}
main{max-width:40rem;margin:0 auto;padding:1.5rem}
h1{font-size:1.6rem;margin:.2rem 0}
.card{background:#141b34;border:1px solid #2a3558;border-radius:.75rem;padding:1rem;margin:1rem 0}
.rec{border-color:#6ee7b7}
a.btn{display:inline-block;background:#6366f1;color:#fff;padding:.5rem 1rem;border-radius:.5rem;text-decoration:none;margin:.3rem 0}
code{word-break:break-all;font-size:.8rem;color:#a5b4fc}
.muted{color:#94a3b8;font-size:.9rem}
img{background:#fff;padding:.5rem;border-radius:.5rem}
</style></head><body><main>
<h1>Trust Pi Controller</h1>
{{if .Missing}}<div class="card"><p>This network has no certificate authority yet. Ask whoever runs Pi Controller to create one on its Certificates page.</p></div>
{{else}}
<p class="muted">Install this certificate authority once and your device will show the home network's services as secure. Nothing has to be reachable afterwards.</p>
<div class="card"><p><strong>{{.Subject}}</strong></p>
<p class="muted">SHA-256 fingerprint. Compare it with the Certificates page in Pi Controller before you install anything.</p>
<p><code>{{.Fingerprint}}</code></p>
<p class="muted">Valid until {{.Expires}}. This page is public and shows only what the certificate already says. It never holds a private key.</p></div>
{{with .Replacing}}<div class="card rec"><p><strong>The certificate authority is being replaced</strong></p>
{{if .Switched}}<p>The authority above is the new one and now signs everything. Install it. The older one is <code>{{.Old}}</code>. Your administrator will tell you when to remove it; do that as soon as you are told.</p>
{{else}}<p>A new authority is being introduced beside the one above. Install it too, so nothing stops working when it takes over.</p>
<p class="muted">New authority SHA-256 fingerprint. Compare it with the Certificates page before you install it.</p><p><code>{{.New}}</code></p>
{{range .Downloads}}<a class="btn" href="/api/v1/ca/certificate?which=next&amp;format={{.Format}}">{{.Label}}</a> {{end}}{{end}}
<p class="muted">This page shows only what the certificates already say. It never holds a private key.</p></div>{{end}}
{{range .Devices}}<div class="card{{if .Recommended}} rec{{end}}"><p><strong>{{.Name}}</strong>{{if .Recommended}} (looks like your device){{end}}</p>
<p class="muted">{{.Steps}}</p>
<a class="btn" href="/api/v1/ca/certificate?format={{.Format}}">{{.Label}}</a></div>{{end}}
<div class="card"><p><strong>Open this page on another device</strong></p>
<img src="{{.QR}}" width="256" height="256" alt="QR code for this page"></div>
{{end}}
</main></body></html>`))

type trustView struct {
	Missing                  bool
	Subject, Fingerprint, QR string
	Expires                  string
	Devices                  []trustDevice
	Replacing                *trustReplacing
}

// trustReplacing is what the page says while the root is being replaced: only the two public fingerprints and whether the
// new root already signs. It does not say why the root is being replaced.
type trustReplacing struct {
	Old, New  string
	Switched  bool
	Downloads []trustDevice
}

// replacing describes a replacement under way, or nil.
func (h *TrustHandler) replacing() *trustReplacing {
	st, err := h.svc.ReplaceStatus()
	if err != nil || st == nil {
		return nil
	}
	return &trustReplacing{
		Old: st.OldFingerprint, New: st.NewFingerprint, Switched: st.Phase != services.ReplacePrepared,
		Downloads: []trustDevice{
			{Format: fmtApple, Label: "iPhone, iPad, Mac profile"},
			{Format: fmtDER, Label: "Windows, Android .cer"},
			{Format: fmtPEM, Label: "Linux .crt"},
		},
	}
}

// Page renders /trust.
func (h *TrustHandler) Page(c *gin.Context) {
	h.headers(c)
	view := trustView{QR: trustQRPath}
	if h.svc == nil {
		view.Missing = true
		c.Status(http.StatusOK)
		_ = trustPage.Execute(c.Writer, view)
		return
	}
	root, err := h.svc.PublicRoot()
	switch {
	case err == nil:
		view.Subject, view.Fingerprint = root.Subject(), root.Fingerprint()
		view.Expires = root.NotAfter().UTC().Format("2006-01-02")
		view.Devices = trustDevices(c.GetHeader("User-Agent"))
		view.Replacing = h.replacing()
	case services.IsNotFound(err):
		view.Missing = true
	default:
		h.logger.WithField("error", err).Warn("trust page could not load the CA")
		c.String(http.StatusInternalServerError, "The certificate authority could not be read")
		return
	}
	c.Header("Content-Type", "text/html; charset=utf-8")
	c.Status(http.StatusOK)
	if err := trustPage.Execute(c.Writer, view); err != nil {
		h.logger.WithField("error", err).Warn("trust page could not be written")
	}
}

// QR serves a QR code of this page's address, so a laptop screen can hand it to a phone.
func (h *TrustHandler) QR(c *gin.Context) {
	h.headers(c)
	target, ok := h.pageURL(c)
	if !ok {
		c.String(http.StatusBadRequest, "Unusable host")
		return
	}
	png, err := qrcode.Encode(target, qrcode.Medium, trustQRSize)
	if err != nil {
		c.String(http.StatusInternalServerError, "QR code failed")
		return
	}
	c.Header("Cache-Control", "no-store")
	c.Data(http.StatusOK, "image/png", png)
}

// headers locks the public page down: no scripts, no framing, no sniffing.
func (h *TrustHandler) headers(c *gin.Context) {
	c.Header("Content-Security-Policy", "default-src 'none'; img-src 'self'; style-src 'unsafe-inline'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'")
	c.Header("X-Content-Type-Options", "nosniff")
	c.Header("X-Frame-Options", "DENY")
	c.Header("Referrer-Policy", "no-referrer")
}
