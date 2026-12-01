package nomad

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"time"
)

// VarMeta is one entry of a variable listing.
type VarMeta struct {
	Path        string
	ModifyIndex uint64
}

// ListVars lists the variables under prefix in one namespace. With
// index > 0 it is a blocking query: it returns when the listing changed after
// index, or when wait has passed. It returns the listing and its index.
func (c *Client) ListVars(ctx context.Context, namespace, prefix string, index uint64, wait time.Duration) ([]VarMeta, uint64, error) {
	q := url.Values{"namespace": {namespace}, "prefix": {prefix}}
	if index > 0 {
		q.Set("index", strconv.FormatUint(index, 10))
		q.Set("wait", fmt.Sprintf("%ds", int(wait.Seconds())))
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.addr+"/v1/vars?"+q.Encode(), nil)
	if err != nil {
		return nil, 0, err
	}
	if c.token != "" {
		req.Header.Set("X-Nomad-Token", c.token)
	}
	// The blocking query outlives the normal request timeout.
	resp, err := c.stream.Do(req)
	if err != nil {
		return nil, 0, fmt.Errorf("nomad: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
		return nil, 0, fmt.Errorf("nomad: list variables: status %d", resp.StatusCode)
	}
	var out []VarMeta
	if err := json.NewDecoder(io.LimitReader(resp.Body, 64<<20)).Decode(&out); err != nil {
		return nil, 0, fmt.Errorf("nomad: list variables: %w", err)
	}
	newIndex, _ := strconv.ParseUint(resp.Header.Get("X-Nomad-Index"), 10, 64)
	return out, newIndex, nil
}

// GetVar reads one variable's items. It returns ErrNotFound when the variable
// does not exist.
func (c *Client) GetVar(ctx context.Context, namespace, path string) (map[string]string, error) {
	var v struct{ Items map[string]string }
	q := url.Values{"namespace": {namespace}}
	if err := c.get(ctx, "/v1/var/"+escapePath(path)+"?"+q.Encode(), &v); err != nil {
		return nil, err
	}
	return v.Items, nil
}

// PutVar creates or replaces one variable.
func (c *Client) PutVar(ctx context.Context, namespace, path string, items map[string]string) error {
	body, err := json.Marshal(map[string]any{"Namespace": namespace, "Path": path, "Items": items})
	if err != nil {
		return err
	}
	q := url.Values{"namespace": {namespace}}
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, c.addr+"/v1/var/"+escapePath(path)+"?"+q.Encode(), bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if c.token != "" {
		req.Header.Set("X-Nomad-Token", c.token)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("nomad: %w", err)
	}
	defer resp.Body.Close()
	io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("nomad: write variable: status %d", resp.StatusCode)
	}
	return nil
}

// escapePath escapes each segment of a variable path and keeps the slashes.
func escapePath(p string) string {
	var b bytes.Buffer
	start := 0
	for i := 0; i <= len(p); i++ {
		if i == len(p) || p[i] == '/' {
			b.WriteString(url.PathEscape(p[start:i]))
			if i < len(p) {
				b.WriteByte('/')
			}
			start = i + 1
		}
	}
	return b.String()
}
