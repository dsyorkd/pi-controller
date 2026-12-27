package controller

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	neturl "net/url"
	"os"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/spf13/cobra"
	"golang.org/x/term"

	"github.com/dsyorkd/pi-controller/internal/config"
)

// passwordEnv names the variable a script can use to give the admin password.
const passwordEnv = "PI_CONTROLLER_PASSWORD"

// secretAPI is a signed-in admin session with one controller, used by the `fleet secret` commands that change or reveal
// the fleet secret. They go through the controller so the sign-in and the audit trail are the controller's.
type secretAPI struct {
	base  string
	http  *http.Client
	token string
}

// pinnedTLS trusts exactly the certificate in file (this node's own API certificate) and checks the name against one of
// the names that certificate was made for, so a controller reached by a different address is still checked.
func pinnedTLS(file string) (*tls.Config, error) {
	raw, err := os.ReadFile(file) //nolint:gosec // the configured certificate file
	if err != nil {
		return nil, fmt.Errorf("read the API certificate %s: %w", file, err)
	}
	block, _ := pem.Decode(raw)
	if block == nil {
		return nil, fmt.Errorf("%s holds no certificate", file)
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", file, err)
	}
	name := ""
	switch {
	case len(cert.DNSNames) > 0:
		name = cert.DNSNames[0]
	case len(cert.IPAddresses) > 0:
		name = cert.IPAddresses[0].String()
	default:
		return nil, fmt.Errorf("the certificate in %s names no host", file)
	}
	pool := x509.NewCertPool()
	pool.AddCert(cert)
	return &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: pool, ServerName: name}, nil
}

func newSecretAPI(cfg *config.Config, url, certFile string) (*secretAPI, error) {
	if url == "" {
		host := cfg.API.Host
		if host == "" || host == "0.0.0.0" || host == "::" {
			host = "127.0.0.1"
		}
		url = "https://" + net.JoinHostPort(host, strconv.Itoa(cfg.API.Port))
	}
	u, err := neturl.Parse(url)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" {
		return nil, fmt.Errorf("the controller's address must be an https:// address (the admin password and the secret are never sent in the clear), not %q", url)
	}
	if certFile == "" {
		certFile = cfg.API.TLSCertFile
	}
	tc, err := pinnedTLS(certFile)
	if err != nil {
		return nil, err
	}
	return &secretAPI{base: strings.TrimRight(url, "/"), http: &http.Client{Timeout: 60 * time.Second, Transport: &http.Transport{TLSClientConfig: tc}}}, nil
}

func readPassword(cmd *cobra.Command) (string, error) {
	if p := os.Getenv(passwordEnv); p != "" {
		return p, nil
	}
	fd := int(syscall.Stdin) //nolint:gosec // a file descriptor number
	if !term.IsTerminal(fd) {
		return "", fmt.Errorf("no terminal to ask the password on: set %s", passwordEnv)
	}
	fmt.Fprint(cmd.ErrOrStderr(), "Admin password: ")
	pw, err := term.ReadPassword(fd)
	fmt.Fprintln(cmd.ErrOrStderr())
	return string(pw), err
}

func (a *secretAPI) signIn(cmd *cobra.Command, user string) error {
	pw, err := readPassword(cmd)
	if err != nil {
		return err
	}
	var out struct {
		Access string `json:"access_token"`
	}
	if err := a.do(cmd.Context(), http.MethodPost, "/api/v1/auth/login", map[string]string{"username": user, "password": pw}, &out); err != nil {
		return fmt.Errorf("sign in: %w", err)
	}
	a.token = out.Access
	return nil
}

func (a *secretAPI) do(ctx context.Context, method, path string, in, out any) error {
	var body io.Reader
	if in != nil {
		raw, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, a.base+path, body)
	if err != nil {
		return err
	}
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if a.token != "" {
		req.Header.Set("Authorization", "Bearer "+a.token)
	}
	resp, err := a.http.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode >= 300 {
		var e struct {
			Error   string `json:"error"`
			Message string `json:"message"`
		}
		if json.Unmarshal(raw, &e) == nil && (e.Error != "" || e.Message != "") {
			return fmt.Errorf("%s %s", resp.Status, strings.TrimSpace(e.Error+" "+e.Message))
		}
		return errors.New(resp.Status)
	}
	if out == nil {
		return nil
	}
	return json.Unmarshal(raw, out)
}

// secretFlags are the options every command that talks to the controller takes.
type secretFlags struct{ url, user, cert string }

func (f *secretFlags) add(c *cobra.Command) {
	c.Flags().StringVar(&f.url, "url", "", "the controller's address (default: this node's API address)")
	c.Flags().StringVar(&f.user, "user", "admin", "the admin account to sign in with (the password is asked for, or taken from "+passwordEnv+")")
	c.Flags().StringVar(&f.cert, "cert", "", "the controller's API certificate to trust (default: api.tls_cert_file)")
}

// session loads the config and signs in.
func (f *secretFlags) session(cmd *cobra.Command) (*secretAPI, error) {
	cfg, err := config.Load(configFile)
	if err != nil {
		return nil, fmt.Errorf("load config: %w", err)
	}
	a, err := newSecretAPI(cfg, f.url, f.cert)
	if err != nil {
		return nil, err
	}
	return a, a.signIn(cmd, f.user)
}
