package netbox

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/netboxlabs/netboxlabs-grafana-datasource/pkg/provider"
)

// checkScopeFilters refuses a filter NetBox would ignore on a scope listing of
// objectType, whose model (app_label.model) custom fields are assigned to.
//
// NetBox answers a query parameter it doesn't know with 200 and every row (see
// deviceScopeParam), so a misspelled field, or an operator the field doesn't
// take (tenant__empty), doesn't fail a scope: it widens it, to the whole
// address table, or to all of a prefix where the typo meant a tenant within
// it, and a rule joins against that without a word. FiltersNarrow can't see
// it: it only asks that something be sent.
//
// Each filter is judged as the parameter it is sent as (filterParam):
//
//   - One that pages or shapes the response (nonFilterParams, startParam) is
//     refused outright. NetBox takes it, but it narrows nothing.
//   - A cf_<name> is judged against the custom-field list, because the schema
//     never lists custom fields (customFieldScopeFilter).
//   - Anything else against the parameters the endpoint declares in the schema
//     (parseFilterSchema), so a lookup NetBox takes but the editor doesn't
//     offer passes.
//
// A row that sends nothing isn't judged. The schema's refusal comes first,
// then the custom fields'.
//
// Both are cached, and the custom-field list holds only what the token may
// see, so either can call a parameter unknown that NetBox applies: one added
// by an upgrade since the schema was read, a field the token can't list. So a
// filter they would refuse is refused only once NetBox confirms it ignores it
// (netBoxIgnores).
//
// The check can only refuse what it can see. A schema not ready within the
// call's schema budget (budgetedSchema), or one that doesn't list the
// endpoint, and a custom-field list that can't say, skip it, and the scope is
// listed as before: a cold or failing read must not fail a rule that may be
// right. The schema read carries on past the budget and fills the cache, so
// the next evaluation is judged; one that fails is remembered for
// schemaRetryTTL rather than asked for again on every evaluation.
func (p *Provider) checkScopeFilters(ctx context.Context, objectType, model string, filters []provider.Filter) error {
	var params []string
	var custom []customScopeFilter
	for _, f := range filters {
		key, _, ok := filterParam(f)
		if !ok {
			continue
		}
		if nonFilterParams[key] || key == startParam {
			return &unknownFilterError{objectType: objectType, param: key}
		}
		if strings.HasPrefix(key, cfPrefix) {
			custom = append(custom, splitCustomFieldParam(key))
			continue
		}
		params = append(params, key)
	}
	if len(params) > 0 {
		entry, err := p.budgetedSchema(ctx)
		if declared := entry.params[objectType]; err == nil && len(declared) > 0 {
			for _, k := range params {
				if !declared[k] && p.confirmIgnored(ctx, objectType, k, func(pos string) bool { return declared[pos] }) {
					return &unknownFilterError{objectType: objectType, param: k}
				}
			}
		}
	}
	if len(custom) > 0 {
		// A field assigned to model or given exact matching since the list
		// was read looks unfilterable: a list old enough is read again before
		// that refuses anything, as a missing name is.
		index, ok := p.customFieldList(ctx, func(index customFieldIndex) bool {
			return slices.ContainsFunc(custom, func(c customScopeFilter) bool { return !customFieldScopeFilter(index, c, model) })
		})
		if ok {
			for _, c := range custom {
				listed := index.knows(c.column)
				if !customFieldScopeFilter(index, c, model) && p.confirmIgnored(ctx, objectType, c.key, func(string) bool { return listed }) {
					return &unknownFilterError{objectType: objectType, param: c.key}
				}
			}
		}
	}
	return nil
}

// probeValue is a filter value no NetBox row holds (netBoxIgnores).
const probeValue = "gfds-probe-7c1e9a"

// negatedLookups maps each negated lookup NetBox builds to its positive form,
// "" for an exact match. NetBox builds both from one lookup map.
var negatedLookups = map[string]string{"n": "", "nic": "ic", "nie": "ie", "nisw": "isw", "niew": "iew"}

// confirmIgnored reports whether to refuse key, a parameter a cached source
// (the schema, the custom-field list) says NetBox ignores, by asking NetBox
// (netBoxIgnores). A negated lookup can't be asked: on a value no row holds it
// matches every row whether NetBox applies it or not. So when the source
// knows the filter it negates (knows, given that filter's parameter), the
// source's word stands; otherwise that filter is asked, and the negation is
// refused when NetBox ignores it.
func (p *Provider) confirmIgnored(ctx context.Context, objectType, key string, knows func(positive string) bool) bool {
	positive, negated := positiveParam(key)
	if negated && knows(positive) {
		return true
	}
	return p.netBoxIgnores(ctx, objectType, positive)
}

// netBoxIgnores asks NetBox whether it ignores the query parameter key on
// objectType's list endpoint.
//
// NetBox answers a parameter it ignores with every row, whatever the value. So
// key is sent with a value no row holds, then with true and with false, one
// brief row each: a filter NetBox applies answers 400 (it validates the
// value), or no rows, or for a boolean filter, which drops a value it can't
// read, a different count on true or false. Three equal counts are compared
// with the count of every row: equal, NetBox ignores key.
//
// Only that is an ignore. A failed request or a context that ends can't say,
// and the filter is let through. A settled answer is kept for cacheTTL per
// branch, so a rule refused on every evaluation doesn't ask again each time.
func (p *Provider) netBoxIgnores(ctx context.Context, objectType, key string) bool {
	ctx, branch := p.client.pinBranch(ctx)
	cacheKey := branch + "\x00" + objectType + "\x00" + key
	p.mu.Lock()
	if v, ok := p.ignoredParams[cacheKey]; ok && time.Now().Before(v.until) {
		p.mu.Unlock()
		return v.ignored
	}
	p.mu.Unlock()

	ignored, settled := p.probeIgnored(ctx, objectType, key)
	if settled {
		p.mu.Lock()
		if p.ignoredParams == nil {
			p.ignoredParams = map[string]ignoredParam{}
		}
		dropExpired(p.ignoredParams, time.Now(), func(v ignoredParam) time.Time { return v.until })
		p.ignoredParams[cacheKey] = ignoredParam{ignored: ignored, until: time.Now().Add(cacheTTL)}
		p.mu.Unlock()
	}
	return ignored
}

// ignoredParam is netBoxIgnores' settled answer about one parameter.
type ignoredParam struct {
	ignored bool
	until   time.Time
}

// probeIgnored is netBoxIgnores' requests. settled is false when they can't
// say.
func (p *Provider) probeIgnored(ctx context.Context, objectType, key string) (ignored, settled bool) {
	count := func(q url.Values) (n int, applied, ok bool) {
		q.Set("brief", "true")
		res, err := p.fetchList(ctx, objectType, q, 1, false)
		var apiErr *APIError
		if errors.As(err, &apiErr) && apiErr.Status == http.StatusBadRequest {
			return 0, true, true
		}
		if err != nil || !res.totalKnown {
			return 0, false, false
		}
		return res.total, false, true
	}
	seen := -1
	for _, v := range []string{probeValue, "true", "false"} {
		n, applied, ok := count(url.Values{key: {v}})
		switch {
		case !ok:
			return false, false
		case applied || n == 0 || (seen >= 0 && n != seen):
			return false, true
		}
		seen = n
	}
	total, _, ok := count(url.Values{})
	if !ok {
		return false, false
	}
	return seen == total, true
}

// positiveParam is key with a negated lookup (negatedLookups) turned into its
// positive form, and negated true; otherwise key itself. A cf_ parameter is
// split as splitCustomFieldParam does.
func positiveParam(key string) (positive string, negated bool) {
	base, lookup := key, ""
	if strings.HasPrefix(key, cfPrefix) {
		c := splitCustomFieldParam(key)
		base, lookup = c.column, c.lookup
	} else if i := strings.LastIndex(key, "__"); i >= 0 {
		base, lookup = key[:i], key[i+2:]
	}
	pos, ok := negatedLookups[lookup]
	switch {
	case !ok:
		return key, false
	case pos == "":
		return base, true
	default:
		return base + "__" + pos, true
	}
}

// customScopeFilter is a cf_ parameter split into the custom field's column
// (cf_<name>) and the lookup after it, "" for an exact match.
type customScopeFilter struct{ key, column, lookup string }

// splitCustomFieldParam splits a cf_ parameter at its last "__". NetBox
// doesn't allow "__" inside a custom field's name, and no lookup has one, so
// the last is the lookup's, even when the name starts or ends with "_"
// (cf__legacy__gte, cf_owner___ic). One inside "cf_" itself is the name's.
func splitCustomFieldParam(key string) customScopeFilter {
	if i := strings.LastIndex(key, "__"); i >= len(cfPrefix) {
		return customScopeFilter{key: key, column: key[:i], lookup: key[i+2:]}
	}
	return customScopeFilter{key: key, column: key}
}

// customFieldScopeFilter reports whether NetBox's filterset for model has the
// custom-field parameter c, as NetBox builds them (NetBoxModelFilterSet and
// CustomField.to_filter, read on 4.7.7, and every kind of field below but
// object measured there): a field it doesn't have isn't there; nor is one not
// assigned to model, one with filtering disabled, or a JSON one, which NetBox
// can't filter. __empty is never refused. Other lookups follow
// customFieldLookups. A field the list doesn't place on any object type is
// judged by name only.
func customFieldScopeFilter(index customFieldIndex, c customScopeFilter, model string) bool {
	if !index.knows(c.column) {
		return false
	}
	typ := index.known[c.column]
	f := index.filters[c.column]
	if f.objectTypes != nil && !slices.Contains(f.objectTypes, model) {
		return false
	}
	if f.logic == "disabled" || typ == "json" {
		return false
	}
	if c.lookup == "" || c.lookup == "empty" {
		return true
	}
	lookups, judged := customFieldLookups(typ, f.logic)
	return !judged || lookups[c.lookup]
}

// The lookups NetBox adds to a custom-field filter, by the filter's kind
// (FILTER_NUMERIC_BASED_LOOKUP_MAP and FILTER_CHAR_BASED_LOOKUP_MAP; a
// multiselect's array map has the char map's names), as read on NetBox 4.7.7.
var (
	numericCustomFieldLookups = map[string]bool{"n": true, "lt": true, "lte": true, "gt": true, "gte": true, "empty": true}
	charCustomFieldLookups    = map[string]bool{
		"n": true, "ic": true, "nic": true, "ie": true, "nie": true, "isw": true, "nisw": true,
		"iew": true, "niew": true, "regex": true, "iregex": true, "empty": true,
	}
	emptyCustomFieldLookups = map[string]bool{"empty": true}
)

// customFieldLookups is the set of lookups NetBox builds for a custom field of
// typ with filter logic, and whether typ is one this knows. A number, date or
// object takes the numeric lookups, and a select, multiselect, or text, long
// text or URL with exact logic the char ones. Loose text matches with a
// contains, which NetBox doesn't extend, and a boolean takes no lookup, so
// both take only __empty. A type not here (multiobject, one NetBox adds
// later) isn't judged.
func customFieldLookups(typ, logic string) (map[string]bool, bool) {
	switch typ {
	case "integer", "decimal", "date", "datetime", "object":
		return numericCustomFieldLookups, true
	case "text", "longtext", "url":
		if logic == "loose" {
			return emptyCustomFieldLookups, true
		}
		return charCustomFieldLookups, true
	case "select", "multiselect":
		return charCustomFieldLookups, true
	case "boolean":
		return emptyCustomFieldLookups, true
	}
	return nil, false
}

// unknownFilterError is a filter NetBox doesn't list for the object type,
// refused before it was sent (checkScopeFilters).
type unknownFilterError struct{ objectType, param string }

func (e *unknownFilterError) Error() string {
	return fmt.Sprintf("netbox: %s has no filter %q; NetBox ignores it", e.objectType, e.param)
}

// Classification reports it as the query's: it can't be answered as written.
func (e *unknownFilterError) Classification() *provider.UpstreamError {
	return &provider.UpstreamError{Kind: provider.ErrorKindUnknownFilter, Filter: logSafe(e.param), ObjectType: e.objectType}
}
