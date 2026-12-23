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

// scopeFilterServer serves the schema (schemaStatus other than 200 refuses
// it), one custom field named owner_ref (cfStatus other than 200 refuses the
// list), and an empty address listing, counting the listings it answers.
func scopeFilterServer(t *testing.T, schema string, schemaStatus, cfStatus int) (*Provider, *int32) {
	t.Helper()
	var listings int32
	mux := http.NewServeMux()
	mux.HandleFunc("/api/schema/", func(w http.ResponseWriter, _ *http.Request) {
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
		_, _ = w.Write([]byte(`{"count":1,"next":null,"results":[{"id":1,"name":"owner_ref","type":{"value":"text","label":"Text"},"object_types":["ipam.ipaddress"]}]}`))
	})
	mux.HandleFunc("/api/ipam/ip-addresses/", func(w http.ResponseWriter, _ *http.Request) {
		atomic.AddInt32(&listings, 1)
		_, _ = w.Write([]byte(`{"count":0,"next":null,"results":[]}`))
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	p := New(srv.URL, "test-token", &http.Client{Timeout: 5 * time.Second})
	p.namesWaitOverride = 2 * time.Second
	p.customFieldsWaitOverride = 2 * time.Second
	return p, &listings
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
		{"known custom field, any lookup", []provider.Filter{{Field: "cf_owner_ref", Operator: "ic", Value: "x"}}},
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
