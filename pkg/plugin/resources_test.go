package plugin

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/netboxlabs/netboxlabs-grafana-datasource/pkg/provider"
	"github.com/netboxlabs/netboxlabs-grafana-datasource/pkg/provider/netbox"
)

func TestResource_Fields_Branch(t *testing.T) {
	fp := &fakeProvider{}
	d := newTestDatasource(fp)
	rec := httptest.NewRecorder()
	d.newRouter().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/fields?type=dcim/devices&branch=td5smq0f", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	if fp.fieldsBranch != "td5smq0f" {
		t.Errorf("Fields branch = %q, want td5smq0f", fp.fieldsBranch)
	}
}

func TestResource_FieldValues_Branch(t *testing.T) {
	fp := &fakeProvider{}
	d := newTestDatasource(fp)
	rec := httptest.NewRecorder()
	d.newRouter().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/field-values?type=dcim/devices&field=name&branch=td5smq0f", nil))
	if fp.fieldValuesBranch != "td5smq0f" {
		t.Errorf("FieldValues branch = %q, want td5smq0f", fp.fieldValuesBranch)
	}
}

func TestResource_Query_Branch(t *testing.T) {
	fp := &fakeProvider{result: &provider.Result{Columns: []string{"name"}, Rows: []map[string]interface{}{{"name": "x"}}}}
	d := newTestDatasource(fp)
	rec := httptest.NewRecorder()
	body := `{"objectType":"dcim/devices","branch":"td5smq0f"}`
	d.newRouter().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/query", strings.NewReader(body)))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
	}
	if fp.branchSeen != "td5smq0f" {
		t.Errorf("Query branch = %q, want td5smq0f", fp.branchSeen)
	}
}

func TestResource_FilterFields(t *testing.T) {
	fp := &fakeProvider{filterFields: []provider.FilterField{{Name: "status", Operators: []string{"", "ic"}}}}
	d := newTestDatasource(fp)
	rec := httptest.NewRecorder()
	d.newRouter().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/filter-fields?type=ipam/prefixes&branch=td5smq0f", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	var got []provider.FilterField
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(got) != 1 || got[0].Name != "status" || len(got[0].Operators) != 2 {
		t.Errorf("got %+v", got)
	}
	if fp.filterFieldsBranch != "td5smq0f" {
		t.Errorf("branch = %q, want td5smq0f", fp.filterFieldsBranch)
	}
}

func TestResource_FilterFields_FallbackOnError(t *testing.T) {
	fp := &fakeProvider{filterFieldsErr: errMsg("boom")}
	d := newTestDatasource(fp)
	rec := httptest.NewRecorder()
	d.newRouter().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/filter-fields?type=ipam/prefixes", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (fallback)", rec.Code)
	}
	if strings.TrimSpace(rec.Body.String()) != "[]" {
		t.Errorf("body = %q, want []", rec.Body.String())
	}
}

func TestResource_Branching(t *testing.T) {
	cases := []struct {
		name       string
		installed  bool
		conclusive bool
		want       bool // expected {"installed": want}
	}{
		{"present", true, true, true},
		{"absent", false, true, false},
		{"inconclusive fails open", false, false, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fp := &fakeProvider{branchingInstalled: tc.installed, branchingConcl: tc.conclusive}
			d := newTestDatasource(fp)
			rec := httptest.NewRecorder()
			d.newRouter().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/branching", nil))
			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200", rec.Code)
			}
			var got map[string]bool
			if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
				t.Fatalf("decode: %v", err)
			}
			if got["installed"] != tc.want {
				t.Errorf("installed = %v, want %v", got["installed"], tc.want)
			}
		})
	}
}

// nonBranchingProvider embeds the provider.Provider interface (which does NOT
// declare BranchingInstalled), so it satisfies provider.Provider but NOT
// provider.BranchingCapable — modeling a future non-NetBox backend.
type nonBranchingProvider struct{ provider.Provider }

func TestResource_Branching_ProviderNotCapable(t *testing.T) {
	d := newTestDatasource(nonBranchingProvider{&fakeProvider{}})
	rec := httptest.NewRecorder()
	d.newRouter().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/branching", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	var got map[string]bool
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if got["installed"] != false {
		t.Errorf("installed = %v, want false (provider not branching-capable)", got["installed"])
	}
}

// sanitizeLog replaces every control character with a space, as the netbox
// provider's logSafe does, so a value can't forge a log line (CR, LF), rewrite
// one in a terminal (a bare CR, an escape sequence) or confuse a log shipper
// (NUL), and two words either side of one stay two words.
func TestSanitizeLog(t *testing.T) {
	cases := map[string]string{
		"dcim/devices\ninjected=evil\r": "dcim/devices injected=evil ",
		"a\x00b\x1b[31mc\x7fd\te":       "a b [31mc d e",
		"ipam/prefixes":                 "ipam/prefixes",
		"naïve/ünïcode":                 "naïve/ünïcode",
	}
	for in, want := range cases {
		if got := sanitizeLog(in); got != want {
			t.Errorf("sanitizeLog(%q) = %q, want %q", in, got, want)
		}
	}
}

// A query that could never work as written, here a filter NetBox would
// ignore, is the caller's to fix: a 400 with the mapped message. A failure
// upstream stays a 502 (TestResource_Query_MapsAPIError).
func TestResource_Query_RefusedFilterIsABadRequest(t *testing.T) {
	fp := &fakeProvider{queryErr: classifiedErr{provider.UpstreamError{Kind: provider.ErrorKindUnknownFilter, Filter: "tennant", ObjectType: "dcim/devices"}}}
	d := newTestDatasource(fp)
	rec := httptest.NewRecorder()
	d.newRouter().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/query", strings.NewReader(`{"objectType":"dcim/devices"}`)))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", rec.Code)
	}
	if body := rec.Body.String(); !strings.Contains(body, `has no filter \"tennant\"`) {
		t.Errorf("body = %q; want the unknown-filter message", body)
	}
}

// The branch variable falls back to "main" on a not-found classification
// (metricFindQuery in src/datasource.ts). No NetBox API at the datasource's URL
// is a not-found too, but a wrong URL hidden behind "main" would look fine, so
// it travels as its own kind.
func TestResource_Query_NoAPIAtTheURLIsClassifiedApart(t *testing.T) {
	for _, tc := range []struct {
		u    provider.UpstreamError
		want string
	}{
		{provider.UpstreamError{Kind: provider.ErrorKindNotFound, Status: 404, APIMissing: true}, "api-missing"},
		{provider.UpstreamError{Kind: provider.ErrorKindNotFound, Status: 404}, "not-found"},
	} {
		d := newTestDatasource(&fakeProvider{queryErr: classifiedErr{tc.u}})
		rec := httptest.NewRecorder()
		d.newRouter().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/query", strings.NewReader(`{"objectType":"plugins/branching/branches"}`)))
		var body struct{ Kind string }
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || body.Kind != tc.want {
			t.Errorf("%+v: kind = %q (%v), want %q", tc.u, body.Kind, err, tc.want)
		}
	}
}

// The older kinds a query can't be answered as written are 400s too, as
// QueryData reports them.
func TestResource_Query_OtherQueryErrorsAreBadRequests(t *testing.T) {
	for _, u := range []provider.UpstreamError{
		{Kind: provider.ErrorKindUnknownObjectType}, {Kind: provider.ErrorKindIDFilterIgnored}, {Kind: provider.ErrorKindTooManyIDs},
		{Kind: provider.ErrorKindRefusedValue}, {Kind: provider.ErrorKindInvalidBranch, BranchMissing: true},
		{Kind: provider.ErrorKindInvalidBranch, BranchListForbidden: true},
	} {
		u.ObjectType = "dcim/devices"
		fp := &fakeProvider{queryErr: classifiedErr{u}}
		d := newTestDatasource(fp)
		rec := httptest.NewRecorder()
		d.newRouter().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/query", strings.NewReader(`{"objectType":"dcim/devices"}`)))
		if rec.Code != http.StatusBadRequest {
			t.Errorf("%s: status = %d, want 400", u.Kind, rec.Code)
		}
	}
}

// An object type of slashes alone names none, as an empty one doesn't: the
// request is refused as missing it, and nothing is asked of the provider.
func TestResource_Query_SlashesAloneAreNoObjectType(t *testing.T) {
	fp := &fakeProvider{}
	d := newTestDatasource(fp)
	rec := httptest.NewRecorder()
	d.newRouter().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/query", strings.NewReader(`{"objectType":"/"}`)))
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "objectType is required") {
		t.Errorf("status = %d, body = %q; want 400 objectType is required", rec.Code, rec.Body.String())
	}
	if fp.querySpec.ObjectType != "" {
		t.Errorf("the provider was asked for %q", fp.querySpec.ObjectType)
	}
}

func TestResource_Query_MapsAPIError(t *testing.T) {
	fp := &fakeProvider{queryErr: &netbox.APIError{Status: 500, Body: `{"exception":"QuerySetNotOrdered"}`}}
	d := newTestDatasource(fp)
	rec := httptest.NewRecorder()
	d.newRouter().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/query", strings.NewReader(`{"objectType":"plugins/x/checkpoints"}`)))
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502", rec.Code)
	}
	body := rec.Body.String()
	if !strings.Contains(body, "pagination") || strings.Contains(body, "QuerySetNotOrdered") {
		t.Errorf("body = %q; want mapped pagination message without raw exception", body)
	}
}
