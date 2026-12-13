// Package agentauth holds the shared-token helpers used by both the control
// plane and the node agent.
package agentauth

import (
	"fmt"
	"os"
	"strings"
)

// TokenEnvVar names the environment variable that carries the shared
// controller-to-agent token for both the agent and the control plane.
const TokenEnvVar = "PI_AGENT_TOKEN"

// LoadToken returns the shared agent token from the environment, or else from
// the given file (surrounding whitespace is trimmed). It returns an empty
// string when neither is set.
func LoadToken(file string) (string, error) {
	if v := strings.TrimSpace(os.Getenv(TokenEnvVar)); v != "" {
		return v, nil
	}
	if file == "" {
		return "", nil
	}
	b, err := os.ReadFile(file)
	if err != nil {
		return "", fmt.Errorf("read agent token file %q: %w", file, err)
	}
	return strings.TrimSpace(string(b)), nil
}
