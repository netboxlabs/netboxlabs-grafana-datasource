package plugin

import (
	"context"
	"strings"
	"testing"

	"github.com/grafana/grafana-plugin-sdk-go/backend"
	"github.com/grafana/grafana-plugin-sdk-go/data"

	"github.com/netboxlabs/netboxlabs-grafana-datasource/pkg/provider"
)

func queryOne(t *testing.T, p provider.Provider, js string) backend.DataResponse {
	t.Helper()
	d := newTestDatasource(p)
	resp, err := d.QueryData(context.Background(), &backend.QueryDataRequest{
		Queries: []backend.DataQuery{{RefID: "A", JSON: []byte(js)}},
	})
	if err != nil {
		t.Fatalf("QueryData: %v", err)
	}
	return resp.Responses["A"]
}

// Grafana's panel header keeps one notice per severity, the last one it reads,
// so a second note replaced the first for anyone looking at the panel: a sort
// the server couldn't apply was said in the editor and nowhere a viewer could
// see it. A frame carries one notice per severity, holding every text of that
// severity in the order they were written.
func TestQueryData_OneNoticePerSeverity(t *testing.T) {
	r := queryOne(t, &fakeProvider{result: &provider.Result{
		Columns:  []string{"name"},
		Rows:     []map[string]interface{}{{"name": "a"}, {"name": "b"}},
		Total:    5,
		Warnings: []string{"Warning one.", "Warning two."},
		Notes:    []string{"Note one.", "Note two."},
	}}, `{"queryType":"objects","objectType":"dcim/devices","limit":2}`)
	if r.Error != nil {
		t.Fatalf("query error: %v", r.Error)
	}
	notices := r.Frames[0].Meta.Notices
	bySeverity := map[data.NoticeSeverity][]string{}
	for _, n := range notices {
		bySeverity[n.Severity] = append(bySeverity[n.Severity], n.Text)
	}
	if len(notices) != 2 || len(bySeverity) != 2 {
		t.Fatalf("notices = %+v, want one warning and one info", notices)
	}
	if got := bySeverity[data.NoticeSeverityWarning][0]; got != "Warning one. Warning two." {
		t.Errorf("warning = %q, want both warnings in order", got)
	}
	info := bySeverity[data.NoticeSeverityInfo][0]
	if !strings.HasPrefix(info, "Note one. Note two. ") || !strings.Contains(info, "2 of 5") {
		t.Errorf("info = %q, want both notes in order, then the truncation", info)
	}
}

// The alert-table shape went out with no notices at all, so its preview in the
// editor and on a dashboard lost what the result said about itself, such as a
// sort the server couldn't apply. Alert evaluation ignores notices either way.
func TestQueryData_AlertTableCarriesTheResultsNotes(t *testing.T) {
	r := queryOne(t, &fakeProvider{result: &provider.Result{
		Columns: []string{"name"},
		Rows:    []map[string]interface{}{{"name": "a"}},
		Total:   1,
		Notes:   []string{`Rows are not sorted by "weight".`},
	}}, `{"queryType":"objects","objectType":"dcim/devices","alertTable":true,"limit":10}`)
	if r.Error != nil {
		t.Fatalf("query error: %v", r.Error)
	}
	var said bool
	for _, n := range r.Frames[0].Meta.Notices {
		said = said || strings.Contains(n.Text, `not sorted by "weight"`)
	}
	if !said {
		t.Errorf("notices = %+v, want the result's note", r.Frames[0].Meta.Notices)
	}
}

func TestQueryData_AlertTable_RefusesAValueThatIsntANumber(t *testing.T) {
	r := queryOne(t, &fakeProvider{result: &provider.Result{
		Columns: []string{"name", "serial"},
		Rows:    []map[string]interface{}{{"name": "a", "serial": "SN-1"}},
		Total:   1,
	}}, `{"queryType":"objects","objectType":"dcim/devices","alertTable":true,"valueField":"serial","limit":10}`)
	if r.Error == nil {
		t.Fatal("a value field that isn't a number must refuse the query")
	}
	if r.Status != backend.StatusBadRequest {
		t.Errorf("status = %d, want 400", r.Status)
	}
	if !strings.Contains(r.Error.Error(), `value field "serial"`) {
		t.Errorf("error = %q, want it to name the value field", r.Error)
	}
}

// A panel whose object type is slashes alone has nothing selected, as an
// empty one: it answers empty, without asking the provider.
func TestQueryData_SlashesAloneAreNothingSelected(t *testing.T) {
	fp := &fakeProvider{}
	r := queryOne(t, fp, `{"queryType":"objects","objectType":"/"}`)
	if r.Error != nil || len(r.Frames) != 0 {
		t.Errorf("error %v, %d frames; want an empty response", r.Error, len(r.Frames))
	}
	if fp.querySpec.ObjectType != "" {
		t.Errorf("the provider was asked for %q", fp.querySpec.ObjectType)
	}
}
