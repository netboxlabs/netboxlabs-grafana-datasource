package netbox

import (
	"context"
	"fmt"
	"strings"

	"github.com/netboxlabs/netboxlabs-grafana-datasource/pkg/provider"
)

// checkScopeFilters refuses a filter NetBox would ignore on a scope listing.
//
// NetBox answers a query parameter it doesn't know with 200 and every row (see
// deviceScopeParam), so a misspelled field, or an operator the field doesn't
// take (tenant__empty), doesn't fail a scope: it widens it, to the whole
// address table, or to all of a prefix where the typo meant a tenant within
// it, and a rule joins against that without a word. FiltersNarrow can't see
// it: it only asks that something be sent.
//
// Each filter is judged as the parameter it is sent as (filterParam), against
// the parameters the endpoint declares in the schema (parseFilterSchema), so a
// lookup NetBox takes but the editor doesn't offer passes. A cf_<name> is
// judged by name against the custom-field list instead (unknownCustomField),
// because the schema never lists custom fields; its lookup isn't judged, nor
// whether the field applies to this object type. A row that sends nothing
// isn't judged. The schema's refusal comes first, then the custom fields'.
//
// The check can only refuse what it can see. A schema not ready within the
// call's schema budget (budgetedSchema), or one that doesn't list the
// endpoint, and a custom-field list that can't say, skip it, and the scope is
// listed as before: a cold or failing read must not fail a rule that may be
// right. The schema read carries on past the budget and fills the cache, so
// the next evaluation is judged.
func (p *Provider) checkScopeFilters(ctx context.Context, objectType string, filters []provider.Filter) error {
	var params, custom []string
	for _, f := range filters {
		key, _, ok := filterParam(f)
		if !ok {
			continue
		}
		if strings.HasPrefix(key, cfPrefix) {
			// NetBox doesn't allow __ in a custom field's name, so the first
			// one starts the lookup.
			name, _, _ := strings.Cut(key, "__")
			custom = append(custom, name)
			continue
		}
		params = append(params, key)
	}
	if len(params) > 0 {
		entry, err := p.budgetedSchema(ctx)
		if declared := entry.params[objectType]; err == nil && len(declared) > 0 {
			for _, k := range params {
				if !declared[k] {
					return &unknownFilterError{objectType: objectType, param: k}
				}
			}
		}
	}
	if len(custom) > 0 {
		if name, ok := p.unknownCustomField(ctx, custom); ok {
			return &unknownFilterError{objectType: objectType, param: name}
		}
	}
	return nil
}

// unknownFilterError is a filter NetBox doesn't list for the object type,
// refused before it was sent (checkScopeFilters).
type unknownFilterError struct{ objectType, param string }

func (e *unknownFilterError) Error() string {
	return fmt.Sprintf("netbox: %s lists no filter %q, and NetBox would ignore it", e.objectType, e.param)
}

// Classification reports it as the query's: it can't be answered as written.
func (e *unknownFilterError) Classification() *provider.UpstreamError {
	return &provider.UpstreamError{Kind: provider.ErrorKindUnknownFilter, Filter: logSafe(e.param), ObjectType: e.objectType}
}
