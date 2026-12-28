package netbox

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/grafana/grafana-plugin-sdk-go/backend/log"

	"github.com/netboxlabs/netboxlabs-grafana-datasource/pkg/provider"
)

// checkScopeFilters is checkFilters for an IP-enrichment scope, which also
// refuses a parameter that pages or shapes the response (responseParam) where
// it would cost the scope addresses, before anything is asked. NetBox takes
// one, but it narrows nothing: given with no filter, the scope would be the
// whole address table, though FiltersNarrow lets it through. Beside a
// filter, one that skips rows or strips what the scope reads
// (scopeBreakingParams) is refused, and the rest are sent as they always
// were: ordering sorts, and the listing sets its own limit.
func (p *Provider) checkScopeFilters(ctx context.Context, objectType string, filters []provider.Filter) error {
	narrows, shaping := false, ""
	for _, f := range filters {
		key, _, ok := filterParam(f)
		switch {
		case !ok:
		case scopeBreakingParams[key]:
			return &unknownFilterError{objectType: objectType, param: key, notAFilter: true}
		case responseParam(key):
			if shaping == "" {
				shaping = key
			}
		default:
			narrows = true
		}
	}
	if !narrows && shaping != "" {
		return &unknownFilterError{objectType: objectType, param: shaping, notAFilter: true}
	}
	return p.checkFilters(ctx, objectType, filters)
}

// scopeBreakingParams are the response parameters that cost a scope addresses
// even beside a filter: offset and start skip rows, and fields, omit, exclude
// and brief strip the properties the scope and its enrichment read.
var scopeBreakingParams = map[string]bool{
	offsetParam: true, startParam: true,
	fieldsParam: true, "omit": true, excludeParam: true, "brief": true,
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
// together, and in a call with a schema budget no longer than it has left
// (checkWait): a cold, slow or failing NetBox must not hold a query, nor fail
// a rule that may be right. Every question is put at once, a cf_ one before
// the schema is waited on, here or by the caller (askCustomFields), and each
// runs apart from the call (askIgnored): one
// not answered in time is sent unchecked, and its answer is kept for the next
// call. A schema read before still says what the endpoint declares once it
// has expired, while it is read again for the next call without waiting, or
// after that read failed (cachedSchemaParams). One never read yet and still
// being read when the wait ends sends the other filters unchecked, bar an
// answer already kept: its read carries on and fills the cache, so the next
// call is judged by it. A schema that can't be read, or doesn't list the
// endpoint, leaves every filter to be asked about, and one that failed holds
// off its own reading for schemaRetryTTL (schemaFailedRecently).
func (p *Provider) checkFilters(ctx context.Context, objectType string, filters []provider.Filter) error {
	deadline := time.Now().Add(p.checkWait(ctx))
	type param struct {
		key     string
		values  []string
		flight  *filterFlight
		refused bool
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
		declared, known, fresh := p.cachedSchemaParams(ctx, objectType)
		slow := false
		switch {
		case fresh || p.schemaFailedRecently(ctx):
		case known:
			// Read it again for the next call without waiting: the expired one
			// says what this call needs.
			rctx, cancel := context.WithCancel(ctx)
			cancel()
			_, _ = p.schema(rctx)
		default:
			sctx, cancel := context.WithDeadline(ctx, deadline)
			entry, err := p.budgetedSchema(sctx)
			cancel()
			switch {
			case err == nil:
				declared, known = entry.params[objectType], true
			case errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil && !p.schemaFailedRecently(ctx):
				// Still being read when the wait ended. One that ran out of its
				// own time has failed, and is kept as failed: its filters are
				// asked about, as after any failure.
				slow = true
			}
		}
		for i, q := range params {
			switch {
			case q.flight != nil || declared[q.key]:
			case declared != nil && negatesResponseParam(q.key):
				// The schema lists the endpoint, and it isn't declared.
				params[i].refused = true
			case slow && !known:
				params[i].flight = p.keptIgnored(ctx, objectType, q.key, q.values)
			default:
				params[i].flight = p.askIgnored(ctx, objectType, q.key, q.values)
			}
		}
	}
	for _, q := range params {
		if q.refused || (q.flight != nil && q.flight.wait(ctx, deadline)) {
			return &unknownFilterError{objectType: objectType, param: q.key}
		}
	}
	return nil
}

// askCustomFields puts checkFilters' questions about filters' custom fields
// (cf_) to NetBox without waiting for the answers. A caller that waits on
// something else first, as Query waits on the schema for a nested column,
// starts them before it: checkFilters then joins them (askIgnored), and the
// time spent waiting is time NetBox has had to answer.
func (p *Provider) askCustomFields(ctx context.Context, objectType string, filters []provider.Filter) {
	for _, f := range filters {
		if key, values, ok := filterParam(f); ok && !responseParam(key) && strings.HasPrefix(key, cfPrefix) {
			p.askIgnored(ctx, objectType, key, values)
		}
	}
}

// cachedSchemaParams is the query parameters objectType declares in the last
// schema read on ctx's branch, and whether there is one and it hasn't
// expired. An expired one is known for schemaStaleKeep past its expiry, as
// long as runSchemaFetch keeps it beside another branch's read. Past that it
// isn't, even while reads fail and nothing replaces it: an upgrade may have
// dropped a parameter it lists, and the check asks NetBox instead.
func (p *Provider) cachedSchemaParams(ctx context.Context, objectType string) (params map[string]bool, known, fresh bool) {
	_, branch := p.client.pinBranch(ctx)
	p.mu.Lock()
	defer p.mu.Unlock()
	e, ok := p.schemaByBranch[branch]
	now := time.Now()
	if !ok || !now.Before(e.expiry.Add(schemaStaleKeep)) {
		return nil, false, false
	}
	return e.params[objectType], true, now.Before(e.expiry)
}

// checkWait is how long checkFilters may wait: namesWait, or less in a call
// whose schema budget (withSchemaBudget) has less left. A Query's nested
// columns and its filter check then wait one namesWait together, as the
// schema reads they make do.
func (p *Provider) checkWait(ctx context.Context) time.Duration {
	wait := p.namesWait()
	if b, _ := ctx.Value(schemaBudgetKey{}).(*schemaBudget); b != nil {
		b.mu.Lock()
		wait = max(min(wait, b.left), 0)
		b.mu.Unlock()
	}
	return wait
}

// responseParam reports whether key pages or shapes NetBox's response rather
// than filtering it (nonFilterParams, startParam).
func responseParam(key string) bool { return nonFilterParams[key] || key == startParam }

// negatesResponseParam reports whether key is a negated lookup on a response
// parameter (ordering__n). Unless a model has a filter of that name, which
// the schema would declare, NetBox ignores one, and it can't be asked as a
// negation is: NetBox 4.6 and later refuses ordering, and offset, beside the
// cursor firstRow reads by, so the answer would stay open.
func negatesResponseParam(key string) bool {
	positive, negated := positiveParam(key)
	return negated && responseParam(positive)
}

// probeValue is a filter value no NetBox row holds (positiveVerdict).
const probeValue = "gfds-probe-7c1e9a"

// negatedLookups maps each negated lookup NetBox builds to its positive form,
// "" for an exact match. NetBox builds both from one lookup map.
var negatedLookups = map[string]string{"n": "", "nic": "ic", "nie": "ie", "nisw": "isw", "niew": "iew"}

// askIgnored asks NetBox whether it ignores the parameter key, sent with
// values, on objectType's list endpoint: positiveVerdict, or negationVerdict
// for a negated lookup. Each request reads one row (firstRow), which NetBox
// doesn't count where it can page by cursor.
//
// The answer comes as a flight: one already landed for a kept answer, else
// the question in progress, joined by every query asking it meanwhile. It
// runs apart from the caller, bounded by objectTypeFetchBudget, so it lands
// in the cache even after the caller has stopped waiting (filterFlight.wait).
//
// Only an answer that NetBox ignores it refuses anything (verdict). Answers
// are kept for cacheTTL per branch (a negation's per value too), so a rule
// refused on every evaluation doesn't ask again each time. One NetBox can't
// give, a request failing, is kept for schemaRetryTTL only, so it isn't asked
// on every query but a filter it ignores isn't sent unchecked for long; one
// it was too slow to give, for cacheTTL, so the requests that took too long
// aren't sent again each minute. One the rows as they stand can't give isn't
// kept: the next call asks again.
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
			ttl := cacheTTL
			if v == verdictUnknown && fctx.Err() == nil {
				ttl = schemaRetryTTL
			}
			p.ignoredParams[cacheKey] = ignoredParam{ignored: v == verdictIgnored, until: time.Now().Add(ttl)}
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
	// out of time. The filter is sent.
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
// a negation, each answer read for its first row (firstRow).
//
// NetBox answers a parameter it ignores with every row, whatever the value,
// so with the first of every row. One it applies answers a value no row holds
// (probeValue) with a 400 naming it, as it validates the value, or with no
// rows, which says so once rows are known to exist (rowsExist), or with
// another first row.
//
// A boolean filter drops a value it can't read and answers every row too, so
// true and false are sent next. Either answering another first row, or none,
// is NetBox applying it, as no row is both. Both answering the first of every
// row is NetBox ignoring it, unless that row turned from true to false between
// the two: true is read again, and answers another row then. A first row
// removed meanwhile reads as applied, and the filter is sent.
func (p *Provider) positiveVerdict(ctx context.Context, objectType, key string) verdict {
	id, invalid, ok := p.firstRow(ctx, objectType, url.Values{key: {probeValue}}, key)
	switch {
	case !ok:
		return verdictUnknown
	case invalid:
		return verdictApplied
	case id == "":
		return p.rowsExist(ctx, objectType)
	}
	first, _, ok := p.firstRow(ctx, objectType, url.Values{}, "")
	switch {
	case !ok:
		return verdictUnknown
	case first == "":
		return verdictOpen
	case id != first:
		return verdictApplied
	}
	for _, v := range []string{"true", "false", "true"} {
		id, invalid, ok := p.firstRow(ctx, objectType, url.Values{key: {v}}, key)
		switch {
		case !ok:
			return verdictUnknown
		case invalid || id != first:
			return verdictApplied
		}
	}
	return verdictIgnored
}

// firstRow is the id of the first row q matches on objectType's list
// endpoint, or "" for none, read brief from start=0. NetBox 4.6 and later
// then pages by cursor: it doesn't count, and answers in primary-key order,
// so rows added meanwhile come last. An older one ignores start, as any
// parameter it doesn't know, and answers in its own order, counted, as it
// answers every listing. The same query answers the same first row either
// way. invalid reports a 400 that names blame, NetBox refusing that
// parameter's value; ok is false for any other failure.
func (p *Provider) firstRow(ctx context.Context, objectType string, q url.Values, blame string) (id string, invalid, ok bool) {
	q.Set("brief", "true")
	res, err := p.fetchList(ctx, objectType, q, 1, true)
	if bad, named := badRequestNaming(err, blame); bad {
		return "", named, named
	}
	if err != nil {
		return "", false, false
	}
	if len(res.rows) == 0 {
		return "", false, true
	}
	var row struct {
		ID json.RawMessage `json:"id"`
	}
	if json.Unmarshal(res.rows[0], &row) != nil || len(row.ID) == 0 {
		return "", false, false
	}
	return string(row.ID), false, true
}

// badRequestNaming reports whether err is a 400, and whether its body names
// blame: NetBox refusing that parameter's value.
func badRequestNaming(err error, blame string) (bad, named bool) {
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.Status != http.StatusBadRequest {
		return false, false
	}
	return true, blame != "" && slices.Contains(blamedParams(apiErr.Body), blame)
}

// rowsExist is verdictApplied when objectType's list endpoint has any row
// (firstRow): a parameter that answered no rows is applied.
// That it has is kept for cacheTTL per branch, as rows seldom all go; that it
// has none (verdictOpen), or a read that failed (verdictUnknown), isn't.
func (p *Provider) rowsExist(ctx context.Context, objectType string) verdict {
	ctx, branch := p.client.pinBranch(ctx)
	key := branch + "\x00" + objectType
	p.mu.Lock()
	until, ok := p.rowsSeenUntil[key]
	p.mu.Unlock()
	if ok && time.Now().Before(until) {
		return verdictApplied
	}
	id, _, ok := p.firstRow(ctx, objectType, url.Values{}, "")
	switch {
	case !ok:
		return verdictUnknown
	case id == "":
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
// positive form matches, its first row among them: the two answer another
// first row, or none. Ignored, the two are the positive form's query, and
// answer its first row. But NetBox builds __n as an exact match whatever the
// positive form's lookup, so beside a case-blind one (serial) it drops only
// the rows holding the value exactly: a __n that keeps the first row is read
// further (exactNegationVerdict). A 400 there is the negation's, as the
// positive form alone was taken, when it names the negation: NetBox reads it.
//
// A positive form that refuses the values, naming itself, matches no rows to
// judge by. The negation is sent alone instead. NetBox builds it from the
// same filter, so applied, it refuses those values too, naming itself;
// answered, it is ignored, and would have listed every row.
func (p *Provider) negationVerdict(ctx context.Context, objectType, key, positive string, values []string) verdict {
	first, refused, ok := p.firstRow(ctx, objectType, url.Values{positive: values}, positive)
	switch {
	case refused:
		_, invalid, ok := p.firstRow(ctx, objectType, url.Values{key: values}, key)
		switch {
		case !ok:
			return verdictUnknown
		case invalid:
			return verdictApplied
		}
		return verdictIgnored
	case !ok:
		return verdictUnknown
	case first == "":
		return verdictOpen
	}
	id, invalid, ok := p.firstRow(ctx, objectType, url.Values{positive: values, key: values}, key)
	switch {
	case !ok:
		return verdictUnknown
	case invalid || id != first:
		return verdictApplied
	case strings.HasSuffix(key, "__n"):
		return p.exactNegationVerdict(ctx, objectType, key, positive, values)
	}
	return verdictIgnored
}

// exactNegationVerdict settles a __n that kept the first row its positive
// form matches. NetBox builds __n as an exact match whatever the positive
// form's lookup, and the other negations with the same lookup as theirs. So
// beside a case-blind positive form (serial) that is also the negation
// applied to values the row doesn't hold exactly. The row is read. Holding
// one of the values exactly, it would have been dropped: the negation is
// ignored. Holding other text, the two are asked again with that text, which
// the row holds exactly: applied, the negation drops it, and they answer
// another first row, or none; ignored, they answer it, the first of the rows
// the positive form matches. Holding no text (a number, a reference, a
// choice, null, or a field it doesn't have), the positive form matched it
// exactly, and holding empty text, the positive form matched it as it matches
// every row: ignored.
func (p *Provider) exactNegationVerdict(ctx context.Context, objectType, key, positive string, values []string) verdict {
	row, held, text, ok := p.heldText(ctx, objectType, positive, url.Values{positive: values})
	switch {
	case !ok:
		return verdictUnknown
	case !text || held == "" || slices.Contains(values, held):
		return verdictIgnored
	case row == "":
		return verdictUnknown
	}
	id, invalid, ok := p.firstRow(ctx, objectType, url.Values{positive: {held}, key: {held}}, key)
	switch {
	case !ok:
		return verdictUnknown
	case invalid || id != row:
		return verdictApplied
	}
	return verdictIgnored
}

// heldText is the id of the first row q matches on objectType, read as
// firstRow reads it, and the text it holds in field, read from custom_fields
// for a custom field (cf_). text is false when it holds none there: a number,
// an object, null, or no such property. The row is read projected to field
// (?fields=): NetBox answers one naming no property with an empty object, and
// an older one ignores it and serializes the whole row. One that refuses it
// (projectionRejected), as NetBox fails a name that looks like a relation it
// can't find, is read again whole. ok is false when no row could be read.
func (p *Provider) heldText(ctx context.Context, objectType, field string, q url.Values) (id, held string, text, ok bool) {
	prop, cf := field, ""
	if name, isCF := strings.CutPrefix(field, "cf_"); isCF {
		prop, cf = "custom_fields", name
	}
	q.Set(fieldsParam, "id,"+prop)
	res, err := p.fetchList(ctx, objectType, q, 1, true)
	if err != nil && projectionRejected(err, q) {
		q.Del(fieldsParam)
		res, err = p.fetchList(ctx, objectType, q, 1, true)
	}
	if err != nil || len(res.rows) == 0 {
		return "", "", false, false
	}
	var row map[string]json.RawMessage
	if json.Unmarshal(res.rows[0], &row) != nil {
		return "", "", false, false
	}
	id = string(row["id"])
	raw := row[prop]
	if cf != "" {
		var cfs map[string]json.RawMessage
		if json.Unmarshal(raw, &cfs) != nil {
			return id, "", false, true
		}
		raw = cfs[cf]
	}
	var s *string // nil for null, which a string would take as ""
	if json.Unmarshal(raw, &s) != nil || s == nil {
		return id, "", false, true
	}
	return id, *s, true, true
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
// before it was sent (checkFilters), or, notAFilter, a parameter that shapes
// the answer given as a scope's filter (checkScopeFilters).
type unknownFilterError struct {
	objectType, param string
	notAFilter        bool
}

func (e *unknownFilterError) Error() string {
	if e.notAFilter {
		return fmt.Sprintf("netbox: %q isn't a filter on %s", e.param, e.objectType)
	}
	return fmt.Sprintf("netbox: %s has no filter %q; NetBox ignores it", e.objectType, e.param)
}

// Classification reports it as the query's: it can't be answered as written.
func (e *unknownFilterError) Classification() *provider.UpstreamError {
	kind := provider.ErrorKindUnknownFilter
	if e.notAFilter {
		kind = provider.ErrorKindNotAFilter
	}
	return &provider.UpstreamError{Kind: kind, Filter: logSafe(e.param), ObjectType: e.objectType}
}
