package cilium

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
)

// serve starts an HTTP server on a unix socket, like the agent does.
func serve(t *testing.T, h http.Handler) *Client {
	t.Helper()
	dir, err := os.MkdirTemp("", "nco")
	if err != nil {
		t.Fatal(err)
	}
	sock := filepath.Join(dir, "c.sock")
	l, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: h}
	go srv.Serve(l)
	t.Cleanup(func() { srv.Close(); os.RemoveAll(dir) })
	return New(sock)
}

func TestEndpoints(t *testing.T) {
	c := serve(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/v1/endpoint" {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		}
		io.WriteString(w, `[
		 {"id":12,"status":{"state":"ready",
		   "external-identifiers":{"cni-attachment-id":"11111111-1111-1111-1111-111111111111:eth0"},
		   "networking":{"addressing":[{"ipv4":"10.250.1.7"}]},
		   "labels":{"security-relevant":["reserved:init"]}}},
		 {"id":13,"status":{"external-identifiers":{"container-id":"22222222-2222-2222-2222-222222222222"},
		   "labels":{"security-relevant":["nomad:tenant=acme"]}}},
		 {"id":14,"status":{"labels":{"security-relevant":["reserved:host"]}}}
		]`)
	}))
	eps, err := c.Endpoints(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(eps) != 3 {
		t.Fatalf("got %d endpoints", len(eps))
	}
	if eps[0].AllocID() != "11111111-1111-1111-1111-111111111111" || eps[0].Labels[0] != "reserved:init" {
		t.Errorf("endpoint 0 = %+v", eps[0])
	}
	if len(eps[0].Addresses) != 1 || eps[0].Addresses[0].String() != "10.250.1.7" {
		t.Errorf("addresses = %v", eps[0].Addresses)
	}
	if eps[1].AllocID() != "22222222-2222-2222-2222-222222222222" {
		t.Errorf("the old container-id field is not read: %+v", eps[1])
	}
	if eps[2].AllocID() != "" {
		t.Errorf("the host endpoint has an alloc id: %+v", eps[2])
	}
}

func TestSetUserLabelsBodyAndRetryOn429(t *testing.T) {
	var calls atomic.Int32
	c := serve(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPatch || r.URL.Path != "/v1/endpoint/12/labels" {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		}
		if calls.Add(1) == 1 {
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		var body struct{ User []string }
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || len(body.User) != 1 || body.User[0] != "nomad:tenant=acme" {
			t.Errorf("body = %+v, err = %v", body, err)
		}
	}))
	if err := c.SetUserLabels(context.Background(), 12, []string{"nomad:tenant=acme"}); err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 2 {
		t.Errorf("calls = %d, want 2 (one retry)", calls.Load())
	}
}

func TestNotFoundAndErrors(t *testing.T) {
	c := serve(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.WriteHeader(http.StatusInternalServerError)
		io.WriteString(w, "boom\nsecond line")
	}))
	if err := c.DeleteEndpoint(context.Background(), 5); !errors.Is(err, ErrNotFound) {
		t.Errorf("delete error = %v, want ErrNotFound", err)
	}
	if err := c.SetUserLabels(context.Background(), 5, nil); err == nil {
		t.Error("a 500 did not return an error")
	}
}

func TestAgentDown(t *testing.T) {
	c := New(filepath.Join(t.TempDir(), "missing.sock"))
	if _, err := c.Endpoints(context.Background()); err == nil {
		t.Error("no error with the socket missing")
	}
}
