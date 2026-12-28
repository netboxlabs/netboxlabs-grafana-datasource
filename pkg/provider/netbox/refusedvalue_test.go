package netbox

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/netboxlabs/netboxlabs-grafana-datasource/pkg/provider"
)

// A 400 is the query's only when NetBox names one of the query's own filters,
// as django-filter and DRF name a value they couldn't read; a range filter's
// error names the range (time), not the bound sent (time_after). A field's
// errors are a list; a gateway's {"status": 400} names no filter, whatever its
// keys are called. Every other 400 is left as it was: a proxy's page, a
// gateway's JSON, a detail for no parameter, a parameter the plugin sets
// itself, an unknown branch, and any refusal already classified otherwise.
func TestRefusedFilter_IsTheQuerysOnlyWhenNetBoxNamesOneOfItsFilters(t *testing.T) {
	filters := []provider.Filter{
		{Field: "id", Value: "21,abc"},
		{Field: "site_id", Value: "999"},
		{Field: "time_after", Value: "notadate"},
		{Field: "limit", Value: "5"},
		{Field: "status", Value: "active"},
	}
	refusal := func(body string) error {
		return &APIError{Status: http.StatusBadRequest, URL: "http://netbox.example/api/dcim/devices/?id=21&id=abc", Body: body}
	}
	for _, tc := range []struct {
		name   string
		err    error
		filter string // "" leaves err as it was
	}{
		{"a value NetBox can't read", refusal(`{"id":["“abc” is not a valid value."]}`), "id"},
		{"a batch's refusal", fmt.Errorf("batch 2 of 3: %w", refusal(`{"id":["“abc” is not a valid value."]}`)), "id"},
		{"a choice NetBox doesn't have", refusal(`{"site_id":["Select a valid choice. 999 is not one of the available choices."]}`), "site_id"},
		{"a field error cut short", refusal(`{"site_id":["Select a valid choice. 999 is not one of the av`), "site_id"},
		{"a range's bound", refusal(`{"time":["Enter a valid date/time."]}`), "time_after"},
		{"a proxy's page", refusal(`<html><body>Request Line is too large</body></html>`), ""},
		{"a request line too long", refusal("Bad Request\nRequest Line is too large (6123 > 4094)"), ""},
		{"a gateway's message", refusal(`{"message":"Request header or cookie too large"}`), ""},
		{"a gateway's problem naming a filter's name", refusal(`{"type":"about:blank","title":"Bad Request","status":400,"detail":"header too large"}`), ""},
		{"a server's error naming a filter's name", refusal(`{"timestamp":"2026-12-28T00:00:00Z","status":400,"error":"Bad Request","path":"/api/dcim/devices/"}`), ""},
		{"an object under a filter's name", refusal(`{"status":{"code":["bad"]}}`), ""},
		{"a field error after a detail", refusal(`{"detail":"Invalid query.","site_id":["Select a valid choice."]}`), "site_id"},
		{"a field error after an object", refusal(`{"meta":{"status":["x"],"n":[1,[2]]},"site_id":["Select a valid choice."]}`), "site_id"},
		{"a detail for no parameter", refusal(`{"detail":"Malformed request."}`), ""},
		{"a parameter the query didn't set", refusal(`{"start":["A valid integer is required."]}`), ""},
		{"a parameter the plugin sets over the query's", refusal(`{"limit":["A valid integer is required."]}`), ""},
		{"an unknown branch", refusal(`{"detail":"Invalid branch identifier: nope"}`), ""},
		{"a 500 naming a filter", &APIError{Status: http.StatusInternalServerError, Body: `{"id":["boom"]}`}, ""},
		{"a refusal already classified", &unknownFilterError{objectType: "dcim/devices", param: "id"}, ""},
		{"no error", nil, ""},
	} {
		got := refusedFilter(tc.err, "dcim/devices", filters)
		if tc.filter == "" {
			if got != tc.err {
				t.Errorf("%s: got %v, want it left as %v", tc.name, got, tc.err)
			}
			continue
		}
		u := provider.Classify(got)
		if u == nil || u.Kind != provider.ErrorKindRefusedValue || u.Filter != tc.filter || u.ObjectType != "dcim/devices" || u.Status != http.StatusBadRequest {
			t.Errorf("%s: classified %+v, want %s refused on dcim/devices, 400", tc.name, u, tc.filter)
			continue
		}
		var apiErr *APIError
		if !errors.As(got, &apiErr) {
			t.Errorf("%s: %v lost NetBox's answer", tc.name, got)
		}
		// The value is the user's data, and Error reaches the log.
		if strings.Contains(got.Error(), "abc") || strings.Contains(got.Error(), "999") || strings.Contains(got.Error(), "notadate") {
			t.Errorf("%s: Error() %q carries a filter's value", tc.name, got.Error())
		}
	}
	// NetBox names the range, not the bound: with both bounds sent, either may
	// be the one it couldn't read, so the range is what's named.
	both := []provider.Filter{{Field: "time_after", Value: "2026-01-01"}, {Field: "time_before", Value: "notadate"}}
	got := refusedFilter(refusal(`{"time":["Enter a valid date/time."]}`), "core/object-changes", both)
	if u := provider.Classify(got); u == nil || u.Kind != provider.ErrorKindRefusedValue || u.Filter != "time" {
		t.Errorf("both bounds: classified %+v, want the range, time, refused", u)
	}
}

// A value NetBox refuses reaches the caller as the query's, whichever read the
// filters go to: a listing (Query, with ids read in batches or not), the
// devices of a topology, or the addresses of an IP scope.
func TestRefusedFilter_ReachesTheCaller(t *testing.T) {
	t.Run("Query", func(t *testing.T) {
		s := &idServer{n: 30, failFor: "abc"}
		_, err := s.start(t).Query(context.Background(), provider.QuerySpec{ObjectType: "dcim/devices/", Filters: []provider.Filter{{Field: "id", Value: "21,abc"}}})
		if u := provider.Classify(err); u == nil || u.Kind != provider.ErrorKindRefusedValue || u.Filter != "id" || u.ObjectType != "dcim/devices" {
			t.Errorf("err = %v (%+v), want id refused on dcim/devices", err, u)
		}
	})
	t.Run("Query in batches", func(t *testing.T) {
		s := &idServer{n: 3000, failFor: "abc"}
		f := idFilter(1, 2000)
		f.Value += ",abc"
		_, err := s.start(t).Query(context.Background(), provider.QuerySpec{ObjectType: "dcim/devices", Filters: []provider.Filter{f}, Limit: MaxLimit})
		if u := provider.Classify(err); u == nil || u.Kind != provider.ErrorKindRefusedValue || u.Filter != "id" {
			t.Errorf("err = %v (%+v), want id refused", err, u)
		}
	})
	// A NetBox that refuses a status of abc by name, with status declared on
	// both listings so the filter check sends it without asking.
	refusing := func(t *testing.T) *Provider {
		listing := func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Query().Get("status") == "abc" {
				http.Error(w, `{"status":["Select a valid choice. abc is not one of the available choices."]}`, http.StatusBadRequest)
				return
			}
			_, _ = fmt.Fprint(w, `{"count":0,"next":null,"results":[]}`)
		}
		mux := http.NewServeMux()
		mux.HandleFunc("/api/dcim/devices/", listing)
		mux.HandleFunc("/api/ipam/ip-addresses/", listing)
		srv := httptest.NewServer(mux)
		t.Cleanup(srv.Close)
		p := New(srv.URL, "test-token", &http.Client{Timeout: 5 * time.Second})
		declareFilters(p, "dcim/devices", "status")
		return declareFilters(p, "ipam/ip-addresses", "status")
	}
	t.Run("Topology", func(t *testing.T) {
		_, err := refusing(t).Topology(context.Background(), provider.TopologySpec{Filters: []provider.Filter{{Field: "status", Value: "abc"}}})
		if u := provider.Classify(err); u == nil || u.Kind != provider.ErrorKindRefusedValue || u.Filter != "status" || u.ObjectType != "dcim/devices" {
			t.Errorf("err = %v (%+v), want status refused on dcim/devices", err, u)
		}
	})
	t.Run("ResolveScope", func(t *testing.T) {
		_, err := refusing(t).ResolveScope(context.Background(), []provider.Filter{{Field: "status", Value: "abc"}}, []string{"ip"}, 10)
		if u := provider.Classify(err); u == nil || u.Kind != provider.ErrorKindRefusedValue || u.Filter != "status" || u.ObjectType != "ipam/ip-addresses" {
			t.Errorf("err = %v (%+v), want status refused on ipam/ip-addresses", err, u)
		}
	})
}
