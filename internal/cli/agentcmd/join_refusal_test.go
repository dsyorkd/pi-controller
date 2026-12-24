package agentcmd

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestRefusalShowsTheServersAdvice(t *testing.T) {
	err := refusal("join", 409, []byte(`{"error":"Conflict","message":"this machine is already registered as the node \"pi\". To replace it, ask an admin"}`))
	assert.Contains(t, err.Error(), "already registered as the node")
	assert.NotContains(t, err.Error(), `{"error"`)
	assert.Contains(t, refusal("join", 502, []byte("bad gateway")).Error(), "bad gateway")
}
