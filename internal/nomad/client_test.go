package nomad

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestAllocation(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Nomad-Token") != "t0ken" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		switch r.URL.Path {
		case "/v1/allocation/a1":
			if r.URL.Query().Get("namespace") != "*" {
				t.Errorf("namespace = %q", r.URL.Query().Get("namespace"))
			}
			io.WriteString(w, `{"ID":"a1","Namespace":"prod","NodeID":"n1","JobID":"web","TaskGroup":"app",
			 "ClientStatus":"running","DesiredStatus":"run","ModifyIndex":42,"DeploymentID":"d1",
			 "DeploymentStatus":{"Healthy":true},"NetworkStatus":{"Address":"10.250.1.7"},
			 "Job":{"Meta":{"tenant":"job"},"TaskGroups":[
			   {"Name":"other","Meta":{"tenant":"wrong"}},
			   {"Name":"app","Meta":{"tenant":"acme"}}]}}`)
		case "/v1/allocation/a2":
			io.WriteString(w, `{"ID":"a2","ClientStatus":"complete","DesiredStatus":"run"}`)
		case "/v1/allocation/a3":
			io.WriteString(w, `{"ID":"a3","ClientStatus":"running","DesiredStatus":"stop"}`)
		case "/v1/allocations":
			if r.URL.Query().Get("task_states") != "false" {
				t.Errorf("task states are asked for")
			}
			w.Header().Set("X-Nomad-Index", "77")
			io.WriteString(w, `[{"ID":"a1","Namespace":"prod","NodeID":"n1","ClientStatus":"running","DesiredStatus":"run","ModifyIndex":42},
			 {"ID":"a2","ClientStatus":"complete","DesiredStatus":"run"}]`)
		case "/v1/agent/self":
			io.WriteString(w, `{"stats":{"client":{"node_id":"n1"}}}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	c, err := New(srv.URL, "t0ken", "*", "")
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	a, err := c.Allocation(ctx, "a1")
	if err != nil {
		t.Fatal(err)
	}
	if a.NodeID != "n1" || a.Namespace != "prod" || a.JobMeta["tenant"] != "job" || a.GroupMeta["tenant"] != "acme" || a.Terminal {
		t.Errorf("alloc = %+v", a)
	}
	if a.ModifyIndex != 42 || a.Address != "10.250.1.7" || a.Healthy == nil || !*a.Healthy || a.DeploymentID != "d1" || a.ClientStatus != "running" {
		t.Errorf("names fields = %+v", a)
	}
	stubs, index, err := c.Allocations(ctx)
	if err != nil || index != 77 || len(stubs) != 2 || stubs[0].ModifyIndex != 42 || stubs[0].Terminal() || !stubs[1].Terminal() {
		t.Errorf("list = %+v, %d, %v", stubs, index, err)
	}
	for _, id := range []string{"a2", "a3"} {
		if a, _ := c.Allocation(ctx, id); !a.Terminal {
			t.Errorf("%s is not terminal", id)
		}
	}
	if _, err := c.Allocation(ctx, "nope"); !errors.Is(err, ErrNotFound) {
		t.Errorf("error = %v, want ErrNotFound", err)
	}
	if id, err := c.NodeID(ctx); err != nil || id != "n1" {
		t.Errorf("node id = %q, %v", id, err)
	}

	bad, _ := New(srv.URL, "wrong", "*", "")
	if _, err := bad.Allocation(ctx, "a1"); err == nil || errors.Is(err, ErrNotFound) {
		t.Errorf("a 403 gave %v", err)
	}
}

func TestStreamAllocations(t *testing.T) {
	var gotIndex string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotIndex = r.URL.Query().Get("index")
		if r.URL.Query().Get("topic") != "Allocation" {
			t.Errorf("topic = %q", r.URL.Query().Get("topic"))
		}
		fmt.Fprintln(w, `{}`)
		fmt.Fprintln(w, `{"Index":7,"Events":[{"Topic":"Allocation","Type":"AllocationUpdated","Key":"a1","Payload":{"Allocation":{"ID":"a1","NodeID":"n1","Namespace":"apps","ClientStatus":"running","DesiredStatus":"stop","ModifyIndex":6}}}]}`)
		fmt.Fprintln(w, `not json`)
		fmt.Fprintln(w, `{"Index":9,"Events":[{"Topic":"Node","Key":"n1"},{"Topic":"Allocation","Key":"a2"}]}`)
		// The handler returns: the stream ends.
	}))
	defer srv.Close()
	c, _ := New(srv.URL, "", "*", "")

	var events []AllocEvent
	connected := false
	last, err := c.StreamAllocations(context.Background(), 4, func() { connected = true }, func(e AllocEvent) { events = append(events, e) })
	if err == nil {
		t.Error("the end of the stream is not reported as an error")
	}
	if !connected || gotIndex != "5" || last != 9 {
		t.Errorf("connected=%v index=%q last=%d", connected, gotIndex, last)
	}
	if len(events) != 2 || events[1] != (AllocEvent{AllocID: "a2"}) ||
		events[0] != (AllocEvent{AllocID: "a1", NodeID: "n1", Namespace: "apps", ClientStatus: "running", DesiredStatus: "stop", ModifyIndex: 6}) ||
		!events[0].Terminal() || events[1].Terminal() {
		t.Errorf("events = %+v", events)
	}
}

func TestVars(t *testing.T) {
	var put string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/v1/vars":
			if r.URL.Query().Get("prefix") != "net" || r.URL.Query().Get("namespace") != "ops" {
				t.Errorf("query = %s", r.URL.RawQuery)
			}
			if r.URL.Query().Get("index") == "12" && r.URL.Query().Get("wait") != "30s" {
				t.Errorf("blocking query without wait: %s", r.URL.RawQuery)
			}
			w.Header().Set("X-Nomad-Index", "42")
			io.WriteString(w, `[{"Path":"net/a","ModifyIndex":40},{"Path":"net/b c","ModifyIndex":42}]`)
		case r.Method == http.MethodGet && r.URL.EscapedPath() == "/v1/var/net/b%20c":
			io.WriteString(w, `{"Path":"net/b c","Items":{"policy":"{}","revision":"3"}}`)
		case r.Method == http.MethodPut && r.URL.Path == "/v1/var/net/ack/n1":
			b, _ := io.ReadAll(r.Body)
			put = string(b)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	c, _ := New(srv.URL, "", "*", "")
	ctx := context.Background()

	list, idx, err := c.ListVars(ctx, "ops", "net", 12, 30*time.Second)
	if err != nil || idx != 42 || len(list) != 2 || list[1] != (VarMeta{"net/b c", 42}) {
		t.Fatalf("list = %+v idx = %d err = %v", list, idx, err)
	}
	items, err := c.GetVar(ctx, "ops", "net/b c")
	if err != nil || items["revision"] != "3" {
		t.Fatalf("items = %v err = %v", items, err)
	}
	if _, err := c.GetVar(ctx, "ops", "net/missing"); !errors.Is(err, ErrNotFound) {
		t.Errorf("error = %v, want ErrNotFound", err)
	}
	if err := c.PutVar(ctx, "ops", "net/ack/n1", map[string]string{"state": "x"}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(put, `"Path":"net/ack/n1"`) || !strings.Contains(put, `"state":"x"`) || !strings.Contains(put, `"Namespace":"ops"`) {
		t.Errorf("put body = %s", put)
	}
}
