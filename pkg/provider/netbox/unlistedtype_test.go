package netbox

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/netboxlabs/netboxlabs-grafana-datasource/pkg/provider"
)

// typesServer is a NetBox whose API lists dcim's devices and the bgp plugin's
// sessions, with netbox-branching's branch "one", and answers 404 for any path
// it doesn't serve, as NetBox does. noAPI 404s every path: a datasource URL
// with no NetBox API behind it. dcimIndex, when set, is the status dcim's
// index answers, and ghost lists a "ghosts" in it that 404s.
type typesServer struct {
	noAPI     bool
	dcimIndex int
	ghost     bool
	// branched counts index reads that carried a branch header.
	branched atomic.Int32
}

func (s *typesServer) start(t *testing.T) *Provider {
	t.Helper()
	mux := http.NewServeMux()
	var base string
	index := func(status func() int, body func() string) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("X-NetBox-Branch") != "" {
				s.branched.Add(1)
			}
			if st := status(); st != 0 {
				w.WriteHeader(st)
				return
			}
			_, _ = fmt.Fprint(w, body())
		}
	}
	none := func() int { return 0 }
	mux.HandleFunc("GET /api/{$}", index(none, func() string {
		return fmt.Sprintf(`{"dcim":"%[1]s/api/dcim/","plugins":"%[1]s/api/plugins/","status":"%[1]s/api/status/"}`, base)
	}))
	mux.HandleFunc("GET /api/dcim/{$}", index(func() int { return s.dcimIndex }, func() string {
		if s.ghost {
			return fmt.Sprintf(`{"devices":"%[1]s/api/dcim/devices/","ghosts":"%[1]s/api/dcim/ghosts/"}`, base)
		}
		return fmt.Sprintf(`{"devices":"%s/api/dcim/devices/"}`, base)
	}))
	mux.HandleFunc("GET /api/plugins/{$}", index(none, func() string {
		return fmt.Sprintf(`{"bgp":"%[1]s/api/plugins/bgp/","branching":"%[1]s/api/plugins/branching/"}`, base)
	}))
	mux.HandleFunc("GET /api/plugins/bgp/{$}", index(none, func() string {
		return fmt.Sprintf(`{"bgp-sessions":"%s/api/plugins/bgp/bgp-sessions/"}`, base)
	}))
	mux.HandleFunc("GET /api/plugins/branching/branches/{$}", func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprint(w, oneBranch)
	})
	list := func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprint(w, `{"count":1,"next":null,"results":[{"id":1,"name":"leaf1"}]}`)
	}
	mux.HandleFunc("GET /api/dcim/devices/{$}", list)
	mux.HandleFunc("GET /api/plugins/bgp/bgp-sessions/{$}", list)
	var handler http.Handler = mux
	if s.noAPI {
		handler = http.NotFoundHandler()
	}
	srv := httptest.NewServer(handler)
	base = srv.URL
	t.Cleanup(srv.Close)
	return New(srv.URL, "tok", &http.Client{Timeout: 5 * time.Second})
}

// An objects or Count query on an object type NetBox doesn't serve gets
// NetBox's 404, which said only "not found", a 500: the datasource broken for
// a typo the reader fixes in the editor. NetBox's API index, which doesn't
// list it, says the type is the query's.
func TestQuery_AnObjectTypeNetBoxDoesntListIsTheQuerys(t *testing.T) {
	for _, tc := range []struct {
		name, objectType string
		count            bool
	}{
		{name: "a typo", objectType: "dcim/nope"},
		{name: "the singular", objectType: "dcim/device"},
		{name: "an app NetBox doesn't have", objectType: "dcmi/devices"},
		{name: "a plugin's", objectType: "plugins/bgp/nope"},
		{name: "a plugin NetBox doesn't have", objectType: "plugins/nope/sessions"},
		{name: "a count", objectType: "dcim/nope", count: true},
		{name: "with slashes around it", objectType: "/dcim/nope/"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := (&typesServer{}).start(t)
			_, err := p.Query(context.Background(), provider.QuerySpec{ObjectType: tc.objectType, CountOnly: tc.count})
			u := provider.Classify(err)
			if want := strings.Trim(tc.objectType, "/"); u == nil || u.Kind != provider.ErrorKindUnknownObjectType || u.ObjectType != want {
				t.Fatalf("classified %+v (%v), want an unknown object type %q", u, err, want)
			}
			// What's logged names the type and no more of NetBox's answer.
			if msg := err.Error(); !strings.Contains(msg, strings.Trim(tc.objectType, "/")) || strings.Contains(msg, "not found") {
				t.Errorf("error = %q", msg)
			}
		})
	}
	// A type NetBox has is listed as before, a plugin's included.
	p := (&typesServer{}).start(t)
	for _, objectType := range []string{"dcim/devices", "plugins/bgp/bgp-sessions"} {
		res, err := p.Query(context.Background(), provider.QuerySpec{ObjectType: objectType})
		if err != nil || len(res.Rows) != 1 {
			t.Errorf("%s: %v, %+v, want its one row", objectType, err, res)
		}
	}
}

// Every path answering 404, /api/ included, is a datasource URL with no NetBox
// API behind it: not the query's, and the message is to say to check the URL.
func TestQuery_ANetBoxAPINotAtTheURLIsTheDatasources(t *testing.T) {
	p := (&typesServer{noAPI: true}).start(t)
	for _, objectType := range []string{"dcim/devices", "dcim/nope"} {
		_, err := p.Query(context.Background(), provider.QuerySpec{ObjectType: objectType})
		if u := provider.Classify(err); u == nil || u.Kind != provider.ErrorKindNotFound || !u.APIMissing {
			t.Errorf("%s: classified %+v (%v), want not found, the API missing", objectType, u, err)
		}
	}
}

// A 404 NetBox's index can't explain is left as it was: not found, the API
// not known to be missing.
func TestQuery_A404TheIndexCantExplainIsLeftAsItWas(t *testing.T) {
	for _, tc := range []struct {
		name       string
		s          *typesServer
		objectType string
	}{
		{name: "an index that can't be read", s: &typesServer{dcimIndex: http.StatusServiceUnavailable}, objectType: "dcim/nope"},
		{name: "an index refused to the token", s: &typesServer{dcimIndex: http.StatusForbidden}, objectType: "dcim/nope"},
		{name: "a type the index lists", s: &typesServer{ghost: true}, objectType: "dcim/ghosts"},
		// The root lists dcim, whose index 404s: they disagree.
		{name: "an index the root lists 404ing", s: &typesServer{dcimIndex: http.StatusNotFound}, objectType: "dcim/nope"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := tc.s.start(t).Query(context.Background(), provider.QuerySpec{ObjectType: tc.objectType})
			if u := provider.Classify(err); u == nil || u.Kind != provider.ErrorKindNotFound || u.APIMissing {
				t.Errorf("classified %+v (%v), want not found, as it was", u, err)
			}
		})
	}
}

// The index is NetBox's code, the same on every branch, so it is read from
// main, as the editor's type list is: a branch's header there could only fail
// the read.
func TestQuery_NetBoxsIndexIsReadFromMain(t *testing.T) {
	s := &typesServer{}
	p := s.start(t)
	_, err := p.Query(provider.WithBranch(context.Background(), "one"), provider.QuerySpec{ObjectType: "dcim/nope"})
	if u := provider.Classify(err); u == nil || u.Kind != provider.ErrorKindUnknownObjectType {
		t.Fatalf("classified %+v (%v), want an unknown object type", u, err)
	}
	if n := s.branched.Load(); n != 0 {
		t.Errorf("%d index reads carried the branch, want none", n)
	}
}

// Only the listing's own 404 is about its object type: another request's,
// for another endpoint, is left as it was.
func TestUnlistedType_LeavesAnotherEndpointsNotFound(t *testing.T) {
	p := (&typesServer{}).start(t)
	err := &APIError{Status: http.StatusNotFound, URL: p.client.apiURL("dcim/interfaces", nil)}
	if got := p.unlistedType(context.Background(), err, "dcim/nope"); got != error(err) {
		t.Errorf("got %v, want the 404 as it was", got)
	}
}
