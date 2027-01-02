package replicacache

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/netboxlabs/netboxlabs-grafana-datasource/pkg/provider"
)

// decimalRacks is a rack table whose weight is stored as text, NetBox's
// DecimalField(8,2) as the connector carries it, marked DECIMAL by the schema
// (DATA-457) or not, as an older replica-cache build serves it.
func decimalRacks(t *testing.T, mark func(f *fakeService)) (*fakeService, *Provider) {
	t.Helper()
	f := newFakeService()
	f.addEntity("dcim/racks", "id:BIGINT:pk", "name:VARCHAR", "weight:VARCHAR")
	if mark != nil {
		mark(f)
	}
	f.entities["dcim/racks"] = []map[string]interface{}{
		{"id": float64(1), "name": "R1", "weight": "9.00"},
		{"id": float64(2), "name": "R2", "weight": "10.00"},
		{"id": float64(3), "name": "R3", "weight": "10.01"},
		{"id": float64(4), "name": "R4", "weight": "10.50"},
		{"id": float64(5), "name": "R5", "weight": "11.00"},
		{"id": float64(6), "name": "R6", "weight": nil},
	}
	return f, newTestProvider(t, f)
}

func markRackWeight(f *fakeService) { f.markDecimal("dcim/racks", "weight", 8, 2) }

func rackIDs(t *testing.T, res *provider.Result) []int {
	t.Helper()
	var out []int
	for _, row := range res.Rows {
		id, ok := toInt(row["id"])
		if !ok {
			t.Fatalf("row without an id: %v", row)
		}
		out = append(out, id)
	}
	return out
}

// The datasource side of DATA-457: a VARCHAR column the schema marks DECIMAL
// takes NetBox's decimal filters, answered by the replica as numbers. Each
// operand is sent as the replica takes it (a plain decimal on the column's
// scale: the fake refuses anything else with the branch's 400), and one no
// stored value can equal or pass is answered without a request, as NetBox
// answers it: no rows, or every row with a value.
func TestQueryFiltersAMarkedDecimalAsNetBoxDoes(t *testing.T) {
	weight := func(op, value string) []provider.Filter {
		return []provider.Filter{{Field: "weight", Operator: op, Value: value}}
	}
	cases := []struct {
		name    string
		filters []provider.Filter
		sent    map[string]string // on the rows request; "" means not sent
		ids     []int
	}{
		{"greater than a whole number", weight("gt", "9"), map[string]string{"filter[weight]__gt": "9.00"}, []int{2, 3, 4, 5}},
		{"at least, on the scale", weight("gte", "10.01"), map[string]string{"filter[weight]__gt": "10.00"}, []int{3, 4, 5}},
		{"at most", weight("lte", "10.5"), map[string]string{"filter[weight]__lt": "10.51"}, []int{1, 2, 3, 4}},
		{"less than a finer value", weight("lt", "10.005"), map[string]string{"filter[weight]__lt": "10.01"}, []int{1, 2}},
		{"equal, written short", weight(opExact, "10.5"), map[string]string{"filter[weight]__eq": "10.50"}, []int{4}},
		{"equal, written with a leading point", weight(opExact, "+.5"), nil, nil},
		{"one of several", weight(opExact, "9,10.5"), map[string]string{"filter[weight]__in": "9.00,10.50"}, []int{1, 4}},
		{"one of several, one past the scale", weight(opExact, "9.001,11"), map[string]string{"filter[weight]__eq": "11.00"}, []int{5}},
		// NetBox ORs two rows on one name (weight=10.001&weight=10), so the one
		// no stored value equals leaves the other's rows.
		{"two rows, one past the scale", append(weight(opExact, "10.001"), weight(opExact, "10")...), map[string]string{"filter[weight]__eq": "10.00"}, []int{2}},
		{"past the scale", weight(opExact, "9.001"), map[string]string{"filter[weight]__eq": ""}, nil},
		{"past the precision", weight(opExact, "1000000"), map[string]string{"filter[weight]__eq": ""}, nil},
		{"not equal keeps NULL", weight("n", "10"), nil, []int{1, 3, 4, 5, 6}},
		{"not equal to a value past the scale", weight("n", "10.001"), nil, []int{1, 2, 3, 4, 5, 6}},
		{"greater than the largest value", weight("gt", "1000000"), map[string]string{"filter[weight]__gt": ""}, nil},
		{"less than past the largest value", weight("lt", "1000000"), map[string]string{"filter[weight]__lt": "", "filter[weight]__isnull": "false"}, []int{1, 2, 3, 4, 5}},
		{"greater than past the smallest value", weight("gt", "-1000000"), map[string]string{"filter[weight]__gt": "", "filter[weight]__isnull": "false"}, []int{1, 2, 3, 4, 5}},
		{"is empty", []provider.Filter{{Field: "weight", Operator: opEmpty}}, nil, []int{6}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f, p := decimalRacks(t, markRackWeight)
			res, err := p.Query(context.Background(), provider.QuerySpec{ObjectType: "dcim/racks", Filters: tc.filters, Ordering: "id"})
			if err != nil {
				t.Fatalf("Query: %v", err)
			}
			if got := rackIDs(t, res); !slices.Equal(got, tc.ids) {
				t.Errorf("ids %v, want %v", got, tc.ids)
			}
			for key, want := range tc.sent {
				r, ok := f.requestWith("dcim/racks", key)
				switch {
				case want == "" && ok:
					t.Errorf("sent %s=%s, want it not sent", key, r.query.Get(key))
				case want != "" && (!ok || r.query.Get(key) != want):
					t.Errorf("%s sent %v %q, want %q", key, ok, r.query.Get(key), want)
				}
			}
		})
	}
}

// A marked decimal reads as NetBox mode reads it: a number (NetBox's API
// sends 10.5, the replica the text "10.50"), typed and sortable as one, and
// sorted by its value.
func TestQueryReadsAndSortsAMarkedDecimalAsANumber(t *testing.T) {
	f, p := decimalRacks(t, markRackWeight)
	ctx := context.Background()

	fields, err := p.Fields(ctx, "dcim/racks")
	if err != nil {
		t.Fatal(err)
	}
	i := slices.IndexFunc(fields, func(fl provider.Field) bool { return fl.Name == "weight" })
	if i < 0 || fields[i] != (provider.Field{Name: "weight", Type: provider.FieldTypeNumber, Sortable: true}) {
		t.Fatalf("fields %v, want weight a sortable number", fields)
	}

	for _, tc := range []struct {
		ordering string
		want     []interface{}
	}{
		{"weight", []interface{}{9.0, 10.0, 10.01, 10.5, 11.0, nil}},
		{"-weight", []interface{}{11.0, 10.5, 10.01, 10.0, 9.0, nil}},
	} {
		f.forget()
		res, err := p.Query(ctx, provider.QuerySpec{ObjectType: "dcim/racks", Fields: []string{"id", "weight"}, Ordering: tc.ordering})
		if err != nil {
			t.Fatalf("ordering %s: %v", tc.ordering, err)
		}
		if r, ok := f.requestWith("dcim/racks", "sort"); !ok || r.query.Get("sort") != tc.ordering {
			t.Errorf("ordering %s: sort sent %v %q", tc.ordering, ok, r.query.Get("sort"))
		}
		var got []interface{}
		for _, row := range res.Rows {
			got = append(got, row["weight"])
		}
		if !slices.Equal(got, tc.want) {
			t.Errorf("ordering %s: weights %#v, want %#v", tc.ordering, got, tc.want)
		}
		for _, n := range res.Notes {
			if strings.Contains(n, "not sorted") {
				t.Errorf("ordering %s: note %q", tc.ordering, n)
			}
		}
	}
}

// The editor offers on a marked decimal what NetBox has on it and a query
// accepts; on an unmarked one, only is-empty and has-any-value, as before.
func TestFilterFieldsOfferNumberOperatorsOnAMarkedDecimal(t *testing.T) {
	operators := func(mark func(*fakeService)) []string {
		_, p := decimalRacks(t, mark)
		ff, err := p.FilterFields(context.Background(), "dcim/racks")
		if err != nil {
			t.Fatal(err)
		}
		for _, fl := range ff {
			if fl.Name == "weight" {
				return fl.Operators
			}
		}
		return nil
	}
	got := operators(markRackWeight)
	for _, op := range []string{opExact, "n", opGT, opGTE, opLT, opLTE, opEmpty, opNEmpty} {
		if !slices.Contains(got, op) {
			t.Errorf("marked weight offers %q, missing %q", got, op)
		}
	}
	if got := operators(nil); !slices.Equal(got, []string{opEmpty, opNEmpty}) {
		t.Errorf("unmarked weight offers %q, want is-empty and has-any-value alone", got)
	}
}

// Without the marker — an older replica-cache build, a column outside its
// allowlist, or a marker that cannot be a DECIMAL — the filter is refused by
// name as before, and nothing is sent.
func TestQueryRefusesADecimalWithoutAUsableMarker(t *testing.T) {
	for name, mark := range map[string]func(*fakeService){
		"no marker":            nil,
		"no precision":         func(f *fakeService) { f.markDecimal("dcim/racks", "weight", 0, 0) },
		"scale past precision": func(f *fakeService) { f.markDecimal("dcim/racks", "weight", 2, 3) },
		"another logical type": func(f *fakeService) {
			f.markDecimal("dcim/racks", "weight", 8, 2)
			e := f.schema.Entities["/v1/dcim/racks"]
			e.Columns[2].LogicalType = "MONEY"
			f.schema.Entities["/v1/dcim/racks"] = e
		},
	} {
		t.Run(name, func(t *testing.T) {
			f, p := decimalRacks(t, mark)
			_, err := p.Query(context.Background(), provider.QuerySpec{ObjectType: "dcim/racks",
				Filters: []provider.Filter{{Field: "weight", Operator: opGT, Value: "9"}}})
			var unsupported *UnsupportedFilterError
			if !errors.As(err, &unsupported) || !strings.Contains(unsupported.Reason, "stores weight as text") {
				t.Fatalf("err %v, want the decimal refusal", err)
			}
			if _, sent := f.requestWith("dcim/racks", "filter[weight]__gt"); sent {
				t.Error("a refused filter was sent")
			}
		})
	}
}

// A decimal filter is lifted onto the column its name names, which holds only
// while every NetBox decimal filter is named after a DecimalField of its own
// model and ends in one of the lookups below. A regenerated vocabulary that
// breaks either (a decimal reached through a relation, a new lookup) fails
// here, before it can be read onto the wrong column.
func TestVocabDecimalFiltersNameTheirOwnColumn(t *testing.T) {
	decimalFields := map[string][]string{
		"circuits_circuit":                  {"distance"},
		"dcim_cable":                        {"length"},
		"dcim_device":                       {"latitude", "longitude", "position"},
		"dcim_devicetype":                   {"u_height", "weight"},
		"dcim_interface":                    {"rf_channel_frequency", "rf_channel_width"},
		"dcim_moduletype":                   {"weight"},
		"dcim_rack":                         {"weight"},
		"dcim_racktype":                     {"weight"},
		"dcim_site":                         {"latitude", "longitude"},
		"extras_customfield":                {"validation_maximum", "validation_minimum"},
		"virtualization_virtualmachine":     {"vcpus"},
		"virtualization_virtualmachinetype": {"default_vcpus"},
		"wireless_wirelesslink":             {"distance"},
	}
	seen := 0
	for table, names := range loadVocab() {
		for name, alts := range names {
			for _, alt := range alts {
				if alt.Kind != kindRefuse || alt.Reason != "decimal" {
					continue
				}
				seen++
				column, suffix, _ := strings.Cut(name, "__")
				if _, ok := decimalLookups[suffix]; !ok {
					t.Errorf("%s %s: lookup %q is not one a decimal filter is lifted with", table, name, suffix)
				}
				if !slices.Contains(decimalFields[table], column) {
					t.Errorf("%s %s: %s is not a DecimalField of the model", table, name, column)
				}
			}
		}
	}
	if seen == 0 {
		t.Fatal("no decimal filter in the vocabulary")
	}
}

// A comparison takes a number on a marked decimal, as >= and = already do: one
// the replica cannot read is refused here with the reason, not sent for the
// replica's 400.
func TestQueryRefusesANonNumberComparedWithAMarkedDecimal(t *testing.T) {
	for _, op := range []string{opGT, opLT} {
		for _, value := range []string{"1e1", "abc", "0x10"} {
			f, p := decimalRacks(t, markRackWeight)
			_, err := p.Query(context.Background(), provider.QuerySpec{ObjectType: "dcim/racks",
				Filters: []provider.Filter{{Field: "weight", Operator: op, Value: value}}})
			var unsupported *UnsupportedFilterError
			if !errors.As(err, &unsupported) || !strings.Contains(unsupported.Reason, "takes a number") {
				t.Errorf("weight %s %s: err %v, want the number refusal", op, value, err)
			}
			if len(f.sentWith("dcim/racks", "filter[weight]__"+op)) != 0 {
				t.Errorf("weight %s %s was sent", op, value)
			}
		}
	}
}

// A nested column reads as its own table does, so a marked decimal reached
// through a reference (a device's device_type__weight) is a number too.
func TestQueryNestedMarkedDecimalIsANumber(t *testing.T) {
	f := nestedWorld()
	f.addColumns("dcim/device-types", "weight:VARCHAR")
	f.markDecimal("dcim/device-types", "weight", 8, 2)
	f.entities["dcim/device-types"][0]["weight"] = "10.50"
	f.entities["dcim/device-types"][1]["weight"] = nil
	res := nestedQuery(t, f, provider.QuerySpec{Fields: []string{"name", "device_type__weight"}, Ordering: "id"})
	if got, want := nestedValues(res, "device_type__weight"), []interface{}{10.5, nil, nil, 10.5}; !slices.Equal(got, want) {
		t.Errorf("device_type__weight %#v, want %#v", got, want)
	}
}
