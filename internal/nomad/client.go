// Package nomad is a small client for the parts of Nomad's HTTP API the
// operator needs: allocations, the local node id and the event stream.
package nomad

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"time"

	"github.com/dotlabshq/nomad-cilium-operator/internal/labels"
)

// ErrNotFound is returned when Nomad does not know the allocation.
var ErrNotFound = errors.New("allocation not found")

// Alloc is the part of a Nomad allocation the operator reads.
type Alloc struct {
	labels.Alloc
	NodeID   string
	Terminal bool

	// For the names resolver.
	ClientStatus  string
	DesiredStatus string
	DeploymentID  string
	// Healthy is the deployment's verdict on the allocation: nil while it
	// has none (or the allocation is not part of a deployment).
	Healthy *bool
	// Address is the allocation's IPv4 address on its CNI network, "" when
	// it has none (host networking, or not set up yet).
	Address     string
	ModifyIndex uint64
}

// AllocStub is one entry of the allocation list.
type AllocStub struct {
	ID            string
	Namespace     string
	NodeID        string
	ClientStatus  string
	DesiredStatus string
	ModifyIndex   uint64
}

// Terminal reports whether the allocation has stopped or is being stopped.
func (s AllocStub) Terminal() bool { return terminal(s.ClientStatus, s.DesiredStatus) }

func terminal(client, desired string) bool {
	switch client {
	case "complete", "failed", "lost":
		return true
	}
	switch desired {
	case "stop", "evict":
		return true
	}
	return false
}

// Client talks to one Nomad agent.
type Client struct {
	addr      string
	token     string
	namespace string
	http      *http.Client // requests with a timeout
	stream    *http.Client // the event stream, no timeout
}

// New returns a client. caCert may be empty.
func New(addr, token, namespace, caCert string) (*Client, error) {
	tr := &http.Transport{MaxIdleConns: 4, IdleConnTimeout: 90 * time.Second}
	if caCert != "" {
		pem, err := os.ReadFile(caCert)
		if err != nil {
			return nil, fmt.Errorf("NOMAD_CACERT: %w", err)
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(pem) {
			return nil, errors.New("NOMAD_CACERT: no certificate found")
		}
		tr.TLSClientConfig = &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}
	}
	return &Client{
		addr:      addr,
		token:     token,
		namespace: namespace,
		http:      &http.Client{Transport: tr, Timeout: 10 * time.Second},
		stream:    &http.Client{Transport: tr},
	}, nil
}

type allocModel struct {
	ID               string
	Namespace        string
	NodeID           string
	JobID            string
	TaskGroup        string
	ClientStatus     string
	DesiredStatus    string
	DeploymentID     string
	ModifyIndex      uint64
	DeploymentStatus *struct {
		Healthy *bool
	}
	NetworkStatus *struct {
		Address string
	}
	Job *struct {
		Meta       map[string]string
		TaskGroups []struct {
			Name string
			Meta map[string]string
		}
	}
}

func (m allocModel) alloc() Alloc {
	a := Alloc{
		Alloc: labels.Alloc{
			ID:        m.ID,
			Namespace: m.Namespace,
			JobID:     m.JobID,
			TaskGroup: m.TaskGroup,
		},
		NodeID:        m.NodeID,
		Terminal:      terminal(m.ClientStatus, m.DesiredStatus),
		ClientStatus:  m.ClientStatus,
		DesiredStatus: m.DesiredStatus,
		DeploymentID:  m.DeploymentID,
		ModifyIndex:   m.ModifyIndex,
	}
	if m.DeploymentStatus != nil {
		a.Healthy = m.DeploymentStatus.Healthy
	}
	if m.NetworkStatus != nil {
		a.Address = m.NetworkStatus.Address
	}
	if m.Job != nil {
		a.JobMeta = m.Job.Meta
		for _, tg := range m.Job.TaskGroups {
			if tg.Name == m.TaskGroup {
				a.GroupMeta = tg.Meta
			}
		}
	}
	return a
}

// Allocation fetches one allocation with its job.
func (c *Client) Allocation(ctx context.Context, id string) (Alloc, error) {
	var m allocModel
	q := url.Values{"namespace": {c.namespace}}
	if err := c.get(ctx, "/v1/allocation/"+url.PathEscape(id)+"?"+q.Encode(), &m); err != nil {
		return Alloc{}, err
	}
	return m.alloc(), nil
}

// Allocations lists the allocations of every node, without task states, and
// returns the index of the list.
func (c *Client) Allocations(ctx context.Context) ([]AllocStub, uint64, error) {
	var out []AllocStub
	q := url.Values{"namespace": {c.namespace}, "task_states": {"false"}}
	index, err := c.getIndex(ctx, "/v1/allocations?"+q.Encode(), &out)
	return out, index, err
}

// NodeID returns the id of the Nomad client node this agent runs on.
func (c *Client) NodeID(ctx context.Context) (string, error) {
	var self struct {
		Stats map[string]map[string]string `json:"stats"`
	}
	if err := c.get(ctx, "/v1/agent/self", &self); err != nil {
		return "", err
	}
	id := self.Stats["client"]["node_id"]
	if id == "" {
		return "", errors.New("the Nomad agent is not a client node; set NCO_NODE_ID")
	}
	return id, nil
}

func (c *Client) get(ctx context.Context, path string, out any) error {
	_, err := c.getIndex(ctx, path, out)
	return err
}

func (c *Client) getIndex(ctx context.Context, path string, out any) (uint64, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.addr+path, nil)
	if err != nil {
		return 0, err
	}
	if c.token != "" {
		req.Header.Set("X-Nomad-Token", c.token)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return 0, fmt.Errorf("nomad: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return 0, ErrNotFound
	}
	if resp.StatusCode != http.StatusOK {
		io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
		return 0, fmt.Errorf("nomad: GET %s: status %d", path, resp.StatusCode)
	}
	index, _ := strconv.ParseUint(resp.Header.Get("X-Nomad-Index"), 10, 64)
	return index, json.NewDecoder(io.LimitReader(resp.Body, 64<<20)).Decode(out)
}

// AllocEvent says that an allocation changed.
type AllocEvent struct {
	AllocID       string
	NodeID        string
	Namespace     string
	ClientStatus  string
	DesiredStatus string
	ModifyIndex   uint64
}

// Terminal reports whether the event says the allocation stopped or is
// being stopped.
func (e AllocEvent) Terminal() bool { return terminal(e.ClientStatus, e.DesiredStatus) }

// StreamAllocations reads the allocation topic of Nomad's event stream,
// starting after index, and calls fn for every allocation event. It returns
// the last index it saw and the error that ended the stream. The caller
// reconnects; a full resync after every reconnect covers events that were
// missed in between.
func (c *Client) StreamAllocations(ctx context.Context, index uint64, connected func(), fn func(AllocEvent)) (uint64, error) {
	q := url.Values{"topic": {"Allocation"}, "namespace": {c.namespace}}
	if index > 0 {
		q.Set("index", strconv.FormatUint(index+1, 10))
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.addr+"/v1/event/stream?"+q.Encode(), nil)
	if err != nil {
		return index, err
	}
	if c.token != "" {
		req.Header.Set("X-Nomad-Token", c.token)
	}
	resp, err := c.stream.Do(req)
	if err != nil {
		return index, fmt.Errorf("nomad event stream: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return index, fmt.Errorf("nomad event stream: status %d", resp.StatusCode)
	}
	if connected != nil {
		connected()
	}

	// The stream is newline-delimited JSON. "{}" is a heartbeat.
	r := bufio.NewReaderSize(resp.Body, 1<<20)
	for {
		line, err := r.ReadBytes('\n')
		if len(line) > 2 {
			var batch struct {
				Index  uint64
				Events []struct {
					Topic   string
					Key     string
					Payload struct {
						Allocation *struct {
							ID            string
							NodeID        string
							Namespace     string
							ClientStatus  string
							DesiredStatus string
							ModifyIndex   uint64
						}
					}
				}
			}
			if jerr := json.Unmarshal(line, &batch); jerr == nil {
				for _, e := range batch.Events {
					if e.Topic != "Allocation" {
						continue
					}
					ev := AllocEvent{AllocID: e.Key}
					if a := e.Payload.Allocation; a != nil {
						ev = AllocEvent{AllocID: a.ID, NodeID: a.NodeID, Namespace: a.Namespace,
							ClientStatus: a.ClientStatus, DesiredStatus: a.DesiredStatus, ModifyIndex: a.ModifyIndex}
					}
					fn(ev)
				}
				if batch.Index > index {
					index = batch.Index
				}
			}
		}
		if err != nil {
			if ctx.Err() != nil {
				return index, ctx.Err()
			}
			return index, fmt.Errorf("nomad event stream: %w", err)
		}
	}
}
