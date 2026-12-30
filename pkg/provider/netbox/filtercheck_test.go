package netbox

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/bits"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/netboxlabs/netboxlabs-grafana-datasource/pkg/provider"
)

// scopeFilterSchema is the slice of NetBox's /api/schema/ the filter check
// reads: the query parameters ipam/ip-addresses declares, as NetBox 4.7.7
// lists them for these fields. tenant takes only __n, so tenant__empty is a
// parameter NetBox doesn't know; tag__any is one the editor doesn't offer.
// dcim/devices declares the same, so the fake serves it as well.
var scopeFilterSchema = func() string {
	var params []string
	for _, n := range []string{"limit", "offset", "parent", "tenant", "tenant__n", "status", "status__n", "status__ic", "tag", "tag__n", "tag__any", "mask_length", "mask_length__gte", "q"} {
		params = append(params, fmt.Sprintf(`{"name":%q,"in":"query","schema":{"type":"string"}}`, n))
	}
	params = append(params, `{"name":"status__empty","in":"query","schema":{"type":"boolean"}}`)
	get := `{"get":{"parameters":[` + strings.Join(params, ",") + `]}}`
	return `{"paths":{"/api/ipam/ip-addresses/":` + get + `,"/api/dcim/devices/":` + get + `}}`
}()

// declareFilters seeds p's schema with params as query parameters objectType
// declares, as NetBox's /api/schema/ lists them, so checkFilters sends them
// without asking. It is for a fake whose listing ignores its parameters, in a
// test about something else: the check would refuse every filter there.
func declareFilters(p *Provider, objectType string, params ...string) *Provider {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.schemaByBranch == nil {
		p.schemaByBranch = map[string]schemaCacheEntry{}
	}
	e := p.schemaByBranch[""]
	if e.params == nil {
		e.params = map[string]map[string]string{}
	}
	if e.params[objectType] == nil {
		e.params[objectType] = map[string]string{}
	}
	for _, k := range params {
		e.params[objectType][k] = "string"
	}
	e.expiry = time.Now().Add(time.Hour)
	p.schemaByBranch[""] = e
	return p
}

// fakeFilter is how the fake NetBox answers one filter over its five rows,
// the first two of which hold "acme" (or 3) wherever a value is matched, and
// over rows added meanwhile (scopeFake.drift), which hold no value.
type fakeFilter int

const (
	// ignoredFilter is a parameter NetBox doesn't have: every row, whatever
	// the value.
	ignoredFilter fakeFilter = iota
	// textFilter matches the rows holding the value.
	textFilter
	// validatedFilter answers 400 on a value it doesn't take (a number, a
	// date, a slug), and otherwise matches as textFilter does.
	validatedFilter
	// booleanFilter drops a value it can't read, as NetBox's own do
	// (readsSelect); true is the first two rows, false the other three.
	booleanFilter
	// widgetBooleanFilter is booleanFilter reading as a plugin's REST
	// framework one may (readsWidget): 1 and 0 too, in any case.
	widgetBooleanFilter
	// negatedTextFilter is every row but those holding the value.
	negatedTextFilter
	// negatedValidatedFilter is negatedTextFilter that validates as
	// validatedFilter does.
	negatedValidatedFilter
	// caseBlindFilter matches the first two rows on "acme" in any case: the
	// first holds "acme", the second "ACME", as an iexact filter (serial).
	caseBlindFilter
	// negatedExactFilter is every row but the one holding the value exactly,
	// as NetBox builds __n beside a case-blind filter.
	negatedExactFilter
)

// fakeRows is the five rows as bits; fakeMatched is the two holding the value.
const (
	fakeRows    uint8 = 0b11111
	fakeMatched uint8 = 0b00011
)

// rows is which of the five rows the filter matches with v, whether it
// matches rows that hold no value, and the status NetBox answers.
func (k fakeFilter) rows(v string) (rows uint8, others bool, status int) {
	match := v == "acme" || v == "3"
	invalid := v == probeValue || v == "true" || v == "false"
	switch k {
	case textFilter, validatedFilter:
		if k == validatedFilter && invalid {
			return 0, false, http.StatusBadRequest
		}
		if match {
			return fakeMatched, false, http.StatusOK
		}
		return 0, false, http.StatusOK
	case booleanFilter:
		switch v {
		case "true", "True", "2":
			return fakeMatched, false, http.StatusOK
		case "false", "False", "3":
			return fakeRows &^ fakeMatched, false, http.StatusOK
		}
	case widgetBooleanFilter:
		switch strings.ToLower(v) {
		case "true", "1":
			return fakeMatched, false, http.StatusOK
		case "false", "0":
			return fakeRows &^ fakeMatched, false, http.StatusOK
		}
	case caseBlindFilter:
		if strings.EqualFold(v, "acme") {
			return fakeMatched, false, http.StatusOK
		}
		return 0, false, http.StatusOK
	case negatedExactFilter:
		switch v {
		case "acme":
			return fakeRows &^ 0b00001, true, http.StatusOK
		case "ACME":
			return fakeRows &^ 0b00010, true, http.StatusOK
		}
	case negatedTextFilter, negatedValidatedFilter:
		if k == negatedValidatedFilter && invalid {
			return 0, false, http.StatusBadRequest
		}
		if match {
			return fakeRows &^ fakeMatched, true, http.StatusOK
		}
	}
	return fakeRows, true, http.StatusOK
}

// held is what row i holds in the field the filter reads, as JSON, or "" for
// no such field: the text "acme" on the rows a text filter matches, in either
// case for a case-blind one, and 3 for a validated one.
func (k fakeFilter) held(i int) string {
	matched := fakeMatched&(1<<i) != 0
	switch {
	case k == caseBlindFilter && i == 1:
		return `"ACME"`
	case (k == caseBlindFilter || k == textFilter) && matched:
		return `"acme"`
	case k == validatedFilter && matched:
		return `3`
	case k == caseBlindFilter || k == textFilter || k == validatedFilter:
		return `null`
	}
	return ""
}

// fakeNetBoxFilters is the filters the fake NetBox has on ipam/ip-addresses,
// as NetBox 4.7.7 builds them; any other parameter is ignored.
//
// The schema's (scopeFilterSchema), then two it doesn't list: vrf_id, as if an
// upgrade added it since the schema was read, assigned, a boolean, and
// reachable, a boolean as a plugin may build one (widgetBooleanFilter). Then
// the custom fields: owner_ref is loose text, case-blind (no lookup but
// __empty), owner_
// exact text, _legacy and rack_u integers, flag a boolean, since a date, color
// a select, colors a multiselect, peers a multiobject (an exact match only),
// hidden one the token can't see in the custom-field list. site_code (on
// devices only), muted (filtering disabled) and blob (JSON) have none, like
// any parameter not here.
var fakeNetBoxFilters = map[string]fakeFilter{
	"parent": textFilter, "tenant": validatedFilter, "tenant__n": negatedValidatedFilter,
	"status": validatedFilter, "status__n": negatedValidatedFilter, "status__ic": textFilter, "status__empty": booleanFilter,
	"tag": validatedFilter, "tag__n": negatedValidatedFilter, "tag__any": validatedFilter,
	"mask_length": validatedFilter, "mask_length__gte": validatedFilter, "q": textFilter,

	"vrf_id": validatedFilter, "vrf_id__n": negatedValidatedFilter, "assigned": booleanFilter, "reachable": widgetBooleanFilter,
	"serial": caseBlindFilter, "serial__n": negatedExactFilter,

	"cf_owner_ref": caseBlindFilter, "cf_owner_ref__empty": booleanFilter,
	"cf_owner_": textFilter, "cf_owner___ic": textFilter, "cf_owner___n": negatedTextFilter,
	"cf__legacy": validatedFilter, "cf__legacy__gte": validatedFilter,
	"cf_flag": booleanFilter, "cf_flag__empty": booleanFilter,
	"cf_rack_u": validatedFilter, "cf_rack_u__lt": validatedFilter, "cf_rack_u__n": negatedValidatedFilter,
	"cf_since": validatedFilter, "cf_since__n": negatedValidatedFilter,
	"cf_color": textFilter, "cf_color__isw": textFilter, "cf_color__n": negatedTextFilter, "cf_color__nisw": negatedTextFilter,
	"cf_colors": textFilter, "cf_colors__iregex": textFilter, "cf_colors__n": negatedTextFilter,
	"cf_peers":  validatedFilter,
	"cf_hidden": textFilter, "cf_hidden__n": negatedTextFilter,
	"cf_site_code": ignoredFilter, "cf_muted": ignoredFilter, "cf_blob": ignoredFilter,
}

// scopeFake is a NetBox for the filter check: the schema (schemaStatus other
// than 200 refuses it) and the address and device listings, whose filters are
// filters (fakeNetBoxFilters when nil), over five rows or, while empty holds
// true, none. A listing that isn't the check's answers no rows. The check's
// own requests ask for brief rows; probeStatus other than 200 refuses them,
// and drift adds two rows holding no value for each request, as if rows were
// being created meanwhile.
type scopeFake struct {
	schema                    string
	schemaStatus, probeStatus int
	probeBody                 string // the body of a probeStatus other than 200
	filters                   map[string]fakeFilter
	empty                     *atomic.Bool
	drift                     bool
	probeDelay                time.Duration // before answering each of the check's requests
	schemaDelay               time.Duration // before answering a schema read
	refetchDelay              time.Duration // before answering a schema read after the first
	refetchStatus             int           // other than 0, refuses a schema read after the first
	cursor                    bool          // the provider pages its listings by cursor
	oldNetBox                 bool          // NetBox before 4.6: start is ignored, and every answer counted
	flip                      bool          // the first row's boolean turns from true to false once NetBox has answered true
	failTrue                  bool          // refuses the check's requests that send a filter true
	// gone is the filters NetBox has stopped applying since the fake started,
	// as a custom field deleted meanwhile: every row, whatever the value.
	gone *sync.Map
	// lateDelay is added before each of the check's requests while set, and
	// failing refuses them with a 500 while it holds true: a NetBox that
	// slows down, or starts failing, after it has answered.
	lateDelay *atomic.Int64
	failing   *atomic.Bool
}

// scopeFakeCounts is what a scopeFake counts: listings, schema reads, the
// check's own requests, those of them NetBox counts, those that count every
// row, and its reads of one row's field. sent is the query of the last
// listing.
type scopeFakeCounts struct {
	listings, schemaReads, probes, counted, wholes, rowReads atomic.Int32
	sent                                                     atomic.Value
}

func (f scopeFake) start(t *testing.T) (*Provider, *scopeFakeCounts) {
	t.Helper()
	if f.schema == "" {
		f.schema = scopeFilterSchema
	}
	if f.filters == nil {
		f.filters = fakeNetBoxFilters
	}
	status := func(s int) int {
		if s == 0 {
			return http.StatusOK
		}
		return s
	}
	var c scopeFakeCounts
	var flipped atomic.Bool
	mux := http.NewServeMux()
	mux.HandleFunc("/api/schema/", func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(f.schemaDelay)
		if c.schemaReads.Add(1) > 1 {
			time.Sleep(f.refetchDelay)
			if f.refetchStatus != 0 {
				w.WriteHeader(f.refetchStatus)
				return
			}
		}
		if s := status(f.schemaStatus); s != http.StatusOK {
			w.WriteHeader(s)
			return
		}
		_, _ = w.Write([]byte(f.schema))
	})
	// match is the rows q's filters match, stacked with AND as NetBox's are,
	// whether they all match rows holding no value, whether q has a filter,
	// and the status NetBox answers, with the parameter it names.
	match := func(q url.Values) (rows uint8, others, filtered bool, code int, blamed string) {
		rows, others = fakeRows, true
		for k, vs := range q {
			if k == "limit" || k == "offset" || k == "brief" || k == startParam || k == fieldsParam {
				continue
			}
			filtered = true
			r, o, code := f.filters[k].rows(vs[0])
			if f.gone != nil {
				if _, ok := f.gone.Load(k); ok {
					r, o, code = ignoredFilter.rows(vs[0])
				}
			}
			if f.flip && f.filters[k] == booleanFilter {
				switch {
				case vs[0] == "true" && flipped.Swap(true):
					r &^= 1
				case vs[0] == "false" && flipped.Load():
					r |= 1
				}
			}
			if code != http.StatusOK {
				return 0, false, true, code, k
			}
			rows, others = rows&r, others && o
		}
		return rows, others, filtered, http.StatusOK, ""
	}
	// firstOf is the first of rows by the order NetBox answers in: by primary
	// key when it pages by cursor, else in its own order, here the reverse.
	firstOf := func(q url.Values, rows uint8) int {
		if q.Has(startParam) && !f.oldNetBox {
			return bits.TrailingZeros8(rows)
		}
		return 7 - bits.LeadingZeros8(rows)
	}
	listing := func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		prop, projected := strings.CutPrefix(q.Get(fieldsParam), "id,")
		if (projected || !q.Has(fieldsParam)) && !q.Has("brief") && q.Get("limit") == "1" {
			// The check reading one row's field, or the whole row: the first
			// row matched. parent is a method filter with no property, and
			// NetBox fails a projection naming it, as one naming a relation
			// it can't find.
			c.rowReads.Add(1)
			if prop == "parent" {
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = w.Write([]byte(`Cannot find 'parent' on IPAddress object`))
				return
			}
			rows, _, _, code, _ := match(q)
			if code != http.StatusOK || rows == 0 {
				_, _ = w.Write([]byte(`{"next":null,"results":[]}`))
				return
			}
			i := firstOf(q, rows)
			fields, cfFields := []string{}, []string{}
			for k := range q {
				name, cf := strings.CutPrefix(k, "cf_")
				if strings.Contains(name, "__") || name == "parent" || (projected && (prop == "custom_fields") != cf) {
					continue
				}
				v := f.filters[k].held(i)
				if _, exists := f.filters[k]; v == "" && exists && cf {
					// A custom field without a filter still has a value.
					v = `null`
					if name == "blob" {
						v = `""`
					}
				}
				switch {
				case v == "":
				case cf:
					cfFields = append(cfFields, fmt.Sprintf("%q:%s", name, v))
				default:
					fields = append(fields, fmt.Sprintf("%q:%s", name, v))
				}
			}
			if len(cfFields) > 0 || prop == "custom_fields" {
				fields = append(fields, `"custom_fields":{`+strings.Join(cfFields, ",")+`}`)
			}
			row := strings.Join(fields, ",")
			if row != "" {
				row = "," + row
			}
			_, _ = fmt.Fprintf(w, `{"next":null,"results":[{"id":%d%s}]}`, i+1, row)
			return
		}
		if !q.Has("brief") {
			c.listings.Add(1)
			c.sent.Store(q)
			_, _ = w.Write([]byte(`{"count":0,"next":null,"results":[]}`))
			return
		}
		time.Sleep(f.probeDelay)
		if f.lateDelay != nil {
			time.Sleep(time.Duration(f.lateDelay.Load()))
		}
		n := c.probes.Add(1)
		if f.failing != nil && f.failing.Load() {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		if s := status(f.probeStatus); s != http.StatusOK {
			w.WriteHeader(s)
			_, _ = w.Write([]byte(f.probeBody))
			return
		}
		for k, vs := range q {
			if f.failTrue && k != "brief" && vs[0] == "true" {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
		}
		if q.Has("ordering") && q.Has(startParam) && !f.oldNetBox {
			// NetBox 4.6 and later orders a cursor's pages by primary key only.
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`["Ordering cannot be specified in conjunction with cursor-based pagination."]`))
			return
		}
		rows, others, filtered, code, blamed := match(q)
		if code != http.StatusOK {
			w.WriteHeader(code)
			_, _ = fmt.Fprintf(w, `{%q:["Select a valid choice."]}`, blamed)
			return
		}
		if !filtered {
			c.wholes.Add(1)
		}
		count := bits.OnesCount8(rows)
		switch {
		case f.empty != nil && f.empty.Load():
			count = 0
		case f.drift && others:
			count += 2 * int(n)
		}
		// The first row if any: rows added meanwhile come after the five.
		results := ""
		switch {
		case count > 0 && rows != 0:
			results = fmt.Sprintf(`{"id":%d}`, firstOf(q, rows)+1)
		case count > 0:
			results = `{"id":100}`
		}
		if q.Has(startParam) && !f.oldNetBox {
			// No count: NetBox pages by cursor.
			_, _ = fmt.Fprintf(w, `{"next":null,"results":[%s]}`, results)
			return
		}
		c.counted.Add(1)
		_, _ = fmt.Fprintf(w, `{"count":%d,"next":null,"results":[%s]}`, count, results)
	}
	mux.HandleFunc("/api/ipam/ip-addresses/", listing)
	mux.HandleFunc("/api/dcim/devices/", listing)
	mux.HandleFunc("/api/plugins/gear/widgets/", listing)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	p := New(srv.URL, "test-token", &http.Client{Timeout: 5 * time.Second}, WithCursorPaging(f.cursor))
	p.namesWaitOverride = 2 * time.Second
	return p, &c
}

// A filter NetBox would ignore fails the query, naming the parameter, before
// anything is listed: NetBox would answer it with every address.
func TestResolveScope_RefusesAFilterNetBoxWouldIgnore(t *testing.T) {
	for _, tc := range []struct {
		name    string
		filters []provider.Filter
		param   string
	}{
		{"misspelled field", []provider.Filter{{Field: "tennant", Value: "acme"}}, "tennant"},
		{"operator the field doesn't take", []provider.Filter{{Field: "tenant", Operator: "empty"}}, "tenant__empty"},
		{"misspelled field beside a good one", []provider.Filter{{Field: "parent", Value: "10.0.0.0/8"}, {Field: "tennant", Value: "acme"}}, "tennant"},
		{"misspelled custom field", []provider.Filter{{Field: "cf_owner_reff", Value: "x"}}, "cf_owner_reff"},
		{"custom field on another model", []provider.Filter{{Field: "cf_site_code", Value: "LON"}}, "cf_site_code"},
		{"custom field with filtering disabled", []provider.Filter{{Field: "cf_muted", Value: "x"}}, "cf_muted"},
		{"custom field NetBox can't filter", []provider.Filter{{Field: "cf_blob", Value: "1"}}, "cf_blob"},
		{"lookup on a loose text custom field", []provider.Filter{{Field: "cf_owner_ref", Operator: "ic", Value: "team"}}, "cf_owner_ref__ic"},
		{"text lookup on an integer custom field", []provider.Filter{{Field: "cf_rack_u", Operator: "ic", Value: "4"}}, "cf_rack_u__ic"},
		{"regex on a date custom field", []provider.Filter{{Field: "cf_since", Operator: "regex", Value: "2026"}}, "cf_since__regex"},
		{"comparison on a select custom field", []provider.Filter{{Field: "cf_color", Operator: "gte", Value: "a"}}, "cf_color__gte"},
		{"lookup on a multiobject custom field", []provider.Filter{{Field: "cf_peers", Operator: "gte", Value: "1"}}, "cf_peers__gte"},
		{"negation on a boolean custom field", []provider.Filter{{Field: "cf_flag", Operator: "n", Value: "true"}}, "cf_flag__n"},
		{"negation on a loose text custom field", []provider.Filter{{Field: "cf_owner_ref", Operator: "n", Value: "acme"}}, "cf_owner_ref__n"},
		{"negation on a multiobject custom field", []provider.Filter{{Field: "cf_peers", Operator: "n", Value: "3"}}, "cf_peers__n"},
		{"negation of a misspelled field", []provider.Filter{{Field: "tennant", Operator: "n", Value: "acme"}}, "tennant__n"},
		{"negation of a misspelled custom field", []provider.Filter{{Field: "cf_owner_reff", Operator: "nic", Value: "acme"}}, "cf_owner_reff__nic"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, c := scopeFake{}.start(t)
			_, err := p.ResolveScope(context.Background(), tc.filters, []string{"ip"}, 10)
			u := provider.Classify(err)
			if u == nil || u.Kind != provider.ErrorKindUnknownFilter {
				t.Fatalf("err = %v, want an unknown-filter refusal", err)
			}
			if u.Filter != tc.param || u.ObjectType != "ipam/ip-addresses" {
				t.Errorf("refused %q on %q, want %q on ipam/ip-addresses", u.Filter, u.ObjectType, tc.param)
			}
			if n := c.listings.Load(); n != 0 {
				t.Errorf("the listing ran %d times, want none", n)
			}
		})
	}
}

// A filter NetBox applies is sent, however the check learns it: the schema
// declares it, or NetBox answers like a filter it applies. That covers one an
// upgrade added since the schema was read and a custom field the token can't
// see in the custom-field list. A negation whose value no address holds
// excludes nothing, so it is sent as it is.
func TestResolveScope_SendsFiltersNetBoxApplies(t *testing.T) {
	for _, tc := range []struct {
		name    string
		filters []provider.Filter
		asked   bool
	}{
		{"plain field", []provider.Filter{{Field: "parent", Value: "10.0.0.0/8"}}, false},
		{"exact spelled out", []provider.Filter{{Field: "parent", Operator: "exact", Value: "10.0.0.0/8"}}, false},
		{"negation", []provider.Filter{{Field: "tenant", Operator: "n", Value: "acme"}}, false},
		{"text lookup", []provider.Filter{{Field: "status", Operator: "ic", Value: "act"}}, false},
		{"is empty", []provider.Filter{{Field: "status", Operator: "empty"}}, false},
		{"has any value", []provider.Filter{{Field: "status", Operator: "nempty"}}, false},
		{"lookup outside the editor's list", []provider.Filter{{Field: "tag", Operator: "any", Value: "edge"}}, false},
		{"number comparison", []provider.Filter{{Field: "mask_length", Operator: "gte", Value: "24"}}, false},
		{"blank row beside a known filter", []provider.Filter{{Field: "parent", Value: "10.0.0.0/8"}, {Field: "tennant", Value: " "}}, false},
		{"filter added since the schema was read", []provider.Filter{{Field: "vrf_id", Value: "3"}}, true},
		{"its negation", []provider.Filter{{Field: "vrf_id", Operator: "n", Value: "3"}}, true},
		{"boolean filter the schema doesn't list", []provider.Filter{{Field: "assigned", Value: "true"}}, true},
		{"custom field", []provider.Filter{{Field: "cf_owner_ref", Value: "x"}}, true},
		{"loose text custom field is empty", []provider.Filter{{Field: "cf_owner_ref", Operator: "empty"}}, true},
		{"loose text custom field has any value", []provider.Filter{{Field: "cf_owner_ref", Operator: "nempty"}}, true},
		{"exact text custom field, a lookup", []provider.Filter{{Field: "cf_owner_", Operator: "ic", Value: "x"}}, true},
		{"exact text custom field, a negation", []provider.Filter{{Field: "cf_owner_", Operator: "n", Value: "acme"}}, true},
		{"custom field name starting with _, a comparison", []provider.Filter{{Field: "cf__legacy", Operator: "gte", Value: "5"}}, true},
		{"boolean custom field", []provider.Filter{{Field: "cf_flag", Value: "true"}}, true},
		{"comparison on an integer custom field", []provider.Filter{{Field: "cf_rack_u", Operator: "lt", Value: "4"}}, true},
		{"negation on an integer custom field", []provider.Filter{{Field: "cf_rack_u", Operator: "n", Value: "3"}}, true},
		{"negation on a date custom field", []provider.Filter{{Field: "cf_since", Operator: "n", Value: "2026-01-02"}}, true},
		{"negated lookup on a select custom field", []provider.Filter{{Field: "cf_color", Operator: "nisw", Value: "acme"}}, true},
		{"regex on a multiselect custom field", []provider.Filter{{Field: "cf_colors", Operator: "iregex", Value: "^r"}}, true},
		{"exact match on a multiobject custom field", []provider.Filter{{Field: "cf_peers", Value: "3"}}, true},
		{"custom field the token can't list", []provider.Filter{{Field: "cf_hidden", Value: "x"}}, true},
		{"its negation too", []provider.Filter{{Field: "cf_hidden", Operator: "n", Value: "acme"}}, true},
		{"negation NetBox ignores, on a value no address holds", []provider.Filter{{Field: "cf_owner_ref", Operator: "n", Value: "nobody"}}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, c := scopeFake{}.start(t)
			if _, err := p.ResolveScope(context.Background(), tc.filters, []string{"ip"}, 10); err != nil {
				t.Fatalf("err = %v, want the scope listed", err)
			}
			if n := c.listings.Load(); n != 1 {
				t.Errorf("the listing ran %d times, want 1", n)
			}
			if asked := c.probes.Load() > 0; asked != tc.asked {
				t.Errorf("NetBox asked = %v, want %v", asked, tc.asked)
			}
		})
	}
}

// NetBox's answers are separate requests, not one snapshot: addresses created
// between them must not read as a filter applied, counted or by cursor.
func TestResolveScope_RowsAddedMeanwhileDontHideAnIgnoredFilter(t *testing.T) {
	for _, cursor := range []bool{false, true} {
		for _, f := range []provider.Filter{
			{Field: "tennant", Value: "acme"},
			{Field: "cf_flag", Operator: "n", Value: "true"},
		} {
			p, _ := scopeFake{drift: true, cursor: cursor}.start(t)
			if _, err := p.ResolveScope(context.Background(), []provider.Filter{f}, []string{"ip"}, 10); provider.Classify(err) == nil {
				t.Errorf("cursor %v, %s: err = %v, want an unknown-filter refusal", cursor, f.Field, err)
			}
		}
	}
}

// The lookups NetBox builds on a custom field have changed between versions:
// before 4.7.4 a boolean takes none, not even __empty, and before 4.4 the text
// lookups have no regex. NetBox is asked, so the version doesn't matter.
func TestResolveScope_AsksAnOlderNetBox(t *testing.T) {
	older := map[string]fakeFilter{}
	for k, v := range fakeNetBoxFilters {
		if k != "cf_flag__empty" && k != "cf_colors__iregex" {
			older[k] = v
		}
	}
	for _, tc := range []struct {
		filter provider.Filter
		param  string
	}{
		{provider.Filter{Field: "cf_flag", Operator: "empty"}, "cf_flag__empty"},
		{provider.Filter{Field: "cf_colors", Operator: "iregex", Value: "^r"}, "cf_colors__iregex"},
	} {
		p, _ := scopeFake{filters: older}.start(t)
		_, err := p.ResolveScope(context.Background(), []provider.Filter{tc.filter}, []string{"ip"}, 10)
		if u := provider.Classify(err); u == nil || u.Filter != tc.param {
			t.Errorf("err = %v, want %s refused", err, tc.param)
		}
	}
}

// Without a schema every filter is asked about, so a misspelled one is still
// refused; when NetBox can't answer either, the scope isn't listed: the
// filter can't be checked.
func TestResolveScope_AsksNetBoxWithoutASchema(t *testing.T) {
	for _, fake := range []scopeFake{
		{schemaStatus: http.StatusForbidden},
		{schema: `{"paths":{"/api/dcim/devices/":{"get":{"parameters":[{"name":"name","in":"query"}]}}}}`},
	} {
		p, _ := fake.start(t)
		_, err := p.ResolveScope(context.Background(), []provider.Filter{{Field: "tennant", Value: "acme"}}, []string{"ip"}, 10)
		if u := provider.Classify(err); u == nil || u.Filter != "tennant" {
			t.Errorf("err = %v, want tennant refused", err)
		}
		p, _ = fake.start(t)
		if _, err := p.ResolveScope(context.Background(), []provider.Filter{{Field: "parent", Value: "10.0.0.0/8"}}, []string{"ip"}, 10); err != nil {
			t.Errorf("err = %v, want parent listed", err)
		}
	}
	p, c := scopeFake{schemaStatus: http.StatusForbidden, probeStatus: http.StatusInternalServerError}.start(t)
	_, err := p.ResolveScope(context.Background(), []provider.Filter{{Field: "parent", Value: "10.0.0.0/8"}}, []string{"ip"}, 10)
	if u := provider.Classify(err); u == nil || u.Kind != provider.ErrorKindUncheckedFilter || u.Filter != "parent" {
		t.Fatalf("err = %v, want parent refused as unchecked", err)
	}
	if n := c.listings.Load(); n != 0 {
		t.Errorf("the listing ran %d times, want none", n)
	}
}

// A parameter that pages or shapes the response is never a filter. Given
// with no filter beside it, the scope would be the whole address table, so it
// is refused as not one, before anything is asked. Beside a filter, one that
// skips rows or strips what the scope reads is refused too, and the others
// are sent as they always were: ordering sorts, and the listing sets its own
// limit.
func TestResolveScope_RefusesAParameterThatIsntAFilter(t *testing.T) {
	parent := provider.Filter{Field: "parent", Value: "10.0.0.0/8"}
	for _, tc := range []struct {
		name    string
		filters []provider.Filter
		param   string // refused; "" for sent
	}{
		{"ordering alone", []provider.Filter{{Field: "ordering", Value: "address"}}, "ordering"},
		{"limit alone", []provider.Filter{{Field: "limit", Value: "5"}}, "limit"},
		{"ordering beside a filter", []provider.Filter{parent, {Field: "ordering", Value: "-address"}}, ""},
		{"limit beside a filter", []provider.Filter{parent, {Field: "limit", Value: "5"}}, ""},
		{"offset", []provider.Filter{parent, {Field: "offset", Value: "100"}}, "offset"},
		{"cursor start", []provider.Filter{parent, {Field: "start", Value: "0"}}, "start"},
		{"fields", []provider.Filter{parent, {Field: "fields", Value: "id"}}, "fields"},
		{"brief", []provider.Filter{{Field: "brief", Value: "true"}, parent}, "brief"},
		{"before a misspelled field", []provider.Filter{{Field: "tennant", Value: "acme"}, {Field: "omit", Value: "tenant"}}, "omit"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, c := scopeFake{}.start(t)
			_, err := p.ResolveScope(context.Background(), tc.filters, []string{"ip"}, 10)
			if tc.param == "" {
				if err != nil {
					t.Fatalf("err = %v, want the scope listed", err)
				}
				if sent, _ := c.sent.Load().(url.Values); !sent.Has(tc.filters[1].Field) {
					t.Errorf("sent %v, want %s with it", sent, tc.filters[1].Field)
				}
				return
			}
			u := provider.Classify(err)
			if u == nil || u.Kind != provider.ErrorKindNotAFilter || u.Filter != tc.param || u.ObjectType != "ipam/ip-addresses" {
				t.Fatalf("err = %v, want %q refused as not a filter", err, tc.param)
			}
			if n := c.listings.Load() + c.probes.Load(); n != 0 {
				t.Errorf("NetBox was asked %d times", n)
			}
		})
	}
}

// It is refused even when the schema can't be read, and without asking NetBox.
func TestResolveScope_RefusesAResponseParamWithoutASchema(t *testing.T) {
	p, c := scopeFake{schemaStatus: http.StatusForbidden}.start(t)
	_, err := p.ResolveScope(context.Background(), []provider.Filter{{Field: "ordering", Value: "address"}}, []string{"ip"}, 10)
	if u := provider.Classify(err); u == nil || u.Kind != provider.ErrorKindNotAFilter || u.Filter != "ordering" {
		t.Fatalf("err = %v, want ordering refused", err)
	}
	if n := c.listings.Load() + c.probes.Load(); n != 0 {
		t.Errorf("NetBox was asked %d times", n)
	}
}

// NetBox's answer is kept, so a rule refused on every evaluation asks once. A
// negation's answer is kept per value.
func TestResolveScope_KeepsNetBoxsAnswer(t *testing.T) {
	p, c := scopeFake{}.start(t)
	for range 3 {
		if _, err := p.ResolveScope(context.Background(), []provider.Filter{{Field: "tennant", Value: "acme"}}, []string{"ip"}, 10); provider.Classify(err) == nil {
			t.Fatalf("err = %v, want an unknown-filter refusal", err)
		}
	}
	if n := c.probes.Load(); n != 5 {
		t.Errorf("NetBox was asked %d times, want 5: four reads of the filter and one of every row, once", n)
	}
	before := c.probes.Load()
	for range 2 {
		_, _ = p.ResolveScope(context.Background(), []provider.Filter{{Field: "cf_owner_ref", Operator: "n", Value: "acme"}}, []string{"ip"}, 10)
	}
	if n := c.probes.Load() - before; n != 2 {
		t.Errorf("NetBox was asked %d times about the negation, want 2: its positive form, then both, once", n)
	}
}

// Rows added while a negation is asked about don't make one NetBox applies
// read as ignored, however few rows its value matches: it is asked beside its
// positive form, in one request.
func TestResolveScope_RowsAddedMeanwhileDontRefuseANegation(t *testing.T) {
	for _, cursor := range []bool{false, true} {
		for _, f := range []provider.Filter{
			{Field: "cf_rack_u", Operator: "n", Value: "3"},
			{Field: "cf_owner_", Operator: "n", Value: "acme"},
			{Field: "cf_color", Operator: "nisw", Value: "acme"},
		} {
			p, c := scopeFake{drift: true, cursor: cursor}.start(t)
			if _, err := p.ResolveScope(context.Background(), []provider.Filter{f}, []string{"ip"}, 10); err != nil {
				t.Errorf("cursor %v, %s__%s: err = %v, want the scope listed", cursor, f.Field, f.Operator, err)
			}
			if n := c.wholes.Load(); n != 0 {
				t.Errorf("cursor %v, %s__%s: the whole table was read %d times, want none", cursor, f.Field, f.Operator, n)
			}
		}
	}
}

// A filter NetBox applies answers a value no row holds with no rows, which
// settles it once rows are known to exist. That is kept, so the whole table
// is read once for every filter asked about meanwhile.
func TestQuery_ReadsTheWholeTableOnceForAWhile(t *testing.T) {
	p, c := scopeFake{}.start(t)
	for _, filters := range [][]provider.Filter{
		{{Field: "cf_owner_ref", Value: "acme"}},
		{{Field: "cf_hidden", Value: "acme"}, {Field: "cf_owner_", Value: "acme"}},
	} {
		if _, err := p.Query(context.Background(), provider.QuerySpec{ObjectType: "dcim/devices", Filters: filters}); err != nil {
			t.Fatalf("err = %v, want the listing to run", err)
		}
	}
	if n := c.wholes.Load(); n != 1 {
		t.Errorf("the whole table was read %d times, want once", n)
	}
}

// While the schema is still being read when the wait ends, a filter it would
// list is sent unchecked rather than asked about, so a cold start doesn't
// ask NetBox about every filter while it builds the schema. A cf_ filter,
// which the schema never lists, is asked about meanwhile. Once the schema is
// in, the next query is judged by it.
func TestQuery_SlowSchemaSendsNamedFiltersUnchecked(t *testing.T) {
	p, c := scopeFake{schemaDelay: 600 * time.Millisecond}.start(t)
	p.namesWaitOverride = 200 * time.Millisecond
	_, err := p.Query(context.Background(), provider.QuerySpec{ObjectType: "dcim/devices",
		Filters: []provider.Filter{{Field: "tennant", Value: "acme"}, {Field: "cf_owner_reff", Value: "acme"}}})
	if u := provider.Classify(err); u == nil || u.Filter != "cf_owner_reff" {
		t.Fatalf("err = %v, want cf_owner_reff refused", err)
	}
	if n := c.probes.Load(); n != 5 {
		t.Errorf("NetBox was asked %d times, want 5: about cf_owner_reff alone", n)
	}
	p.namesWaitOverride = 10 * time.Second
	_, err = p.Query(context.Background(), provider.QuerySpec{ObjectType: "dcim/devices",
		Filters: []provider.Filter{{Field: "tennant", Value: "acme"}}})
	if u := provider.Classify(err); u == nil || u.Filter != "tennant" {
		t.Fatalf("err = %v, want tennant refused once the schema is in", err)
	}
}

// Queries asking NetBox the same question together share one set of
// requests.
func TestQuery_AsksOnceForQueriesTogether(t *testing.T) {
	p, c := scopeFake{probeDelay: 50 * time.Millisecond}.start(t)
	var wg sync.WaitGroup
	for range 5 {
		wg.Go(func() {
			_, err := p.Query(context.Background(), provider.QuerySpec{ObjectType: "dcim/devices",
				Filters: []provider.Filter{{Field: "tennant", Value: "acme"}}})
			if u := provider.Classify(err); u == nil || u.Kind != provider.ErrorKindUnknownFilter {
				t.Errorf("err = %v, want an unknown-filter refusal", err)
			}
		})
	}
	wg.Wait()
	if n := c.probes.Load(); n != 5 {
		t.Errorf("NetBox was asked %d times, want 5: four reads of the filter and one of every row, once", n)
	}
}

// A NetBox too slow to answer within namesWait doesn't hold the query: the
// filter is sent unchecked. The question carries on, and the next query
// takes its answer.
func TestQuery_SlowNetBoxDoesntHoldTheQuery(t *testing.T) {
	p, c := scopeFake{probeDelay: 100 * time.Millisecond}.start(t)
	p.namesWaitOverride = 20 * time.Millisecond
	filters := []provider.Filter{{Field: "tennant", Value: "acme"}}
	if _, err := p.Query(context.Background(), provider.QuerySpec{ObjectType: "dcim/devices", Filters: filters}); err != nil {
		t.Fatalf("err = %v, want the listing to run unchecked", err)
	}
	if n := c.listings.Load(); n != 1 {
		t.Fatalf("the listing ran %d times, want once", n)
	}
	p.namesWaitOverride = 10 * time.Second
	_, err := p.Query(context.Background(), provider.QuerySpec{ObjectType: "dcim/devices", Filters: filters})
	if u := provider.Classify(err); u == nil || u.Kind != provider.ErrorKindUnknownFilter {
		t.Fatalf("err = %v, want the first query's question to refuse it", err)
	}
	if n := c.probes.Load(); n != 5 {
		t.Errorf("NetBox was asked %d times, want 5: the first query's question, once", n)
	}
}

// A scope waits for NetBox's answers past namesWait, to the query's deadline:
// on a NetBox slower than namesWait, cold, a filter it ignores is refused on
// the first evaluation instead of widening the scope to every address, and
// one it applies lists the scope. The schema is waited on as long.
func TestResolveScope_WaitsForASlowNetBox(t *testing.T) {
	slow, slowSchema := scopeFake{probeDelay: 50 * time.Millisecond}, scopeFake{schemaDelay: 300 * time.Millisecond}
	for _, tc := range []struct {
		name   string
		fake   scopeFake
		filter provider.Filter
		refuse string // the filter refused; "" for the scope listed
	}{
		{"misspelled field", slow, provider.Filter{Field: "tennant", Value: "acme"}, "tennant"},
		{"misspelled custom field", slow, provider.Filter{Field: "cf_owner_reff", Value: "acme"}, "cf_owner_reff"},
		{"misspelled field, the schema still being read", slowSchema, provider.Filter{Field: "tennant", Value: "acme"}, "tennant"},
		{"custom field", slow, provider.Filter{Field: "cf_owner_ref", Value: "acme"}, ""},
		{"declared field, the schema still being read", slowSchema, provider.Filter{Field: "parent", Value: "10.0.0.0/8"}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, c := tc.fake.start(t)
			p.namesWaitOverride = 10 * time.Millisecond
			_, err := p.ResolveScope(context.Background(), []provider.Filter{tc.filter}, []string{"ip"}, 10)
			if tc.refuse == "" {
				if err != nil {
					t.Fatalf("err = %v, want the scope listed", err)
				}
				if n := c.listings.Load(); n != 1 {
					t.Errorf("the listing ran %d times, want once", n)
				}
				return
			}
			if u := provider.Classify(err); u == nil || u.Kind != provider.ErrorKindUnknownFilter || u.Filter != tc.refuse {
				t.Fatalf("err = %v, want %s refused as unknown", err, tc.refuse)
			}
			if n := c.listings.Load(); n != 0 {
				t.Errorf("the listing ran %d times, want none", n)
			}
		})
	}
}

// A scope waits on a schema it has never read no longer than namesWait, not
// to its deadline: NetBox may take longer to build it than that (90 s for a
// demo NetBox 4.4's), and every named filter would go unchecked, a correct
// one too. Past namesWait each is asked about, as without a schema, and the
// read carries on for the next call.
func TestResolveScope_DoesntWaitOnASchemaNeverRead(t *testing.T) {
	p, c := scopeFake{schemaDelay: 2 * time.Second}.start(t)
	p.namesWaitOverride = 100 * time.Millisecond
	start := time.Now()
	if _, err := p.ResolveScope(context.Background(), []provider.Filter{{Field: "parent", Value: "10.0.0.0/8"}}, []string{"ip"}, 10); err != nil {
		t.Fatalf("err = %v, want parent listed", err)
	}
	_, err := p.ResolveScope(context.Background(), []provider.Filter{{Field: "tennant", Value: "acme"}}, []string{"ip"}, 10)
	if u := provider.Classify(err); u == nil || u.Kind != provider.ErrorKindUnknownFilter || u.Filter != "tennant" {
		t.Fatalf("err = %v, want tennant refused as unknown", err)
	}
	if took := time.Since(start); took > time.Second {
		t.Errorf("the scopes took %v, want them answered without the schema", took)
	}
	time.Sleep(2500 * time.Millisecond) // the read carries on to its end
	if n := c.schemaReads.Load(); n != 1 {
		t.Errorf("the schema was read %d times, want once, for the next call", n)
	}
}

// A scope whose filter NetBox hasn't answered for by the query's deadline
// isn't listed: it fails, naming the filter, rather than sending it
// unchecked. Without a deadline on the query, the datasource's request
// timeout is the deadline, as it bounds each answer. An answer landing after
// the refusal is kept for the next evaluation.
func TestResolveScope_RefusesAFilterNetBoxHasntAnsweredInTime(t *testing.T) {
	for _, tc := range []struct {
		name     string
		fake     scopeFake
		deadline time.Duration // on the query's context; 0 for none
		timeout  time.Duration // the datasource's request timeout; 0 for the default
		filter   string
	}{
		{"answers past the query's deadline", scopeFake{probeDelay: 200 * time.Millisecond}, 100 * time.Millisecond, 0, "tennant"},
		{"a custom field's answers past the deadline", scopeFake{probeDelay: 200 * time.Millisecond}, 100 * time.Millisecond, 0, "cf_owner_ref"},
		{"answers past the request timeout", scopeFake{probeDelay: 200 * time.Millisecond}, 0, 100 * time.Millisecond, "tennant"},
		{"a declared filter's answers, the schema unread", scopeFake{probeDelay: 200 * time.Millisecond, schemaDelay: 300 * time.Millisecond}, 100 * time.Millisecond, 0, "parent"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, c := tc.fake.start(t)
			p.requestTimeout = tc.timeout
			ctx := context.Background()
			if tc.deadline > 0 {
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, tc.deadline)
				defer cancel()
			}
			start := time.Now()
			_, err := p.ResolveScope(ctx, []provider.Filter{{Field: tc.filter, Value: "acme"}}, []string{"ip"}, 10)
			if u := provider.Classify(err); u == nil || u.Kind != provider.ErrorKindUncheckedFilter || u.Filter != tc.filter || u.ObjectType != "ipam/ip-addresses" {
				t.Fatalf("err = %v, want %s on ipam/ip-addresses refused as unchecked", err, tc.filter)
			}
			if took := time.Since(start); took > 250*time.Millisecond {
				t.Errorf("the refusal took %v, want it at the deadline", took)
			}
			if n := c.listings.Load(); n != 0 {
				t.Errorf("the listing ran %d times, want none", n)
			}
		})
	}

	p, c := scopeFake{probeDelay: 50 * time.Millisecond}.start(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	filters := []provider.Filter{{Field: "tennant", Value: "acme"}}
	if _, err := p.ResolveScope(ctx, filters, []string{"ip"}, 10); provider.Classify(err) == nil || provider.Classify(err).Kind != provider.ErrorKindUncheckedFilter {
		t.Fatalf("err = %v, want tennant refused as unchecked", err)
	}
	time.Sleep(500 * time.Millisecond) // the question carries on to its answer
	asked := c.probes.Load()
	_, err := p.ResolveScope(context.Background(), filters, []string{"ip"}, 10)
	if u := provider.Classify(err); u == nil || u.Kind != provider.ErrorKindUnknownFilter {
		t.Fatalf("err = %v, want the kept answer to refuse tennant", err)
	}
	if n := c.probes.Load(); n != asked {
		t.Errorf("NetBox was asked %d more times, want none: the answer was kept", n-asked)
	}
}

// A scope's check leaves the listing part of the query's deadline: an answer
// that lands in its last fifth is too late, rather than one that leaves the
// listing no time to run.
func TestResolveScope_LeavesTheListingPartOfTheDeadline(t *testing.T) {
	p, c := scopeFake{probeDelay: 450 * time.Millisecond}.start(t) // two requests: answered at 900ms
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	start := time.Now()
	_, err := p.ResolveScope(ctx, []provider.Filter{{Field: "cf_owner_ref", Value: "acme"}}, []string{"ip"}, 10)
	if u := provider.Classify(err); u == nil || u.Kind != provider.ErrorKindUncheckedFilter || u.Filter != "cf_owner_ref" {
		t.Fatalf("err = %v, want cf_owner_ref refused as unchecked", err)
	}
	if took := time.Since(start); took >= 900*time.Millisecond {
		t.Errorf("the refusal took %v, want it before NetBox answered", took)
	}
	if n := c.listings.Load(); n != 0 {
		t.Errorf("the listing ran %d times, want none", n)
	}
}

// A scope doesn't take an answer NetBox couldn't give, kept from a table
// query that ran out of time: it asks again, and waits for the answer.
func TestResolveScope_AsksAgainPastAnAnswerNetBoxCouldntGive(t *testing.T) {
	p, c := scopeFake{probeDelay: 100 * time.Millisecond}.start(t)
	p.requestTimeout = 150 * time.Millisecond
	filters := []provider.Filter{{Field: "tennant", Value: "acme"}}
	if _, err := p.Query(context.Background(), provider.QuerySpec{ObjectType: "ipam/ip-addresses", Filters: filters}); err != nil {
		t.Fatalf("err = %v, want the table query listed", err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		p.mu.Lock()
		kept := len(p.ignoredParams)
		p.mu.Unlock()
		if kept == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the table query's question kept no answer")
		}
		time.Sleep(10 * time.Millisecond)
	}
	asked := c.probes.Load()
	p.requestTimeout = 5 * time.Second
	_, err := p.ResolveScope(context.Background(), filters, []string{"ip"}, 10)
	if u := provider.Classify(err); u == nil || u.Kind != provider.ErrorKindUnknownFilter || u.Filter != "tennant" {
		t.Fatalf("err = %v, want tennant refused as unknown", err)
	}
	if n := c.probes.Load(); n == asked {
		t.Error("NetBox wasn't asked again, want the scope to ask past the kept answer")
	}
}

// NetBox builds __n as an exact match beside a case-blind filter (serial). A
// negation that drops some of the rows its positive form matches is sent:
// NetBox applies it, matching case. So is one whose value no row holds
// exactly, in that case: applied, it drops none of them, and every row is
// the right answer. One row is read to tell it from a __n NetBox ignores: a
// loose custom field (owner_ref) has none, whether its row holds the value in
// that case or not, and a misspelled field none either.
func TestResolveScope_NegationBesideACaseBlindFilter(t *testing.T) {
	for _, tc := range []struct {
		field, value string
		refused      bool
	}{
		{"serial", "acme", false},
		{"serial", "Acme", false},
		{"cf_owner_ref", "acme", true},
		{"cf_owner_ref", "Acme", true},
		{"seriall", "Acme", true},
	} {
		t.Run(tc.field+"__n="+tc.value, func(t *testing.T) {
			p, c := scopeFake{}.start(t)
			_, err := p.ResolveScope(context.Background(), []provider.Filter{{Field: tc.field, Operator: "n", Value: tc.value}}, []string{"ip"}, 10)
			u := provider.Classify(err)
			switch {
			case tc.refused && (u == nil || u.Filter != tc.field+"__n"):
				t.Errorf("err = %v, want it refused", err)
			case !tc.refused && err != nil:
				t.Errorf("err = %v, want the scope listed", err)
			}
			if n := c.listings.Load(); tc.refused == (n != 0) {
				t.Errorf("listings = %d", n)
			}
		})
	}
}

// A query waits on a cold schema once: a column spelt like a nested one
// (schemaProperties) and the filter check draw on one budget, so the check
// doesn't wait again on the schema read the column already waited for.
func TestQuery_WaitsOnAColdSchemaOnce(t *testing.T) {
	p, _ := scopeFake{schemaDelay: 3 * time.Second}.start(t)
	p.namesWaitOverride = 300 * time.Millisecond
	began := time.Now()
	_, err := p.Query(context.Background(), provider.QuerySpec{
		ObjectType: "dcim/devices", Fields: []string{"name", "tenant__name"},
		Filters: []provider.Filter{{Field: "status", Value: "active"}},
	})
	if err != nil {
		t.Fatalf("err = %v, want the listing to run", err)
	}
	if took := time.Since(began); took > time.Second {
		t.Errorf("the query took %v, want one wait for the schema", took)
	}
}

// NetBox fails a projection naming a relation it can't find (HTTP 500), as
// it may one naming a method filter (parent), which has no property. The row
// is read whole then, so a __n NetBox ignores on such a filter is still
// refused.
func TestResolveScope_NegationOfAFilterWithNoProperty(t *testing.T) {
	p, c := scopeFake{}.start(t)
	_, err := p.ResolveScope(context.Background(), []provider.Filter{{Field: "parent", Operator: "n", Value: "acme"}}, []string{"ip"}, 10)
	if u := provider.Classify(err); u == nil || u.Filter != "parent__n" {
		t.Errorf("err = %v, want parent__n refused", err)
	}
	if n := c.rowReads.Load(); n != 2 {
		t.Errorf("the row was read %d times, want twice: projected, then whole", n)
	}
}

// Another branch's schema read doesn't drop this branch's expired schema
// while the filter check could still judge by it: it stays a while past its
// expiry (schemaStaleKeep).
func TestSchemaRead_KeepsAnotherBranchsExpiredSchemaAWhile(t *testing.T) {
	p, _ := scopeFake{}.start(t)
	p.mu.Lock()
	p.schemaByBranch = map[string]schemaCacheEntry{
		"recent": {expiry: time.Now().Add(-time.Minute)},
		"old":    {expiry: time.Now().Add(-schemaStaleKeep - time.Minute)},
	}
	p.mu.Unlock()
	if _, err := p.schema(context.Background()); err != nil {
		t.Fatalf("err = %v, want the schema read", err)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if _, ok := p.schemaByBranch["recent"]; !ok {
		t.Error("a branch's schema expired a minute ago was dropped")
	}
	if _, ok := p.schemaByBranch["old"]; ok {
		t.Error("a branch's schema expired past schemaStaleKeep was kept")
	}
}

// When the schema expires, the expired one still says what the endpoint
// declares while it is read again, without waiting for that, or after that
// read failed: a filter NetBox ignores is still refused, and one it declares
// is still sent without asking.
func TestQuery_SchemaReadAgainStillJudges(t *testing.T) {
	for _, tc := range []struct {
		name string
		fake scopeFake
	}{
		{"slowly", scopeFake{refetchDelay: 600 * time.Millisecond}},
		{"and failing", scopeFake{refetchStatus: http.StatusInternalServerError}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, c := tc.fake.start(t)
			query := func(filter provider.Filter) error {
				_, err := p.Query(context.Background(), provider.QuerySpec{ObjectType: "dcim/devices", Filters: []provider.Filter{filter}})
				return err
			}
			if u := provider.Classify(query(provider.Filter{Field: "tennant", Value: "acme"})); u == nil {
				t.Fatal("tennant wasn't refused with the schema read")
			}
			p.mu.Lock()
			e := p.schemaByBranch[""]
			e.expiry = time.Now().Add(-time.Second)
			p.schemaByBranch[""] = e
			p.mu.Unlock()
			p.namesWaitOverride = 5 * time.Second
			asked := c.probes.Load()
			began := time.Now()
			if u := provider.Classify(query(provider.Filter{Field: "tennant", Value: "acme"})); u == nil || u.Filter != "tennant" {
				t.Errorf("tennant wasn't refused while the schema is read again")
			}
			for range 2 {
				if err := query(provider.Filter{Field: "tenant", Value: "acme"}); err != nil {
					t.Errorf("tenant: err = %v, want it sent", err)
				}
			}
			if n := c.probes.Load() - asked; n != 0 {
				t.Errorf("NetBox was asked %d times while the schema was read again, want none", n)
			}
			if took := time.Since(began); took > 400*time.Millisecond {
				t.Errorf("the queries took %v, want no wait for the schema read", took)
			}
		})
	}
}

// An answer NetBox couldn't give, a request failing, is kept a short while
// only (schemaRetryTTL), so a filter it ignores isn't sent unchecked for long
// after a failure. One it gave, or was too slow to give, is kept for
// cacheTTL: the reads that took too long aren't sent again each minute.
func TestQuery_KeepsAnAnswerNetBoxCouldntGiveBriefly(t *testing.T) {
	for _, tc := range []struct {
		name           string
		fake           scopeFake
		filter         string
		longer, within time.Duration
	}{
		{"failing", scopeFake{probeStatus: http.StatusInternalServerError}, "tennant", 0, schemaRetryTTL},
		{"too slow", scopeFake{probeDelay: 300 * time.Millisecond}, "tennant", schemaRetryTTL, cacheTTL},
		{"answering", scopeFake{}, "cf_owner_ref", schemaRetryTTL, cacheTTL},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, _ := tc.fake.start(t)
			p.requestTimeout = 100 * time.Millisecond
			if _, err := p.Query(context.Background(), provider.QuerySpec{ObjectType: "dcim/devices", Filters: []provider.Filter{{Field: tc.filter, Value: "acme"}}}); err != nil {
				t.Fatalf("err = %v, want the listing to run", err)
			}
			p.mu.Lock()
			defer p.mu.Unlock()
			if len(p.ignoredParams) != 1 {
				t.Fatalf("kept %d answers, want 1", len(p.ignoredParams))
			}
			for _, v := range p.ignoredParams {
				if left := time.Until(v.until); left <= tc.longer || left > tc.within {
					t.Errorf("kept for %v, want more than %v and at most %v", left, tc.longer, tc.within)
				}
			}
		})
	}
}

// A parameter is judged by the first row, by primary key, of each answer.
// One NetBox ignores answers every value with the first of every row; one it
// applies answers the value no row holds with no rows or another first row,
// and a boolean one answers true or false so. On a plugin's endpoint, a
// boolean one's answer to 1 or 0 says how it reads: as true or false, or
// dropped; one that fails leaves the reading open and is kept briefly
// (verdictUnknown). On NetBox's own, it reads as NetBox's do, unasked, and so
// does a filter whose true or false went unanswered. An answer changed
// meanwhile, every row's first or a plugin's true or false read again, says
// nothing of how it reads: it is ignored or boolean, and either way NetBox
// drops a value no boolean of its kind reads, so it reads as NetBox's code
// says, kept briefly (verdictUnknown).
func TestFirstRowVerdict(t *testing.T) {
	for _, tc := range []struct {
		name    string
		first   map[string]int // the first row's id by the value of flag; "" is every row, 0 none, -1 a failure
		then    map[string]int // the first row's id by the value of flag from its second read on
		want    verdict
		reading booleanReading
		core    bool // on an endpoint NetBox serves, not a plugin's
	}{
		{"applied, the value no row holds answers none", map[string]int{"": 1}, nil, verdictApplied, readsNoBoolean, false},
		{"applied, the value no row holds answers another row", map[string]int{"": 1, probeValue: 7, "true": 1, "false": 1}, nil, verdictApplied, readsNoBoolean, false},
		{"applied boolean, false starts later", map[string]int{"": 1, probeValue: 1, "true": 1, "false": 4, "0": 1}, nil, verdictBoolean, readsSelect, false},
		{"applied boolean, nothing false", map[string]int{"": 1, probeValue: 1, "true": 1, "0": 1}, nil, verdictBoolean, readsSelect, false},
		{"applied boolean, true starts later", map[string]int{"": 1, probeValue: 1, "true": 3, "false": 1, "1": 1}, nil, verdictBoolean, readsSelect, false},
		{"applied boolean reading 0 as false", map[string]int{"": 1, probeValue: 1, "true": 1, "false": 4, "0": 4}, nil, verdictBoolean, readsWidget, false},
		{"applied boolean reading 1 as true", map[string]int{"": 1, probeValue: 1, "true": 3, "1": 3}, nil, verdictBoolean, readsWidget, false},
		{"applied boolean, its reading unsettled", map[string]int{"": 1, probeValue: 1, "true": 1, "false": 4, "0": 7}, nil, verdictBoolean, readsEither, false},
		{"ignored", map[string]int{"": 1, probeValue: 1, "true": 1, "false": 1}, nil, verdictIgnored, readsNoBoolean, false},
		{"ignored, first row removed before every row's read", map[string]int{"": 2, probeValue: 1, "true": 2, "false": 2}, map[string]int{probeValue: 2}, verdictIgnored, readsNoBoolean, false},
		{"applied, the probe's row read again", map[string]int{"": 1, probeValue: 7}, map[string]int{probeValue: 7}, verdictApplied, readsNoBoolean, false},
		{"rows still changing when the probe is read again", map[string]int{"": 2, probeValue: 1}, map[string]int{probeValue: 3}, verdictUnknown, readsNoBoolean, false},
		{"applied boolean, its reading unanswered", map[string]int{"": 1, probeValue: 1, "true": 1, "false": 4, "0": -1}, nil, verdictUnknown, readsEither, false},
		{"ignored, first row removed meanwhile", map[string]int{"": 1, probeValue: 1, "true": 2, "false": 2, "1": 2}, map[string]int{"": 2}, verdictUnknown, readsEither, false},
		{"applied boolean, its true changed meanwhile", map[string]int{"": 1, probeValue: 1, "true": 3, "1": 1}, map[string]int{"true": 1}, verdictUnknown, readsEither, false},
		{"NetBox's own, first row removed meanwhile", map[string]int{"": 1, probeValue: 1, "true": 2, "false": 2}, map[string]int{"": 2}, verdictUnknown, readsSelect, true},
		{"no rows", map[string]int{}, nil, verdictOpen, readsNoBoolean, false},
		{"a plugin's boolean, true unanswered", map[string]int{"": 1, probeValue: 1, "true": -1}, nil, verdictUnknown, readsEither, false},
		{"NetBox's own boolean, read as NetBox's are, unasked", map[string]int{"": 1, probeValue: 1, "true": 1, "false": 4, "0": 4}, nil, verdictBoolean, readsSelect, true},
		{"NetBox's own boolean, true unanswered", map[string]int{"": 1, probeValue: 1, "true": -1}, nil, verdictUnknown, readsSelect, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var reads struct {
				sync.Mutex
				n map[string]int // by the value of flag
			}
			reads.n = map[string]int{}
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if !r.URL.Query().Has(startParam) {
					t.Errorf("request %s isn't by cursor", r.URL.RawQuery)
				}
				flag := r.URL.Query().Get("flag")
				id := tc.first[flag]
				reads.Lock()
				reads.n[flag]++
				if v, ok := tc.then[flag]; ok && reads.n[flag] > 1 {
					id = v
				}
				reads.Unlock()
				if id == -1 {
					w.WriteHeader(http.StatusInternalServerError)
					return
				}
				results := ""
				if id != 0 {
					results = fmt.Sprintf(`{"id":%d}`, id)
				}
				_, _ = fmt.Fprintf(w, `{"next":null,"results":[%s]}`, results)
			}))
			t.Cleanup(srv.Close)
			p := New(srv.URL, "test-token", &http.Client{Timeout: 5 * time.Second})
			objectType := "plugins/gear/widgets"
			if tc.core {
				objectType = "dcim/devices"
			}
			if got, reading := p.positiveVerdict(context.Background(), objectType, "flag", false); got != tc.want || reading != tc.reading {
				t.Errorf("verdict = %d reading %d, want %d reading %d", got, reading, tc.want, tc.reading)
			}
		})
	}
}

// A plugin's boolean whose reading NetBox was too slow to give is kept briefly
// (schemaRetryTTL), as a failed one is: unplaced, its filter takes 1 and 0,
// which NetBox's own booleans drop, so it is asked again soon rather than
// sent so for cacheTTL.
func TestAskIgnored_ABooleanReadingOutOfTimeIsKeptBriefly(t *testing.T) {
	first := map[string]int{"": 1, probeValue: 1, "true": 1, "false": 4, "0": 1}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		flag := r.URL.Query().Get("flag")
		if flag == "0" {
			select {
			case <-time.After(time.Second):
			case <-r.Context().Done():
				return
			}
		}
		_, _ = fmt.Fprintf(w, `{"next":null,"results":[{"id":%d}]}`, first[flag])
	}))
	t.Cleanup(srv.Close)
	p := New(srv.URL, "test-token", &http.Client{Timeout: 5 * time.Second})
	p.requestTimeout = 300 * time.Millisecond
	<-p.askIgnored(context.Background(), "plugins/gear/widgets", "flag", []string{"0"}).done
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.ignoredParams) != 1 {
		t.Fatalf("kept %d answers, want 1", len(p.ignoredParams))
	}
	for _, v := range p.ignoredParams {
		if v.reading != readsEither {
			t.Errorf("reading = %d, want it open", v.reading)
		}
		if left := time.Until(v.until); left > schemaRetryTTL {
			t.Errorf("kept for %v, want at most %v", left, schemaRetryTTL)
		}
	}
}

// A 400 is NetBox reading the filter only when it names the filter. One that
// names another parameter (brief, say) says nothing of it, so it isn't taken
// as NetBox applying it, and the filter is sent.
func TestPositiveVerdict_A400NamingAnotherParameter(t *testing.T) {
	for _, tc := range []struct {
		body string
		want verdict
	}{
		{`{"flag":["Select a valid choice."]}`, verdictApplied},
		{`{"brief":["Not a valid boolean."]}`, verdictUnknown},
		{`<html>Bad Request</html>`, verdictUnknown},
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(tc.body))
		}))
		p := New(srv.URL, "test-token", &http.Client{Timeout: 5 * time.Second})
		if got, _ := p.positiveVerdict(context.Background(), "dcim/devices", "flag", false); got != tc.want {
			t.Errorf("400 %s: verdict = %d, want %d", tc.body, got, tc.want)
		}
		srv.Close()
	}
}

// The check reads first rows from start=0, so NetBox 4.6 and later, paging
// by cursor, counts nothing for it, whether the data source pages its own
// listings by cursor or not: not a filter NetBox applies, a boolean among
// them, a negation, a __n beside a case-blind filter, nor one it ignores.
func TestQuery_TheCheckCountsNothing(t *testing.T) {
	for _, cursor := range []bool{false, true} {
		p, c := scopeFake{cursor: cursor}.start(t)
		_, err := p.Query(context.Background(), provider.QuerySpec{ObjectType: "dcim/devices", Filters: []provider.Filter{
			{Field: "cf_owner_ref", Value: "acme"}, {Field: "cf_flag", Value: "true"},
			{Field: "cf_rack_u", Operator: "n", Value: "3"}, {Field: "cf_color", Operator: "nisw", Value: "acme"},
			{Field: "serial", Operator: "n", Value: "Acme"},
		}})
		if err != nil {
			t.Fatalf("cursor %v: err = %v, want the listing to run", cursor, err)
		}
		for _, f := range []provider.Filter{{Field: "tennant", Value: "acme"}, {Field: "cf_owner_ref", Operator: "n", Value: "Acme"}} {
			_, err = p.Query(context.Background(), provider.QuerySpec{ObjectType: "dcim/devices", Filters: []provider.Filter{f}})
			if u := provider.Classify(err); u == nil || u.Filter != f.Field+map[string]string{"": "", "n": "__n"}[f.Operator] {
				t.Errorf("cursor %v: err = %v, want %s refused", cursor, err, f.Field)
			}
		}
		if n := c.counted.Load(); n != 0 {
			t.Errorf("cursor %v: NetBox counted %d of the check's reads, want none", cursor, n)
		}
	}
}

// NetBox before 4.6 ignores start, as any parameter it doesn't know, and
// answers counted, in its own order: the check judges by first rows all the
// same.
func TestQuery_AnOlderNetBoxIsJudgedAlike(t *testing.T) {
	for _, tc := range []struct {
		filter provider.Filter
		param  string // refused; "" for sent
	}{
		{provider.Filter{Field: "cf_owner_ref", Value: "acme"}, ""},
		{provider.Filter{Field: "cf_flag", Value: "true"}, ""},
		{provider.Filter{Field: "cf_rack_u", Operator: "n", Value: "3"}, ""},
		{provider.Filter{Field: "serial", Operator: "n", Value: "Acme"}, ""},
		{provider.Filter{Field: "tennant", Value: "acme"}, "tennant"},
		{provider.Filter{Field: "cf_flag", Operator: "n", Value: "true"}, "cf_flag__n"},
		{provider.Filter{Field: "cf_owner_ref", Operator: "n", Value: "Acme"}, "cf_owner_ref__n"},
	} {
		p, c := scopeFake{oldNetBox: true}.start(t)
		_, err := p.Query(context.Background(), provider.QuerySpec{ObjectType: "dcim/devices", Filters: []provider.Filter{tc.filter}})
		u := provider.Classify(err)
		switch {
		case tc.param == "" && err != nil:
			t.Errorf("%v: err = %v, want the listing to run", tc.filter, err)
		case tc.param != "" && (u == nil || u.Filter != tc.param):
			t.Errorf("%v: err = %v, want %s refused", tc.filter, err, tc.param)
		}
		if c.counted.Load() == 0 {
			t.Errorf("%v: nothing was counted, want an older NetBox to count", tc.filter)
		}
	}
}

// That nothing a negation names is held, or that there are no addresses at
// all, is true only until rows change, so it isn't kept: the next evaluation
// asks again, and refuses once the rows are there.
func TestResolveScope_AsksAgainWhileNothingIsHeld(t *testing.T) {
	p, c := scopeFake{}.start(t)
	for range 2 {
		if _, err := p.ResolveScope(context.Background(), []provider.Filter{{Field: "cf_owner_ref", Operator: "n", Value: "nobody"}}, []string{"ip"}, 10); err != nil {
			t.Fatalf("err = %v, want the scope listed", err)
		}
	}
	if n := c.probes.Load(); n != 2 {
		t.Errorf("NetBox was asked %d times, want 2: once per evaluation", n)
	}

	var empty atomic.Bool
	empty.Store(true)
	p, _ = scopeFake{empty: &empty}.start(t)
	f := []provider.Filter{{Field: "tennant", Value: "acme"}}
	if _, err := p.ResolveScope(context.Background(), f, []string{"ip"}, 10); err != nil {
		t.Fatalf("err = %v, want the empty scope listed", err)
	}
	empty.Store(false)
	if _, err := p.ResolveScope(context.Background(), f, []string{"ip"}, 10); provider.Classify(err) == nil {
		t.Fatalf("err = %v, want tennant refused once there are addresses", err)
	}
}

// A NetBox that can't answer leaves a scope's filter unchecked, and the scope
// isn't listed: NetBox is asked again on every evaluation. A table query lets
// the filter through on that answer, kept for schemaRetryTTL, so a NetBox
// failing to answer isn't asked on every query.
func TestResolveScope_RefusesWhenNetBoxCantSay(t *testing.T) {
	p, c := scopeFake{probeStatus: http.StatusInternalServerError}.start(t)
	filters := []provider.Filter{{Field: "tennant", Value: "acme"}}
	for range 2 {
		_, err := p.ResolveScope(context.Background(), filters, []string{"ip"}, 10)
		if u := provider.Classify(err); u == nil || u.Kind != provider.ErrorKindUncheckedFilter || u.Filter != "tennant" {
			t.Fatalf("err = %v, want tennant refused as unchecked", err)
		}
	}
	if n := c.listings.Load(); n != 0 {
		t.Errorf("the listing ran %d times, want none", n)
	}
	if n := c.probes.Load(); n != 2 {
		t.Errorf("NetBox was asked %d times, want 2: once per evaluation", n)
	}
	if _, err := p.Query(context.Background(), provider.QuerySpec{ObjectType: "ipam/ip-addresses", Filters: filters}); err != nil {
		t.Fatalf("err = %v, want the table query listed", err)
	}
	if n := c.probes.Load(); n != 2 {
		t.Errorf("NetBox was asked %d times, want 2: the table query takes the kept answer", n)
	}
	// The refusal carries the status NetBox failed the check with: raising
	// Timeout wouldn't help.
	for _, status := range []int{http.StatusBadRequest, http.StatusTooManyRequests, http.StatusInternalServerError} {
		p, _ := scopeFake{probeStatus: status}.start(t)
		_, err := p.ResolveScope(context.Background(), filters, []string{"ip"}, 10)
		if u := provider.Classify(err); u == nil || u.Kind != provider.ErrorKindUncheckedFilter || u.Status != status {
			t.Errorf("NetBox failing with %d: err = %v, want tennant refused as unchecked with that status", status, err)
		}
	}
}

// A scope NetBox couldn't be asked about fails as its listing would have: on
// NetBox out of reach, refusing the token, or without the branch or the
// endpoint, not as a filter left unchecked, whose advice (try again, raise
// Timeout) wouldn't help.
func TestResolveScope_SaysWhyNetBoxCouldntBeAsked(t *testing.T) {
	withFastRetries(t)
	srv := httptest.NewServer(http.NotFoundHandler())
	srv.Close()
	p := New(srv.URL, "test-token", &http.Client{Timeout: 5 * time.Second})
	filters := []provider.Filter{{Field: "cf_owner_ref", Value: "acme"}}
	_, err := p.ResolveScope(context.Background(), filters, []string{"ip"}, 10)
	if !errors.Is(err, syscall.ECONNREFUSED) || provider.Classify(err) != nil {
		t.Errorf("NetBox out of reach: err = %v, want the connection refused", err)
	}

	for _, tc := range []struct {
		name string
		fake scopeFake
		kind provider.ErrorKind
	}{
		{"the token refused", scopeFake{probeStatus: http.StatusForbidden}, provider.ErrorKindAuth},
		{"no such branch", scopeFake{probeStatus: http.StatusBadRequest, probeBody: `{"detail":"Invalid branch identifier"}`}, provider.ErrorKindInvalidBranch},
		{"no such endpoint", scopeFake{probeStatus: http.StatusNotFound}, provider.ErrorKindNotFound},
		{"not listable", scopeFake{probeStatus: http.StatusMethodNotAllowed}, provider.ErrorKindNotListable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, c := tc.fake.start(t)
			_, err := p.ResolveScope(context.Background(), filters, []string{"ip"}, 10)
			if u := provider.Classify(err); u == nil || u.Kind != tc.kind {
				t.Errorf("err = %v, want %s", err, tc.kind)
			}
			if n := c.listings.Load(); n != 0 {
				t.Errorf("the listing ran %d times, want none", n)
			}
		})
	}
}

// With no addresses at all an ignored filter widens nothing, so nothing is
// refused.
func TestResolveScope_EmptyTableRefusesNothing(t *testing.T) {
	var empty atomic.Bool
	empty.Store(true)
	p, _ := scopeFake{empty: &empty}.start(t)
	for _, f := range []provider.Filter{{Field: "tennant", Value: "acme"}, {Field: "tennant", Operator: "n", Value: "acme"}} {
		if _, err := p.ResolveScope(context.Background(), []provider.Filter{f}, []string{"ip"}, 10); err != nil {
			t.Errorf("err = %v, want the empty scope listed", err)
		}
	}
}

// Scope queries run on every rule evaluation. A schema NetBox fails to serve
// is remembered for a while, so each evaluation doesn't ask for the whole
// document again and wait for it.
func TestResolveScope_FailedSchemaReadIsNotRepeatedEachQuery(t *testing.T) {
	p, c := scopeFake{schemaStatus: http.StatusInternalServerError}.start(t)
	filters := []provider.Filter{{Field: "parent", Value: "10.0.0.0/8"}}
	if _, err := p.ResolveScope(context.Background(), filters, []string{"ip"}, 10); err != nil {
		t.Fatal(err)
	}
	first := c.schemaReads.Load()
	if first == 0 {
		t.Fatal("the first scope query didn't read the schema")
	}
	for range 3 {
		if _, err := p.ResolveScope(context.Background(), filters, []string{"ip"}, 10); err != nil {
			t.Fatal(err)
		}
	}
	if n := c.schemaReads.Load(); n != first {
		t.Errorf("the schema was read %d times over four queries, want %d (the first query's)", n, first)
	}
	if n := c.listings.Load(); n != 4 {
		t.Errorf("the listing ran %d times, want 4", n)
	}
}

// The failed schema read the scope check remembers is the scope check's: the
// editor and the other schema readers read it again, as they always have.
func TestResolveScope_FailedSchemaReadHoldsOffOnlyTheScopeCheck(t *testing.T) {
	p, c := scopeFake{schemaStatus: http.StatusInternalServerError}.start(t)
	if _, err := p.ResolveScope(context.Background(), []provider.Filter{{Field: "parent", Value: "10.0.0.0/8"}}, []string{"ip"}, 10); err != nil {
		t.Fatal(err)
	}
	first := c.schemaReads.Load()
	if _, err := p.schema(context.Background()); err == nil {
		t.Fatal("schema() = nil error, want the failed read")
	}
	if n := c.schemaReads.Load(); n == first {
		t.Errorf("schema() answered from the scope check's memory; the schema was read %d times, want more than %d", n, first)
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

// listingRun is one way a filter reaches a device listing: a table query, a
// count query or a topology.
type listingRun struct {
	name string
	run  func(p *Provider, filters []provider.Filter) error
}

var deviceListingRuns = []listingRun{
	{"table", func(p *Provider, filters []provider.Filter) error {
		_, err := p.Query(context.Background(), provider.QuerySpec{ObjectType: "dcim/devices", Filters: filters})
		return err
	}},
	{"count", func(p *Provider, filters []provider.Filter) error {
		_, err := p.Query(context.Background(), provider.QuerySpec{ObjectType: "dcim/devices", Filters: filters, CountOnly: true})
		return err
	}},
	{"topology", func(p *Provider, filters []provider.Filter) error {
		_, err := p.Topology(context.Background(), provider.TopologySpec{Filters: filters})
		return err
	}},
}

// A query or a topology refuses a filter NetBox would ignore as a scope does,
// before anything is listed: a panel, a variable or a count alert would take
// in every row, and a topology every device.
func TestQueryAndTopology_RefuseAFilterNetBoxWouldIgnore(t *testing.T) {
	for _, tc := range []struct {
		name    string
		filters []provider.Filter
		param   string
	}{
		{"misspelled field", []provider.Filter{{Field: "tennant", Value: "acme"}}, "tennant"},
		{"operator the field doesn't take", []provider.Filter{{Field: "tenant", Operator: "empty"}}, "tenant__empty"},
		{"misspelled custom field", []provider.Filter{{Field: "cf_owner_reff", Value: "x"}}, "cf_owner_reff"},
		{"negation of a misspelled field", []provider.Filter{{Field: "tennant", Operator: "n", Value: "acme"}}, "tennant__n"},
		{"negation of a custom field with filtering off", []provider.Filter{{Field: "cf_muted", Operator: "n", Value: "alice"}}, "cf_muted__n"},
		{"negation of a custom field holding empty text", []provider.Filter{{Field: "cf_blob", Operator: "n", Value: "alice"}}, "cf_blob__n"},
	} {
		for _, r := range deviceListingRuns {
			t.Run(tc.name+"/"+r.name, func(t *testing.T) {
				p, c := scopeFake{}.start(t)
				err := r.run(p, tc.filters)
				u := provider.Classify(err)
				if u == nil || u.Kind != provider.ErrorKindUnknownFilter {
					t.Fatalf("err = %v, want an unknown-filter refusal", err)
				}
				if u.Filter != tc.param || u.ObjectType != "dcim/devices" {
					t.Errorf("refused %q on %q, want %q on dcim/devices", u.Filter, u.ObjectType, tc.param)
				}
				if n := c.listings.Load(); n != 0 {
					t.Errorf("the listing ran %d times, want none", n)
				}
			})
		}
	}
}

// A query or a topology sends a filter NetBox applies, whether the schema
// declares it or NetBox answers for it, as it is.
func TestQueryAndTopology_SendFiltersNetBoxApplies(t *testing.T) {
	filters := []provider.Filter{{Field: "tenant", Value: "acme"}, {Field: "cf_owner_ref", Value: "x"}}
	for _, r := range deviceListingRuns {
		t.Run(r.name, func(t *testing.T) {
			p, c := scopeFake{}.start(t)
			if err := r.run(p, filters); err != nil {
				t.Fatalf("err = %v, want the listing to run", err)
			}
			if n := c.listings.Load(); n != 1 {
				t.Fatalf("the listing ran %d times, want once", n)
			}
			sent, _ := c.sent.Load().(url.Values)
			if sent.Get("tenant") != "acme" || sent.Get("cf_owner_ref") != "x" {
				t.Errorf("listing sent %v, want tenant=acme and cf_owner_ref=x", sent)
			}
		})
	}
}

// A query doesn't judge a parameter that shapes the response, as a scope
// refuses it: NetBox applies it, and Query yields its own exclude to a
// caller's. So it is sent without asking NetBox, schema or not.
func TestQuery_SendsAResponseParamUnjudged(t *testing.T) {
	p, c := scopeFake{schemaStatus: http.StatusForbidden}.start(t)
	_, err := p.Query(context.Background(), provider.QuerySpec{ObjectType: "dcim/devices",
		Filters: []provider.Filter{{Field: "exclude", Value: "config_context"}}})
	if err != nil {
		t.Fatalf("err = %v, want the listing to run", err)
	}
	if n := c.probes.Load(); n != 0 {
		t.Errorf("NetBox was asked about it %d times, want none", n)
	}
	if sent, _ := c.sent.Load().(url.Values); sent.Get("exclude") != "config_context" {
		t.Errorf("listing sent %v, want exclude=config_context", sent)
	}
}

// A query's schema reads and its filter check wait one namesWait together:
// after a column spelt like a nested one has waited it out on a cold schema,
// the check doesn't wait again on a slow answer about a custom field. The
// field is sent unchecked, as past any wait.
func TestQuery_TheCheckWaitsWithinTheQuerysSchemaBudget(t *testing.T) {
	p, _ := scopeFake{schemaDelay: 2 * time.Second, probeDelay: 2 * time.Second}.start(t)
	p.namesWaitOverride = 500 * time.Millisecond
	began := time.Now()
	_, err := p.Query(context.Background(), provider.QuerySpec{
		ObjectType: "dcim/devices", Fields: []string{"name", "tenant__name"},
		Filters: []provider.Filter{{Field: "cf_owner_ref", Value: "acme"}},
	})
	if err != nil {
		t.Fatalf("err = %v, want the listing to run", err)
	}
	if took := time.Since(began); took > 800*time.Millisecond {
		t.Errorf("the query took %v, want one namesWait for the schema and the check together", took)
	}
}

// A schema expired past schemaStaleKeep no longer says what the endpoint
// declares, even while it can't be read again: a parameter it listed that
// NetBox has since stopped applying is asked about, and refused.
func TestQuery_ASchemaExpiredLongAgoIsntTrusted(t *testing.T) {
	p, _ := scopeFake{schemaStatus: http.StatusInternalServerError}.start(t)
	declareFilters(p, "dcim/devices", "tennant")
	p.mu.Lock()
	e := p.schemaByBranch[""]
	e.expiry = time.Now().Add(-schemaStaleKeep - time.Minute)
	p.schemaByBranch[""] = e
	p.mu.Unlock()
	// The first query finds the schema unreadable, the second judges while
	// that failure is kept.
	for i := range 2 {
		_, err := p.Query(context.Background(), provider.QuerySpec{ObjectType: "dcim/devices",
			Filters: []provider.Filter{{Field: "tennant", Value: "acme"}}})
		if u := provider.Classify(err); u == nil || u.Filter != "tennant" {
			t.Fatalf("query %d: err = %v, want tennant refused", i+1, err)
		}
	}
}

// A schema read that runs out of its own time has failed, though the query
// could still wait: its filters are asked about, as after any failed read,
// rather than sent unchecked as while a read is still going.
func TestQuery_ASchemaReadOutOfItsOwnTimeHasFailed(t *testing.T) {
	p, _ := scopeFake{schemaDelay: time.Second}.start(t)
	p.requestTimeout = 200 * time.Millisecond
	_, err := p.Query(context.Background(), provider.QuerySpec{ObjectType: "dcim/devices",
		Filters: []provider.Filter{{Field: "tennant", Value: "acme"}}})
	if u := provider.Classify(err); u == nil || u.Filter != "tennant" {
		t.Fatalf("err = %v, want tennant refused", err)
	}
}

// A negation of a parameter that pages or shapes the answer (ordering__n) is
// one NetBox doesn't build: it ignores it and answers every row. It is
// refused without asking. NetBox 4.6 and later refuses its positive form
// beside the cursor the check reads by, which would leave it unjudged.
func TestCheck_RefusesANegatedResponseParam(t *testing.T) {
	for _, old := range []bool{false, true} {
		p, c := scopeFake{oldNetBox: old}.start(t)
		filters := []provider.Filter{{Field: "ordering", Operator: "n", Value: "address"}}
		_, err := p.ResolveScope(context.Background(), filters, []string{"ip"}, 10)
		if u := provider.Classify(err); u == nil || u.Kind != provider.ErrorKindUnknownFilter || u.Filter != "ordering__n" {
			t.Errorf("NetBox before 4.6 %v, scope: err = %v, want ordering__n refused", old, err)
		}
		_, err = p.Query(context.Background(), provider.QuerySpec{ObjectType: "dcim/devices", Filters: filters})
		if u := provider.Classify(err); u == nil || u.Filter != "ordering__n" {
			t.Errorf("NetBox before 4.6 %v, query: err = %v, want ordering__n refused", old, err)
		}
		if n := c.listings.Load(); n != 0 {
			t.Errorf("NetBox before 4.6 %v: the listing ran %d times, want none", old, n)
		}
	}
}

// An object type spelt with slashes reaches the endpoint the schema lists
// without them, and is checked as that one: ordering__n is refused unasked,
// as for dcim/devices, not asked about and sent.
func TestQuery_AnObjectTypeWithSlashesIsCheckedAsWithout(t *testing.T) {
	for _, objectType := range []string{"dcim/devices/", "/dcim/devices"} {
		p, c := scopeFake{}.start(t)
		_, err := p.Query(context.Background(), provider.QuerySpec{ObjectType: objectType,
			Filters: []provider.Filter{{Field: "ordering", Operator: "n", Value: "name"}}})
		if u := provider.Classify(err); u == nil || u.Filter != "ordering__n" {
			t.Errorf("%s: err = %v, want ordering__n refused", objectType, err)
		}
		if n := c.listings.Load(); n != 0 {
			t.Errorf("%s: the listing ran %d times, want none", objectType, n)
		}
		if n := c.probes.Load(); n != 0 {
			t.Errorf("%s: NetBox was asked %d times, want none", objectType, n)
		}
	}
}

// A boolean filter drops a value it can't read, and the filter with it:
// NetBox answers every row. Its own read true and false, True and False, and
// 2 and 3 for them (Django's NullBooleanSelect), but not 1, 0 or a typo. Of
// several values, or rows on one key, NetBox reads the last. A filter the
// schema types boolean is judged unasked; NetBox is asked whether one it
// doesn't list is boolean. A query is refused as a scope is.
func TestCheck_RefusesAValueABooleanFilterCantRead(t *testing.T) {
	for _, tc := range []struct {
		name    string
		filters []provider.Filter
		key     string
		asked   bool
	}{
		{"boolean custom field, a typo", []provider.Filter{{Field: "cf_flag", Value: "treu"}}, "cf_flag", true},
		{"boolean custom field, 1", []provider.Filter{{Field: "cf_flag", Value: "1"}}, "cf_flag", true},
		{"boolean filter the schema doesn't list", []provider.Filter{{Field: "assigned", Value: "yes"}}, "assigned", true},
		{"a value it can't read beside one it can", []provider.Filter{{Field: "assigned", Value: "true,treu"}}, "assigned", true},
		{"true and false, of which NetBox reads the last", []provider.Filter{{Field: "cf_flag", Value: "true,false"}}, "cf_flag", true},
		{"true and false in two rows", []provider.Filter{{Field: "assigned", Value: "true"}, {Field: "assigned", Value: "false"}}, "assigned", true},
		{"boolean filter the schema doesn't list, 1", []provider.Filter{{Field: "assigned", Value: "1"}}, "assigned", true},
		{"boolean the schema lists, a value no boolean reads", []provider.Filter{{Field: "status__empty", Value: "yes"}}, "status__empty", false},
		{"boolean the schema lists, 0", []provider.Filter{{Field: "status__empty", Value: "0"}}, "status__empty", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, c := scopeFake{}.start(t)
			_, err := p.ResolveScope(context.Background(), tc.filters, []string{"ip"}, 10)
			if u := provider.Classify(err); u == nil || u.Kind != provider.ErrorKindNotABoolean || u.Filter != tc.key || u.ObjectType != "ipam/ip-addresses" {
				t.Fatalf("scope: err = %v, want %s refused as not a boolean", err, tc.key)
			}
			if asked := c.probes.Load() > 0; asked != tc.asked {
				t.Errorf("NetBox asked %v, want %v", asked, tc.asked)
			}
			_, err = p.Query(context.Background(), provider.QuerySpec{ObjectType: "dcim/devices", Filters: tc.filters})
			if u := provider.Classify(err); u == nil || u.Kind != provider.ErrorKindNotABoolean || u.Filter != tc.key {
				t.Errorf("query: err = %v, want %s refused as not a boolean", err, tc.key)
			}
			if n := c.listings.Load(); n != 0 {
				t.Errorf("the listing ran %d times, want none", n)
			}
		})
	}
}

// The refusal is of the value, not the filter: the same filter is sent with
// a value NetBox reads, or several that mean the same, on the answers
// already kept. (A custom field's, applied, a scope asks about again:
// recheck.)
func TestCheck_ABooleanRefusalIsOfTheValue(t *testing.T) {
	p, c := scopeFake{}.start(t)
	_, err := p.ResolveScope(context.Background(), []provider.Filter{{Field: "assigned", Value: "treu"}}, []string{"ip"}, 10)
	if u := provider.Classify(err); u == nil || u.Kind != provider.ErrorKindNotABoolean {
		t.Fatalf("err = %v, want assigned refused as not a boolean", err)
	}
	asked := c.probes.Load()
	values := []string{"true", "True", "false", "False", "2", "3", "true,True,2"}
	for _, v := range values {
		if _, err := p.ResolveScope(context.Background(), []provider.Filter{{Field: "assigned", Value: v}}, []string{"ip"}, 10); err != nil {
			t.Errorf("%s: err = %v, want the scope listed", v, err)
		}
	}
	if n := c.probes.Load() - asked; n != 0 {
		t.Errorf("NetBox was asked %d more times, want the kept answer", n)
	}
	if n := c.listings.Load(); n != int32(len(values)) {
		t.Errorf("the listing ran %d times, want %d", n, len(values))
	}
}

// A filter whose check couldn't finish once the probe answered every row is
// ignored or boolean, and NetBox drops a value no boolean of its kind reads
// either way: it is refused as a filter NetBox would ignore with that value,
// not claimed boolean. One true or false is sent: the answers can't say.
func TestCheck_AFilterNetBoxMayIgnoreIsRefusedAsSuch(t *testing.T) {
	p, _ := scopeFake{failTrue: true}.start(t)
	_, err := p.Query(context.Background(), provider.QuerySpec{ObjectType: "dcim/devices",
		Filters: []provider.Filter{{Field: "stauts", Value: "active"}}})
	if u := provider.Classify(err); u == nil || u.Kind != provider.ErrorKindIgnoredValue || u.Filter != "stauts" {
		t.Fatalf("err = %v, want stauts refused as ignored with that value", err)
	}
	if _, err := p.Query(context.Background(), provider.QuerySpec{ObjectType: "dcim/devices",
		Filters: []provider.Filter{{Field: "stauts", Value: "false"}}}); err != nil {
		t.Errorf("stauts=false: err = %v, want it sent", err)
	}
	// A scope refuses the value as NetBox would ignore it too, not as
	// unchecked: no answer would change that. One it would read is unchecked.
	_, err = p.ResolveScope(context.Background(), []provider.Filter{{Field: "stauts", Value: "active"}}, []string{"ip"}, 10)
	if u := provider.Classify(err); u == nil || u.Kind != provider.ErrorKindIgnoredValue || u.Filter != "stauts" {
		t.Errorf("scope stauts=active: err = %v, want it refused as ignored with that value", err)
	}
	_, err = p.ResolveScope(context.Background(), []provider.Filter{{Field: "stauts", Value: "false"}}, []string{"ip"}, 10)
	if u := provider.Classify(err); u == nil || u.Kind != provider.ErrorKindUncheckedFilter || u.Filter != "stauts" {
		t.Errorf("scope stauts=false: err = %v, want it refused as unchecked", err)
	}
}

// A plugin's own boolean may read as django-filter's REST framework one does
// (BooleanWidget): 1 and 0 in any case, but not 2 or 3. NetBox is asked how
// it reads, and it is judged so; one that reads as NetBox's own is judged as
// they are. A custom field on a plugin's model is NetBox's.
func TestCheck_APluginsBooleanIsJudgedAsItReads(t *testing.T) {
	p, _ := scopeFake{}.start(t)
	query := func(field, value string) error {
		_, err := p.Query(context.Background(), provider.QuerySpec{ObjectType: "plugins/gear/widgets",
			Filters: []provider.Filter{{Field: field, Value: value}}})
		return err
	}
	for _, v := range []string{"1", "0", "TRUE", "False", "1,true"} {
		if err := query("reachable", v); err != nil {
			t.Errorf("reachable=%s: err = %v, want it sent", v, err)
		}
	}
	for _, tc := range []struct{ field, value string }{
		{"reachable", "2"}, {"reachable", "treu"}, {"reachable", "1,0"}, {"assigned", "1"}, {"cf_flag", "0"},
	} {
		if u := provider.Classify(query(tc.field, tc.value)); u == nil || u.Kind != provider.ErrorKindNotABoolean || u.Filter != tc.field {
			t.Errorf("%s=%s: err = %v, want it refused as not a boolean", tc.field, tc.value, u)
		}
	}
}

// On a filter the schema types boolean, on NetBox's own endpoint, values are
// judged as NetBox's own booleans read them, without asking.
func TestCheck_ABooleanTheSchemaListsIsJudgedUnasked(t *testing.T) {
	p, c := scopeFake{}.start(t)
	for _, v := range []string{"true", "False", "2"} {
		if _, err := p.ResolveScope(context.Background(), []provider.Filter{{Field: "status__empty", Value: v}}, []string{"ip"}, 10); err != nil {
			t.Errorf("status__empty=%s: err = %v, want the scope listed", v, err)
		}
	}
	_, err := p.ResolveScope(context.Background(), []provider.Filter{{Field: "status__empty", Value: "1"}}, []string{"ip"}, 10)
	if u := provider.Classify(err); u == nil || u.Kind != provider.ErrorKindNotABoolean {
		t.Errorf("status__empty=1: err = %v, want it refused as not a boolean", err)
	}
	if n := c.probes.Load(); n != 0 {
		t.Errorf("NetBox was asked %d times, want none", n)
	}
}

// Without a schema listing the endpoint, a negation of a response parameter
// isn't refused unasked: a model may have a filter of that name (Query yields
// fields to one). It is asked about as any other, and NetBox 4.6 and later
// can't say, so a table query sends it, and a scope refuses it as unchecked.
func TestCheck_ANegatedResponseParamWithoutASchemaIsAsked(t *testing.T) {
	filters := []provider.Filter{{Field: "ordering", Operator: "n", Value: "address"}}
	p, c := scopeFake{schemaStatus: http.StatusInternalServerError}.start(t)
	if _, err := p.Query(context.Background(), provider.QuerySpec{ObjectType: "ipam/ip-addresses", Filters: filters}); err != nil {
		t.Fatalf("err = %v, want ordering__n sent", err)
	}
	if n := c.probes.Load(); n == 0 {
		t.Error("NetBox wasn't asked")
	}
	p, _ = scopeFake{schemaStatus: http.StatusInternalServerError}.start(t)
	_, err := p.ResolveScope(context.Background(), filters, []string{"ip"}, 10)
	if u := provider.Classify(err); u == nil || u.Kind != provider.ErrorKindUncheckedFilter || u.Filter != "ordering__n" {
		t.Fatalf("err = %v, want ordering__n refused as unchecked", err)
	}
}

// A row whose boolean turns between NetBox's answers to true and to false is
// the first row of both, as a filter NetBox ignores answers. true is read
// again before a refusal, and the row no longer matches it: the filter is
// sent.
func TestPositiveVerdict_ARowTurnedBetweenReads(t *testing.T) {
	p, c := scopeFake{flip: true}.start(t)
	_, err := p.Query(context.Background(), provider.QuerySpec{ObjectType: "dcim/devices",
		Filters: []provider.Filter{{Field: "cf_flag", Value: "true"}}})
	if err != nil {
		t.Fatalf("err = %v, want cf_flag sent", err)
	}
	if n := c.listings.Load(); n != 1 {
		t.Errorf("the listing ran %d times, want once", n)
	}
}

// A negation sent with a value its positive form refuses can't be judged by
// the rows that form matches. NetBox builds a negation from the same filter,
// so one it applies refuses the value too, naming it, and one that answers is
// one it ignores. cf__legacy validates its values and has no negation;
// cf_rack_u__n is one NetBox applies.
func TestResolveScope_ANegationWithAValueItsFilterRefuses(t *testing.T) {
	p, c := scopeFake{}.start(t)
	_, err := p.ResolveScope(context.Background(),
		[]provider.Filter{{Field: "cf__legacy", Operator: "n", Value: "true"}}, []string{"ip"}, 10)
	if u := provider.Classify(err); u == nil || u.Filter != "cf__legacy__n" {
		t.Fatalf("err = %v, want cf__legacy__n refused", err)
	}
	if n := c.listings.Load(); n != 0 {
		t.Errorf("the listing ran %d times, want none", n)
	}

	p, _ = scopeFake{}.start(t)
	if _, err := p.ResolveScope(context.Background(),
		[]provider.Filter{{Field: "cf_rack_u", Operator: "n", Value: "true"}}, []string{"ip"}, 10); err != nil {
		t.Errorf("err = %v, want cf_rack_u__n sent: NetBox reads it", err)
	}
}

// A custom-field filter is asked about before a nested column waits on the
// schema, so a quick answer refuses a misspelled one even while a cold schema
// read holds the rest of the query's wait.
func TestQuery_ACustomFieldIsAskedBeforeTheSchemaIsWaitedOn(t *testing.T) {
	p, c := scopeFake{schemaDelay: 2 * time.Second}.start(t)
	p.namesWaitOverride = 500 * time.Millisecond
	_, err := p.Query(context.Background(), provider.QuerySpec{
		ObjectType: "dcim/devices", Fields: []string{"name", "tenant__name"},
		Filters: []provider.Filter{{Field: "cf_owner_reff", Value: "acme"}},
	})
	if u := provider.Classify(err); u == nil || u.Filter != "cf_owner_reff" {
		t.Fatalf("err = %v, want cf_owner_reff refused", err)
	}
	if n := c.listings.Load(); n != 0 {
		t.Errorf("the listing ran %d times, want none", n)
	}
}

// scriptedRows answers each request by its query, less the paging
// parameters (brief, start, limit, offset): the next of script's answers to
// it, the last one repeated. An answer is a row as JSON, "" for none.
func scriptedRows(t *testing.T, script map[string][]string) *Provider {
	t.Helper()
	var mu sync.Mutex
	reads := map[string]int{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		for _, k := range []string{"brief", startParam, "limit", "offset"} {
			q.Del(k)
		}
		key := q.Encode()
		answers, ok := script[key]
		if !ok {
			t.Errorf("unscripted request %s", key)
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		mu.Lock()
		n := reads[key]
		reads[key]++
		mu.Unlock()
		_, _ = fmt.Fprintf(w, `{"next":null,"results":[%s]}`, answers[min(n, len(answers)-1)])
	}))
	t.Cleanup(srv.Close)
	return New(srv.URL, "test-token", &http.Client{Timeout: 5 * time.Second})
}

// Rows removed between a negation's reads, or added where an older NetBox
// answers them first, part its answers as NetBox applying it would. The
// reads such a difference rests on are read again: one that changed says the
// rows did, and the answer isn't taken as NetBox's. serial is case-blind, so
// its __n is read for the text the row it kept holds (exactNegationVerdict).
func TestNegationVerdict_RowsChangedBetweenReads(t *testing.T) {
	for _, tc := range []struct {
		name, key, positive string
		values              []string
		script              map[string][]string
		want                verdict
	}{
		{"ignored, the first row removed between the two reads", "cf_color__nisw", "cf_color__isw", []string{"re"}, map[string][]string{
			"cf_color__isw=re":                   {`{"id":1}`, `{"id":2}`},
			"cf_color__isw=re&cf_color__nisw=re": {`{"id":2}`},
		}, verdictIgnored},
		{"ignored, the only row removed between the two reads", "cf_color__nisw", "cf_color__isw", []string{"re"}, map[string][]string{
			"cf_color__isw=re":                   {`{"id":1}`, ``},
			"cf_color__isw=re&cf_color__nisw=re": {``},
		}, verdictOpen},
		{"applied, its row read again", "cf_color__nisw", "cf_color__isw", []string{"re"}, map[string][]string{
			"cf_color__isw=re":                   {`{"id":1}`},
			"cf_color__isw=re&cf_color__nisw=re": {`{"id":3}`},
		}, verdictApplied},
		{"the kept row removed before its text is read", "serial__n", "serial", []string{"Acme"}, map[string][]string{
			"serial=Acme":                    {`{"id":1}`},
			"serial=Acme&serial__n=Acme":     {`{"id":1}`},
			"fields=id%2Cserial&serial=Acme": {`{"id":2,"serial":"Acme"}`},
		}, verdictUnknown},
		{"the kept row removed before the negation is sent its text", "serial__n", "serial", []string{"Acme"}, map[string][]string{
			"serial=Acme":                    {`{"id":1}`},
			"serial=Acme&serial__n=Acme":     {`{"id":1}`},
			"fields=id%2Cserial&serial=Acme": {`{"id":1,"serial":"ACME"}`},
			"serial=ACME&serial__n=ACME":     {`{"id":2}`},
			"serial=ACME":                    {`{"id":2}`},
		}, verdictUnknown},
		{"applied beside a case-blind filter, its row read again", "serial__n", "serial", []string{"Acme"}, map[string][]string{
			"serial=Acme":                    {`{"id":1}`},
			"serial=Acme&serial__n=Acme":     {`{"id":1}`},
			"fields=id%2Cserial&serial=Acme": {`{"id":1,"serial":"ACME"}`},
			"serial=ACME&serial__n=ACME":     {``},
			"serial=ACME":                    {`{"id":1}`},
		}, verdictApplied},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := scriptedRows(t, tc.script)
			if got := p.negationVerdict(context.Background(), "dcim/devices", tc.key, tc.positive, tc.values); got != tc.want {
				t.Errorf("verdict = %d, want %d", got, tc.want)
			}
		})
	}
}

// "is empty" and "has any value" on one field are sent as one __empty
// parameter, the last row's (buildFilterValues), as NetBox would read only
// the last. Two that disagree are refused as several values that disagree,
// rather than running the second alone; two that agree are sent.
func TestCheck_AnEmptyAndAHasAnyValueOnOneFieldAreRefused(t *testing.T) {
	p, c := scopeFake{}.start(t)
	_, err := p.Query(context.Background(), provider.QuerySpec{ObjectType: "dcim/devices",
		Filters: []provider.Filter{{Field: "status", Operator: "empty"}, {Field: "status", Operator: "nempty"}}})
	if u := provider.Classify(err); u == nil || u.Kind != provider.ErrorKindNotABoolean || u.Filter != "status__empty" {
		t.Fatalf("err = %v, want status__empty refused as not one true or false", err)
	}
	if n := c.listings.Load(); n != 0 {
		t.Errorf("the listing ran %d times, want none", n)
	}
	if _, err := p.Query(context.Background(), provider.QuerySpec{ObjectType: "dcim/devices",
		Filters: []provider.Filter{{Field: "status", Operator: "empty"}, {Field: "status", Operator: "empty"}}}); err != nil {
		t.Errorf("two \"is empty\" rows: err = %v, want them sent", err)
	}

	// The pair needs no answer to be refused: one on a custom field is refused
	// while NetBox can't say how it reads, unasked.
	p, c = scopeFake{probeStatus: http.StatusInternalServerError}.start(t)
	_, err = p.Query(context.Background(), provider.QuerySpec{ObjectType: "dcim/devices",
		Filters: []provider.Filter{{Field: "cf_owner_ref", Operator: "nempty"}, {Field: "cf_owner_ref", Operator: "empty"}}})
	if u := provider.Classify(err); u == nil || u.Kind != provider.ErrorKindNotABoolean || u.Filter != "cf_owner_ref__empty" {
		t.Fatalf("custom field: err = %v, want cf_owner_ref__empty refused as not one true or false", err)
	}
	if n := c.listings.Load() + c.probes.Load(); n != 0 {
		t.Errorf("custom field: %d listings and requests, want none", n)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if n := len(p.filterFlights) + len(p.ignoredParams); n != 0 {
		t.Errorf("custom field: %d questions put to NetBox, want none", n)
	}
}

// A schema that types a boolean filter as OpenAPI 3.1 does a nullable one,
// ["boolean","null"], declares a boolean filter: its value is judged as one,
// unasked. The editor still doesn't offer empty and has-any-value on such an
// __empty (TestParseFilterFields_UnionTypedEmptyNotOffered).
func TestCheck_ANullableBooleanTheSchemaListsIsJudged(t *testing.T) {
	p, c := scopeFake{schema: `{"paths":{"/api/dcim/devices/":{"get":{"parameters":[
		{"name":"assigned","in":"query","schema":{"type":["boolean","null"]}}]}}}}`}.start(t)
	_, err := p.Query(context.Background(), provider.QuerySpec{ObjectType: "dcim/devices",
		Filters: []provider.Filter{{Field: "assigned", Value: "treu"}}})
	if u := provider.Classify(err); u == nil || u.Kind != provider.ErrorKindNotABoolean || u.Filter != "assigned" {
		t.Fatalf("err = %v, want assigned refused as not one true or false", err)
	}
	if n := c.listings.Load() + c.probes.Load(); n != 0 {
		t.Errorf("%d listings and requests, want none", n)
	}
}

// A custom-field question asked before a nested column waits on the schema
// (askAhead) is the one the check waits on, even when its answer isn't
// kept: a negation whose positive form matches no row is asked once a query.
func TestQuery_ACustomFieldsAnswerIsntAskedAgainInTheQuery(t *testing.T) {
	p, c := scopeFake{schemaDelay: 300 * time.Millisecond}.start(t)
	if _, err := p.Query(context.Background(), provider.QuerySpec{
		ObjectType: "dcim/devices", Fields: []string{"name", "tenant__name"},
		Filters: []provider.Filter{{Field: "cf_color", Operator: "n", Value: "blue"}},
	}); err != nil {
		t.Fatalf("err = %v, want cf_color__n sent", err)
	}
	if n := c.probes.Load(); n != 1 {
		t.Errorf("the check made %d requests, want 1", n)
	}
}

// Installed plugins, and the background queues and workers, serve rows with
// no id, and filter on nothing. The check tells their rows apart by a property
// that stays put, the package or the name, so a filter given there is judged,
// and refused, as on any endpoint: a queue's job count changing between reads
// doesn't count, nor a row read brief, or projected to the field a negation
// reads, as an endpoint of a plugin's may serve one.
func TestCheck_RowsWithoutAnIDAreJudged(t *testing.T) {
	plugins := []string{
		`{"name":"Branching","package":"netbox_branching","label":"b","jobs":%d}`,
		`{"name":"Diode","package":"netbox_diode_plugin","label":"d","jobs":%d}`}
	queues := []string{
		`{"name":"default","label":"b","jobs":%d}`,
		`{"name":"high","label":"d","jobs":%d}`}
	for _, tc := range []struct {
		objectType    string
		bare          bool // a JSON array, not a page
		brief, fields bool // honors brief, fields, as NetBox's own serializers do
		rows          []string
	}{
		{"plugins/installed-plugins", true, false, false, plugins},
		{"core/background-queues", false, false, false, queues},
		{"plugins/gear/queues", false, true, true, queues},
		{"plugins/gear/packages", false, false, true, plugins},
		{"plugins/gear/briefs", false, true, true, plugins},
	} {
		var n atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			q := r.URL.Query()
			jobs := n.Add(1)
			var rows []string
			for _, row := range tc.rows {
				var m map[string]json.RawMessage
				_ = json.Unmarshal(fmt.Appendf(nil, row, jobs), &m)
				keep := map[string]bool{}
				switch {
				case tc.fields && q.Has(fieldsParam):
					for _, f := range strings.Split(q.Get(fieldsParam), ",") {
						keep[f] = true
					}
				case tc.brief && q.Has("brief"):
					keep["name"] = true
				}
				if len(keep) > 0 {
					for k := range m {
						if !keep[k] {
							delete(m, k)
						}
					}
				}
				b, _ := json.Marshal(m)
				rows = append(rows, string(b))
			}
			list := "[" + strings.Join(rows, ",") + "]"
			if tc.bare {
				_, _ = w.Write([]byte(list))
				return
			}
			_, _ = fmt.Fprintf(w, `{"count":%d,"next":null,"results":%s}`, len(rows), list)
		}))
		p := New(srv.URL, "test-token", &http.Client{Timeout: 5 * time.Second})
		if got, _ := p.positiveVerdict(context.Background(), tc.objectType, "nmae", false); got != verdictIgnored {
			t.Errorf("%s nmae: verdict = %d, want ignored", tc.objectType, got)
		}
		for _, neg := range []struct {
			key, positive string
			values        []string
		}{
			{"name__nisw", "name__isw", []string{"Branching", "default"}},
			{"name__n", "name", []string{"Branching", "default"}},
			{"label__n", "label", []string{"b"}},
		} {
			if got := p.negationVerdict(context.Background(), tc.objectType, neg.key, neg.positive, neg.values); got != verdictIgnored {
				t.Errorf("%s %s: verdict = %d, want ignored", tc.objectType, neg.key, got)
			}
		}
		srv.Close()
	}
}

// A negation is asked with its positive form beside it, which would double
// its length. A long one is asked in parts no longer than the negation alone,
// as the listing sends it, so a request NetBox's front end would refuse as too
// long where the listing fits doesn't leave a negation it ignores unchecked.
func TestNegationVerdict_ALongNegationIsAskedInParts(t *testing.T) {
	var values []string
	for i := range 300 {
		values = append(values, fmt.Sprintf("tenant-%03d", i))
	}
	limit := len(url.Values{"tennant__n": values}.Encode()) + 200
	var longest atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := int64(len(r.URL.RawQuery))
		for old := longest.Load(); n > old && !longest.CompareAndSwap(old, n); old = longest.Load() {
		}
		if int(n) > limit {
			w.WriteHeader(http.StatusRequestURITooLong)
			return
		}
		_, _ = w.Write([]byte(`{"next":null,"results":[{"id":1}]}`))
	}))
	t.Cleanup(srv.Close)
	p := New(srv.URL, "test-token", &http.Client{Timeout: 5 * time.Second})
	if got := p.negationVerdict(context.Background(), "dcim/devices", "tennant__n", "tennant", values); got != verdictIgnored {
		t.Errorf("verdict = %d, want ignored; the longest request was %d bytes against a limit of %d", got, longest.Load(), limit)
	}
}

// A schema read before, expired and being read again, still says which named
// filters the endpoint doesn't declare. Those are asked before a nested
// column waits on the new read, as custom fields are, so a read slow enough
// to spend the query's wait doesn't send a misspelled one unchecked.
func TestQuery_AFilterTheKeptSchemaLacksIsAskedBeforeANestedColumnWaits(t *testing.T) {
	p, c := scopeFake{refetchDelay: 3 * time.Second}.start(t)
	p.namesWaitOverride = 700 * time.Millisecond
	if _, err := p.Query(context.Background(), provider.QuerySpec{ObjectType: "dcim/devices",
		Filters: []provider.Filter{{Field: "tenant", Value: "acme"}}}); err != nil {
		t.Fatalf("reading the schema: err = %v", err)
	}
	p.mu.Lock()
	e := p.schemaByBranch[""]
	e.expiry = time.Now().Add(-time.Second)
	p.schemaByBranch[""] = e
	p.mu.Unlock()
	_, err := p.Query(context.Background(), provider.QuerySpec{
		ObjectType: "dcim/devices", Fields: []string{"name", "tenant__name"},
		Filters: []provider.Filter{{Field: "tennant", Value: "acme"}},
	})
	if u := provider.Classify(err); u == nil || u.Filter != "tennant" {
		t.Fatalf("err = %v, want tennant refused", err)
	}
	if n := c.listings.Load(); n != 1 {
		t.Errorf("the listing ran %d times, want once, for the first query", n)
	}
}

// An answer is kept by a key of one length, whatever the filter's name and a
// negation's values, which a query chooses, and the key tells apart value
// lists that join to the same text.
func TestIgnoredKey_IsBoundedAndTellsValueListsApart(t *testing.T) {
	long := strings.Repeat("x", 64<<10)
	short := ignoredKey("main", "dcim/devices", "name__n", []string{"a"})
	for _, k := range []string{
		ignoredKey("main", "dcim/devices", long, nil),
		ignoredKey("main", "dcim/devices", "name__n", []string{long, long}),
	} {
		if len(k) != len(short) {
			t.Errorf("a key of %d bytes, want %d as for a short one", len(k), len(short))
		}
	}
	for _, pair := range [][2][]string{
		{{"a\x00b"}, {"a", "b"}},
		{{"a", ""}, {"a"}},
		{{""}, nil},
	} {
		if ignoredKey("main", "dcim/devices", "name__n", pair[0]) == ignoredKey("main", "dcim/devices", "name__n", pair[1]) {
			t.Errorf("values %q and %q share a key", pair[0], pair[1])
		}
	}
	if ignoredKey("main\x00dcim", "devices", "name", nil) == ignoredKey("main", "dcim\x00devices", "name", nil) {
		t.Error("two branches and object types that join alike share a key")
	}
	if ignoredKey("main", "dcim/devices", "name__n", []string{"a"}) != short {
		t.Error("the same question has two keys")
	}
}

// Past maxKeptAnswers, a kept answer makes room for a new one: the kept
// answers are filters a query chose, and bounded. One that refuses nothing,
// NetBox applying the filter and reading it as no boolean, goes before one
// that refuses something, which, dropped, a call that can't ask would send
// unchecked (keptIgnored); among them, the one expiring soonest.
func TestAskIgnored_KeptAnswersAreCapped(t *testing.T) {
	ignored := filterAnswer{ignored: true}
	for _, tc := range []struct {
		name            string
		soonest, others filterAnswer
		dropped         string // "applied": one more, refusing nothing and expiring later than soonest
	}{
		{"the soonest to expire, all ignored", ignored, ignored, "soonest"},
		{"an applied one before an ignored one expiring sooner", ignored, ignored, "applied"},
		{"an applied one before a boolean reading expiring sooner", filterAnswer{reading: readsSelect}, ignored, "applied"},
		{"the soonest to expire, all applied", filterAnswer{}, filterAnswer{}, "soonest"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, _ := scopeFake{}.start(t)
			now := time.Now()
			p.mu.Lock()
			p.ignoredParams = map[string]ignoredParam{"soonest": {filterAnswer: tc.soonest, until: now.Add(time.Minute)}}
			if tc.dropped == "applied" {
				p.ignoredParams["applied"] = ignoredParam{until: now.Add(4 * time.Minute)}
			}
			for i := len(p.ignoredParams); i < maxKeptAnswers; i++ {
				p.ignoredParams[fmt.Sprint(i)] = ignoredParam{filterAnswer: tc.others, until: now.Add(cacheTTL)}
			}
			p.mu.Unlock()

			<-p.askIgnored(context.Background(), "dcim/devices", "tennant", nil).done

			p.mu.Lock()
			n := len(p.ignoredParams)
			_, dropped := p.ignoredParams[tc.dropped]
			_, soonest := p.ignoredParams["soonest"]
			p.mu.Unlock()
			if n != maxKeptAnswers {
				t.Errorf("kept %d answers, want %d", n, maxKeptAnswers)
			}
			if dropped {
				t.Errorf("%s is still kept", tc.dropped)
			}
			if tc.dropped != "soonest" && !soonest {
				t.Error("the answer expiring soonest, refusing something, was dropped before the applied one")
			}
			f := p.keptIgnored(context.Background(), "dcim/devices", "tennant", nil)
			if f == nil {
				t.Fatal("the new answer isn't kept")
			}
			if a := f.wait(context.Background(), time.Now()); !a.ignored {
				t.Errorf("kept answer = %+v, want tennant ignored", a)
			}
		})
	}
}
