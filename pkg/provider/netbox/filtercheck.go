package netbox

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/grafana/grafana-plugin-sdk-go/backend/log"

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
//   - Anything else is asked about (askIgnored) and refused when NetBox
//     ignores it. That takes in every cf_<name>, which the schema never lists:
//     asking NetBox, not reading the custom-field list, holds whatever fields
//     the token may see and whatever lookups this NetBox version builds. It
//     also takes in a parameter an upgrade added since the schema was read.
//
// A row that sends nothing isn't judged. Filters are judged in order, and the
// first NetBox ignores is refused.
//
// The check waits at most namesWait, the schema read and NetBox's answers
// together: a cold, slow or failing NetBox must not hold a query, nor fail a
// rule that may be right. Every question is put at once, a cf_ one before
// the schema is waited on, and each runs apart from the call (askIgnored): one
// not answered in time is sent unchecked, and its answer is kept for the next
// call. A schema that can't be read now but was before, as it is read again
// past its expiry or after that failed, still says what the endpoint
// declares (lastSchemaParams). One never read yet and still being read when
// the wait ends sends the other filters unchecked, bar an answer already
// kept: its read carries on and fills the cache, so the next call is judged
// by it. A schema that can't be read, or doesn't list the endpoint, leaves
// every filter to be asked about, and one that failed holds off its own
// reading for schemaRetryTTL (schemaFailedRecently).
func (p *Provider) checkFilters(ctx context.Context, objectType string, filters []provider.Filter) error {
	deadline := time.Now().Add(p.namesWait())
	type param struct {
		key    string
		values []string
		flight *filterFlight
	}
	var params []param
	var named bool
	for _, f := range filters {
		key, values, ok := filterParam(f)
		if !ok || responseParam(key) {
			continue
		}
		q := param{key: key, values: values}
		if strings.HasPrefix(key, cfPrefix) {
			q.flight = p.askIgnored(ctx, objectType, key, values)
		} else {
			named = true
		}
		params = append(params, q)
	}
	if named {
		var declared map[string]bool
		known, slow := false, false
		if !p.schemaFailedRecently(ctx) {
			sctx, cancel := context.WithDeadline(ctx, deadline)
			entry, err := p.budgetedSchema(sctx)
			cancel()
			switch {
			case err == nil:
				declared, known = entry.params[objectType], true
			case errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil:
				slow = true
			}
		}
		if !known {
			declared, known = p.lastSchemaParams(ctx, objectType)
		}
		for i, q := range params {
			switch {
			case q.flight != nil || declared[q.key]:
			case slow && !known:
				params[i].flight = p.keptIgnored(ctx, objectType, q.key, q.values)
			default:
				params[i].flight = p.askIgnored(ctx, objectType, q.key, q.values)
			}
		}
	}
	for _, q := range params {
		if q.flight != nil && q.flight.wait(ctx, deadline) {
			return &unknownFilterError{objectType: objectType, param: q.key}
		}
	}
	return nil
}

// lastSchemaParams is the query parameters objectType declares in the last
// schema read on ctx's branch, expired or not; ok is false when there is
// none. An expired schema stays until a read replaces it (runSchemaFetch).
func (p *Provider) lastSchemaParams(ctx context.Context, objectType string) (params map[string]bool, ok bool) {
	_, branch := p.client.pinBranch(ctx)
	p.mu.Lock()
	defer p.mu.Unlock()
	e, ok := p.schemaByBranch[branch]
	return e.params[objectType], ok
}

// responseParam reports whether key pages or shapes NetBox's response rather
// than filtering it (nonFilterParams, startParam).
func responseParam(key string) bool { return nonFilterParams[key] || key == startParam }

// probeValue is a filter value no NetBox row holds (positiveVerdict).
const probeValue = "gfds-probe-7c1e9a"

// negatedLookups maps each negated lookup NetBox builds to its positive form,
// "" for an exact match. NetBox builds both from one lookup map.
var negatedLookups = map[string]string{"n": "", "nic": "ic", "nie": "ie", "nisw": "isw", "niew": "iew"}

// askIgnored asks NetBox whether it ignores the parameter key, sent with
// values, on objectType's list endpoint: positiveVerdict, or negationVerdict
// for a negated lookup. Each request is one brief row, read for its count.
//
// The answer comes as a flight: one already landed for a kept answer, else
// the question in progress, joined by every query asking it meanwhile. It
// runs apart from the caller, bounded by objectTypeFetchBudget, so it lands
// in the cache even after the caller has stopped waiting (filterFlight.wait).
//
// Only an answer that NetBox ignores it refuses anything (verdict). Answers
// are kept for cacheTTL per branch (a negation's per value too), so a rule
// refused on every evaluation doesn't ask again each time, and a NetBox
// failing or too slow to answer isn't asked on every query. One the rows as
// they stand can't give isn't kept: the next call asks again.
func (p *Provider) askIgnored(ctx context.Context, objectType, key string, values []string) *filterFlight {
	return p.ignoredFlight(ctx, objectType, key, values, true)
}

// keptIgnored is askIgnored without asking: a kept answer, or a question
// already in progress, and nil otherwise.
func (p *Provider) keptIgnored(ctx context.Context, objectType, key string, values []string) *filterFlight {
	return p.ignoredFlight(ctx, objectType, key, values, false)
}

// ignoredFlight is askIgnored, and keptIgnored when ask is false.
func (p *Provider) ignoredFlight(ctx context.Context, objectType, key string, values []string, ask bool) *filterFlight {
	ctx, branch := p.client.pinBranch(ctx)
	positive, negated := positiveParam(key)
	cacheKey := branch + "\x00" + objectType + "\x00" + key
	if negated {
		cacheKey += "\x00" + strings.Join(values, "\x00")
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if v, ok := p.ignoredParams[cacheKey]; ok && time.Now().Before(v.until) {
		f := &filterFlight{done: make(chan struct{}), ignored: v.ignored}
		close(f.done)
		return f
	}
	if f := p.filterFlights[cacheKey]; f != nil || !ask {
		return f
	}
	f := &filterFlight{done: make(chan struct{})}
	if p.filterFlights == nil {
		p.filterFlights = map[string]*filterFlight{}
	}
	p.filterFlights[cacheKey] = f
	go func() {
		fctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), p.objectTypeFetchBudget())
		defer cancel()
		var v verdict
		if negated {
			v = p.negationVerdict(fctx, objectType, key, positive, values)
		} else {
			v = p.positiveVerdict(fctx, objectType, key)
		}
		p.mu.Lock()
		delete(p.filterFlights, cacheKey)
		if v != verdictOpen {
			if p.ignoredParams == nil {
				p.ignoredParams = map[string]ignoredParam{}
			}
			dropExpired(p.ignoredParams, time.Now(), func(v ignoredParam) time.Time { return v.until })
			p.ignoredParams[cacheKey] = ignoredParam{ignored: v == verdictIgnored, until: time.Now().Add(cacheTTL)}
		}
		p.mu.Unlock()
		f.ignored = v == verdictIgnored
		close(f.done)
	}()
	return f
}

// verdict is what NetBox's answers say of a parameter.
type verdict int

const (
	// verdictOpen is an answer the rows as they stand can't give: there are
	// none, or none holds the value a negation names. The filter narrows
	// nothing NetBox would have, so it is sent, and the next call asks again.
	verdictOpen verdict = iota
	// verdictUnknown is an answer NetBox can't give: a request failed or ran
	// out of time, or the answers point both ways. The filter is sent.
	verdictUnknown
	// verdictApplied is NetBox applying the parameter.
	verdictApplied
	// verdictIgnored is NetBox ignoring it.
	verdictIgnored
)

// filterFlight is one askIgnored question; ignored is set before done closes.
type filterFlight struct {
	done    chan struct{}
	ignored bool
}

// wait is whether NetBox ignores the parameter, as f answers by deadline.
// An answer that hasn't landed by then, or by the time ctx ends, is taken as
// applied: the filter is sent unchecked, and f carries on to fill the cache.
func (f *filterFlight) wait(ctx context.Context, deadline time.Time) bool {
	t := time.NewTimer(time.Until(deadline))
	defer t.Stop()
	select {
	case <-f.done:
		return f.ignored
	case <-t.C:
	case <-ctx.Done():
	}
	select {
	case <-f.done:
		return f.ignored
	default:
		log.DefaultLogger.Debug("netbox: a filter check is still waiting on NetBox; sending the filter unchecked")
		return false
	}
}

// ignoredParam is askIgnored's kept answer about one parameter.
type ignoredParam struct {
	ignored bool
	until   time.Time
}

// positiveVerdict is what NetBox's answers say of key, a parameter that isn't
// a negation.
//
// NetBox answers a parameter it ignores with every row, whatever the value.
// One it applies answers a value no row holds (probeValue) with 400, as it
// validates the value, or with no rows, which says so once rows are known to
// exist (rowsExist). An answer of at most half of every row says so too.
// Half, not none: the requests aren't one snapshot, and rows added or removed
// between them mustn't read as an answer.
//
// A boolean filter drops a value it can't read and answers every row too, so
// true and false are sent next. Either answering at most half is NetBox
// applying it, and both answering every row or more, as rows are added, is
// NetBox ignoring it. Both over half but short of every row points both
// ways: a boolean NetBox applies (one whose false keeps every row, or with
// rows added on both sides), or one it ignores as rows go.
func (p *Provider) positiveVerdict(ctx context.Context, objectType, key string) verdict {
	n, invalid, ok := p.probeCount(ctx, objectType, url.Values{key: {probeValue}})
	switch {
	case !ok:
		return verdictUnknown
	case invalid:
		return verdictApplied
	case n == 0:
		return p.rowsExist(ctx, objectType)
	}
	total, invalid, ok := p.probeCount(ctx, objectType, url.Values{})
	switch {
	case !ok || invalid:
		return verdictUnknown
	case total == 0:
		return verdictOpen
	case 2*n <= total:
		return verdictApplied
	}
	every := true
	for _, v := range []string{"true", "false"} {
		n, invalid, ok := p.probeCount(ctx, objectType, url.Values{key: {v}})
		switch {
		case !ok:
			return verdictUnknown
		case invalid || 2*n <= total:
			return verdictApplied
		}
		every = every && n >= total
	}
	if every {
		return verdictIgnored
	}
	return verdictUnknown
}

// rowsExist is verdictApplied when objectType's list endpoint has any row,
// from a count of every row: a parameter that answered no rows is applied.
// That it has is kept for cacheTTL per branch, as rows seldom all go; that it
// has none (verdictOpen), or a count that failed (verdictUnknown), isn't.
func (p *Provider) rowsExist(ctx context.Context, objectType string) verdict {
	ctx, branch := p.client.pinBranch(ctx)
	key := branch + "\x00" + objectType
	p.mu.Lock()
	until, ok := p.rowsSeenUntil[key]
	p.mu.Unlock()
	if ok && time.Now().Before(until) {
		return verdictApplied
	}
	n, invalid, ok := p.probeCount(ctx, objectType, url.Values{})
	switch {
	case !ok || invalid:
		return verdictUnknown
	case n == 0:
		return verdictOpen
	}
	p.mu.Lock()
	if p.rowsSeenUntil == nil {
		p.rowsSeenUntil = map[string]time.Time{}
	}
	dropExpired(p.rowsSeenUntil, time.Now(), func(until time.Time) time.Time { return until })
	p.rowsSeenUntil[key] = time.Now().Add(cacheTTL)
	p.mu.Unlock()
	return verdictApplied
}

// negationVerdict is what NetBox's answers say of key, a negated lookup sent
// with values, whose positive form is positive.
//
// A negation can't be asked as positiveVerdict asks: on a value no row holds
// it answers every row whether NetBox applies it or not. So it is asked with
// its own values. The positive form is sent first: when no row matches it,
// the negation excludes nothing, and the rows can't say (verdictOpen). Then
// the two are sent together. Applied, the negation drops the rows the
// positive form matches, so together they match none; ignored, they match
// every row the positive form did, or more as rows are added. NetBox builds
// __n as an exact match whatever the positive form's lookup, so one applied
// beside a case-blind positive form (serial) drops only the rows holding the
// value exactly. Some dropped is applied that way, or ignored as rows go, so
// it points both ways. None dropped leaves in every row the filter names,
// whichever it is, so it is refused. A 400 there is the negation's, as the
// positive form alone was taken: NetBox reads it.
func (p *Provider) negationVerdict(ctx context.Context, objectType, key, positive string, values []string) verdict {
	m, invalid, ok := p.probeCount(ctx, objectType, url.Values{positive: values})
	switch {
	case !ok || invalid:
		return verdictUnknown
	case m == 0:
		return verdictOpen
	}
	c, invalid, ok := p.probeCount(ctx, objectType, url.Values{positive: values, key: values})
	switch {
	case !ok:
		return verdictUnknown
	case invalid || c == 0:
		return verdictApplied
	case c >= m:
		return verdictIgnored
	}
	return verdictUnknown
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
