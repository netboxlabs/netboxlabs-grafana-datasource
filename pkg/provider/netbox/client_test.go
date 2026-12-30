package netbox

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/netboxlabs/netboxlabs-grafana-datasource/pkg/provider"
)

// branchResolveServer serves a branch list at the branching endpoint and echoes
// the X-NetBox-Branch header (into *got) on every other path.
func branchResolveServer(t *testing.T, got *string, branchesBody string, branchesStatus int) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/plugins/branching/branches/") {
			if branchesStatus != 0 {
				w.WriteHeader(branchesStatus)
			}
			_, _ = w.Write([]byte(branchesBody))
			return
		}
		*got = r.Header.Get("X-NetBox-Branch")
		_, _ = w.Write([]byte(`{}`))
	}))
	t.Cleanup(srv.Close)
	return srv
}

// "main"/"Main" (any case) is the default branch and must send NO X-NetBox-Branch
// header — even when branching isn't installed (the branches endpoint 404s, but
// "main" short-circuits before any fetch).
func TestResolveBranch_MainIsDefaultNoHeader(t *testing.T) {
	var present bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/plugins/branching/branches/") {
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"detail":"Not found."}`))
			return
		}
		_, present = r.Header["X-Netbox-Branch"] // canonicalized header key
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()
	c := NewClient(srv.URL, "t", &http.Client{Timeout: 5 * time.Second})

	for _, v := range []string{"main", "Main", "MAIN"} {
		present = false
		if _, err := c.getBytes(provider.WithBranch(context.Background(), v), srv.URL+"/api/x/"); err != nil {
			t.Fatalf("getBytes(%q): %v", v, err)
		}
		if present {
			t.Errorf("branch %q must send NO X-NetBox-Branch header (it is the default)", v)
		}
	}
}

func TestResolveBranch_NameToSchemaID(t *testing.T) {
	var got string
	srv := branchResolveServer(t, &got,
		`{"count":1,"next":null,"results":[{"name":"demo-branch","schema_id":"kc4v9jtd"}]}`, 0)
	c := NewClient(srv.URL, "t", &http.Client{Timeout: 5 * time.Second})

	cases := []struct{ in, want string }{
		{"demo-branch", "kc4v9jtd"}, // a name resolves to its schema id
		{"kc4v9jtd", "kc4v9jtd"},    // a schema id passes through
		{"nope", "nope"},            // an unknown value passes through (NetBox rejects it)
	}
	for _, tc := range cases {
		got = ""
		if _, err := c.getBytes(provider.WithBranch(context.Background(), tc.in), srv.URL+"/api/dcim/devices/"); err != nil {
			t.Fatalf("getBytes(%q): %v", tc.in, err)
		}
		if got != tc.want {
			t.Errorf("Branch %q -> header %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestResolveBranch_SchemaIDBeatsCollidingName(t *testing.T) {
	var got string
	// Branch "collide" is NAMED "kc4v9jtd" — the same string as branch
	// "demo-branch"'s schema id. Entering that schema id must resolve to itself,
	// not to the branch that happens to be named it.
	srv := branchResolveServer(t, &got,
		`{"count":2,"next":null,"results":[`+
			`{"name":"demo-branch","schema_id":"kc4v9jtd"},`+
			`{"name":"kc4v9jtd","schema_id":"zzzz1111"}]}`, 0)
	c := NewClient(srv.URL, "t", &http.Client{Timeout: 5 * time.Second})

	if _, err := c.getBytes(provider.WithBranch(context.Background(), "kc4v9jtd"), srv.URL+"/api/x/"); err != nil {
		t.Fatalf("getBytes: %v", err)
	}
	if got != "kc4v9jtd" {
		t.Errorf("header = %q, want kc4v9jtd (a known schema id wins over a colliding branch name)", got)
	}
}

func TestResolveBranch_FollowsPagination(t *testing.T) {
	var got, base string
	mux := http.NewServeMux()
	mux.HandleFunc("/api/plugins/branching/branches/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("offset") == "1" { // page 2
			_, _ = w.Write([]byte(`{"count":2,"next":null,"results":[{"name":"page2-branch","schema_id":"pp222222"}]}`))
			return
		}
		// page 1 points to page 2 via an absolute "next"
		_, _ = w.Write([]byte(`{"count":2,"next":"` + base + `/api/plugins/branching/branches/?offset=1","results":[{"name":"page1-branch","schema_id":"pp111111"}]}`))
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Get("X-NetBox-Branch")
		_, _ = w.Write([]byte(`{}`))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	base = srv.URL
	c := NewClient(srv.URL, "t", &http.Client{Timeout: 5 * time.Second})

	// A branch name that only appears on the SECOND page still resolves.
	if _, err := c.getBytes(provider.WithBranch(context.Background(), "page2-branch"), srv.URL+"/api/x/"); err != nil {
		t.Fatalf("getBytes: %v", err)
	}
	if got != "pp222222" {
		t.Errorf("header = %q, want pp222222 (resolved from page 2)", got)
	}
}

// A transient branch-list failure (5xx/timeout) must not be cached like a real
// result: fetchBranches reports an error so resolveBranch retries soon instead
// of blocking resolution for the full TTL. A 404 (branching absent) is an
// authoritative empty result (no error).
func TestFetchBranches_TransientVsAuthoritative(t *testing.T) {
	client := func(status int, body string) *Client {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if status != 0 {
				w.WriteHeader(status)
			}
			_, _ = w.Write([]byte(body))
		}))
		t.Cleanup(srv.Close)
		return NewClient(srv.URL, "t", &http.Client{Timeout: 5 * time.Second})
	}

	if _, _, absent, _, err := client(http.StatusInternalServerError, `oops`).fetchBranches(context.Background()); err == nil || absent {
		t.Errorf("5xx should be a transient failure: err=%v absent=%v, want an error/false", err, absent)
	}
	if names, _, absent, _, err := client(http.StatusNotFound, `{"detail":"Not found."}`).fetchBranches(context.Background()); err != nil || !absent || len(names) != 0 {
		t.Errorf("404 should be authoritative absence: err=%v absent=%v names=%d, want nil/true/0", err, absent, len(names))
	}
	if names, _, absent, complete, err := client(0, `{"count":1,"next":null,"results":[{"name":"b","schema_id":"s1"}]}`).fetchBranches(context.Background()); err != nil || absent || !complete || names["b"] != "s1" {
		t.Errorf("success should populate: err=%v absent=%v names=%v, want nil/false/{b:s1}", err, absent, names)
	}
}

// BranchingInstalled must mirror the branches-endpoint signal: a 2xx means the
// plugin is present, an authoritative 404 means absent, and anything else
// (5xx/network/timeout) is inconclusive (conclusive=false) so callers fail open.
func TestBranchingInstalled(t *testing.T) {
	probe := func(status int, body string) (bool, bool) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if status != 0 {
				w.WriteHeader(status)
			}
			_, _ = w.Write([]byte(body))
		}))
		t.Cleanup(srv.Close)
		c := NewClient(srv.URL, "t", &http.Client{Timeout: 5 * time.Second})
		return c.BranchingInstalled(context.Background())
	}

	if inst, ok := probe(0, `{"count":0,"results":[]}`); !ok || !inst {
		t.Errorf("2xx => installed+conclusive, got installed=%v conclusive=%v", inst, ok)
	}
	if inst, ok := probe(http.StatusNotFound, `{"detail":"Not found."}`); !ok || inst {
		t.Errorf("404 => absent+conclusive, got installed=%v conclusive=%v", inst, ok)
	}
	if inst, ok := probe(http.StatusInternalServerError, `oops`); ok || inst {
		t.Errorf("5xx => inconclusive (both false), got installed=%v conclusive=%v", inst, ok)
	}
}

// The probe must target main and send no X-NetBox-Branch header even if a branch
// sits on the context — it sets noBranchResolveKey (like fetchBranches).
func TestBranchingInstalled_SendsNoBranchHeader(t *testing.T) {
	var hadHeader bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, hadHeader = r.Header["X-Netbox-Branch"] // canonicalized key
		_, _ = w.Write([]byte(`{"count":0,"results":[]}`))
	}))
	defer srv.Close()
	c := NewClient(srv.URL, "t", &http.Client{Timeout: 5 * time.Second})

	if _, ok := c.BranchingInstalled(provider.WithBranch(context.Background(), "td5smq0f")); !ok {
		t.Fatal("expected a conclusive probe")
	}
	if hadHeader {
		t.Error("BranchingInstalled must send NO X-NetBox-Branch header (targets main)")
	}
}

func TestResolveBranch_NoBranchingPlugin(t *testing.T) {
	var got string
	srv := branchResolveServer(t, &got, `{"detail":"Not found."}`, http.StatusNotFound)
	c := NewClient(srv.URL, "t", &http.Client{Timeout: 5 * time.Second})

	// Branching absent: the list fetch 404s, NetBox would ignore the header and
	// answer from main, so the value is main and no header is sent.
	got = "unset"
	if _, err := c.getBytes(provider.WithBranch(context.Background(), "demo-branch"), srv.URL+"/api/x/"); err != nil {
		t.Fatalf("getBytes: %v", err)
	}
	if got != "" {
		t.Errorf("header = %q, want none (no branching: every value is main)", got)
	}
}

func TestGetBytes_BranchHeader(t *testing.T) {
	var gotBranch string
	var hadHeader bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotBranch = r.Header.Get("X-NetBox-Branch")
		_, hadHeader = r.Header["X-Netbox-Branch"] // canonicalized key
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()
	c := NewClient(srv.URL, "test-token", &http.Client{Timeout: 5 * time.Second})

	// With a branch on the context, the header is sent.
	if _, err := c.getBytes(provider.WithBranch(context.Background(), "td5smq0f"), srv.URL); err != nil {
		t.Fatalf("getBytes: %v", err)
	}
	if gotBranch != "td5smq0f" {
		t.Errorf("X-NetBox-Branch = %q, want td5smq0f", gotBranch)
	}

	// Without a branch, the header is absent (targets main).
	if _, err := c.getBytes(context.Background(), srv.URL); err != nil {
		t.Fatalf("getBytes: %v", err)
	}
	if hadHeader {
		t.Error("X-NetBox-Branch must be absent when no branch is set")
	}
}

func TestGetListPage_ShapeTolerant(t *testing.T) {
	var body string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(body))
	}))
	defer srv.Close()
	c := NewClient(srv.URL, "test-token", &http.Client{Timeout: 5 * time.Second})

	t.Run("envelope", func(t *testing.T) {
		body = `{"count":3,"next":null,"results":[{"name":"a"}]}`
		page, err := c.getListPage(context.Background(), srv.URL)
		if err != nil {
			t.Fatalf("getListPage: %v", err)
		}
		total, known := page.total()
		if total != 3 || !known || len(page.Results) != 1 || page.Next != nil {
			t.Errorf("envelope not parsed: count=%d known=%v results=%d next=%v", total, known, len(page.Results), page.Next)
		}
	})

	t.Run("bare array normalized to one page", func(t *testing.T) {
		body = `[{"name":"x"},{"name":"y"}]`
		page, err := c.getListPage(context.Background(), srv.URL)
		if err != nil {
			t.Fatalf("getListPage: %v", err)
		}
		total, known := page.total()
		if total != 2 || !known || len(page.Results) != 2 || page.Next != nil {
			t.Errorf("bare array not normalized: count=%d known=%v results=%d next=%v", total, known, len(page.Results), page.Next)
		}
	})

	// A cursor-mode envelope: NetBox 4.6 omits the count when paging by primary
	// key. "Not counted" must stay distinguishable from "counted zero" — the
	// whole reason listPage.Count is a pointer.
	t.Run("null count is not zero", func(t *testing.T) {
		body = `{"count":null,"next":null,"results":[{"name":"a"},{"name":"b"}]}`
		page, err := c.getListPage(context.Background(), srv.URL)
		if err != nil {
			t.Fatalf("getListPage: %v", err)
		}
		if total, known := page.total(); known || total != 0 {
			t.Errorf("null count should be unknown: count=%d known=%v", total, known)
		}
	})

	t.Run("zero count is counted zero", func(t *testing.T) {
		body = `{"count":0,"next":null,"results":[]}`
		page, err := c.getListPage(context.Background(), srv.URL)
		if err != nil {
			t.Fatalf("getListPage: %v", err)
		}
		if total, known := page.total(); !known || total != 0 {
			t.Errorf("zero count should be known: count=%d known=%v", total, known)
		}
	})

	t.Run("neither shape errors", func(t *testing.T) {
		body = `"not a list"`
		if _, err := c.getListPage(context.Background(), srv.URL); err == nil {
			t.Error("expected an error for a non-list JSON body, got nil")
		}
	})
}

// TestAPIErrorNamesRequestWithoutQueryOrBody: an APIError's text is what the
// plugin logs, so it carries the status and the request's scheme, host and
// path, and nothing NetBox sent back. Grafana's catalog review of 1.1.0 asked
// that the response body not be logged. The query string stays out too: it
// holds what the user typed into the query editor, and on a batched
// IP-enrichment hop it is ~6 KB of ?address= parameters. The host stays in, so
// a log with two NetBox datasources says which one failed. Classification
// still reads Body.
func TestAPIErrorNamesRequestWithoutQueryOrBody(t *testing.T) {
	cases := []struct {
		name string
		err  *APIError
		want string
	}{
		{
			"body, query string and userinfo left out",
			&APIError{Status: 400, URL: "http://user:pw@netbox.example/api/dcim/devices/?name=QUERY-MARKER&limit=100#frag", Body: `{"name":["BODY-MARKER"]}`},
			"netbox API 400 for http://netbox.example/api/dcim/devices/",
		},
		{
			"a batched URL is its endpoint",
			&APIError{Status: 500, URL: "http://netbox.example/api/ipam/ip-addresses/?" + strings.Repeat("address=10.0.0.1&", 400), Body: "boom"},
			"netbox API 500 for http://netbox.example/api/ipam/ip-addresses/",
		},
		{
			"a base path and a port are kept",
			&APIError{Status: 404, URL: "https://example.com:8443/netbox/api/dcim/sites/?limit=1"},
			"netbox API 404 for https://example.com:8443/netbox/api/dcim/sites/",
		},
		{
			"an unparseable URL is not printed",
			&APIError{Status: 502, URL: "http://[::1/?name=QUERY-MARKER", Body: "BODY-MARKER"},
			"netbox API 502 for " + unparseableURL,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.err.Error(); got != tc.want {
				t.Errorf("Error() = %q, want %q", got, tc.want)
			}
		})
	}

	// Wrapping keeps it that way: callers log fmt.Errorf("…: %w", err).
	wrapped := fmt.Errorf("list devices: %w", cases[0].err).Error()
	for _, leak := range []string{"BODY-MARKER", "QUERY-MARKER", "user:", "pw@", "frag"} {
		if strings.Contains(wrapped, leak) {
			t.Errorf("wrapped error carries %q: %q", leak, wrapped)
		}
	}
	// Classification is unaffected: it reads the body, not the text.
	branch := &APIError{Status: 400, URL: "http://netbox.example/api/dcim/devices/", Body: `{"detail":"Invalid branch identifier"}`}
	if k := branch.Classification().Kind; k != provider.ErrorKindInvalidBranch {
		t.Errorf("classification lost the body: kind %q", k)
	}
}

// TestClientErrorsLeaveOutQuery covers the client's other errors: a body that
// isn't JSON, a request that never got an answer, and URLs that don't parse.
// None names the query string, and none carries any of the body.
func TestClientErrorsLeaveOutQuery(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("<html>BODY-MARKER</html>"))
	}))
	c := NewClient(srv.URL, "t", &http.Client{Timeout: 5 * time.Second})
	target := srv.URL + "/api/dcim/devices/?name=QUERY-MARKER"

	_, decodeErr := c.getListPage(context.Background(), target)
	srv.Close()
	_, transportErr := c.getListPage(context.Background(), target)

	for name, err := range map[string]error{"decode": decodeErr, "transport": transportErr} {
		if err == nil {
			t.Fatalf("%s: expected an error", name)
		}
		msg := err.Error()
		for _, leak := range []string{"BODY-MARKER", "QUERY-MARKER"} {
			if strings.Contains(msg, leak) {
				t.Errorf("%s error carries %q: %q", name, leak, msg)
			}
		}
		if !strings.Contains(msg, srv.URL+"/api/dcim/devices/") {
			t.Errorf("%s error must still name the request: %q", name, msg)
		}
	}
	// The transport error keeps its type, so cause-matching still sees it.
	var ue *url.Error
	if !errors.As(transportErr, &ue) {
		t.Errorf("transport error lost its *url.Error: %T", transportErr)
	}

	// A next link NetBox sent that doesn't parse: the parse error would
	// otherwise print the link, which is response text with the query string.
	malformed := "http://netbox.example/api/dcim/devices/%zz/?name=QUERY-MARKER&offset=50"
	_, nextErr := c.nextPageURL(target, malformed)
	_, curErr := c.nextPageURL(malformed, "http://netbox.example/api/dcim/devices/?offset=50")
	_, limitErr := withLimit(malformed, 10)
	_, reqErr := c.getListPage(context.Background(), malformed)
	for name, err := range map[string]error{"next link": nextErr, "page URL": curErr, "withLimit": limitErr, "request": reqErr} {
		if err == nil {
			t.Fatalf("%s: expected a parse error", name)
		}
		if strings.Contains(err.Error(), "QUERY-MARKER") {
			t.Errorf("%s error carries the query string: %q", name, err.Error())
		}
		if !strings.Contains(err.Error(), unparseableURL) {
			t.Errorf("%s error must say the URL didn't parse, not that it was empty: %q", name, err.Error())
		}
		if !errors.As(err, &ue) {
			t.Errorf("%s error lost its *url.Error: %T", name, err)
		}
	}
}
