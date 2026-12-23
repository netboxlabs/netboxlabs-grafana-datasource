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

// scopeFilterSchema is the slice of NetBox's /api/schema/ the scope check
// reads: the query parameters ipam/ip-addresses declares, as NetBox 4.7.7
// lists them for these fields. tenant takes only __n, so tenant__empty is a
// parameter NetBox doesn't know; tag__any is one the editor doesn't offer.
var scopeFilterSchema = func() string {
	var params []string
	for _, n := range []string{"limit", "offset", "parent", "tenant", "tenant__n", "status", "status__n", "status__ic", "tag", "tag__n", "tag__any", "mask_length", "mask_length__gte", "q"} {
		params = append(params, fmt.Sprintf(`{"name":%q,"in":"query","schema":{"type":"string"}}`, n))
	}
	params = append(params, `{"name":"status__empty","in":"query","schema":{"type":"boolean"}}`)
	return `{"paths":{"/api/ipam/ip-addresses/":{"get":{"parameters":[` + strings.Join(params, ",") + `]}}}}`
}()

// scopeCustomFields is the custom-field list the scope check reads, shaped as
// NetBox 4.7.7 lists them. NetBox builds an ip-addresses filter for a field
// assigned to ipam.ipaddress whose filtering isn't disabled and whose type it
// can filter (not JSON). Lookups follow the type and filter logic: a text
// field with loose logic, the default, takes none but __empty, and neither
// does a boolean. A number or date takes the numeric lookups and a select the
// text ones (both measured: the others answer every row). undeclared stands
// for a list that doesn't say.
const scopeCustomFields = `{"count":13,"next":null,"results":[
	{"id":1,"name":"owner_ref","type":{"value":"text"},"filter_logic":{"value":"loose"},"object_types":["ipam.ipaddress"]},
	{"id":2,"name":"owner_","type":{"value":"text"},"filter_logic":{"value":"exact"},"object_types":["ipam.ipaddress"]},
	{"id":3,"name":"_legacy","type":{"value":"integer"},"filter_logic":{"value":"exact"},"object_types":["dcim.device","ipam.ipaddress"]},
	{"id":4,"name":"site_code","type":{"value":"text"},"filter_logic":{"value":"loose"},"object_types":["dcim.device"]},
	{"id":5,"name":"muted","type":{"value":"text"},"filter_logic":{"value":"disabled"},"object_types":["ipam.ipaddress"]},
	{"id":6,"name":"blob","type":{"value":"json"},"filter_logic":{"value":"loose"},"object_types":["ipam.ipaddress"]},
	{"id":7,"name":"flag","type":{"value":"boolean"},"filter_logic":{"value":"loose"},"object_types":["ipam.ipaddress"]},
	{"id":8,"name":"undeclared","type":{"value":"text"}},
	{"id":9,"name":"rack_u","type":{"value":"integer"},"filter_logic":{"value":"loose"},"object_types":["ipam.ipaddress"]},
	{"id":10,"name":"since","type":{"value":"date"},"filter_logic":{"value":"loose"},"object_types":["ipam.ipaddress"]},
	{"id":11,"name":"color","type":{"value":"select"},"filter_logic":{"value":"loose"},"object_types":["ipam.ipaddress"]},
	{"id":12,"name":"colors","type":{"value":"multiselect"},"filter_logic":{"value":"loose"},"object_types":["ipam.ipaddress"]},
	{"id":13,"name":"peers","type":{"value":"multiobject"},"filter_logic":{"value":"loose"},"object_types":["ipam.ipaddress"]}]}`

// scopeNetBoxApplies is what the fake NetBox applies on ipam/ip-addresses:
// every parameter scopeFilterSchema declares, the custom-field filters NetBox
// builds from scopeCustomFields, and three it applies that the schema and the
// list don't show: vrf_id (a schema read before an upgrade), cf_hidden (a
// field the token can't see in the list) and assigned, a boolean filter that
// drops a value it can't read, as NetBox's do. Anything else is ignored.
func scopeNetBoxApplies(param, value string) bool {
	switch param {
	case "parent", "tenant", "tenant__n", "status", "status__n", "status__ic", "status__empty", "tag", "tag__n", "tag__any", "mask_length", "mask_length__gte", "q",
		"cf_owner_ref", "cf_owner_ref__empty", "cf_owner_", "cf_owner___ic", "cf__legacy", "cf__legacy__gte", "cf_flag", "cf_flag__empty",
		"cf_undeclared__ic", "cf_rack_u", "cf_rack_u__lt", "cf_since", "cf_color", "cf_color__isw", "cf_colors", "cf_colors__iregex", "cf_peers__gte",
		"vrf_id", "cf_hidden":
		return true
	case "assigned":
		return value == "true" || value == "false"
	}
	return false
}

// fakeAddressListing answers ipam/ip-addresses as NetBox does: five addresses,
// one when the request carries a parameter applies takes, all five when every
// parameter is ignored. A request without brief is a scope listing and is
// counted; the check's own probes ask for brief rows.
func fakeAddressListing(applies func(param, value string) bool, listings *int32) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if !q.Has("brief") {
			atomic.AddInt32(listings, 1)
		}
		count := 5
		for k, vs := range q {
			if k != "limit" && k != "offset" && k != "brief" && applies(k, vs[0]) {
				count = 1
			}
		}
		_, _ = fmt.Fprintf(w, `{"count":%d,"next":null,"results":[]}`, count)
	}
}

// scopeFilterServer serves the schema (schemaStatus other than 200 refuses
// it), scopeCustomFields (cfStatus other than 200 refuses the list), and the
// address listing (fakeAddressListing with scopeNetBoxApplies), counting the
// scope listings it answers.
func scopeFilterServer(t *testing.T, schema string, schemaStatus, cfStatus int) (*Provider, *int32) {
	p, listings, _ := scopeFilterServerCounting(t, schema, schemaStatus, cfStatus)
	return p, listings
}

// scopeFilterServerCounting is scopeFilterServer that also counts the schema
// reads.
func scopeFilterServerCounting(t *testing.T, schema string, schemaStatus, cfStatus int) (*Provider, *int32, *int32) {
	t.Helper()
	var listings, schemaReads int32
	mux := http.NewServeMux()
	mux.HandleFunc("/api/schema/", func(w http.ResponseWriter, _ *http.Request) {
		atomic.AddInt32(&schemaReads, 1)
		if schemaStatus != http.StatusOK {
			w.WriteHeader(schemaStatus)
			return
		}
		_, _ = w.Write([]byte(schema))
	})
	mux.HandleFunc("/api/extras/custom-fields/", func(w http.ResponseWriter, _ *http.Request) {
		if cfStatus != http.StatusOK {
			w.WriteHeader(cfStatus)
			return
		}
		_, _ = w.Write([]byte(scopeCustomFields))
	})
	mux.HandleFunc("/api/ipam/ip-addresses/", fakeAddressListing(scopeNetBoxApplies, &listings))
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	p := New(srv.URL, "test-token", &http.Client{Timeout: 5 * time.Second})
	p.namesWaitOverride = 2 * time.Second
	p.customFieldsWaitOverride = 2 * time.Second
	return p, &listings, &schemaReads
}

// NetBox answers a query parameter it doesn't know with 200 and every row, so
// a scope filter it would ignore makes the scope the whole address table, or
// all of a prefix where a typo meant a tenant within it. Each is
// refused before the listing, naming the parameter as it would be sent.
func TestResolveScope_RefusesAFilterNetBoxWouldIgnore(t *testing.T) {
	for _, tc := range []struct {
		name    string
		filters []provider.Filter
		want    string
	}{
		{"misspelled field", []provider.Filter{{Field: "tennant", Value: "acme"}}, "tennant"},
		{"operator the field doesn't take", []provider.Filter{{Field: "tenant", Operator: "empty"}}, "tenant__empty"},
		{"comparison on a text field", []provider.Filter{{Field: "status", Operator: "gt", Value: "1"}}, "status__gt"},
		{"typo beside a known filter", []provider.Filter{{Field: "parent", Value: "10.0.0.0/8"}, {Field: "tennant", Value: "acme"}}, "tennant"},
		{"custom field this NetBox doesn't have", []provider.Filter{{Field: "cf_owner_reff", Value: "x"}}, "cf_owner_reff"},
		{"custom field typo with a lookup", []provider.Filter{{Field: "cf_owner_reff", Operator: "n", Value: "x"}}, "cf_owner_reff__n"},
		{"custom field on another model", []provider.Filter{{Field: "cf_site_code", Value: "LON"}}, "cf_site_code"},
		{"custom field with filtering off", []provider.Filter{{Field: "cf_muted", Value: "x"}}, "cf_muted"},
		{"custom field NetBox can't filter", []provider.Filter{{Field: "cf_blob", Value: "1"}}, "cf_blob"},
		{"lookup on a loose text custom field", []provider.Filter{{Field: "cf_owner_ref", Operator: "ic", Value: "team"}}, "cf_owner_ref__ic"},
		{"lookup on a boolean custom field", []provider.Filter{{Field: "cf_flag", Operator: "n", Value: "true"}}, "cf_flag__n"},
		{"negation of a misspelled field", []provider.Filter{{Field: "tennant", Operator: "n", Value: "acme"}}, "tennant__n"},
		{"negation of a field the custom-field list doesn't have", []provider.Filter{{Field: "cf_owner_reff", Operator: "nic", Value: "team"}}, "cf_owner_reff__nic"},
		{"text lookup on an integer custom field", []provider.Filter{{Field: "cf_rack_u", Operator: "ic", Value: "4"}}, "cf_rack_u__ic"},
		{"regex on a date custom field", []provider.Filter{{Field: "cf_since", Operator: "regex", Value: "2026"}}, "cf_since__regex"},
		{"comparison on a select custom field", []provider.Filter{{Field: "cf_color", Operator: "gte", Value: "a"}}, "cf_color__gte"},
		{"comparison on a multiselect custom field", []provider.Filter{{Field: "cf_colors", Operator: "lt", Value: "a"}}, "cf_colors__lt"},
		{"comparison on an exact text custom field", []provider.Filter{{Field: "cf_owner_", Operator: "gt", Value: "a"}}, "cf_owner___gt"},
		// Declared, but they shape or page the response: none narrows it.
		{"ordering", []provider.Filter{{Field: "ordering", Value: "address"}}, "ordering"},
		{"limit", []provider.Filter{{Field: "limit", Value: "5"}}, "limit"},
		{"brief", []provider.Filter{{Field: "brief", Value: "true"}}, "brief"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, listings := scopeFilterServer(t, scopeFilterSchema, http.StatusOK, http.StatusOK)
			_, err := p.ResolveScope(context.Background(), tc.filters, []string{"ip"}, 10)
			u := provider.Classify(err)
			if u == nil || u.Kind != provider.ErrorKindUnknownFilter {
				t.Fatalf("err = %v, want an unknown-filter refusal", err)
			}
			if u.Filter != tc.want || u.ObjectType != "ipam/ip-addresses" {
				t.Errorf("refusal names %q on %q, want %q on ipam/ip-addresses", u.Filter, u.ObjectType, tc.want)
			}
			if n := atomic.LoadInt32(listings); n != 0 {
				t.Errorf("the listing ran %d times; a refused scope must not reach NetBox", n)
			}
		})
	}
}

// Every filter NetBox lists for the endpoint goes through, including operators
// the editor doesn't offer. A custom field is judged by name against the
// custom-field list, since the schema never lists them. A row with no value
// never reaches NetBox, so it isn't judged either.
func TestResolveScope_SendsFiltersNetBoxLists(t *testing.T) {
	for _, tc := range []struct {
		name    string
		filters []provider.Filter
	}{
		{"plain field", []provider.Filter{{Field: "parent", Value: "10.0.0.0/8"}}},
		{"exact spelled out", []provider.Filter{{Field: "parent", Operator: "exact", Value: "10.0.0.0/8"}}},
		{"negation", []provider.Filter{{Field: "tenant", Operator: "n", Value: "acme"}}},
		{"text lookup", []provider.Filter{{Field: "status", Operator: "ic", Value: "act"}}},
		{"is empty", []provider.Filter{{Field: "status", Operator: "empty"}}},
		{"has any value", []provider.Filter{{Field: "status", Operator: "nempty"}}},
		{"lookup outside the editor's list", []provider.Filter{{Field: "tag", Operator: "any", Value: "edge"}}},
		{"number comparison", []provider.Filter{{Field: "mask_length", Operator: "gte", Value: "24"}}},
		{"known custom field", []provider.Filter{{Field: "cf_owner_ref", Value: "x"}}},
		{"loose text custom field is empty", []provider.Filter{{Field: "cf_owner_ref", Operator: "empty"}}},
		{"loose text custom field has any value", []provider.Filter{{Field: "cf_owner_ref", Operator: "nempty"}}},
		{"exact text custom field, a lookup", []provider.Filter{{Field: "cf_owner_", Operator: "ic", Value: "x"}}},
		{"custom field name ending in _", []provider.Filter{{Field: "cf_owner_", Value: "x"}}},
		{"custom field name starting with _, a comparison", []provider.Filter{{Field: "cf__legacy", Operator: "gte", Value: "5"}}},
		{"boolean custom field", []provider.Filter{{Field: "cf_flag", Value: "true"}}},
		{"custom field the list doesn't place", []provider.Filter{{Field: "cf_undeclared", Operator: "ic", Value: "x"}}},
		{"comparison on an integer custom field", []provider.Filter{{Field: "cf_rack_u", Operator: "lt", Value: "4"}}},
		{"negation on a date custom field", []provider.Filter{{Field: "cf_since", Operator: "n", Value: "2026-01-02"}}},
		{"text lookup on a select custom field", []provider.Filter{{Field: "cf_color", Operator: "nisw", Value: "r"}}},
		{"text lookup on a multiselect custom field", []provider.Filter{{Field: "cf_colors", Operator: "iregex", Value: "^r"}}},
		{"lookup on a type it doesn't model", []provider.Filter{{Field: "cf_peers", Operator: "gte", Value: "1"}}},
		{"blank row beside a known filter", []provider.Filter{{Field: "parent", Value: "10.0.0.0/8"}, {Field: "tennant", Value: " "}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, listings := scopeFilterServer(t, scopeFilterSchema, http.StatusOK, http.StatusOK)
			if _, err := p.ResolveScope(context.Background(), tc.filters, []string{"ip"}, 10); err != nil {
				t.Fatalf("err = %v, want the scope listed", err)
			}
			if n := atomic.LoadInt32(listings); n != 1 {
				t.Errorf("the listing ran %d times, want 1", n)
			}
		})
	}
}

// The check only words a refusal NetBox can't give. A schema or custom-field
// list that can't be read, or a schema that doesn't list the endpoint, can't
// say a filter is unknown, so the scope is listed as before rather than
// refused for want of an answer.
func TestResolveScope_ListsTheScopeWhenItCannotJudgeAFilter(t *testing.T) {
	for _, tc := range []struct {
		name                   string
		schema                 string
		schemaStatus, cfStatus int
		filters                []provider.Filter
	}{
		{"schema refused", scopeFilterSchema, http.StatusForbidden, http.StatusOK, []provider.Filter{{Field: "tennant", Value: "acme"}}},
		{"schema without the endpoint", `{"paths":{"/api/dcim/devices/":{"get":{"parameters":[{"name":"name","in":"query"}]}}}}`, http.StatusOK, http.StatusOK, []provider.Filter{{Field: "tennant", Value: "acme"}}},
		{"custom-field list refused", scopeFilterSchema, http.StatusOK, http.StatusForbidden, []provider.Filter{{Field: "cf_owner_reff", Value: "x"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, listings := scopeFilterServer(t, tc.schema, tc.schemaStatus, tc.cfStatus)
			if _, err := p.ResolveScope(context.Background(), tc.filters, []string{"ip"}, 10); err != nil {
				t.Fatalf("err = %v, want the scope listed unchecked", err)
			}
			if n := atomic.LoadInt32(listings); n != 1 {
				t.Errorf("the listing ran %d times, want 1", n)
			}
		})
	}
}

// A parameter that pages or shapes the response is never a filter, so it is
// refused even when the schema can't be read.
func TestResolveScope_RefusesAResponseParamWithoutASchema(t *testing.T) {
	p, listings := scopeFilterServer(t, scopeFilterSchema, http.StatusForbidden, http.StatusOK)
	_, err := p.ResolveScope(context.Background(), []provider.Filter{{Field: "ordering", Value: "address"}}, []string{"ip"}, 10)
	if u := provider.Classify(err); u == nil || u.Kind != provider.ErrorKindUnknownFilter || u.Filter != "ordering" {
		t.Fatalf("err = %v, want ordering refused", err)
	}
	if n := atomic.LoadInt32(listings); n != 0 {
		t.Errorf("the listing ran %d times", n)
	}
}

// Scope queries run on every rule evaluation. A schema NetBox fails to serve
// is remembered for a while, so each evaluation doesn't ask for the whole
// document again and wait for it.
func TestResolveScope_FailedSchemaReadIsNotRepeatedEachQuery(t *testing.T) {
	p, listings, schemaReads := scopeFilterServerCounting(t, scopeFilterSchema, http.StatusInternalServerError, http.StatusOK)
	filters := []provider.Filter{{Field: "parent", Value: "10.0.0.0/8"}}
	if _, err := p.ResolveScope(context.Background(), filters, []string{"ip"}, 10); err != nil {
		t.Fatal(err)
	}
	first := atomic.LoadInt32(schemaReads)
	if first == 0 {
		t.Fatal("the first scope query didn't read the schema")
	}
	for range 3 {
		if _, err := p.ResolveScope(context.Background(), filters, []string{"ip"}, 10); err != nil {
			t.Fatal(err)
		}
	}
	if n := atomic.LoadInt32(schemaReads); n != first {
		t.Errorf("the schema was read %d times over four queries, want %d (the first query's)", n, first)
	}
	if n := atomic.LoadInt32(listings); n != 4 {
		t.Errorf("the listing ran %d times, want 4", n)
	}
}

// The custom-field list is cached, so a field an admin has just assigned to IP
// addresses, or switched to exact matching, reads as one NetBox wouldn't
// filter. Before refusing on that, a list at least customFieldsRetryTTL old is
// read again, as a missing name is.
func TestResolveScope_RereadsTheCustomFieldsBeforeRefusing(t *testing.T) {
	var assigned atomic.Bool
	mux := http.NewServeMux()
	mux.HandleFunc("/api/schema/", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(scopeFilterSchema)) })
	mux.HandleFunc("/api/extras/custom-fields/", func(w http.ResponseWriter, _ *http.Request) {
		model := "dcim.device"
		if assigned.Load() {
			model = "ipam.ipaddress"
		}
		_, _ = fmt.Fprintf(w, `{"count":1,"next":null,"results":[{"id":1,"name":"site_code","type":{"value":"text"},"filter_logic":{"value":"exact"},"object_types":[%q]}]}`, model)
	})
	var listings int32
	mux.HandleFunc("/api/ipam/ip-addresses/", fakeAddressListing(func(param, _ string) bool {
		return param == "cf_site_code" && assigned.Load()
	}, &listings))
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	p := New(srv.URL, "test-token", &http.Client{Timeout: 5 * time.Second})
	p.namesWaitOverride, p.customFieldsWaitOverride = 2*time.Second, 2*time.Second
	filters := []provider.Filter{{Field: "cf_site_code", Value: "LON"}}

	if _, err := p.ResolveScope(context.Background(), filters, []string{"ip"}, 10); provider.Classify(err) == nil {
		t.Fatalf("err = %v, want a refusal while the field is on devices only", err)
	}
	assigned.Store(true)
	// Within customFieldsRetryTTL of the read, the cached answer stands, and
	// so does NetBox's answer to the probe that confirmed it (cacheTTL).
	if _, err := p.ResolveScope(context.Background(), filters, []string{"ip"}, 10); provider.Classify(err) == nil {
		t.Fatalf("err = %v, want the cached refusal inside the retry window", err)
	}
	ageIndex(t, p)
	if _, err := p.ResolveScope(context.Background(), filters, []string{"ip"}, 10); err != nil {
		t.Fatalf("err = %v, want the scope listed once the list is read again", err)
	}
}

// The schema and the custom-field list are cached, and the list holds only
// what the token may see, so either can call a parameter unknown that NetBox
// applies. Before refusing, the check asks NetBox: an ignored parameter
// answers every row whatever its value, and one NetBox applies doesn't, for a
// value no row holds or, for a boolean filter that drops one it can't read,
// for true or false. A negated lookup is asked in its positive form, since on
// a value no row holds it matches every row by design.
func TestResolveScope_AsksNetBoxBeforeRefusing(t *testing.T) {
	for _, tc := range []struct {
		name    string
		filters []provider.Filter
	}{
		{"parameter added since the schema was read", []provider.Filter{{Field: "vrf_id", Value: "3"}}},
		{"its negation", []provider.Filter{{Field: "vrf_id", Operator: "n", Value: "3"}}},
		{"custom field the token can't see", []provider.Filter{{Field: "cf_hidden", Value: "x"}}},
		{"boolean filter", []provider.Filter{{Field: "assigned", Value: "true"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, listings := scopeFilterServer(t, scopeFilterSchema, http.StatusOK, http.StatusOK)
			if _, err := p.ResolveScope(context.Background(), tc.filters, []string{"ip"}, 10); err != nil {
				t.Fatalf("err = %v, want the scope listed: NetBox applies it", err)
			}
			if n := atomic.LoadInt32(listings); n != 1 {
				t.Errorf("the listing ran %d times, want 1", n)
			}
		})
	}
}

// With no addresses at all, an ignored parameter and an applied one answer
// alike, so nothing is refused; the scope is empty either way.
func TestResolveScope_EmptyTableRefusesNothing(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/schema/", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(scopeFilterSchema)) })
	mux.HandleFunc("/api/ipam/ip-addresses/", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"count":0,"next":null,"results":[]}`))
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	p := New(srv.URL, "test-token", &http.Client{Timeout: 5 * time.Second})
	p.namesWaitOverride = 2 * time.Second
	if _, err := p.ResolveScope(context.Background(), []provider.Filter{{Field: "tennant", Value: "acme"}}, []string{"ip"}, 10); err != nil {
		t.Fatalf("err = %v, want the empty scope listed", err)
	}
}

// countingBriefListing is fakeAddressListing with scopeNetBoxApplies that also
// counts the check's own requests (brief rows), and answers them with status
// instead when it isn't 200.
func countingBriefListing(t *testing.T, status int) (*Provider, *int32, *int32) {
	t.Helper()
	var listings, probes int32
	listing := fakeAddressListing(scopeNetBoxApplies, &listings)
	mux := http.NewServeMux()
	mux.HandleFunc("/api/schema/", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(scopeFilterSchema)) })
	mux.HandleFunc("/api/extras/custom-fields/", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(scopeCustomFields)) })
	mux.HandleFunc("/api/ipam/ip-addresses/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Has("brief") {
			atomic.AddInt32(&probes, 1)
			if status != http.StatusOK {
				w.WriteHeader(status)
				return
			}
		}
		listing(w, r)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	p := New(srv.URL, "test-token", &http.Client{Timeout: 5 * time.Second})
	p.namesWaitOverride, p.customFieldsWaitOverride = 2*time.Second, 2*time.Second
	return p, &listings, &probes
}

// NetBox's answer is kept, so a rule refused on every evaluation asks once.
func TestResolveScope_KeepsNetBoxsAnswer(t *testing.T) {
	p, _, probes := countingBriefListing(t, http.StatusOK)
	filters := []provider.Filter{{Field: "tennant", Value: "acme"}}
	for range 3 {
		if _, err := p.ResolveScope(context.Background(), filters, []string{"ip"}, 10); provider.Classify(err) == nil {
			t.Fatalf("err = %v, want an unknown-filter refusal", err)
		}
	}
	if n := atomic.LoadInt32(probes); n != 4 {
		t.Errorf("NetBox was asked %d times, want 4: three values and the count of every row, once", n)
	}
}

// A NetBox that can't answer the question lets the filter through, and isn't
// taken at its word: the next evaluation asks again.
func TestResolveScope_LetsThroughWhenNetBoxCantSay(t *testing.T) {
	p, listings, probes := countingBriefListing(t, http.StatusForbidden)
	filters := []provider.Filter{{Field: "tennant", Value: "acme"}}
	for range 2 {
		if _, err := p.ResolveScope(context.Background(), filters, []string{"ip"}, 10); err != nil {
			t.Fatalf("err = %v, want the scope listed", err)
		}
	}
	if n := atomic.LoadInt32(listings); n != 2 {
		t.Errorf("the listing ran %d times, want 2", n)
	}
	if n := atomic.LoadInt32(probes); n != 2 {
		t.Errorf("NetBox was asked %d times, want 2: once per evaluation", n)
	}
}

// A custom-field definition whose filter settings come in a shape the check
// doesn't expect keeps its name: the filter is judged by name, not refused as
// a field NetBox doesn't have.
func TestResolveScope_KeepsAFieldWithFilterSettingsItCantRead(t *testing.T) {
	var listings int32
	mux := http.NewServeMux()
	mux.HandleFunc("/api/schema/", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(scopeFilterSchema)) })
	mux.HandleFunc("/api/extras/custom-fields/", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"count":2,"next":null,"results":[
			{"id":1,"name":"plain","type":{"value":"text"},"filter_logic":{"value":"exact"},"object_types":["ipam.ipaddress"]},
			{"id":2,"name":"odd","type":{"value":"text"},"filter_logic":7,"object_types":[{"app_label":"ipam","model":"ipaddress"}]}]}`))
	})
	mux.HandleFunc("/api/ipam/ip-addresses/", fakeAddressListing(func(string, string) bool { return false }, &listings))
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	p := New(srv.URL, "test-token", &http.Client{Timeout: 5 * time.Second})
	p.namesWaitOverride, p.customFieldsWaitOverride = 2*time.Second, 2*time.Second
	if _, err := p.ResolveScope(context.Background(), []provider.Filter{{Field: "cf_odd", Operator: "ic", Value: "x"}}, []string{"ip"}, 10); err != nil {
		t.Fatalf("err = %v, want the scope listed", err)
	}
}

func TestPositiveParam(t *testing.T) {
	for _, tc := range []struct {
		key, positive string
		negated       bool
	}{
		{"tenant__n", "tenant", true},
		{"status__nic", "status__ic", true},
		{"cf_owner_ref__nisw", "cf_owner_ref__isw", true},
		{"cf__legacy__n", "cf__legacy", true},
		{"cf_owner___n", "cf_owner_", true},
		{"tenant", "tenant", false},
		{"status__ic", "status__ic", false},
		{"cf_n", "cf_n", false},
	} {
		if pos, neg := positiveParam(tc.key); pos != tc.positive || neg != tc.negated {
			t.Errorf("positiveParam(%q) = %q, %v, want %q, %v", tc.key, pos, neg, tc.positive, tc.negated)
		}
	}
}
