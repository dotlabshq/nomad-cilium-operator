package nomad

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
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
			 "ClientStatus":"running","DesiredStatus":"run",
			 "Job":{"Meta":{"tenant":"job"},"TaskGroups":[
			   {"Name":"other","Meta":{"tenant":"wrong"}},
			   {"Name":"app","Meta":{"tenant":"acme"}}]}}`)
		case "/v1/allocation/a2":
			io.WriteString(w, `{"ID":"a2","ClientStatus":"complete","DesiredStatus":"run"}`)
		case "/v1/allocation/a3":
			io.WriteString(w, `{"ID":"a3","ClientStatus":"running","DesiredStatus":"stop"}`)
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
		fmt.Fprintln(w, `{"Index":7,"Events":[{"Topic":"Allocation","Type":"AllocationUpdated","Key":"a1","Payload":{"Allocation":{"ID":"a1","NodeID":"n1"}}}]}`)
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
	if len(events) != 2 || events[0] != (AllocEvent{"a1", "n1"}) || events[1] != (AllocEvent{"a2", ""}) {
		t.Errorf("events = %+v", events)
	}
}
