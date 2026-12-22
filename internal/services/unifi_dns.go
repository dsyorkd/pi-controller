package services

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
)

// ErrUnifiChangesOff means a write was asked for while "allow changes" is off.
var ErrUnifiChangesOff = errors.New("UniFi changes are turned off")

// UnifiForward is a "forward this domain to that DNS server" policy on the console.
type UnifiForward struct {
	ID      string `json:"id"`
	Domain  string `json:"domain"`
	IP      string `json:"ip_address"`
	Enabled bool   `json:"enabled"`
}

type unifiForwardWire struct {
	ID        string `json:"id,omitempty"`
	Type      string `json:"type"`
	Enabled   bool   `json:"enabled"`
	Domain    string `json:"domain"`
	IPAddress string `json:"ipAddress"`
}

const unifiForwardType = "FORWARD_DOMAIN"

func (c *unifiClient) dnsPath(ctx context.Context) (string, error) {
	site, err := c.site(ctx)
	if err != nil {
		return "", err
	}
	return "/v1/sites/" + url.PathEscape(site.ID) + "/dns/policies", nil
}

// send makes one write call and checks the answer.
func (c *unifiClient) send(ctx context.Context, method, path string, body any) ([]byte, error) {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, rd)
	if err != nil {
		return nil, err
	}
	req.Header.Set("X-API-KEY", c.key)
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrUnifiUnreachable, err)
	}
	defer res.Body.Close()
	out, _ := io.ReadAll(io.LimitReader(res.Body, unifiMaxBody))
	switch {
	case res.StatusCode == http.StatusUnauthorized || res.StatusCode == http.StatusForbidden:
		return nil, ErrUnifiRejected
	case res.StatusCode < 200 || res.StatusCode > 299:
		return nil, fmt.Errorf("%w: console answered %d for %s %s", ErrUnifiUnreachable, res.StatusCode, method, path)
	}
	return out, nil
}

func (c *unifiClient) forwards(ctx context.Context, path, domain string) ([]UnifiForward, error) {
	var out []UnifiForward
	err := c.list(ctx, path, func(r json.RawMessage) error {
		var w unifiForwardWire
		if err := json.Unmarshal(r, &w); err != nil {
			return err
		}
		if w.Type == unifiForwardType && strings.EqualFold(strings.TrimSuffix(w.Domain, "."), domain) {
			out = append(out, UnifiForward{ID: w.ID, Domain: w.Domain, IP: w.IPAddress, Enabled: w.Enabled})
		}
		return nil
	})
	return out, err
}

// DNSForwards lists the console's forwarding policies for domain.
func (s *UnifiService) DNSForwards(ctx context.Context, domain string) ([]UnifiForward, error) {
	c, err := s.client()
	if err != nil {
		return nil, err
	}
	path, err := c.dnsPath(ctx)
	if err != nil {
		return nil, err
	}
	return c.forwards(ctx, path, domain)
}

func (s *UnifiService) requireChanges() error {
	st, err := s.Status()
	if err != nil {
		return err
	}
	if !st.AllowChanges {
		return ErrUnifiChangesOff
	}
	return nil
}

// EnsureDNSForwards makes the console forward domain to every address in ips,
// adding only what is missing. It needs "allow changes". It returns what it added.
func (s *UnifiService) EnsureDNSForwards(ctx context.Context, domain string, ips []string) ([]UnifiForward, error) {
	if err := s.requireChanges(); err != nil {
		return nil, err
	}
	for _, ip := range ips {
		if net.ParseIP(ip) == nil {
			return nil, fmt.Errorf("%w: %q is not an IP address", ErrInvalidInput, ip)
		}
	}
	c, err := s.client()
	if err != nil {
		return nil, err
	}
	path, err := c.dnsPath(ctx)
	if err != nil {
		return nil, err
	}
	have, err := c.forwards(ctx, path, domain)
	if err != nil {
		return nil, err
	}
	present := map[string]bool{}
	for _, f := range have {
		present[f.IP] = true
	}
	var added []UnifiForward
	for _, ip := range ips {
		if present[ip] {
			continue
		}
		if _, err := c.send(ctx, http.MethodPost, path, unifiForwardWire{Type: unifiForwardType, Enabled: true, Domain: domain, IPAddress: ip}); err != nil {
			return added, err
		}
		added = append(added, UnifiForward{Domain: domain, IP: ip, Enabled: true})
		present[ip] = true
	}
	return added, nil
}

// RemoveDNSForwards deletes the console's forwarding policies for domain and
// returns how many it removed. It needs "allow changes".
func (s *UnifiService) RemoveDNSForwards(ctx context.Context, domain string) (int, error) {
	if err := s.requireChanges(); err != nil {
		return 0, err
	}
	c, err := s.client()
	if err != nil {
		return 0, err
	}
	path, err := c.dnsPath(ctx)
	if err != nil {
		return 0, err
	}
	have, err := c.forwards(ctx, path, domain)
	if err != nil {
		return 0, err
	}
	for i, f := range have {
		if _, err := c.send(ctx, http.MethodDelete, path+"/"+url.PathEscape(f.ID), nil); err != nil {
			return i, err
		}
	}
	return len(have), nil
}
