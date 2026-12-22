package middleware

import (
	"encoding/json"
	"testing"

	"github.com/dsyorkd/pi-controller/internal/logger"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A Grafana dashboard is JSON full of quotes, brackets and query text, and the
// Home dashboard sends it as a setting. It must get past the injection scan
// while ordinary settings are still scanned.
func TestDashboardSettingIsNotScannedAsInjection(t *testing.T) {
	v := NewValidator(nil, logger.Default())
	dash := `{"title":"Your nodes","panels":[{"targets":[{"expr":"100 - avg by (instance) (rate(node_cpu_seconds_total{mode=\"idle\"}[2m])) * 100"}]}]}`

	var body map[string]interface{}
	require.NoError(t, json.Unmarshal([]byte(`{"settings":{"web_port":"3000","dashboard":`+jsonString(dash)+`}}`), &body))
	assert.NoError(t, v.scanValue("body", body))

	var bad map[string]interface{}
	require.NoError(t, json.Unmarshal([]byte(`{"settings":{"web_port":"3000","note":"1; DROP TABLE nodes; --"}}`), &bad))
	assert.Error(t, v.scanValue("body", bad), "other settings are still scanned")
}

func jsonString(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}
