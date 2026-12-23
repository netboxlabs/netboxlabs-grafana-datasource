package netbox

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/netboxlabs/netboxlabs-grafana-datasource/pkg/provider"
)

// checkScopeFilters is checkFilters for an IP-enrichment scope, which also
// refuses a parameter that pages or shapes the response (responseParam).
// NetBox takes one, but it narrows nothing, and the scope's own listing sets
// those. It is refused before anything is asked.
func (p *Provider) checkScopeFilters(ctx context.Context, objectType string, filters []provider.Filter) error {
	for _, f := range filters {
		if key, _, ok := filterParam(f); ok && responseParam(key) {
			return &unknownFilterError{objectType: objectType, param: key}
		}
	}
	return p.checkFilters(ctx, objectType, filters)
}

// checkFilters refuses a filter NetBox would ignore on a listing of
// objectType.
//
// NetBox answers a query parameter it doesn't know with 200 and every row (see
// deviceScopeParam), so a misspelled field, or an operator the field doesn't
// take (tenant__empty), doesn't fail a query: it widens it. A panel or a
// variable lists the whole table, a count alert counts all of it, a topology
// takes in every device and a scope every address, and nothing says so.
// FiltersNarrow can't see it: it only asks that something be sent.
//
// Each filter is judged as the parameter it is sent as (filterParam):
//
//   - One that pages or shapes the response (responseParam) isn't judged.
//     NetBox applies it, and Query yields its own to a caller's fields or
//     exclude.
//   - One the endpoint declares in the schema (parseFilterSchema) is sent: it
//     is NetBox's own list of what it filters on, lookups the editor doesn't
//     offer included.
//   - Anything else is asked about (netBoxIgnores) and refused when NetBox
//     ignores it. That takes in every cf_<name>, which the schema never lists:
//     asking NetBox, not reading the custom-field list, holds whatever fields
//     the token may see and whatever lookups this NetBox version builds. It
//     also takes in a parameter an upgrade added since the schema was read.
//
// A row that sends nothing isn't judged. Filters are judged in order, and the
// first NetBox ignores is refused.
//
// The check can only refuse what it can see. A schema not ready within the
// call's schema budget (budgetedSchema), or one that doesn't list the
// endpoint, leaves every filter to be asked about, and a filter NetBox's
// answers can't settle is sent: a cold or failing read must not fail a rule
// that may be right. The schema read carries on past the budget and fills the
// cache, so the next evaluation is judged by it; one that fails holds the
// check off it for schemaRetryTTL rather than being asked for again on every
// evaluation (schemaFailedRecently).
func (p *Provider) checkFilters(ctx context.Context, objectType string, filters []provider.Filter) error {
	type param struct {
		key    string
		values []string
	}
	var params []param
	var named bool
	for _, f := range filters {
		key, values, ok := filterParam(f)
		if !ok || responseParam(key) {
			continue
		}
		params = append(params, param{key, values})
		named = named || !strings.HasPrefix(key, cfPrefix)
	}
	var declared map[string]bool
	if named && !p.schemaFailedRecently(ctx) {
		if entry, err := p.budgetedSchema(ctx); err == nil {
			declared = entry.params[objectType]
		}
	}
	// Every filter asked about here shares one count of every row.
	var all rowCount
	for _, q := range params {
		if !declared[q.key] && p.netBoxIgnores(ctx, objectType, q.key, q.values, &all) {
			return &unknownFilterError{objectType: objectType, param: q.key}
		}
	}
	return nil
}

// responseParam reports whether key pages or shapes NetBox's response rather
// than filtering it (nonFilterParams, startParam).
func responseParam(key string) bool { return nonFilterParams[key] || key == startParam }

// probeValue is a filter value no NetBox row holds (positiveIgnored).
const probeValue = "gfds-probe-7c1e9a"

// negatedLookups maps each negated lookup NetBox builds to its positive form,
// "" for an exact match. NetBox builds both from one lookup map.
var negatedLookups = map[string]string{"n": "", "nic": "ic", "nie": "ie", "nisw": "isw", "niew": "iew"}

// netBoxIgnores asks NetBox whether it ignores the parameter key, sent with
// values, on objectType's list endpoint: positiveIgnored, or negationIgnored
// for a negated lookup. Each request is one brief row, read for its count;
// all is the count of every row, read once for the call.
//
// Only answers that settle it refuse anything. A failed request or a context
// that ends can't say, and the filter is sent; so is one the rows as they
// stand can't tell from one NetBox applies (no rows at all, a negation
// whose value none holds), since it narrows nothing NetBox would have
// narrowed, and the next evaluation asks again. A settled answer is kept for
// cacheTTL per branch (a negation's per value too), so a rule refused on every
// evaluation doesn't ask again each time.
func (p *Provider) netBoxIgnores(ctx context.Context, objectType, key string, values []string, all *rowCount) bool {
	ctx, branch := p.client.pinBranch(ctx)
	positive, negated := positiveParam(key)
	cacheKey := branch + "\x00" + objectType + "\x00" + key
	if negated {
		cacheKey += "\x00" + strings.Join(values, "\x00")
	}
	p.mu.Lock()
	if v, ok := p.ignoredParams[cacheKey]; ok && time.Now().Before(v.until) {
		p.mu.Unlock()
		return v.ignored
	}
	p.mu.Unlock()

	var ignored, settled bool
	if negated {
		ignored, settled = p.negationIgnored(ctx, objectType, key, positive, values)
	} else {
		ignored, settled = p.positiveIgnored(ctx, objectType, key, all)
	}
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

// positiveIgnored reports whether NetBox ignores key, a parameter that isn't
// a negation, and whether its answers settle it.
//
// NetBox answers a parameter it ignores with every row, whatever the value.
// One it applies answers a value no row holds (probeValue) with 400, as it
// validates the value, or with no rows. So key is sent with probeValue first,
// and an answer of at most half of every row settles it as applied. Half, not
// none or all: the requests aren't one snapshot, and rows added or removed
// between them mustn't read as an answer.
//
// A boolean filter drops a value it can't read and answers every row too, so
// true and false are sent next. Either answering at most half settles it as
// applied. Otherwise NetBox ignores it when the two add up to more than every
// row and a half: ignored, each is every row; applied, the two split the rows
// and add up to more only by rows added between the requests. No rows at all
// can't settle it: an ignored filter answers none there too.
func (p *Provider) positiveIgnored(ctx context.Context, objectType, key string, all *rowCount) (ignored, settled bool) {
	var answers []int
	for _, v := range []string{probeValue, "true", "false"} {
		n, invalid, ok := p.probeCount(ctx, objectType, url.Values{key: {v}})
		if !ok {
			return false, false
		}
		if invalid {
			return false, true
		}
		total, ok := all.read(ctx, p, objectType)
		if !ok || total == 0 {
			return false, false
		}
		if 2*n <= total {
			return false, true
		}
		answers = append(answers, n)
	}
	total, _ := all.read(ctx, p, objectType)
	return 2*(answers[1]+answers[2]) > 3*total, true
}

// rowCount is the count of every row on a list endpoint, read when a check
// first needs it and kept for the rest of the call (rowCount.read).
type rowCount struct {
	n, state int // state: 0 unread, 1 read, -1 unreadable
}

// read is the count of every row on objectType's list endpoint, asked of
// NetBox the first time; ok is false when NetBox didn't answer one.
func (c *rowCount) read(ctx context.Context, p *Provider, objectType string) (n int, ok bool) {
	if c.state == 0 {
		c.state = -1
		if n, invalid, ok := p.probeCount(ctx, objectType, url.Values{}); ok && !invalid {
			c.n, c.state = n, 1
		}
	}
	return c.n, c.state == 1
}

// negationIgnored reports whether NetBox ignores key, a negated lookup sent
// with values, whose positive form is positive, and whether its answers
// settle it.
//
// A negation can't be asked as positiveIgnored asks: on a value no row holds
// it answers every row whether NetBox applies it or not. So it is asked with
// its own values. The positive form is sent first: when no row matches it,
// the negation excludes nothing, and its answers can't settle it. Then the
// two are sent together. Applied, the negation drops every row the positive
// form matches, so together they match none; ignored, they match the positive
// form's rows. One request is one snapshot, so rows added or removed meanwhile
// can't make one read as the other. A 400 there is the negation's, as the
// positive form alone was taken: NetBox reads it.
func (p *Provider) negationIgnored(ctx context.Context, objectType, key, positive string, values []string) (ignored, settled bool) {
	m, invalid, ok := p.probeCount(ctx, objectType, url.Values{positive: values})
	if !ok || invalid || m == 0 {
		return false, false
	}
	c, invalid, ok := p.probeCount(ctx, objectType, url.Values{positive: values, key: values})
	if !ok {
		return false, false
	}
	if invalid {
		return false, true
	}
	return c > 0, true
}

// probeCount is the count NetBox answers for q on objectType's list endpoint,
// asking for one brief row. invalid reports a 400, NetBox refusing a value;
// ok is false when the answer is no count at all.
func (p *Provider) probeCount(ctx context.Context, objectType string, q url.Values) (n int, invalid, ok bool) {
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

// positiveParam is key with a negated lookup (negatedLookups) turned into its
// positive form, and negated true; otherwise key itself. A cf_ parameter is
// split at its last "__": NetBox doesn't allow "__" inside a custom field's
// name, and no lookup has one, so the last is the lookup's, even when the
// name starts or ends with "_" (cf__legacy__n, cf_owner___n). One inside
// "cf_" itself is the name's.
func positiveParam(key string) (positive string, negated bool) {
	i := strings.LastIndex(key, "__")
	if i < 0 || (strings.HasPrefix(key, cfPrefix) && i < len(cfPrefix)) {
		return key, false
	}
	pos, ok := negatedLookups[key[i+2:]]
	switch {
	case !ok:
		return key, false
	case pos == "":
		return key[:i], true
	default:
		return key[:i] + "__" + pos, true
	}
}

// unknownFilterError is a filter NetBox ignores on the object type, refused
// before it was sent (checkFilters).
type unknownFilterError struct{ objectType, param string }

func (e *unknownFilterError) Error() string {
	return fmt.Sprintf("netbox: %s has no filter %q; NetBox ignores it", e.objectType, e.param)
}

// Classification reports it as the query's: it can't be answered as written.
func (e *unknownFilterError) Classification() *provider.UpstreamError {
	return &provider.UpstreamError{Kind: provider.ErrorKindUnknownFilter, Filter: logSafe(e.param), ObjectType: e.objectType}
}
