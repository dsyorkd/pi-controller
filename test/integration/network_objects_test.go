package integration

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dsyorkd/pi-controller/internal/api"
	"github.com/dsyorkd/pi-controller/internal/config"
)

var doJSONSeq atomic.Int64

func doJSON(srv *api.Server, method, path string, body any) *httptest.ResponseRecorder {
	var buf bytes.Buffer
	if body != nil {
		_ = json.NewEncoder(&buf).Encode(body)
	}
	req, _ := http.NewRequest(method, path, &buf)
	req.Header.Set("Content-Type", "application/json")
	// A fresh client address per call: the rate limiter exempts nobody.
	n := doJSONSeq.Add(1)
	req.RemoteAddr = fmt.Sprintf("10.7.%d.%d:1234", (n>>8)&255, n&255)
	w := httptest.NewRecorder()
	srv.Router().ServeHTTP(w, req)
	return w
}

func TestNetworkCanvasObjectsOverREST(t *testing.T) {
	db, log := newTestDB(t)
	srv := api.New(&config.APIConfig{Host: "localhost", Port: 8080, ReadTimeout: "30s", WriteTimeout: "30s"}, log, db)

	// A VLAN, then a load balancer dropped into it.
	rec := doJSON(srv, "POST", "/api/v1/network/objects", map[string]any{
		"kind": "vlan", "name": "lab", "x": 10, "y": 20, "config": map[string]any{"vlan_id": 20, "cidr": "10.20.0.0/24"},
	})
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), `"links":[]`, "empty lists are [] not null")
	var vlan struct {
		ID       uint `json:"id"`
		Proposed bool `json:"proposed"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &vlan))
	assert.True(t, vlan.Proposed, "new objects are proposals")

	rec = doJSON(srv, "POST", "/api/v1/network/objects", map[string]any{
		"kind": "lb", "name": "web-pool", "parent_id": vlan.ID, "links": []string{"node:1"},
		"config": map[string]any{"type": "metallb-l2"},
	})
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	var lb struct {
		ID uint `json:"id"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &lb))

	// Validation.
	assert.Equal(t, http.StatusBadRequest, doJSON(srv, "POST", "/api/v1/network/objects", map[string]any{"kind": "toaster", "name": "x"}).Code)
	assert.Equal(t, http.StatusBadRequest, doJSON(srv, "POST", "/api/v1/network/objects", map[string]any{"kind": "router", "name": ""}).Code)
	assert.Equal(t, http.StatusBadRequest, doJSON(srv, "POST", "/api/v1/network/objects", map[string]any{"kind": "router", "name": "r", "links": []string{"bogus"}}).Code)
	assert.Equal(t, http.StatusBadRequest, doJSON(srv, "POST", "/api/v1/network/objects", map[string]any{"kind": "router", "name": "r", "parent_id": lb.ID}).Code, "an lb can't hold objects")
	assert.Equal(t, http.StatusBadRequest, doJSON(srv, "POST", "/api/v1/network/objects", map[string]any{"kind": "router", "name": "r", "parent_id": 999}).Code)

	// Save the plan, then moving an object keeps it saved but renaming proposes again.
	rec = doJSON(srv, "POST", "/api/v1/network/plan/commit", nil)
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Contains(t, rec.Body.String(), `"saved":2`)

	rec = doJSON(srv, "PUT", "/api/v1/network/objects/"+itoa(lb.ID), map[string]any{
		"name": "web-pool", "x": 300, "y": 40, "parent_id": vlan.ID, "links": []string{"node:1"}, "config": map[string]any{"type": "metallb-l2"},
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), `"proposed":false`, "dragging isn't a change to review")
	rec = doJSON(srv, "PUT", "/api/v1/network/objects/"+itoa(lb.ID), map[string]any{
		"name": "renamed", "parent_id": vlan.ID, "config": map[string]any{"type": "metallb-l2"},
	})
	assert.Contains(t, rec.Body.String(), `"proposed":true`)

	// Discard drops only proposals; deleting a group ungroups its members.
	rec = doJSON(srv, "POST", "/api/v1/network/plan/discard", nil)
	assert.Contains(t, rec.Body.String(), `"discarded":1`)
	assert.Equal(t, http.StatusNoContent, doJSON(srv, "DELETE", "/api/v1/network/objects/"+itoa(vlan.ID), nil).Code)
	assert.Equal(t, http.StatusNotFound, doJSON(srv, "DELETE", "/api/v1/network/objects/"+itoa(vlan.ID), nil).Code)
	assert.Equal(t, http.StatusBadRequest, doJSON(srv, "DELETE", "/api/v1/network/objects/abc", nil).Code)

	rec = doJSON(srv, "GET", "/api/v1/network/objects", nil)
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Contains(t, rec.Body.String(), `"objects":[`)
}

func TestNetworkSuggestOverREST(t *testing.T) {
	db, log := newTestDB(t)
	srv := api.New(&config.APIConfig{Host: "localhost", Port: 8080, ReadTimeout: "30s", WriteTimeout: "30s"}, log, db)
	rec := doJSON(srv, "POST", "/api/v1/network/suggest", map[string]any{"kind": "vlan"})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), `"vlan_id":10`)
	assert.Equal(t, http.StatusBadRequest, doJSON(srv, "POST", "/api/v1/network/suggest", map[string]any{"kind": "toaster"}).Code)
}

func itoa(id uint) string { return strconv.FormatUint(uint64(id), 10) }
