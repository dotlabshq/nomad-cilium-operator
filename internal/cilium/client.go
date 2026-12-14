// Package cilium is a small client for the Cilium agent's REST API over its
// unix socket. It covers only the calls the operator needs, so the operator
// does not depend on the cilium Go module.
package cilium

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"time"
)

// ErrNotFound is returned when the agent does not know the endpoint.
var ErrNotFound = errors.New("endpoint not found")

// Endpoint is the part of the agent's endpoint model the operator reads.
type Endpoint struct {
	ID int64
	// AttachmentID is "<container id>:<interface>". Nomad passes the
	// allocation id as the CNI container id.
	AttachmentID string
	// Labels are the security-relevant labels in "source:key=value" form.
	Labels []string
	State  string
	// Addresses are the endpoint's IP addresses.
	Addresses []netip.Addr
}

// AllocID returns the Nomad allocation id the endpoint belongs to, or "" when
// the endpoint was not created through CNI for a Nomad allocation.
func (e Endpoint) AllocID() string {
	id, _, _ := strings.Cut(e.AttachmentID, ":")
	if len(id) != 36 || strings.Count(id, "-") != 4 {
		return ""
	}
	return id
}

// Client talks to one Cilium agent.
type Client struct {
	http *http.Client
}

// New returns a client for the agent listening on the given unix socket.
func New(socket string) *Client {
	return &Client{http: &http.Client{
		Timeout: 15 * time.Second,
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				var d net.Dialer
				return d.DialContext(ctx, "unix", socket)
			},
			MaxIdleConns: 2,
		},
	}}
}

type endpointModel struct {
	ID     int64 `json:"id"`
	Status struct {
		ExternalIdentifiers struct {
			CNIAttachmentID string `json:"cni-attachment-id"`
			ContainerID     string `json:"container-id"` // agents before 1.16
		} `json:"external-identifiers"`
		Labels struct {
			SecurityRelevant []string `json:"security-relevant"`
		} `json:"labels"`
		State      string `json:"state"`
		Networking *struct {
			Addressing []struct {
				IPv4 string `json:"ipv4"`
				IPv6 string `json:"ipv6"`
			} `json:"addressing"`
		} `json:"networking"`
	} `json:"status"`
}

// Endpoints lists the agent's endpoints.
func (c *Client) Endpoints(ctx context.Context) ([]Endpoint, error) {
	var models []endpointModel
	if err := c.do(ctx, http.MethodGet, "/v1/endpoint", nil, &models); err != nil {
		return nil, err
	}
	out := make([]Endpoint, 0, len(models))
	for _, m := range models {
		att := m.Status.ExternalIdentifiers.CNIAttachmentID
		if att == "" {
			att = m.Status.ExternalIdentifiers.ContainerID
		}
		ep := Endpoint{
			ID:           m.ID,
			AttachmentID: att,
			Labels:       m.Status.Labels.SecurityRelevant,
			State:        m.Status.State,
		}
		if n := m.Status.Networking; n != nil {
			for _, a := range n.Addressing {
				for _, s := range []string{a.IPv4, a.IPv6} {
					if ip, err := netip.ParseAddr(s); err == nil {
						ep.Addresses = append(ep.Addresses, ip.Unmap())
					}
				}
			}
		}
		out = append(out, ep)
	}
	return out, nil
}

// SetUserLabels sets the endpoint's complete set of user labels. The agent
// computes what to add and what to delete.
//
// The agent removes reserved:init only on a request that changes nothing (see
// docs/compatibility.md). To move an endpoint out of init, call this twice
// with the same labels.
func (c *Client) SetUserLabels(ctx context.Context, id int64, labels []string) error {
	body := struct {
		User []string `json:"user"`
	}{User: labels}
	if body.User == nil {
		body.User = []string{}
	}
	return c.do(ctx, http.MethodPatch, fmt.Sprintf("/v1/endpoint/%d/labels", id), body, nil)
}

// DeleteEndpoint removes an endpoint and releases its address.
func (c *Client) DeleteEndpoint(ctx context.Context, id int64) error {
	return c.do(ctx, http.MethodDelete, fmt.Sprintf("/v1/endpoint/%d", id), nil, nil)
}

// Healthy reports whether the agent answers.
func (c *Client) Healthy(ctx context.Context) error {
	return c.do(ctx, http.MethodGet, "/v1/healthz?brief=true", nil, nil)
}

func (c *Client) do(ctx context.Context, method, path string, in, out any) error {
	const attempts = 4
	var payload []byte
	if in != nil {
		var err error
		if payload, err = json.Marshal(in); err != nil {
			return err
		}
	}
	for i := 0; ; i++ {
		req, err := http.NewRequestWithContext(ctx, method, "http://cilium"+path, bytes.NewReader(payload))
		if err != nil {
			return err
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json")
		resp, err := c.http.Do(req)
		if err != nil {
			return fmt.Errorf("cilium agent: %w", err)
		}
		data, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
		resp.Body.Close()

		switch {
		case resp.StatusCode == http.StatusTooManyRequests && i < attempts-1:
			// The agent rate-limits endpoint changes.
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(time.Duration(200*(1<<i)) * time.Millisecond):
			}
			continue
		case resp.StatusCode == http.StatusNotFound:
			return ErrNotFound
		case resp.StatusCode < 200 || resp.StatusCode > 299:
			return fmt.Errorf("cilium agent: %s %s: status %d: %s", method, path, resp.StatusCode, firstLine(data))
		}
		if out != nil {
			if err := json.Unmarshal(data, out); err != nil {
				return fmt.Errorf("cilium agent: %s %s: %w", method, path, err)
			}
		}
		return nil
	}
}

func firstLine(b []byte) string {
	s := strings.TrimSpace(string(b))
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	if len(s) > 200 {
		s = s[:200]
	}
	return s
}
