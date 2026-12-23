package middleware

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dsyorkd/pi-controller/internal/logger"
)

const pemRequest = "-----BEGIN CERTIFICATE REQUEST-----\nMIHsMIGTAgEAMBAxDjAMBgNVBAMTBXBpLTA0\n-----END CERTIFICATE REQUEST-----\n"

// A certificate request is PEM text, and its dashes look like an SQL comment. It
// gets past the scan on the two routes that parse it, and only there.
func TestACertificateRequestIsOnlyExemptOnTheRoutesThatParseIt(t *testing.T) {
	v := NewValidator(nil, logger.Default())
	var body map[string]interface{}
	require.NoError(t, json.Unmarshal([]byte(`{"csr":`+jsonString(pemRequest)+`}`), &body))

	for route := range opaqueRouteFields {
		assert.NoError(t, v.scanFields("body", body, opaqueRouteFields[route]), route)
	}
	assert.Error(t, v.scanValue("body", body), "a csr field anywhere else is still scanned")
	assert.Error(t, v.scanFields("body", body, opaqueRouteFields["/api/v1/nodes"]))
}
