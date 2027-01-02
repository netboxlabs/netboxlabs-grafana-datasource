package netbox

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"fmt"
	"github.com/netboxlabs/netboxlabs-grafana-datasource/pkg/provider"
)

// applyNetBoxFields reproduces NetBox's ?fields= semantics on one object: keep
// the named top-level properties, and SILENTLY drop every name the serializer
// does not know. Verified live against NetBox 4.4.10 —
// dcim/devices/?fields=name,site_id,nosuch answers HTTP 200 with {"name": ...}
// and no hint that two thirds of the request went nowhere.
//
// That silence is the whole reason these tests exist. A projecting server is the
// only way a wrong projection can be caught: a server that ignores ?fields=
// (which is also what an older NetBox does) returns the right answer no matter
// what we ask for, so every assertion about the RESULT would pass for the wrong
// reason.
func applyNetBoxFields(obj map[string]interface{}, fields string) map[string]interface{} {
	if fields == "" {
		return obj
	}
	out := map[string]interface{}{}
	for _, f := range strings.Split(fields, ",") {
		if v, ok := obj[f]; ok {
			out[f] = v
		}
	}
	return out
}

// listSpy records the query parameters of every list request.
type listSpy struct {
	mu      sync.Mutex
	queries []url.Values
}

func (s *listSpy) record(q url.Values) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.queries = append(s.queries, q)
}

// fieldsFor returns the ?fields= value of the first request to a path.
func (s *listSpy) fieldsFor(path string) (string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, q := range s.queries {
		if q.Get("__path") == path {
			v, ok := q["fields"]
			if !ok {
				return "", false
			}
			return v[0], true
		}
	}
	return "", false
}

// topLevelLists counts the requests that fetched the QUERY'S OWN objects from a
// path. The child lookups utilization makes hit the same paths and always carry
// `within` (child prefixes) or `parent` (child addresses), so excluding those
// two leaves exactly the list requests Query itself issued — one per query
// unless something made it fetch the page twice.
func (s *listSpy) topLevelLists(path string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, q := range s.queries {
		if q.Get("__path") == path && q.Get("within") == "" && q.Get("parent") == "" {
			n++
		}
	}
	return n
}

// fieldSet returns the ?fields= names of the first request to a path, as a set.
func (s *listSpy) fieldSet(t *testing.T, path string) map[string]bool {
	t.Helper()
	v, ok := s.fieldsFor(path)
	if !ok {
		t.Fatalf("no ?fields= projection was sent to %s — NetBox serialized every property", path)
	}
	set := map[string]bool{}
	for _, n := range strings.Split(v, ",") {
		set[n] = true
	}
	return set
}

// fakeNetBox serves list endpoints from fixtures. honorFields switches between
// the two NetBox behaviours that matter here: a server that applies ?fields=
// (4.x) and one that ignores it (the control, and any older release).
type fakeNetBox struct {
	honorFields bool
	spy         *listSpy
	// objects maps an object-type path ("ipam/prefixes") to a function of the
	// request's query params, so a fixture can depend on filters (vrf_id, parent).
	objects map[string]func(url.Values) []map[string]interface{}
}

func (f *fakeNetBox) start(t *testing.T) *Provider {
	t.Helper()
	mux := http.NewServeMux()
	for path, fn := range f.objects {
		mux.HandleFunc("/api/"+path+"/", f.handler(path, fn))
	}
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return New(srv.URL, "token", &http.Client{Timeout: 5 * time.Second})
}

func (f *fakeNetBox) handler(path string, fn func(url.Values) []map[string]interface{}) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if f.spy != nil {
			rec := url.Values{}
			for k, v := range q {
				rec[k] = v
			}
			rec.Set("__path", path)
			f.spy.record(rec)
		}
		objs := fn(q)
		results := make([]map[string]interface{}, 0, len(objs))
		for _, o := range objs {
			if f.honorFields {
				o = applyNetBoxFields(o, q.Get("fields"))
			}
			results = append(results, o)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"count": len(objs), "next": nil, "results": results,
		})
	}
}

func fixed(objs ...map[string]interface{}) func(url.Values) []map[string]interface{} {
	return func(url.Values) []map[string]interface{} { return objs }
}

// deviceFixtures are one page of devices carrying every shape flattenObject
// derives a column from: a nested object (site), a choice object (status), a
// list (tags), a real *_count property, and custom fields.
func deviceFixtures() []map[string]interface{} {
	return []map[string]interface{}{
		{
			"id": 1.0, "name": "leaf1", "display_url": "http://nb/dcim/devices/1/",
			"site":            map[string]interface{}{"id": 2.0, "name": "dc1", "slug": "dc1"},
			"status":          map[string]interface{}{"value": "active", "label": "Active"},
			"tags":            []interface{}{map[string]interface{}{"id": 9.0, "name": "edge", "slug": "edge"}},
			"interface_count": 48.0,
			"serial":          "SN1",
			"custom_fields":   map[string]interface{}{"owner": "neteng", "ticket": "T-1"},
		},
		{
			"id": 2.0, "name": "leaf2", "display_url": "http://nb/dcim/devices/2/",
			"site":            map[string]interface{}{"id": 3.0, "name": "dc2", "slug": "dc2"},
			"status":          map[string]interface{}{"value": "planned", "label": "Planned"},
			"tags":            []interface{}{},
			"interface_count": 24.0,
			"serial":          "SN2",
			"custom_fields":   map[string]interface{}{"owner": "sre", "ticket": "T-2"},
		},
	}
}

// runBoth executes the same spec against a server that IGNORES ?fields= (what
// the provider used to rely on, and what the answer must keep looking like) and
// one that APPLIES it, returning both results plus the projecting run's spy.
func runBoth(t *testing.T, spec provider.QuerySpec, objects map[string]func(url.Values) []map[string]interface{}) (control, projected *provider.Result, spy *listSpy) {
	t.Helper()
	unprojected := (&fakeNetBox{honorFields: false, objects: objects}).start(t)
	control, err := unprojected.Query(context.Background(), spec)
	if err != nil {
		t.Fatalf("control query: %v", err)
	}
	spy = &listSpy{}
	honoring := (&fakeNetBox{honorFields: true, spy: spy, objects: objects}).start(t)
	projected, err = honoring.Query(context.Background(), spec)
	if err != nil {
		t.Fatalf("projected query: %v", err)
	}
	return control, projected, spy
}

// assertSameAnswer compares what a caller can observe: the columns, the total,
// and every value under a returned column (plus any fetch-only column the caller
// named). Rows may legitimately carry fewer OTHER keys once the request is
// projected — nothing reads them — but a single returned value differing is the
// regression this change must not have.
func assertSameAnswer(t *testing.T, control, projected *provider.Result, alsoReadable ...string) {
	t.Helper()
	if !reflect.DeepEqual(control.Columns, projected.Columns) {
		t.Fatalf("columns changed: %v -> %v", control.Columns, projected.Columns)
	}
	if control.Total != projected.Total {
		t.Errorf("total changed: %d -> %d", control.Total, projected.Total)
	}
	if len(control.Rows) != len(projected.Rows) {
		t.Fatalf("row count changed: %d -> %d", len(control.Rows), len(projected.Rows))
	}
	read := append(append([]string{}, control.Columns...), alsoReadable...)
	for i := range control.Rows {
		for _, c := range read {
			want, got := control.Rows[i][c], projected.Rows[i][c]
			if !reflect.DeepEqual(want, got) {
				t.Errorf("row %d column %q: %#v -> %#v", i, c, want, got)
			}
		}
	}
}

func TestQuerySendsFieldsProjection(t *testing.T) {
	objects := map[string]func(url.Values) []map[string]interface{}{
		"dcim/devices": fixed(deviceFixtures()...),
	}
	spec := provider.QuerySpec{ObjectType: "dcim/devices", Fields: []string{"name", "site", "serial"}, Limit: 100}
	control, projected, spy := runBoth(t, spec, objects)

	got, ok := spy.fieldsFor("dcim/devices")
	if !ok {
		t.Fatal("no ?fields= projection was sent: NetBox serialized all 66 properties to return 3")
	}
	if got != "name,site,serial" {
		t.Errorf("fields = %q, want %q", got, "name,site,serial")
	}
	assertSameAnswer(t, control, projected)
}

func TestQueryProjectionRequestsDerivedColumnBases(t *testing.T) {
	// Every one of these columns is DERIVED by flattenObject from a property with
	// a different name — except interface_count, which is a real device property
	// whose name happens to look derived. Both kinds have to survive.
	objects := map[string]func(url.Values) []map[string]interface{}{
		"dcim/devices": fixed(deviceFixtures()...),
	}
	spec := provider.QuerySpec{ObjectType: "dcim/devices", Limit: 100, Fields: []string{
		"name", "site_id", "site_slug", "status_value", "tags_count", "interface_count", "cf_owner",
	}}
	control, projected, spy := runBoth(t, spec, objects)

	sent := spy.fieldSet(t, "dcim/devices")
	for _, want := range []string{"name", "site", "status", "tags", "interface_count", "custom_fields"} {
		if !sent[want] {
			t.Errorf("projection %v omits %q — the column derived from it comes back empty", sortedKeysOf(sent), want)
		}
	}
	assertSameAnswer(t, control, projected)

	// And the values are actually there, not merely the column headings.
	if got := projected.Rows[0]["cf_owner"]; got != "neteng" {
		t.Errorf("cf_owner = %#v, want %q (custom_fields must be requested for cf_* columns)", got, "neteng")
	}
	if got := projected.Rows[0]["site_slug"]; got != "dc1" {
		t.Errorf("site_slug = %#v, want %q", got, "dc1")
	}
	if got := projected.Rows[0]["status_value"]; got != "active" {
		t.Errorf("status_value = %#v, want %q", got, "active")
	}
	if got := projected.Rows[0]["tags_count"]; got != 1.0 {
		t.Errorf("tags_count = %#v, want 1", got)
	}
}

func sortedKeysOf(set map[string]bool) []string {
	out := make([]string, 0, len(set))
	for k := range set {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// utilizationObjects models a VRF-scoped leaf prefix. The child-IP endpoint
// answers differently per vrf_id, so a projection that drops `vrf` does not
// error — it silently counts the GLOBAL table instead of the prefix's own VRF.
func utilizationObjects() map[string]func(url.Values) []map[string]interface{} {
	ips := make([]map[string]interface{}, 0, 100)
	for i := 0; i < 100; i++ {
		ips = append(ips, map[string]interface{}{"address": "10.0.0." + string(rune('0'+i%10)) + "/24"})
	}
	return map[string]func(url.Values) []map[string]interface{}{
		"ipam/prefixes": func(q url.Values) []map[string]interface{} {
			if q.Get("within") != "" { // container child-prefix lookup
				return []map[string]interface{}{{"prefix": "10.1.0.0/24"}, {"prefix": "10.1.1.0/24"}}
			}
			return []map[string]interface{}{
				{
					"id": 1.0, "prefix": "10.0.0.0/24", "description": "leaf",
					"status":        map[string]interface{}{"value": "active", "label": "Active"},
					"is_pool":       false,
					"mark_utilized": false,
					"vrf":           map[string]interface{}{"id": 7.0, "name": "blue"},
				},
				{
					"id": 2.0, "prefix": "10.1.0.0/16", "description": "container",
					"status":        map[string]interface{}{"value": "container", "label": "Container"},
					"is_pool":       false,
					"mark_utilized": false,
					"vrf":           nil,
				},
			}
		},
		"ipam/ip-addresses": func(q url.Values) []map[string]interface{} {
			if q.Get("vrf_id") == "7" {
				// The prefix's own VRF holds exactly two addresses.
				return []map[string]interface{}{{"address": "10.0.0.1/24"}, {"address": "10.0.0.2/24"}}
			}
			// The global table holds a hundred. Reachable only by dropping `vrf`.
			return ips
		},
		"ipam/ip-ranges": fixed(),
	}
}

func TestQueryProjectionKeepsUtilizationSources(t *testing.T) {
	spec := provider.QuerySpec{
		ObjectType: "ipam/prefixes",
		Fields:     []string{"prefix", "utilization", "used", "available"},
		Limit:      100,
	}
	control, projected, spy := runBoth(t, spec, utilizationObjects())

	sent := spy.fieldSet(t, "ipam/prefixes")
	for _, want := range []string{"prefix", "status", "is_pool", "mark_utilized", "vrf", "start_address", "end_address", "size"} {
		if !sent[want] {
			t.Errorf("projection %v omits %q — utilization is then computed from a property that was never fetched", sortedKeysOf(sent), want)
		}
	}
	for _, never := range utilizationFieldNames() {
		if sent[never] {
			t.Errorf("projection asks NetBox for %q, which is computed here and is not a NetBox field", never)
		}
	}

	assertSameAnswer(t, control, projected)

	// State the numbers outright: the VRF-scoped leaf has 2 used of 254 usable.
	// Losing `vrf` would count the global table's 100 and still return HTTP 200.
	if got := projected.Rows[0]["used"]; got != 2.0 {
		t.Errorf("used = %#v, want 2 (the prefix's own VRF); 100 means vrf was dropped", got)
	}
	if got := projected.Rows[0]["available"]; got != 252.0 {
		t.Errorf("available = %#v, want 252", got)
	}
	// The container's utilization comes from child PREFIXES (512 of 65536), which
	// is only reached because `status` said "container".
	if got := projected.Rows[1]["used"]; got != 512.0 {
		t.Errorf("container used = %#v, want 512; a dropped status turns it into a leaf", got)
	}
}

// TestQueryComputedOnlySelectionFetchesOnce covers the selection an alert table
// or a variable makes when it wants the number and nothing else: Fields is only
// computed columns, so the projection asks for the properties utilization is
// computed FROM and none of the requested names can come back in the response.
// The safety net must not read that as an unhonoured projection — refetching
// here throws away a correct answer and re-reads up to MaxLimit whole objects,
// which is the cost the projection exists to avoid.
func TestQueryComputedOnlySelectionFetchesOnce(t *testing.T) {
	for _, fields := range [][]string{
		{"utilization"},
		{"utilization", "used", "available"},
	} {
		t.Run(strings.Join(fields, ","), func(t *testing.T) {
			spec := provider.QuerySpec{ObjectType: "ipam/prefixes", Fields: fields, Limit: 100}
			control, projected, spy := runBoth(t, spec, utilizationObjects())

			if n := spy.topLevelLists("ipam/prefixes"); n != 1 {
				t.Errorf("ipam/prefixes was listed %d times, want 1: the projection guard refetched every object unprojected", n)
			}
			assertSameAnswer(t, control, projected)
			if !reflect.DeepEqual(projected.Columns, fields) {
				t.Fatalf("columns = %v, want %v", projected.Columns, fields)
			}
			// The numbers still have to be the computed ones, not blanks.
			if got := projected.Rows[0]["utilization"]; got != 0.0 {
				t.Errorf("utilization = %#v, want 0 (2 of 254 used)", got)
			}
		})
	}
}

func TestQueryProjectionIncludesKeyFields(t *testing.T) {
	objects := map[string]func(url.Values) []map[string]interface{}{
		"dcim/devices": fixed(deviceFixtures()...),
	}
	// "Return fields" is just name; the join key reads site_slug out of the row.
	spec := provider.QuerySpec{
		ObjectType: "dcim/devices",
		Fields:     []string{"name"},
		KeyFields:  []string{"site_slug", "status"},
		Limit:      100,
	}
	control, projected, spy := runBoth(t, spec, objects)

	sent := spy.fieldSet(t, "dcim/devices")
	for _, want := range []string{"name", "site", "status"} {
		if !sent[want] {
			t.Errorf("projection %v omits %q — a join key reading it would derive an empty column on every row", sortedKeysOf(sent), want)
		}
	}
	assertSameAnswer(t, control, projected, "site_slug", "status")

	if got := projected.Rows[0]["site_slug"]; got != "dc1" {
		t.Errorf("row is missing the join-key source: site_slug = %#v, want %q", got, "dc1")
	}
	// A key source must not become a column: joining on a field is not asking to
	// display it, and adding it would relayout every existing panel.
	if !reflect.DeepEqual(projected.Columns, []string{"name"}) {
		t.Errorf("columns = %v, want [name] — KeyFields must not add columns", projected.Columns)
	}
}

func TestQueryDoesNotClobberAFilterNamedFields(t *testing.T) {
	objects := map[string]func(url.Values) []map[string]interface{}{
		"dcim/devices": fixed(deviceFixtures()...),
	}
	spy := &listSpy{}
	p := (&fakeNetBox{honorFields: true, spy: spy, objects: objects}).start(t)
	_, err := p.Query(context.Background(), provider.QuerySpec{
		ObjectType: "dcim/devices",
		Filters:    []provider.Filter{{Field: "fields", Value: "serial"}},
		Fields:     []string{"name", "site"},
		Limit:      100,
	})
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	got, ok := spy.fieldsFor("dcim/devices")
	if !ok {
		t.Fatal("the user's fields filter disappeared from the request")
	}
	if got != "serial" {
		t.Errorf("fields = %q, want %q: the projection overwrote the user's own filter", got, "serial")
	}
}

func TestQuerySendsNoProjectionForAllColumns(t *testing.T) {
	objects := map[string]func(url.Values) []map[string]interface{}{
		"dcim/devices": fixed(deviceFixtures()...),
	}
	spy := &listSpy{}
	p := (&fakeNetBox{honorFields: true, spy: spy, objects: objects}).start(t)
	res, err := p.Query(context.Background(), provider.QuerySpec{ObjectType: "dcim/devices", Limit: 100})
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	if v, ok := spy.fieldsFor("dcim/devices"); ok {
		t.Errorf("an unrestricted query sent ?fields=%q; no projection can express every column", v)
	}
	if len(res.Columns) < 10 {
		t.Errorf("columns = %v, want the full flattened set", res.Columns)
	}
}

// KeyFields with no Fields is an ordinary query: a join mapping puts its source
// there, and an alert table left at "All columns" puts its value field there
// (pkg/plugin). Reading it as a selection would narrow the table to the key
// alone, so it stays unprojected and keeps every column.
func TestQueryKeepsAllColumnsWhenOnlyKeyFieldsAreGiven(t *testing.T) {
	objects := map[string]func(url.Values) []map[string]interface{}{
		"dcim/devices": fixed(deviceFixtures()...),
	}
	spy := &listSpy{}
	p := (&fakeNetBox{honorFields: true, spy: spy, objects: objects}).start(t)
	res, err := p.Query(context.Background(), provider.QuerySpec{ObjectType: "dcim/devices", KeyFields: []string{"status"}, Limit: 100})
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	if v, ok := spy.fieldsFor("dcim/devices"); ok {
		t.Errorf("a query with only key fields sent ?fields=%q; it must stay unprojected", v)
	}
	if len(res.Columns) < 10 {
		t.Errorf("columns = %v, want the full flattened set", res.Columns)
	}
}

// TestQueryRefetchesWhenProjectionYieldsNothing pins the fallback: a NetBox that
// answers a projected request with objects carrying none of the requested
// properties must cost the user a second request, not their whole table.
func TestQueryRefetchesWhenProjectionYieldsNothing(t *testing.T) {
	var mu sync.Mutex
	var projectedReqs, plainReqs int
	mux := http.NewServeMux()
	mux.HandleFunc("/api/dcim/devices/", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		if r.URL.Query().Get("fields") != "" {
			projectedReqs++
		} else {
			plainReqs++
		}
		projected := r.URL.Query().Get("fields") != ""
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if projected {
			// A serializer that discards the projection entirely.
			_, _ = w.Write([]byte(`{"count":2,"next":null,"results":[{},{}]}`))
			return
		}
		_, _ = w.Write([]byte(`{"count":2,"next":null,"results":[{"name":"leaf1"},{"name":"leaf2"}]}`))
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	p := New(srv.URL, "token", &http.Client{Timeout: 5 * time.Second})

	res, err := p.Query(context.Background(), provider.QuerySpec{
		ObjectType: "dcim/devices", Fields: []string{"name"}, Limit: 100,
	})
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	if !reflect.DeepEqual(res.Columns, []string{"name"}) {
		t.Fatalf("columns = %v, want [name]: an unhonoured projection must fall back, not empty the table", res.Columns)
	}
	if res.Rows[0]["name"] != "leaf1" {
		t.Errorf("row 0 = %#v, want the unprojected value", res.Rows[0])
	}
	mu.Lock()
	defer mu.Unlock()
	if projectedReqs == 0 || plainReqs == 0 {
		t.Errorf("projected=%d plain=%d, want one of each", projectedReqs, plainReqs)
	}
}

// TestVariableQueryValuesSurviveProjection is the variable-list path: the
// frontend sends fields=[valueField,textField] as FLATTENED names and then reads
// row[valueField] straight off the resource response. A projection that fetched
// the wrong property leaves both reads empty and the dashboard's variable
// dropdown simply has nothing in it — no error to explain why.
func TestVariableQueryValuesSurviveProjection(t *testing.T) {
	objects := map[string]func(url.Values) []map[string]interface{}{
		"dcim/devices": fixed(deviceFixtures()...),
	}
	for _, tc := range []struct {
		valueField, textField string
		want                  []string
	}{
		{"name", "name", []string{"leaf1", "leaf2"}},
		{"site_slug", "site", []string{"dc1", "dc2"}},
		{"status_value", "status", []string{"active", "planned"}},
		// The pairs below put a resolvable textField beside a derived valueField
		// on purpose. When BOTH names miss, the response is empty enough for the
		// refetch guard to catch it; when only the value name misses, the query
		// looks perfectly healthy and the dropdown is simply blank. That is the
		// shape this path actually fails in.
		{"site_slug", "name", []string{"dc1", "dc2"}},
		{"cf_owner", "name", []string{"neteng", "sre"}},
		{"status_value", "name", []string{"active", "planned"}},
	} {
		t.Run(tc.valueField+"-"+tc.textField, func(t *testing.T) {
			p := (&fakeNetBox{honorFields: true, objects: objects}).start(t)
			res, err := p.Query(context.Background(), provider.QuerySpec{
				ObjectType: "dcim/devices",
				Fields:     []string{tc.valueField, tc.textField},
				Limit:      1000,
			})
			if err != nil {
				t.Fatalf("query: %v", err)
			}
			var got []string
			for _, row := range res.Rows {
				s, _ := row[tc.valueField].(string)
				got = append(got, s)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("variable values for %q = %v, want %v", tc.valueField, got, tc.want)
			}
		})
	}
}

func TestFetchableFields(t *testing.T) {
	for _, tc := range []struct {
		name   string
		fields []string
		want   []string
	}{
		{"no selection stays empty", nil, []string{}},
		{"plain columns pass through", []string{"prefix", "status"}, []string{"prefix", "status"}},
		{"computed columns are removed", []string{"prefix", "utilization", "used", "available"}, []string{"prefix"}},
		{"a selection of only computed columns is empty", utilizationFieldNames(), []string{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := fetchableFields(tc.fields); !reflect.DeepEqual(got, tc.want) {
				t.Errorf("fetchableFields(%v) = %v, want %v", tc.fields, got, tc.want)
			}
		})
	}
}

// flattenProbe is one input shape, the object key it arrives under, and the
// column names it may legitimately emit UNSUFFIXED.
//
// key is per-probe because flattenField branches on the KEY as well as the
// value: the custom_fields hoist is reachable under that one name and no other.
// A probe set with a single hardcoded key can never enter it, so the branch
// whose cf_ mechanism the failure message below cites as the thing this test
// detects was precisely the branch this test could not see.
//
// bases defaults to {key}. custom_fields overrides it because the hoist renames
// its columns wholesale — `custom_fields` emits `cf_<name>`, never
// `custom_fields<suffix>` — and that rename is the second naming mechanism both
// readers of derivedSuffixes special-case by hand.
type flattenProbe struct {
	key   string
	value interface{}
	bases []string
}

func (p flattenProbe) columnBases() []string {
	if len(p.bases) > 0 {
		return p.bases
	}
	return []string{p.key}
}

// TestDerivedSuffixesMatchFlattenField pins derivedSuffixes to the set of
// suffixes the flattener actually appends.
//
// Nothing else in this package can catch a suffix being ADDED. Both readers of
// the list — appendUpstreamNames here and dimIndex.resolve in dimension.go — are
// covered only through their own call sites, which name the four suffixes that
// exist today; teaching the flattener a fifth leaves every one of those tests
// green while the new column is fetched under a name NetBox was never asked for
// and resolved to no property at all. Deduplicating the list removed one of the
// two ways to drift, not this one.
//
// What a missed suffix costs is silence, not an error. Verified on the bundled
// demo (NetBox 4.4.10): dcim/devices/?limit=1&fields=site_url answers HTTP 200
// with "results":[{}] — the name it does not know is dropped, and the column is
// empty on every row with nothing anywhere to say why.
//
// Each probe is driven down BOTH paths that can name a column:
//
//   - flattenObject, which every result column in this provider comes out of,
//     and whose own key loop can derive a column without flattenField ever
//     seeing it. Probing flattenField alone left that loop unwatched: a
//     `<key>_url` hoist added there kept this test green while projectionValue
//     sent NetBox the derived name and NetBox answered with empty objects.
//   - flattenField, which dimension.go's flattenValues calls directly, and which
//     alone can reach the default branch — JSON decoding yields only the shapes
//     the cases above it match, so flattenObject can never get there.
//
// ADD A PROBE when you add a branch: a suffix this input set never provokes is a
// suffix this test cannot see. That includes a branch selected by the KEY rather
// than by the value — which is what flattenProbe.key exists for.
func TestDerivedSuffixesMatchFlattenField(t *testing.T) {
	probes := []flattenProbe{
		// Scalars and null pass through under the bare key: no suffix.
		{key: "probe", value: nil},
		{key: "probe", value: true},
		{key: "probe", value: 4.2},
		{key: "probe", value: "text"},
		// A nested object reference. Carries every well-known subkey at once so a
		// new branch reading any of them fires here rather than going unseen.
		{key: "probe", value: map[string]interface{}{
			"id": 1.0, "url": "http://nb/api/dcim/sites/1/", "display": "dc1 (DC1)",
			"name": "dc1", "slug": "dc1", "description": "site", "label": "DC1",
			"value": "dc1", "address": "10.0.0.0/24", "prefix": "10.0.0.0/24",
			"cid": "C-1", "model": "M-1", "rgb": "ff0000", "depth": 2.0,
		}},
		// A choice object: no "id", so the raw value comes out beside the label.
		// It needs its own probe because flattenField's id/value branches are
		// exclusive — one object can never show both.
		{key: "probe", value: map[string]interface{}{"value": "active", "label": "Active"}},
		// A choice that also carries a slug: two derived columns from one object.
		{key: "probe", value: map[string]interface{}{"value": "active", "label": "Active", "slug": "active"}},
		// An object with none of the recognised subkeys.
		{key: "probe", value: map[string]interface{}{"other": "x"}},
		// Lists: of objects, of scalars, and the empty case, which takes a
		// separate branch and still owes a count.
		{key: "probe", value: []interface{}{map[string]interface{}{"id": 9.0, "name": "edge", "slug": "edge"}}},
		{key: "probe", value: []interface{}{"a", "b"}},
		{key: "probe", value: []interface{}{}},
		// The default branch: a Go shape flattenField json-encodes whole.
		{key: "probe", value: int(42)},
		// The custom_fields hoist. The key is spelled out rather than taken from
		// customFieldsKey so that this probe still enters the branch flatten.go
		// actually guards, and the values cover both a plain custom field and an
		// object one, whose nested flattenField call derives further columns
		// under the hoisted name.
		{key: "custom_fields", bases: []string{"cf_owner", "cf_ticket"}, value: map[string]interface{}{
			"owner":  "neteng",
			"ticket": map[string]interface{}{"id": 4.0, "name": "T-1", "slug": "t-1"},
		}},
	}

	got := map[string]bool{}
	// record classifies one emitted column: a base name, a base plus a derived
	// suffix, or a naming mechanism nothing downstream knows how to undo.
	record := func(via string, p flattenProbe, name string) {
		t.Helper()
		// The LONGEST matching base, not the first. Two bases sharing a prefix
		// would otherwise be read against the wrong one: with bases `cf_owner`
		// and `cf_owner_kind`, first-match-wins reads the column `cf_owner_kind`
		// as `cf_owner` plus a suffix and records `_kind` — a suffix nothing
		// appends, reported by the one test whose job is to notice new suffixes
		// (verified: that probe pair fails the test under first-match and passes
		// under longest). No probe has such a pair today; having the rule be
		// unambiguous is what makes adding one safe.
		base, matched := "", false
		for _, b := range p.columnBases() {
			if strings.HasPrefix(name, b) && (!matched || len(b) > len(base)) {
				base, matched = b, true
			}
		}
		if !matched {
			t.Fatalf("%s(%q, %#v) emitted column %q, which is none of %v nor one of those plus a suffix — "+
				"a new naming mechanism needs handling in appendUpstreamNames and dimIndex.resolve, not just here",
				via, p.key, p.value, name, p.columnBases())
		}
		if suffix := strings.TrimPrefix(name, base); suffix != "" {
			got[suffix] = true
		}
	}

	for _, p := range probes {
		raw, err := json.Marshal(map[string]interface{}{p.key: p.value})
		if err != nil {
			t.Fatalf("marshal probe %#v: %v", p.value, err)
		}
		cols, _, err := flattenObject(raw)
		if err != nil {
			t.Fatalf("flattenObject(%s): %v", raw, err)
		}
		for _, name := range cols {
			record("flattenObject", p, name)
		}
		flattenField(p.key, p.value, func(name string, _ interface{}) {
			record("flattenField", p, name)
		})
	}

	want := append([]string(nil), derivedSuffixes...)
	sort.Strings(want)
	if have := sortedKeysOf(got); !reflect.DeepEqual(have, want) {
		t.Errorf("the flattener appends %v, derivedSuffixes is %v.\n"+
			"A suffix the flattener appends and this list omits: the projection asks NetBox for the derived name "+
			"(which it silently ignores) instead of the property it came from, and dimIndex.resolve cannot map the "+
			"column to a property, so it is neither filterable nor fetched. A suffix listed and never appended: "+
			"appendUpstreamNames strips it off a real property name and requests something that does not exist.",
			have, want)
	}
}

func TestProjectionValue(t *testing.T) {
	for _, tc := range []struct {
		name   string
		fields []string
		extra  []string
		want   string
	}{
		{"nothing to ask for is no projection", nil, nil, ""},
		// Only the computed columns were selected: nothing of the selection is a
		// NetBox property, but the properties utilization is computed from still
		// have to be fetched, so the request stays projected.
		{"computed-only selection still projects its sources",
			fetchableFields([]string{"utilization", "used"}), []string{"prefix", "vrf"}, "prefix,vrf"},
		{"plain columns pass through", []string{"name", "serial"}, nil, "name,serial"},
		{"nested id sends the object too", []string{"site_id"}, nil, "site_id,site"},
		{"slug sends the object too", []string{"site_slug"}, nil, "site_slug,site"},
		{"choice value sends the choice too", []string{"status_value"}, nil, "status_value,status"},
		{"list count sends the list too", []string{"tags_count"}, nil, "tags_count,tags"},
		{"a real _count property is kept as well", []string{"interface_count"}, nil, "interface_count,interface"},
		{"custom fields map to their container", []string{"cf_owner"}, nil, "cf_owner,custom_fields"},
		{"derived custom field maps too", []string{"cf_site_id"}, nil, "cf_site_id,custom_fields,cf_site"},
		{"only one suffix is stripped", []string{"vlan_group_id"}, nil, "vlan_group_id,vlan_group"},
		{"computed columns are never asked for",
			fetchableFields([]string{"prefix", "utilization", "used", "available"}), nil, "prefix"},
		{"extras are appended and de-duplicated", []string{"name", "site"}, []string{"site", "status_value"}, "name,site,status_value,status"},
		{"duplicates collapse", []string{"name", "name", "site_id", "site"}, nil, "name,site_id,site"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := projectionValue(tc.fields, tc.extra); got != tc.want {
				t.Errorf("projectionValue(%v, %v) = %q, want %q", tc.fields, tc.extra, got, tc.want)
			}
		})
	}
}

// rejectingNetBox answers a list request with HTTP 500 whenever the ?fields=
// projection names a property it cannot serialize, and serves the objects
// normally otherwise.
//
// This is NetBox's real behaviour, not a hypothetical: `?fields=` feeds
// prefetch_related(), so a name that looks like a relation and is not one raises
// AttributeError. Verified on NetBox 4.4.10 —
// dcim/sites/?fields=prefix answers HTTP 500 with
// "Cannot find 'prefix' on Site object, 'prefix' is an invalid parameter to
// prefetch_related()". A `prefix_count` column on dcim/sites sends exactly that
// name, because appendUpstreamNames must strip the derived suffix (`tags_count`
// really does come from `tags`) and nothing in the column name says which is
// which.
type rejectingNetBox struct {
	poison  string // the projection name that provokes the 500
	spy     *listSpy
	objects []map[string]interface{}
}

func (f *rejectingNetBox) start(t *testing.T) *Provider {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/api/dcim/sites/", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if f.spy != nil {
			rec := url.Values{}
			for k, v := range q {
				rec[k] = v
			}
			rec.Set("__path", "dcim/sites")
			f.spy.record(rec)
		}
		for _, n := range strings.Split(q.Get("fields"), ",") {
			if n == f.poison {
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = w.Write([]byte(`{"error": "Cannot find '` + f.poison + `' on Site object"}`))
				return
			}
		}
		results := make([]map[string]interface{}, 0, len(f.objects))
		for _, o := range f.objects {
			results = append(results, applyNetBoxFields(o, q.Get("fields")))
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"count": len(f.objects), "next": nil, "results": results,
		})
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return New(srv.URL, "token", &http.Client{Timeout: 5 * time.Second})
}

func siteFixtures() []map[string]interface{} {
	return []map[string]interface{}{
		{"id": 1.0, "name": "dc1", "prefix_count": 4.0, "device_count": 7.0,
			"tags": []interface{}{}, "config_context": map[string]interface{}{"k": "v"}},
		{"id": 2.0, "name": "dc2", "prefix_count": 1.0, "device_count": 4.0,
			"tags": []interface{}{}, "config_context": map[string]interface{}{"k": "v"}},
	}
}

// A projection NetBox refuses must cost the query its speed, never its answer.
func TestQueryRefetchesWhenProjectionIsRejected(t *testing.T) {
	spy := &listSpy{}
	p := (&rejectingNetBox{poison: "prefix", spy: spy, objects: siteFixtures()}).start(t)

	res, err := p.Query(context.Background(), provider.QuerySpec{
		ObjectType: "dcim/sites",
		Fields:     []string{"name", "prefix_count"},
	})
	if err != nil {
		t.Fatalf("query: %v — a rejected projection must not fail the query", err)
	}
	if want := []string{"name", "prefix_count"}; !reflect.DeepEqual(res.Columns, want) {
		t.Fatalf("columns = %v, want %v", res.Columns, want)
	}
	if len(res.Rows) != 2 || res.Rows[0]["prefix_count"] != 4.0 || res.Rows[1]["name"] != "dc2" {
		t.Fatalf("rows = %v, want the two sites with their prefix_count", res.Rows)
	}
	if res.Total != 2 {
		t.Fatalf("total = %d, want 2", res.Total)
	}

	// Exactly two requests: the rejected projected one, then the whole-object
	// refetch — which must carry neither ?fields= nor the config-context
	// exclusion that rides with it.
	if n := spy.topLevelLists("dcim/sites"); n != 2 {
		t.Fatalf("requests = %d, want 2 (projected, then unprojected)", n)
	}
	spy.mu.Lock()
	last := spy.queries[len(spy.queries)-1]
	spy.mu.Unlock()
	if last.Has("fields") || last.Has("exclude") {
		t.Fatalf("refetch still carried %v, want no fields/exclude", last)
	}
}

// filterRejectingNetBox answers 400 to any request carrying a FILTER it refuses,
// projected or not, and names that filter in the body — django-filter's
// validation error, rendered by DRF as {"<param>": ["<why>"]}.
//
// Measured on the bundled demo (NetBox 4.4.10), both spellings of the same query:
//
//	dcim/interfaces/?fields=id,name&speed__empty=true -> 400 {"speed__empty":["Enter a whole number."]}
//	dcim/interfaces/?speed__empty=true               -> 400 {"speed__empty":["Enter a whole number."]}
//
// The projection is not what NetBox is refusing, so dropping it cannot help: the
// second line IS the fallback's request, and it fails identically.
type filterRejectingNetBox struct {
	poison  string // the request parameter NetBox refuses
	spy     *listSpy
	objects []map[string]interface{}
}

func (f *filterRejectingNetBox) start(t *testing.T) *Provider {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/api/dcim/sites/", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if f.spy != nil {
			rec := url.Values{}
			for k, v := range q {
				rec[k] = v
			}
			rec.Set("__path", "dcim/sites")
			f.spy.record(rec)
		}
		if q.Has(f.poison) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"` + f.poison + `":["Enter a whole number."]}`))
			return
		}
		results := make([]map[string]interface{}, 0, len(f.objects))
		for _, o := range f.objects {
			results = append(results, applyNetBoxFields(o, q.Get("fields")))
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"count": len(f.objects), "next": nil, "results": results,
		})
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return New(srv.URL, "token", &http.Client{Timeout: 5 * time.Second})
}

// A 400 the FILTERS caused must not be blamed on the projection. The fallback
// would re-ask the same rejected filter, unprojected and at up to MaxLimit whole
// objects, and get the same 400 back — a doubled round trip that cannot succeed.
func TestQueryDoesNotRefetchWhenAFilterCausedThe400(t *testing.T) {
	spy := &listSpy{}
	p := (&filterRejectingNetBox{poison: "speed__empty", spy: spy, objects: siteFixtures()}).start(t)
	declareFilters(p, "dcim/sites", "speed__empty")

	_, err := p.Query(context.Background(), provider.QuerySpec{
		ObjectType: "dcim/sites",
		Fields:     []string{"name", "id"},
		Filters:    []provider.Filter{{Field: "speed", Operator: "empty"}},
	})
	if err == nil {
		t.Fatal("query succeeded, want the upstream 400 to surface")
	}
	// What surfaces is the filter's 400 itself, which the user is shown as
	// "check the filters". Its text names the endpoint, not the body.
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.Status != http.StatusBadRequest {
		t.Errorf("error = %v, want the upstream 400", err)
	}
	if n := spy.topLevelLists("dcim/sites"); n != 1 {
		t.Fatalf("requests = %d, want 1 — the refetch cannot fix a rejected filter", n)
	}
}

// A NetBox model may have a filter literally named `fields`, and Query yields the
// parameter to it (the user's filter is the answer they asked for; the projection
// is only an optimisation). If that query then fails, the fallback must not fire:
// there is no projection to drop, and deleting the parameter would delete the
// USER'S FILTER and quietly answer a wider question than the one asked.
func TestQueryDoesNotDropACallersOwnFieldsFilter(t *testing.T) {
	spy := &listSpy{}
	p := (&filterRejectingNetBox{poison: "fields", spy: spy, objects: siteFixtures()}).start(t)

	_, err := p.Query(context.Background(), provider.QuerySpec{
		ObjectType: "dcim/sites",
		Fields:     []string{"name", "id"},
		Filters:    []provider.Filter{{Field: "fields", Value: "7"}},
	})
	if err == nil {
		t.Fatal("query succeeded, want the upstream 400 to surface — a refetch here answers a question nobody asked")
	}
	if n := spy.topLevelLists("dcim/sites"); n != 1 {
		t.Fatalf("requests = %d, want 1", n)
	}
	spy.mu.Lock()
	defer spy.mu.Unlock()
	for _, q := range spy.queries {
		if q.Get("fields") != "7" {
			t.Fatalf("request carried fields=%q, want the caller's own filter value", q.Get("fields"))
		}
	}
}

// The retry is for a request NetBox REFUSED, not for one it never answered: a
// transport failure has nothing to do with the projection, and repeating it
// costs another full timeout on a query that is already slow.
func TestProjectionRejected(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want bool
	}{
		{"a 500 is the observed rejection", &APIError{Status: 500}, true},
		{"a 400 is the stricter spelling of the same", &APIError{Status: 400}, true},
		// Was true, on the reasoning that a second 404 is harmless. It is not
		// about the projection — the test name always said so — and once this
		// predicate became an allowlist of what a bad projection actually
		// causes, "harmless" stopped being a reason to include it. A 404 means
		// the object type is not there; dropping ?fields= cannot change that.
		{"404 is the endpoint, not the projection", &APIError{Status: 404}, false},
		{"502 is load shedding, already retried", &APIError{Status: 502}, false},
		{"503 likewise", &APIError{Status: 503}, false},
		{"504 likewise", &APIError{Status: 504}, false},
		{"a transport failure never reached NetBox", &url.Error{Op: "Get", Err: context.DeadlineExceeded}, false},
		{"a decode failure is not an answer either", errors.New("decode"), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// A projected query that also carries a filter, so "the request had
			// filters" cannot by itself be what suppresses the fallback: only a
			// BODY naming one of them may.
			sent := url.Values{"fields": {"name,status"}, "status": {"active"}}
			if got := projectionRejected(tc.err, sent); got != tc.want {
				t.Errorf("projectionRejected(%v) = %v, want %v", tc.err, got, tc.want)
			}
		})
	}
}

// A 400 says the request was refused; it does not say WHICH parameter was
// refused. Reading it as "the projection was refused" made every rejected filter
// cost a second, unprojected fetch of up to MaxLimit whole objects that carried
// the same bad filter and failed the same way.
//
// The discriminator is the body, which django-filter/DRF key by the offending
// parameter — verified live on NetBox 4.4.10, see blamesAnotherParam. It has to
// stay biased towards firing: a body it cannot read must degrade to the old
// behaviour, because the fallback is what keeps an over-projected query
// answerable at all.
func TestProjectionRejected_400IsAttributedFromTheBody(t *testing.T) {
	projected := url.Values{"fields": {"name,speed"}, "exclude": {"config_context"}, "speed__empty": {"true"}}
	for _, tc := range []struct {
		name string
		body string
		sent url.Values
		want bool
	}{
		// Fires — the projection is, or may be, the thing NetBox refused.
		{"no body at all says nothing about the cause", "", projected, true},
		{"a body that is not JSON says nothing either", "<html>400 Bad Request</html>", projected, true},
		{"a shape we have not seen keeps the fallback", `{"detail":"Malformed request."}`, projected, true},
		{"a body naming fields IS the projection", `{"fields":["Unknown field 'prefix_count'."]}`, projected, true},
		{"so is one naming the exclusion that rides with it", `{"exclude":["Unknown field."]}`, projected, true},
		{"a parameter we never sent is not our filter", `{"speed__empty":["Enter a whole number."]}`,
			url.Values{"fields": {"name,speed"}}, true},

		// Does not fire — NetBox already named a parameter that is not the
		// projection, and the refetch would carry it unchanged.
		{"the demonstrated case: a rejected filter", `{"speed__empty":["Enter a whole number."]}`, projected, false},
		{"an invalid choice", `{"status":["Select a valid choice. nosuch is not one of the available choices."]}`,
			url.Values{"fields": {"name"}, "status": {"nosuch"}}, false},
		{"several bad filters at once",
			`{"id":["Enter a whole number."],"status":["Select a valid choice."],"created__gte":["Enter a valid date/time."]}`,
			url.Values{"fields": {"name"}, "id": {"abc"}, "status": {"nosuch"}, "created__gte": {"notadate"}}, false},
		// Both blamed: the refetch still carries the filter, so it still 400s.
		// Surfacing NetBox's answer, which names both, beats spending a request
		// to rediscover half of it.
		{"a filter blamed alongside the projection", `{"fields":["Unknown field."],"speed__empty":["Enter a whole number."]}`,
			projected, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := fmt.Errorf("wrapped: %w", &APIError{Status: http.StatusBadRequest, URL: "http://x/api/dcim/sites/", Body: tc.body})
			if got := projectionRejected(err, tc.sent); got != tc.want {
				t.Errorf("projectionRejected(400, %q) = %v, want %v", tc.body, got, tc.want)
			}
		})
	}

	// The 500 this fallback was BUILT for is not body-gated. NetBox renders it
	// through Django's handler, not django-filter's, so it has no per-parameter
	// key to read — and a 500 arriving with one must not disarm the one failure
	// mode #110 actually observed.
	for _, body := range []string{
		`{"error": "Cannot find 'prefix' on Site object, 'prefix' is an invalid parameter to prefetch_related()"}`,
		`{"speed__empty":["Enter a whole number."]}`,
	} {
		err := &APIError{Status: http.StatusInternalServerError, Body: body}
		if !projectionRejected(err, projected) {
			t.Errorf("a 500 with body %q did not trigger the fallback; the prefetch_related case must always fire", body)
		}
	}
}

// The projection fallback costs a second unprojected fetch of up to MaxLimit
// whole objects, so it must fire only where dropping ?fields= could be the cure.
// It used to be a denylist — everything except 502/503/504 — which swept in 429
// and re-issued the expensive request while NetBox was throttling us, through
// the very door getListPageRetry closes on purpose.
func TestProjectionRejected_OnlyForStatusesAProjectionCanCause(t *testing.T) {
	cases := []struct {
		status int
		want   bool
		why    string
	}{
		{http.StatusBadRequest, true, "NetBox rejecting the fields parameter outright"},
		{http.StatusInternalServerError, true, "a projected name that is a relation on another model hits prefetch_related"},
		{http.StatusTooManyRequests, false, "re-requesting unprojected ignores Retry-After and doubles load while throttled"},
		{http.StatusUnauthorized, false, "the token will not become valid on the second try"},
		{http.StatusForbidden, false, "permission will not change on the second try"},
		{http.StatusNotFound, false, "the object type is not there at all"},
		{http.StatusBadGateway, false, "transient; getListPageRetry already owns it"},
		{http.StatusServiceUnavailable, false, "transient; getListPageRetry already owns it"},
		{http.StatusGatewayTimeout, false, "transient; getListPageRetry already owns it"},
	}
	sent := url.Values{"fields": {"name,site"}, "status": {"active"}}
	for _, tc := range cases {
		t.Run(http.StatusText(tc.status), func(t *testing.T) {
			err := fmt.Errorf("wrapped: %w", &APIError{Status: tc.status, URL: "http://x/api/dcim/devices/"})
			if got := projectionRejected(err, sent); got != tc.want {
				t.Errorf("projectionRejected(%d) = %v, want %v — %s", tc.status, got, tc.want, tc.why)
			}
		})
	}
	if projectionRejected(errors.New("not an API error"), sent) {
		t.Error("a transport failure is not a projection rejection")
	}
}

// netboxFilterError400 is a REAL NetBox 400 body, copied byte for byte from the
// bundled demo (4.4.10):
//
//	dcim/devices/?fields=id,name&status=nosuch&airflow=sideways&face=diagonal
//	             &created__gte=notadate&id=abc  ->  400, 319 bytes
//
// It is here as a fixture because its LENGTH is the point. A synthetic body of
// one short error passes every assertion below while the bug it guards is still
// live: an invalid-choice error alone is 81 bytes, so a panel whose filter row
// has a few stale values overruns snippet()'s 300-character cap easily — and a
// truncated body is exactly the body this attribution has to read.
const netboxFilterError400 = `{"id":["Enter a whole number."],"face":["Select a valid choice. diagonal is not one of the available choices."],"airflow":["Select a valid choice. sideways is not one of the available choices."],"status":["Select a valid choice. nosuch is not one of the available choices."],"created__gte":["Enter a valid date/time."]}`

// The body that reaches projectionRejected is APIError.Body, which snippet()
// has already cut to 300 characters for the log line. Attribution must survive
// that cut: a whole-body json.Unmarshal does not, and its failure degrades to
// "the projection was rejected" — so the misattributed second fetch of up to
// MaxLimit whole objects came back for precisely the bodies that named enough
// parameters to be worth reading.
func TestProjectionRejected_400AttributedThroughTheSnippetCap(t *testing.T) {
	body := snippet([]byte(netboxFilterError400))
	if !strings.HasSuffix(body, "…") {
		t.Fatalf("fixture no longer exceeds snippet()'s cap (%d bytes); this test would pass without testing anything", len(netboxFilterError400))
	}
	// Everything the panel actually sent: the projection, its config-context
	// exclusion, and the five filters NetBox came back objecting to.
	sent := url.Values{
		"fields": {"id,name"}, "exclude": {"config_context"},
		"id": {"abc"}, "face": {"diagonal"}, "airflow": {"sideways"},
		"status": {"nosuch"}, "created__gte": {"notadate"},
		"limit": {"1000"},
	}
	for _, tc := range []struct {
		name string
		body string
	}{
		{"whole", netboxFilterError400},
		{"cut by the log cap", body},
		{"cut mid-key", netboxFilterError400[:130]},
		{"cut mid-value", netboxFilterError400[:60]},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := fmt.Errorf("wrapped: %w", &APIError{Status: http.StatusBadRequest, URL: "http://x/api/dcim/devices/", Body: tc.body})
			if projectionRejected(err, sent) {
				t.Errorf("projectionRejected(400, %q) = true; NetBox named five filters of ours, and the refetch carries every one of them unchanged", tc.body)
			}
		})
	}

	// The other direction still holds through the same parser: a prefix that
	// spells out no key we sent leaves the fallback armed.
	for _, body := range []string{
		"",
		"<html>400 Bad Request</html>",
		`{"detail":"Malformed request."}`,
		`{"fields":["Unknown field 'prefix_count'."]}`,
		`{"created__gte":["Enter a valid`, // truncated, and not a parameter we sent
	} {
		err := &APIError{Status: http.StatusBadRequest, Body: body}
		if !projectionRejected(err, url.Values{"fields": {"id,name"}, "exclude": {"config_context"}}) {
			t.Errorf("body %q disarmed the fallback; only a parameter WE SENT may do that", body)
		}
	}
}

// scriptedReply is one canned answer from scriptedNetBox. A zero status means
// "serve the fixtures", honouring ?fields= as a 4.x NetBox does.
type scriptedReply struct {
	status int
	body   string
}

// scriptedNetBox answers dcim/sites from a script: request i gets reply i, and
// the last reply repeats. It exists for the failures that depend on WHEN they
// happen — a blip that clears on the second request, and a refusal that repeats.
type scriptedNetBox struct {
	spy     *listSpy
	replies []scriptedReply
	objects []map[string]interface{}

	mu sync.Mutex
	n  int
}

func (f *scriptedNetBox) start(t *testing.T) *Provider {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/api/dcim/sites/", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if f.spy != nil {
			rec := url.Values{}
			for k, v := range q {
				rec[k] = v
			}
			rec.Set("__path", "dcim/sites")
			f.spy.record(rec)
		}
		f.mu.Lock()
		reply := f.replies[min(f.n, len(f.replies)-1)]
		f.n++
		f.mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		if reply.status != 0 {
			w.WriteHeader(reply.status)
			_, _ = w.Write([]byte(reply.body))
			return
		}
		results := make([]map[string]interface{}, 0, len(f.objects))
		for _, o := range f.objects {
			results = append(results, applyNetBoxFields(o, q.Get("fields")))
		}
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"count": len(f.objects), "next": nil, "results": results,
		})
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return New(srv.URL, "token", &http.Client{Timeout: 5 * time.Second})
}

// The same query, end to end, with the 400 body NetBox really sends. The unit
// test above proves the attribution; this proves the request count the user
// pays, which is what the truncation was costing: a second UNPROJECTED fetch of
// up to MaxLimit whole objects, carrying the same rejected filters, for the same
// 400.
func TestQueryDoesNotRefetchWhenALongFilterErrorWasTruncated(t *testing.T) {
	spy := &listSpy{}
	p := (&scriptedNetBox{spy: spy, objects: siteFixtures(), replies: []scriptedReply{
		{status: http.StatusBadRequest, body: netboxFilterError400},
	}}).start(t)
	declareFilters(p, "dcim/sites", "id", "face", "airflow", "status", "created__gte")

	_, err := p.Query(context.Background(), provider.QuerySpec{
		ObjectType: "dcim/sites",
		Fields:     []string{"name", "id"},
		Filters: []provider.Filter{
			{Field: "id", Value: "abc"},
			{Field: "face", Value: "diagonal"},
			{Field: "airflow", Value: "sideways"},
			{Field: "status", Value: "nosuch"},
			{Field: "created", Operator: "gte", Value: "notadate"},
		},
	})
	if err == nil {
		t.Fatal("query succeeded, want the upstream 400 to surface")
	}
	if n := spy.topLevelLists("dcim/sites"); n != 1 {
		t.Fatalf("requests = %d, want 1 — the refetch carries the same rejected filters and gets the same 400", n)
	}
}

// One repeat rescues a transient 500, and WHICH COLUMNS a panel selects must not
// decide whether it gets one. getListPageRetry does not cover 500 (it owns
// 502/503/504 and transport failures), so this call site is the only place a 500
// is ever tried twice — and before the projection precondition existed, the
// all-columns query got that repeat for free, because "refetch without the
// projection" was the identical request when there was no projection.
func TestQueryRetriesATransient500(t *testing.T) {
	for _, tc := range []struct {
		name   string
		fields []string
	}{
		{"all columns — nothing to drop, so the repeat is the identical request", nil},
		{"a column selection — the same repeat, minus the projection", []string{"name", "id"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			spy := &listSpy{}
			p := (&scriptedNetBox{spy: spy, objects: siteFixtures(), replies: []scriptedReply{
				{status: http.StatusInternalServerError, body: `{"error":"Internal Server Error"}`},
				{}, // the blip has passed
			}}).start(t)

			res, err := p.Query(context.Background(), provider.QuerySpec{ObjectType: "dcim/sites", Fields: tc.fields})
			if err != nil {
				t.Fatalf("query: %v — one 500 must not be the end of a query the retry would have rescued", err)
			}
			if len(res.Rows) != 2 {
				t.Fatalf("rows = %v, want the two sites", res.Rows)
			}
			if n := spy.topLevelLists("dcim/sites"); n != 2 {
				t.Fatalf("requests = %d, want 2 (the 500, then the repeat)", n)
			}
		})
	}
}

// A NetBox model may have a filter named `exclude`, exactly as one may have a
// filter named `fields`: setExcludeConfigContext already yields the parameter to
// it, and Query yields `fields` to its own. The fallback has to yield the same
// way — it may only delete what IT added. Deleting the caller's filter turns a
// rescued query into a wider answer than the user asked for, silently.
func TestQueryKeepsACallersOwnExcludeFilterAcrossTheRefetch(t *testing.T) {
	spy := &listSpy{}
	p := (&rejectingNetBox{poison: "prefix", spy: spy, objects: siteFixtures()}).start(t)

	res, err := p.Query(context.Background(), provider.QuerySpec{
		ObjectType: "dcim/sites",
		Fields:     []string{"name", "prefix_count"},
		Filters:    []provider.Filter{{Field: "exclude", Value: "7"}},
	})
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	if len(res.Rows) != 2 {
		t.Fatalf("rows = %v, want the two sites", res.Rows)
	}
	if n := spy.topLevelLists("dcim/sites"); n != 2 {
		t.Fatalf("requests = %d, want 2 (rejected projection, then the refetch)", n)
	}
	spy.mu.Lock()
	last := spy.queries[len(spy.queries)-1]
	spy.mu.Unlock()
	if last.Has("fields") {
		t.Errorf("refetch still carried fields=%q", last.Get("fields"))
	}
	if last.Get("exclude") != "7" {
		t.Errorf("refetch carried exclude=%q, want the caller's own filter value — the fallback deleted a filter it never set", last.Get("exclude"))
	}
}

// The OTHER refetch — the one for a projection NetBox answered 200 to and
// ignored — deletes the same parameter for the same reason, and must yield it to
// a caller's own filter the same way. It is worse here than above, because this
// refetch SUCCEEDS: the panel fills with rows for a question nobody asked, and
// nothing in the result says the filter went missing.
//
// The shape is the live one this branch exists for (see Query): a hand-rolled
// serializer that ignores ?fields= and carries none of the requested properties.
func TestQueryKeepsACallersOwnExcludeFilterWhenTheProjectionWasIgnored(t *testing.T) {
	spy := &listSpy{}
	// Neither object has `name` or `id`, so the projected response flattens to no
	// requested column at all and the safety net fires.
	p := (&scriptedNetBox{spy: spy, replies: []scriptedReply{{}}, objects: []map[string]interface{}{
		{"queue": "default", "jobs": 3.0},
		{"queue": "high", "jobs": 1.0},
	}}).start(t)

	res, err := p.Query(context.Background(), provider.QuerySpec{
		ObjectType: "dcim/sites",
		Fields:     []string{"name", "id"},
		Filters:    []provider.Filter{{Field: "exclude", Value: "7"}},
	})
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	if n := spy.topLevelLists("dcim/sites"); n != 2 {
		t.Fatalf("requests = %d, want 2 (ignored projection, then the refetch)", n)
	}
	spy.mu.Lock()
	last := spy.queries[len(spy.queries)-1]
	spy.mu.Unlock()
	if last.Get("exclude") != "7" {
		t.Errorf("refetch carried exclude=%q, want the caller's own filter value", last.Get("exclude"))
	}
	if len(res.Rows) != 2 {
		t.Fatalf("rows = %v, want the two objects the refetch returned", res.Rows)
	}
}
