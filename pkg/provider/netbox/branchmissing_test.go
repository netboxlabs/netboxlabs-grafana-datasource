package netbox

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/netboxlabs/netboxlabs-grafana-datasource/pkg/provider"
)

// branchServer is a NetBox with netbox-branching whose branch list is list
// (answered with listStatus and listBody when that isn't 0) and whose devices
// answer 400 "Invalid branch identifier" for a header other than a listed
// schema id.
type branchServer struct {
	list       atomic.Value // string
	listStatus atomic.Int32
	listBody   atomic.Value // string
	listReads  atomic.Int32
	endless    bool // each page of the list links to another
}

func (s *branchServer) start(t *testing.T) *Client {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/api/plugins/branching/branches/", func(w http.ResponseWriter, r *http.Request) {
		s.listReads.Add(1)
		if st := s.listStatus.Load(); st != 0 {
			w.WriteHeader(int(st))
			if body, ok := s.listBody.Load().(string); ok {
				_, _ = w.Write([]byte(body))
			}
			return
		}
		if s.endless {
			n := s.listReads.Load()
			_, _ = fmt.Fprintf(w, `{"count":100000,"next":"http://%s/api/plugins/branching/branches/?limit=1000&offset=%d","results":[{"name":"b%d","schema_id":"s%d"}]}`, r.Host, n*1000, n, n)
			return
		}
		_, _ = w.Write([]byte(s.list.Load().(string)))
	})
	mux.HandleFunc("/api/dcim/devices/", func(w http.ResponseWriter, r *http.Request) {
		if b := r.Header.Get("X-NetBox-Branch"); b != "" && b != "aaaa1111" {
			http.Error(w, `{"detail":"Invalid branch identifier: `+b+`"}`, http.StatusBadRequest)
			return
		}
		_, _ = w.Write([]byte(`{"count":1,"next":null,"results":[{"id":1}]}`))
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return NewClient(srv.URL, "tok", &http.Client{Timeout: 5 * time.Second})
}

const (
	noBranches  = `{"count":0,"next":null,"results":[]}`
	oneBranch   = `{"count":1,"next":null,"results":[{"name":"one","schema_id":"aaaa1111"}]}`
	devicesPath = "dcim/devices"
)

func (c *Client) readDevices(branch string) error {
	_, err := c.getBytes(provider.WithBranch(context.Background(), branch), c.apiURL(devicesPath, nil))
	return err
}

// NetBox refusing a branch says only that it didn't take what was sent, and a
// name is sent untranslated when the branch list couldn't be read, or was read
// before the branch was made. So a branch is the query's to change only when
// the list, read afresh, has no such branch, by name or schema id; otherwise
// it may exist, and the fresh read lets the next query send its schema id.
func TestBranchMissing_OnlyWhenTheBranchListSaysSo(t *testing.T) {
	t.Run("a branch NetBox doesn't have", func(t *testing.T) {
		s := &branchServer{}
		s.list.Store(oneBranch)
		c := s.start(t)
		for _, branch := range []string{"nope", "zzzz9999"} {
			u := provider.Classify(c.readDevices(branch))
			if u == nil || u.Kind != provider.ErrorKindInvalidBranch || !u.BranchMissing {
				t.Errorf("%s: classified %+v, want an invalid branch, missing", branch, u)
			}
		}
		// The list read to resolve the branch is fresh enough to say so.
		if n := s.listReads.Load(); n != 1 {
			t.Errorf("branch list read %d times, want once", n)
		}
	})
	t.Run("a NetBox with no branches", func(t *testing.T) {
		s := &branchServer{}
		s.list.Store(noBranches)
		u := provider.Classify(s.start(t).readDevices("nope"))
		if u == nil || u.Kind != provider.ErrorKindInvalidBranch || !u.BranchMissing {
			t.Errorf("classified %+v, want an invalid branch, missing", u)
		}
	})
	t.Run("a branch list that can't be read", func(t *testing.T) {
		s := &branchServer{}
		s.list.Store(oneBranch)
		s.listStatus.Store(http.StatusServiceUnavailable)
		c := s.start(t)
		for range 2 {
			u := provider.Classify(c.readDevices("one"))
			if u == nil || u.Kind != provider.ErrorKindInvalidBranch || u.BranchMissing {
				t.Errorf("classified %+v, want an invalid branch, not known missing", u)
			}
		}
		// A failed read isn't tried again on each refusal, holding every
		// branch's resolution behind it, but after branchRetryTTL as before.
		if n := s.listReads.Load(); n != 1 {
			t.Errorf("branch list read %d times, want once", n)
		}
	})
	// A read cut short by the caller leaving says nothing of NetBox, so the
	// next refusal still reads the list.
	t.Run("a read the caller left", func(t *testing.T) {
		s := &branchServer{}
		s.list.Store(oneBranch)
		c := s.start(t)
		gone, cancel := context.WithCancel(context.Background())
		cancel()
		if missing, _ := c.branchMissing(gone, "nope", "nope"); missing {
			t.Error("missing on a cancelled read, want unknown")
		}
		if missing, _ := c.branchMissing(context.Background(), "nope", "nope"); !missing {
			t.Error("not missing after a cancelled read, want the list read again")
		}
	})
	// A list read only in part can't say a branch is missing: it may be in the
	// part not read.
	t.Run("a branch list read in part", func(t *testing.T) {
		for _, tc := range []struct {
			name, list string
			endless    bool
		}{
			{name: "past the page cap", endless: true},
			{name: "an entry unreadable", list: `{"count":2,"next":null,"results":[{"name":"one","schema_id":"aaaa1111"},{"name":"two"}]}`},
			{name: "an envelope with no results", list: `{}`},
			{name: "a null page", list: `null`},
			{name: "a page with no count", list: `{"next":null,"results":[]}`},
			{name: "fewer entries than counted", list: `{"count":3,"next":null,"results":[{"name":"one","schema_id":"aaaa1111"}]}`},
		} {
			s := &branchServer{endless: tc.endless}
			s.list.Store(tc.list)
			u := provider.Classify(s.start(t).readDevices("nope"))
			if u == nil || u.Kind != provider.ErrorKindInvalidBranch || u.BranchMissing {
				t.Errorf("%s: classified %+v, want an invalid branch, not known missing", tc.name, u)
			}
		}
	})
	// A re-read that fails holds off resolveBranch's reads too, for as long
	// as its own: the cache expiring meanwhile doesn't send another.
	t.Run("a re-read that fails as the cache expires", func(t *testing.T) {
		s := &branchServer{}
		s.list.Store(oneBranch)
		c := s.start(t)
		_ = c.readDevices("nope")
		c.branchMu.Lock()
		c.branchReadAt = time.Now().Add(-time.Minute)
		c.branchExpiry = time.Now().Add(200 * time.Millisecond)
		c.branchMu.Unlock()
		s.listStatus.Store(http.StatusServiceUnavailable)
		_ = c.readDevices("nope") // the re-read fails
		time.Sleep(300 * time.Millisecond)
		_ = c.readDevices("nope")
		if n := s.listReads.Load(); n != 2 {
			t.Errorf("branch list read %d times, want twice: the first read and the failed re-read", n)
		}
	})
	t.Run("a branch made after the list was read", func(t *testing.T) {
		s := &branchServer{}
		s.list.Store(noBranches)
		c := s.start(t)
		_ = c.readDevices("other") // reads the list, which has no branch yet
		c.branchMu.Lock()
		c.branchReadAt = time.Now().Add(-time.Minute)
		c.branchMu.Unlock()
		s.list.Store(oneBranch)

		u := provider.Classify(c.readDevices("one"))
		if u == nil || u.Kind != provider.ErrorKindInvalidBranch || u.BranchMissing {
			t.Errorf("classified %+v, want an invalid branch, not known missing", u)
		}
		// The fresh read is kept: the next query sends the schema id.
		if err := c.readDevices("one"); err != nil {
			t.Errorf("retry: %v, want the branch read", err)
		}
	})
}
