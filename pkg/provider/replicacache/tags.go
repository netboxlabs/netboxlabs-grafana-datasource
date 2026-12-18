package replicacache

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/netboxlabs/netboxlabs-grafana-datasource/pkg/provider"
)

// NetBox's tag_id (extras/filters.py, TagIDFilter) is a ModelMultipleChoiceFilter
// on tags__id with conjoined=True: several values select the objects carrying
// every one, __any those carrying any, __n leaves out those carrying one, and a
// value naming no tag is 400 "Select a valid choice. 7 is not one of the
// available choices." (NetBox 4.6). A replica-cache build that joins tags lists
// tag_id among an entity's virtual_filters, with eq alone (staging, 2026-12-16:
// dcim/devices, dcim/modules, dcim/module-bays and dcim/module-types;
// filter[tag_id]__in is 400 "invalid filter", the key twice 400 "duplicate
// filter", and while the assignments have received nothing every value is 404
// "no data received for this entity"). So one tag, by id, is sent as written,
// once NetBox's checks pass; the rest is refused, saying why, as tag (by slug) is.

const (
	tagIDFilter     = "tag_id"
	tagTable        = "extras_tag"
	taggedItemTable = "extras_taggeditem"
)

// filtersTags reports whether the replica answers tag_id on the entity.
func (e entity) filtersTags() bool {
	ops, ok := e.virtualFilter(tagIDFilter)
	return ok && slices.Contains(ops, "eq")
}

// tagTables are the tables tag_id reads: the tags, which a value is looked up
// in, and their assignments, which the replica joins.
type tagTables struct {
	tagsType, itemsType string
	tags, items         entity
}

// tagTablesOf finds the tag tables in the catalogue, or says why tag_id cannot
// be answered: a value checked against no tags is NetBox's invalid choice, and
// a join with no assignments matches nothing while looking healthy.
func tagTablesOf(c *catalog) (tagTables, string) {
	var t tagTables
	tagsType, tags, ok := c.servedTable(tagTable)
	if !ok {
		return t, tagsNotServedReason("extras/tags")
	}
	itemsType, items, ok := c.servedTable(taggedItemTable)
	if !ok {
		return t, tagsNotServedReason("extras/tagged-items")
	}
	switch {
	case !tags.Ingested:
		return t, tagsUnfedReason(tagsType)
	case !items.Ingested:
		return t, tagsUnfedReason(itemsType)
	}
	return tagTables{tagsType: tagsType, itemsType: itemsType, tags: tags, items: items}, ""
}

func tagsNotServedReason(objectType string) string {
	return fmt.Sprintf("tag_id cannot be answered on this replica: it does not serve %s; %s", objectType, netboxModeAdvice)
}

func tagsUnfedReason(objectType string) string {
	return fmt.Sprintf("tag_id cannot be answered on this replica: %s has received no data (not replicated, or empty in NetBox — the cache cannot tell); %s", objectType, netboxModeAdvice)
}

// tagsReason is the refusal of tag or tag_id, with any lookup, that the
// translation does not answer, or "": tag_id on an entity the replica tags is
// translated (tagID).
func tagsReason(base string, e entity) string {
	switch {
	case !e.filtersTags():
		return base + " filters on tags, and this replica has no tag filter on this object type; " + netboxModeAdvice
	case base == "tag":
		return "tag filters on tags by slug, and this replica filters on tags by id alone; filter on tag_id with the tag's id, or " + netboxModeAdvice
	}
	return ""
}

// tagID translates the rows of tag_id, or one of its lookups, on an entity the
// replica tags: NetBox's checks of the values that need no read, in its order
// (every value it cannot parse first), then one tag, sent as written.
func (tr translation) tagID(name string, first provider.Filter, values []string) ([]provider.Filter, bool, error) {
	switch name {
	case tagIDFilter + "__n":
		return refused(first, name+" leaves out the objects carrying a tag, and this replica can only select them; "+netboxModeAdvice)
	case tagIDFilter + "__any":
		return refused(first, name+" matches the objects carrying any of several tags, and this replica filters on one tag at a time; "+netboxModeAdvice)
	}
	takes := tagIDTakes(tr.c)
	for _, v := range values {
		if _, ok := pythonInt(v); !ok {
			return refused(first, fmt.Sprintf("“%s” is not a valid value. NetBox mode answers the same; %s", v, takes))
		}
	}
	for _, v := range values {
		if id, _ := pythonInt(v); strconv.FormatInt(id, 10) != v {
			return refused(first, tagInvalidChoice(v, takes))
		}
	}
	if values = slices.Compact(slices.Sorted(slices.Values(values))); len(values) > 1 {
		return refused(first, "NetBox returns the objects carrying every tag given, and this replica filters on one tag at a time; select one tag, or "+netboxModeAdvice)
	}
	return []provider.Filter{{Field: tagIDFilter, Value: values[0], Label: first.Field}}, false, nil
}

// tagIDTakes ends a refusal of a value with what tag_id takes, as a related
// filter's does (relatedName.takes).
func tagIDTakes(c *catalog) string {
	target := "extras/tags"
	if objectType, _, ok := c.servedTable(tagTable); ok {
		target = objectType
	}
	return fmt.Sprintf("tag_id takes the id of an object in %s, as a plain whole number", target)
}

func tagInvalidChoice(v, takes string) string {
	return fmt.Sprintf("Select a valid choice. %s is not one of the available choices. NetBox mode answers the same; %s", v, takes)
}

// checkTagFilter makes NetBox's last check of the tag_id the translation sends
// (one tag, by id): that the tag exists. tagged is whether a tag is filtered
// on; asOf is then the assignments' age, which the result takes on since the
// replica joins them, read now: the catalogue's is up to ten minutes old, and
// would fail a tight Max data age on a replica that is current.
func (p *Provider) checkTagFilter(ctx context.Context, e entity, filters []provider.Filter, c *catalog) (tagged bool, asOf *time.Time, err error) {
	if _, covered := vocabFor(e.Table); !covered || !e.filtersTags() {
		return false, nil, nil
	}
	i := slices.IndexFunc(filters, func(f provider.Filter) bool { return f.Field == tagIDFilter })
	if i < 0 {
		return false, nil, nil
	}
	f := filters[i]
	refuse := func(reason string) error {
		return &UnsupportedFilterError{Field: fieldLabel(f), Operator: operatorLabel(f), Reason: reason}
	}
	t, reason := tagTablesOf(c)
	if reason != "" {
		return false, nil, refuse(reason)
	}
	// The catalogue is up to ten minutes old: a table it lists as fed may
	// answer that it has nothing, which is the same refusal.
	read := func(objectType string, q url.Values) ([]json.RawMessage, *time.Time, error) {
		rows, _, asOf, err := p.client.list(ctx, objectType, q, 1)
		var apiErr *APIError
		if errors.As(err, &apiErr) && apiErr.Classification().Kind == provider.ErrorKindNotReplicated {
			return nil, nil, refuse(tagsUnfedReason(objectType))
		}
		return rows, asOf, err
	}
	pk := t.tags.pk()
	rows, _, err := read(t.tagsType, withFields(url.Values{param(pk, "eq"): {f.Value}}, []string{pk}))
	if err != nil {
		return false, nil, err
	}
	if len(rows) == 0 {
		return false, nil, refuse(tagInvalidChoice(f.Value, tagIDTakes(c)))
	}
	if _, asOf, err = read(t.itemsType, withFields(url.Values{}, []string{t.items.pk()})); err != nil {
		return false, nil, err
	}
	return true, asOf, nil
}

// filtersTags reports whether the failed request carried the tag filter, whose
// assignments the replica joins: their 404 names the entity read.
func (e *APIError) filtersTags() bool {
	u, err := url.Parse(e.URL)
	if err != nil {
		return false
	}
	for k := range u.Query() {
		if strings.HasPrefix(k, "filter["+tagIDFilter+"]") {
			return true
		}
	}
	return false
}
