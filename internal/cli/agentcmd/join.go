package agentcmd

import (
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/dsyorkd/pi-controller/internal/agent"
	"github.com/dsyorkd/pi-controller/internal/config"
	"github.com/dsyorkd/pi-controller/internal/enroll"
	"github.com/dsyorkd/pi-controller/internal/grpc/client"
)

var (
	joinController string
	joinToken      string
	joinCAFile     string
	joinTokenFile  string
	joinName       string
	joinInsecure   bool
	joinPin        string
	joinRequest    bool
	joinNoTrustCA  bool
)

// NewJoinCommand builds the `join` command.
func NewJoinCommand() *cobra.Command {
	joinCmd := &cobra.Command{
		Use:   "join",
		Short: "Enroll this node with a control plane using a join token",
		Long: `Enroll this node with a control plane. The control plane issues this node its
own agent token, which is written to the agent token file (mode 0600). Start the
agent afterwards to begin serving.

After a join over a verified https connection, the node also puts the fleet's
certificate authority in its trust store (when run as root and no root
replacement is under way), so tools here accept certificates the fleet signed.
Pass --no-trust-ca to skip that; remove it later with pi ca untrust.

Without --controller, the node looks for a control plane on the local network
(mDNS) and uses it if exactly one answers. Anyone on the network can claim to be
a control plane, so the join token is only sent over https to a host you verify
with --pin or --ca-file, or over plain http when you pass --insecure.`,
		RunE: runJoin,
	}
	joinCmd.Flags().StringVar(&joinController, "controller", "", "control plane REST base URL, e.g. https://pi-controller:8080")
	joinCmd.Flags().StringVar(&joinToken, "token", "", "join token created by an admin (or set PI_JOIN_TOKEN)")
	joinCmd.Flags().StringVar(&joinCAFile, "ca-file", "", "PEM CA bundle to verify the control plane's TLS certificate")
	joinCmd.Flags().StringVar(&joinTokenFile, "token-file", "", "where to write the agent token (default: agent_server.auth_token_file from config)")
	joinCmd.Flags().StringVar(&joinPin, "pin", "", "trust the control plane by its public key pin (sha256//...), for self-signed certificates")
	joinCmd.Flags().BoolVar(&joinInsecure, "insecure", false, "allow an http:// controller URL (the join token and agent token are sent unencrypted)")
	joinCmd.Flags().BoolVar(&joinRequest, "request", false, "ask to join without a token: an admin approves this node in the web UI")
	joinCmd.Flags().BoolVar(&joinNoTrustCA, "no-trust-ca", false, "do not put the fleet CA in this node's trust store after joining")
	joinCmd.Flags().StringVar(&joinName, "name", "", "node name (default: hostname)")
	joinCmd.Flags().StringVarP(&configFile, "config", "c", "", "config file path")
	return joinCmd
}

func runJoin(cmd *cobra.Command, args []string) error {
	token := joinToken
	if token == "" {
		token = os.Getenv("PI_JOIN_TOKEN")
	}
	if joinRequest && token != "" {
		return fmt.Errorf("use either --request or a join token, not both")
	}
	if token == "" && !joinRequest {
		return fmt.Errorf("a join token is required (--token or PI_JOIN_TOKEN), or use --request to ask an admin to approve this node")
	}

	if joinController == "" {
		found, err := discoverController(cmd.Context())
		if err != nil {
			return err
		}
		joinController = found.URL()
		fmt.Printf("Found control plane %q at %s\n", found.Name, joinController)
	}
	if err := checkControllerURL(joinController, joinInsecure); err != nil {
		return err
	}

	cfg, err := config.Load(configFile)
	if err != nil {
		return fmt.Errorf("failed to load config: %w", err)
	}
	tokenFile := joinTokenFile
	if tokenFile == "" {
		tokenFile = cfg.AgentServer.AuthTokenFile
	}
	if tokenFile == "" {
		return fmt.Errorf("no agent token file: set --token-file or agent_server.auth_token_file")
	}

	name := joinName
	if name == "" {
		if name, err = os.Hostname(); err != nil {
			return fmt.Errorf("determine hostname: %w", err)
		}
	}
	info, err := client.CollectNodeInfo("", name)
	if err != nil {
		return fmt.Errorf("collect node info: %w", err)
	}

	fields := map[string]interface{}{
		"name":           name,
		"ip_address":     info.IPAddress,
		"mac_address":    info.MACAddress,
		"architecture":   info.Architecture,
		"model":          info.Model,
		"serial_number":  info.SerialNumber,
		"cpu_cores":      info.CPUCores,
		"memory":         info.Memory,
		"os_version":     info.OSVersion,
		"kernel_version": info.KernelVersion,
	}
	// The agent's own certificate is pinned from the start: the controller learns
	// its fingerprint here, over the same channel as the join itself.
	if err := addAgentFingerprint(fields, tokenFile); err != nil {
		return err
	}
	httpClient, err := joinHTTPClient(joinCAFile, joinPin)
	if err != nil {
		return err
	}
	base := strings.TrimRight(joinController, "/") + "/api/v1"
	if joinRequest {
		if err := runRequestFlow(cmd.Context(), httpClient, base, fields, tokenFile); err != nil {
			return err
		}
		maybeTrustCA(cmd.OutOrStdout(), httpClient, joinController, joinInsecure, joinNoTrustCA)
		return nil
	}

	fields["join_token"] = token
	status, respBody, err := postJSON(httpClient, base+"/join", fields)
	if err != nil {
		return err
	}
	if status != http.StatusCreated {
		return refusal("join", status, respBody)
	}
	if err := finishJoin(respBody, tokenFile); err != nil {
		return err
	}
	maybeTrustCA(cmd.OutOrStdout(), httpClient, joinController, joinInsecure, joinNoTrustCA)
	return nil
}

// addAgentFingerprint puts the fingerprint of the agent's own TLS certificate
// (made here if it does not exist yet, beside the token file) into a join body.
// An older control plane ignores the field.
func addAgentFingerprint(fields map[string]interface{}, tokenFile string) error {
	_, _, fp, err := agent.EnsureSelfSigned(filepath.Dir(tokenFile))
	if err != nil {
		return fmt.Errorf("make the agent certificate: %w", err)
	}
	fields["agent_cert_fingerprint"] = fp
	return nil
}

// postJSON sends a JSON body and returns the status and (size-limited) reply.
func postJSON(c *http.Client, url string, body interface{}) (int, []byte, error) {
	raw, err := json.Marshal(body)
	if err != nil {
		return 0, nil, err
	}
	resp, err := c.Post(url, "application/json", bytes.NewReader(raw))
	if err != nil {
		return 0, nil, fmt.Errorf("contact control plane: %w", err)
	}
	defer resp.Body.Close()
	respBody, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return 0, nil, fmt.Errorf("read response: %w", err)
	}
	return resp.StatusCode, respBody, nil
}

// finishJoin reads the control plane's reply and writes the agent token.
func finishJoin(respBody []byte, tokenFile string) error {
	var out struct {
		Node struct {
			ID   uint   `json:"id"`
			Name string `json:"name"`
		} `json:"node"`
		AgentToken string `json:"agent_token"`
	}
	if err := json.Unmarshal(respBody, &out); err != nil || out.AgentToken == "" {
		return fmt.Errorf("unexpected response from control plane")
	}
	if err := os.MkdirAll(filepath.Dir(tokenFile), 0o700); err != nil {
		return fmt.Errorf("create token directory: %w", err)
	}
	if err := writeTokenFile(tokenFile, out.AgentToken+"\n"); err != nil {
		return fmt.Errorf("write agent token: %w", err)
	}
	// Remember where the control plane is, so `pi upgrade` and `pi uninstall`
	// can tell it what this node is doing.
	if err := saveControllerLink(tokenFile, controllerLink{
		URL: joinController, Pin: joinPin, CAFile: absPath(joinCAFile), Insecure: joinInsecure, Node: out.Node.Name,
	}); err != nil {
		return err
	}
	fmt.Printf("Joined as node %q (id %d). Agent token written to %s\n", out.Node.Name, out.Node.ID, tokenFile)
	return nil
}

// joinTimeout is how long the node waits for the controller to answer a join. The
// controller may wait up to 15 s for the database lock and then sync the disk on
// each commit (about 2 s each on a slow disk), and its own write timeout is 60 s.
// Giving up sooner would report a failure for a join the controller then finishes,
// and the retry would meet a used token.
const joinTimeout = 90 * time.Second

func joinHTTPClient(caFile, pin string) (*http.Client, error) {
	c := &http.Client{Timeout: joinTimeout}
	if pin != "" {
		if caFile != "" {
			return nil, fmt.Errorf("use either --pin or --ca-file, not both")
		}
		tlsConfig, err := enroll.PinnedTLSConfig(pin)
		if err != nil {
			return nil, err
		}
		c.Transport = &http.Transport{TLSClientConfig: tlsConfig, Proxy: http.ProxyFromEnvironment}
		return c, nil
	}
	if caFile == "" {
		return c, nil
	}
	pem, err := os.ReadFile(caFile)
	if err != nil {
		return nil, fmt.Errorf("read CA file: %w", err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(pem) {
		return nil, fmt.Errorf("CA file %s has no valid certificates", caFile)
	}
	c.Transport = &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}}
	return c, nil
}

// checkControllerURL refuses plaintext controller URLs unless the user opted in,
// because the join exchange carries the join token and the new agent token.
func checkControllerURL(raw string, allowInsecure bool) error {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return fmt.Errorf("--controller must be a URL such as https://host:8080")
	}
	switch u.Scheme {
	case "https":
		return nil
	case "http":
		if allowInsecure {
			return nil
		}
		return fmt.Errorf("refusing to send credentials over plain http; use https:// or pass --insecure")
	default:
		return fmt.Errorf("--controller must start with https:// (or http:// with --insecure)")
	}
}

// refusal turns the control plane's answer into a sentence a person can act on.
// The server's own message says what to do next; the status is kept for logs.
func refusal(what string, status int, body []byte) error {
	var parsed struct {
		Message string `json:"message"`
	}
	if json.Unmarshal(body, &parsed) == nil && parsed.Message != "" {
		return fmt.Errorf("the control plane refused the %s (HTTP %d): %s", what, status, parsed.Message)
	}
	return fmt.Errorf("the control plane refused the %s (HTTP %d): %s", what, status, strings.TrimSpace(string(body)))
}

// writeTokenFile writes the agent token with mode 0600 whatever an older file
// had: os.WriteFile keeps the mode of a file that exists, so a token file left
// readable by everyone would stay that way. The new file is written beside it
// and renamed over it.
func writeTokenFile(path, token string) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".token-")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.WriteString(token); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}
