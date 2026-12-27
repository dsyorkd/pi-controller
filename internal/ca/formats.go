package ca

import (
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"strings"
	"time"
)

// Download is one way to hand the CA certificate to a device.
type Download struct {
	Format      string // the ?format= value
	Filename    string
	ContentType string
}

// Downloads lists the formats the CA certificate is offered in, in the order a
// person is likely to want them.
var Downloads = []Download{
	{Format: "pem", Filename: "pi-controller-ca.crt", ContentType: "application/x-pem-file"},
	{Format: "der", Filename: "pi-controller-ca.cer", ContentType: "application/x-x509-ca-cert"},
	{Format: "mobileconfig", Filename: "pi-controller-ca.mobileconfig", ContentType: "application/x-apple-aseprofile"},
	{Format: "chain", Filename: "pi-controller-ca-chain.pem", ContentType: "application/x-pem-file"},
}

// DownloadFor finds a download by its format name.
func DownloadFor(format string) (Download, bool) {
	for _, d := range Downloads {
		if d.Format == format {
			return d, true
		}
	}
	return Download{}, false
}

// DER returns the root certificate in DER form (what Windows, Android and
// macOS call a .cer).
func (c *CA) DER() []byte { return append([]byte(nil), c.cert.Raw...) }

// ChainPEM returns the certificates a service should list as its CA file. A
// fleet has one root; cluster intermediates travel with the certificates they
// sign, so the root is the whole chain a client needs to trust.
func (c *CA) ChainPEM() []byte { return c.CACertPEM() }

// MobileConfig returns an Apple configuration profile that installs the root
// on an iPhone, iPad or Mac. The identifiers come from the certificate's hash,
// so installing it again replaces the old profile instead of adding another.
// The profile is not signed, so Settings calls it "not verified"; the person
// installing it is the one who decides to trust it.
func (c *CA) MobileConfig() []byte {
	sum := sha256.Sum256(c.cert.Raw)
	id := strings.ToLower(strings.ReplaceAll(c.Fingerprint()[:23], ":", ""))
	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
	<key>PayloadContent</key>
	<array>
		<dict>
			<key>PayloadCertificateFileName</key><string>pi-controller-ca.cer</string>
			<key>PayloadContent</key><data>`)
	b.WriteString(base64.StdEncoding.EncodeToString(c.cert.Raw))
	fmt.Fprintf(&b, `</data>
			<key>PayloadDescription</key><string>Trusts certificates signed by your Pi Controller fleet.</string>
			<key>PayloadDisplayName</key><string>Pi Controller CA</string>
			<key>PayloadIdentifier</key><string>io.pi-controller.ca.root.%[1]s</string>
			<key>PayloadType</key><string>com.apple.security.root</string>
			<key>PayloadUUID</key><string>%[2]s</string>
			<key>PayloadVersion</key><integer>1</integer>
		</dict>
	</array>
	<key>PayloadDescription</key><string>Adds your Pi Controller certificate authority.</string>
	<key>PayloadDisplayName</key><string>Pi Controller CA</string>
	<key>PayloadIdentifier</key><string>io.pi-controller.ca.%[1]s</string>
	<key>PayloadRemovalDisallowed</key><false/>
	<key>PayloadType</key><string>Configuration</string>
	<key>PayloadUUID</key><string>%[3]s</string>
	<key>PayloadVersion</key><integer>1</integer>
</dict>
</plist>
`, id, uuidFrom(sum[:16]), uuidFrom(sum[16:]))
	return []byte(b.String())
}

// uuidFrom formats 16 bytes as a version-4-shaped UUID, so the same
// certificate always yields the same identifiers.
func uuidFrom(b []byte) string {
	u := append([]byte(nil), b...)
	u[6] = u[6]&0x0f | 0x40
	u[8] = u[8]&0x3f | 0x80
	return fmt.Sprintf("%X-%X-%X-%X-%X", u[0:4], u[4:6], u[6:8], u[8:10], u[10:16])
}

// Bytes returns the certificate in the given download format.
func (c *CA) Bytes(format string) ([]byte, bool) {
	switch format {
	case "pem":
		return c.CACertPEM(), true
	case "der":
		return c.DER(), true
	case "mobileconfig":
		return c.MobileConfig(), true
	case "chain":
		return c.ChainPEM(), true
	}
	return nil, false
}

// Subject is the root's common name, for showing to a person who is asked to trust it.
func (c *CA) Subject() string { return c.cert.Subject.CommonName }

// NotAfter is when the root certificate expires.
func (c *CA) NotAfter() time.Time { return c.cert.NotAfter }
