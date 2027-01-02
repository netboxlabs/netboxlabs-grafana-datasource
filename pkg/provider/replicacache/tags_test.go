package replicacache

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/netboxlabs/netboxlabs-grafana-datasource/pkg/provider"
)

// The replica's tag filter, as a staging replica serves it (2026-12-16, GET
// /v1/_meta/schema): dcim/devices, dcim/modules, dcim/module-bays and
// dcim/module-types each list virtual_filters [{"name":"tag_id",
// "operators":["eq"]}], answered through extras_taggeditem.

// taggedVocabDevices is vocabDevices with the replica's tag filter and the
// tables it reads, fed.
func taggedVocabDevices() served {
	s := vocabDevices()
	s.e.VirtualFilters = map[string][]string{"tag_id": {"eq"}}
	s.c.Entities[s.objectType] = s.e
	s.c.Entities["extras/tags"] = entity{Table: "extras_tag", PrimaryKey: "id", Ingested: true}
	s.c.Entities["extras/tagged-items"] = entity{Table: "extras_taggeditem", PrimaryKey: "id", Ingested: true}
	return s
}

func tagFake() *fakeService {
	f := newFakeService()
	f.addTags()
	f.entities["dcim/devices"] = []map[string]interface{}{deviceFixture(1, "a", 4001), deviceFixture(2, "b", 4001), deviceFixture(3, "c", 4001)}
	return f
}

func TestCatalog_ReadsTheTagFilter(t *testing.T) {
	f := newFakeService()
	f.addTags()
	c, err := newTestProvider(t, f).catalogue(context.Background(), false)
	if err != nil {
		t.Fatal(err)
	}
	if ops, ok := c.Entities["dcim/devices"].virtualFilter("tag_id"); !ok || !slices.Equal(ops, []string{"eq"}) {
		t.Errorf("devices tag_id = %v %v, want [eq]", ops, ok)
	}
	if _, ok := c.Entities["dcim/sites"].virtualFilter("tag_id"); ok {
		t.Error("sites list no virtual filter")
	}
}

// virtual_filters is optional, and one in a shape this datasource cannot read
// is no tag filter, not a catalogue that cannot be decoded.
func TestCatalog_AnUnreadableTagFilterIsNoTagFilter(t *testing.T) {
	for _, block := range []string{`["tag_id"]`, `{"tag_id":["eq"]}`, `[{"name":"tag_id","operators":"eq"}]`} {
		e := schemaEntity{Table: "dcim_device", PrimaryKey: "id", Ingested: true, VirtualFilters: json.RawMessage(block)}
		if got := e.toEntity(); got.filtersTags() {
			t.Errorf("%s: read as %v, want no tag filter", block, got.VirtualFilters)
		}
	}
	doc := `{"snapshot_complete":true,"entities":{"/v1/dcim/devices":{"table":"dcim_device","primary_key":"id","ingested":true,"columns":[],"virtual_filters":["tag_id"]}}}`
	var d schemaDoc
	if err := json.Unmarshal([]byte(doc), &d); err != nil {
		t.Fatalf("a schema with an unreadable virtual_filters block does not decode: %v", err)
	}
}

// One tag, by id, goes to the replica as written. NetBox ANDs a tag given
// twice with itself, which is the tag.
func TestTagID_IsSentAsTheReplicasTagFilter(t *testing.T) {
	s := taggedVocabDevices()
	want := provider.Filter{Field: "tag_id", Value: "7", Label: "tag_id"}
	wantFilters(t, s.translate(t, provider.Filter{Field: "tag_id", Value: "7"}), want)
	wantFilters(t, s.translate(t, provider.Filter{Field: "tag_id", Value: "7,7"}), want)
	wantFilters(t, s.translate(t, provider.Filter{Field: "tag_id", Value: "7"}, provider.Filter{Field: "tag_id", Value: "7"}), want)
}

// What the replica's filter cannot say is refused, saying why: it takes one
// tag, by id, with equality alone. A value NetBox's form refuses is refused in
// its words, every value read before any is compared.
func TestTagID_RefusesWhatTheReplicaCannotAnswer(t *testing.T) {
	takes := " NetBox mode answers the same; tag_id takes the id of an object in extras/tags, as a plain whole number"
	slug := "tag filters on tags by slug, and this replica filters on tags by id alone; filter on tag_id with the tag's id, or " + netboxModeAdvice
	for _, c := range []struct {
		filter provider.Filter
		reason string
	}{
		{provider.Filter{Field: "tag_id", Value: "7,9"}, "NetBox returns the objects carrying every tag given, and this replica filters on one tag at a time; select one tag, or " + netboxModeAdvice},
		{provider.Filter{Field: "tag_id", Operator: "n", Value: "7"}, "tag_id__n leaves out the objects carrying a tag, and this replica can only select them; " + netboxModeAdvice},
		{provider.Filter{Field: "tag_id__any", Value: "7"}, "tag_id__any matches the objects carrying any of several tags, and this replica filters on one tag at a time; " + netboxModeAdvice},
		{provider.Filter{Field: "tag_id", Value: "abc"}, "“abc” is not a valid value." + takes},
		{provider.Filter{Field: "tag_id", Value: "7,abc"}, "“abc” is not a valid value." + takes},
		{provider.Filter{Field: "tag_id", Value: "01"}, "Select a valid choice. 01 is not one of the available choices." + takes},
		{provider.Filter{Field: "tag", Value: "core"}, slug},
		{provider.Filter{Field: "tag", Operator: "n", Value: "core"}, slug},
	} {
		u := taggedVocabDevices().refusal(t, c.filter)
		if u.Reason != c.reason || u.Field != c.filter.Field || u.Operator != c.filter.Operator {
			t.Errorf("%+v: refused %q on %s %q,\nwant %q", c.filter, u.Reason, u.Field, u.Operator, c.reason)
		}
	}
}

func TestTagID_ReadsTheObjectsCarryingTheTag(t *testing.T) {
	f := tagFake()
	p := newTestProvider(t, f)
	if got := relatedRows(t, p, "dcim/devices", provider.Filter{Field: "tag_id", Value: "7"}); !slices.Equal(got, []int{1, 3}) {
		t.Errorf("tag_id=7: rows %v, want [1 3]", got)
	}
	if sent := f.sentWith("dcim/devices", "filter[tag_id]__eq"); len(sent) != 1 || sent[0].query.Get("filter[tag_id]__eq") != "7" {
		t.Errorf("devices read %v, want one with filter[tag_id]__eq=7", sent)
	}
	if looked := f.sentWith("extras/tags", "filter[id]__eq"); len(looked) != 1 || looked[0].query.Get("filter[id]__eq") != "7" {
		t.Errorf("tags read %v, want one with filter[id]__eq=7", looked)
	}
	// Module 1 carries edge; device 1 does not.
	if got := relatedRows(t, p, "dcim/devices", provider.Filter{Field: "tag_id", Value: "8"}); !slices.Equal(got, []int{2}) {
		t.Errorf("tag_id=8: rows %v, want [2]", got)
	}
	res, err := p.Query(context.Background(), provider.QuerySpec{ObjectType: "dcim/devices", CountOnly: true, Filters: []provider.Filter{{Field: "tag_id", Value: "7"}}})
	if err != nil || res.Total != 2 {
		t.Errorf("count of tag_id=7 = %v, %v; want 2", res, err)
	}
}

// NetBox refuses a tag it does not have; an empty result would read as
// nothing wrong to an alert rule.
func TestTagID_ATagNetBoxDoesNotHaveIsAnInvalidChoice(t *testing.T) {
	f := tagFake()
	p := newTestProvider(t, f)
	u := relatedRefusal(t, p, "dcim/devices", provider.Filter{Field: "tag_id", Value: "99"})
	wantReason(t, u, "Select a valid choice. 99 is not one of the available choices. NetBox mode answers the same; tag_id takes the id of an object in extras/tags")
	noRequestsFor(t, f, "dcim/devices")
}

// The tags, or their assignments, not yet on the replica: refused from the
// catalogue before anything is read, and from the route's own 404 when the
// catalogue (up to ten minutes old) still lists them as fed.
func TestTagID_TagsTheReplicaHasNotReceivedAreRefused(t *testing.T) {
	for _, unfed := range []string{"extras/tags", "extras/tagged-items"} {
		f := tagFake()
		f.unfeed(unfed)
		p := newTestProvider(t, f)
		u := relatedRefusal(t, p, "dcim/devices", provider.Filter{Field: "tag_id", Value: "7"})
		wantReason(t, u, "tag_id cannot be answered on this replica: "+unfed+" has received no data (not replicated, or empty in NetBox — the cache cannot tell); "+netboxModeAdvice)
		noRequestsFor(t, f, "dcim/devices", "extras/tags")
	}

	f := tagFake()
	p := newTestProvider(t, f)
	relatedRows(t, p, "dcim/devices", provider.Filter{Field: "tag_id", Value: "7"})
	f.setIngested("extras/tags", false)
	u := relatedRefusal(t, p, "dcim/devices", provider.Filter{Field: "tag_id", Value: "7"})
	wantReason(t, u, "tag_id cannot be answered on this replica: extras/tags has received no data")

	f = tagFake()
	p = newTestProvider(t, f)
	relatedRows(t, p, "dcim/devices", provider.Filter{Field: "tag_id", Value: "7"})
	f.setIngested("extras/tagged-items", false)
	f.forget()
	u = relatedRefusal(t, p, "dcim/devices", provider.Filter{Field: "tag_id", Value: "7"})
	wantReason(t, u, "tag_id cannot be answered on this replica: extras/tagged-items has received no data")
	noRequestsFor(t, f, "dcim/devices")

	// Between that read and the device read, the replica's own 404 says the
	// same, naming both tables: it does not say which has nothing.
	apiErr := &APIError{Status: 404, URL: "https://cache.example/v1/dcim/devices?filter%5Btag_id%5D__eq=7&limit=100", Message: "no data received for this entity"}
	c := apiErr.Classification()
	want := "dcim/devices, or the tag assignments its tag_id filter reads, has received no data on this replica (not replicated, or empty in NetBox — the cache cannot tell)."
	if c.Kind != provider.ErrorKindNotReplicated || c.Detail != want {
		t.Errorf("classified %s %q,\nwant not-replicated %q", c.Kind, c.Detail, want)
	}
}

// A type the replica has no tag filter on keeps NetBox mode's.
func TestTagFilters_OnATypeWithoutOneAreRefused(t *testing.T) {
	for _, f := range []provider.Filter{{Field: "tag", Value: "core"}, {Field: "tag_id", Value: "7"}, {Field: "tag_id", Operator: "n", Value: "7"}} {
		u := vocabDevices().refusal(t, f)
		base, _, _ := strings.Cut(f.Field, "__")
		want := base + " filters on tags, and this replica has no tag filter on this object type; " + netboxModeAdvice
		if u.Reason != want {
			t.Errorf("%+v: refused %q, want %q", f, u.Reason, want)
		}
	}
}

// A result filtered by tag is as old as the assignments the replica joined.
func TestTagID_TheResultIsAsOldAsTheAssignments(t *testing.T) {
	f := tagFake()
	f.mu.Lock()
	items := f.schema.Entities["/v1/extras/tagged-items"]
	items.DataAsOf = strp("2026-09-01T00:00:00Z")
	f.schema.Entities["/v1/extras/tagged-items"] = items
	f.mu.Unlock()
	p := newTestProvider(t, f)
	res, err := p.Query(context.Background(), provider.QuerySpec{ObjectType: "dcim/devices", Filters: []provider.Filter{{Field: "tag_id", Value: "7"}}})
	if err != nil {
		t.Fatal(err)
	}
	if res.DataAsOf == nil || !res.DataAsOf.Equal(time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC)) {
		t.Errorf("data as of %v, want the assignments' 2026-09-01", res.DataAsOf)
	}

	// The age is the replica's when the query runs, not the catalogue's, which
	// is up to ten minutes old: a stale one would fail a tight Max data age.
	f.mu.Lock()
	items = f.schema.Entities["/v1/extras/tagged-items"]
	items.DataAsOf = strp("2026-09-22T14:03:11Z")
	f.schema.Entities["/v1/extras/tagged-items"] = items
	f.mu.Unlock()
	res, err = p.Query(context.Background(), provider.QuerySpec{ObjectType: "dcim/devices", Filters: []provider.Filter{{Field: "tag_id", Value: "7"}}})
	if err != nil {
		t.Fatal(err)
	}
	if res.DataAsOf == nil || !res.DataAsOf.Equal(time.Date(2026, 9, 22, 14, 3, 11, 0, time.UTC)) {
		t.Errorf("data as of %v after the assignments moved on, want 2026-09-22T14:03:11Z", res.DataAsOf)
	}
}

// The editor offers tag_id, equality alone, where the replica answers it.
func TestTagID_TheEditorOffersItWhereTheReplicaAnswersIt(t *testing.T) {
	offered := func(f *fakeService) []string {
		fields, err := newTestProvider(t, f).FilterFields(context.Background(), "dcim/devices")
		if err != nil {
			t.Fatal(err)
		}
		for _, ff := range fields {
			if ff.Name == "tag_id" {
				return ff.Operators
			}
			if ff.Name == "tag" {
				t.Errorf("tag offered: %v", ff.Operators)
			}
		}
		return nil
	}
	if ops := offered(tagFake()); !slices.Equal(ops, []string{opExact}) {
		t.Errorf("tag_id offered with %q, want equality alone", ops)
	}
	f := tagFake()
	f.unfeed("extras/tagged-items")
	if ops := offered(f); ops != nil {
		t.Errorf("tag_id offered with %q while the assignments have no data", ops)
	}
	if ops := offered(newFakeService()); ops != nil {
		t.Errorf("tag_id offered with %q on a replica without the tag filter", ops)
	}
}
