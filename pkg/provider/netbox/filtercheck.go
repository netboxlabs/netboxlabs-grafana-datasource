package netbox

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net"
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
//
// A scope sends no filter unchecked: the check waits for NetBox to the
// scope's deadline (scopeDeadline), and a filter NetBox hasn't settled by
// then is refused (checkFilters, scope).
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
	return p.checkFilters(ctx, objectType, filters, nil, true)
}

// scopeDeadline is how long a scope's check may wait for NetBox: to four
// fifths of what's left of the query's deadline, leaving the rest for the
// listing (reservedDeadline), and no longer than the request timeout, which
// bounds each of NetBox's answers (askIgnored) and is the wait of a query
// with no deadline.
func (p *Provider) scopeDeadline(ctx context.Context) time.Time {
	return deadlineWithin(ctx, p.objectTypeFetchBudget())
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
// A boolean filter is judged by its values too (takesOneBoolean): NetBox
// drops a value it can't read, and the filter with it, and of several reads
// the last, so a value it can't read, or values that don't mean the same, are
// refused. It is one NetBox's answers show drops a value it can't read
// (positiveVerdict), or one the schema types boolean. How it reads is
// NetBox's own way for a custom field and on an endpoint NetBox serves
// (ownReading); a plugin's own filter is asked (booleanVerdict) when its
// values don't read as one either way. What is kept is how a filter reads;
// its values are judged on each call, each row's as given. Of two
// empty-family rows on one field only the last is sent (buildFilterValues),
// and NetBox would read only that one, so two that disagree are refused
// first, unasked (emptyFamilyConflict).
//
// A row that sends nothing isn't judged. Filters are judged in order, and the
// first NetBox ignores is refused.
//
// The check waits at most namesWait, the schema read and NetBox's answers
// together, and in a call with a schema budget no longer than it has left
// (checkWait): a cold, slow or failing NetBox must not hold a query, nor fail
// a rule that may be right. Every question is put at once, a cf_ one before
// the schema is waited on, here or by the caller (askAhead, whose questions it
// is given by row as asked, so an answer that isn't kept isn't asked twice),
// and each runs apart from the call (askIgnored): one not
// answered in time is sent unchecked, and its answer is kept for the next
// call. A schema read before still says what the endpoint declares once it
// has expired, while it is read again for the next call without waiting, or
// after that read failed (cachedSchemaParams). One never read yet and still
// being read when the wait ends sends the other filters unchecked, bar an
// answer already kept: its read carries on and fills the cache, so the next
// call is judged by it. A schema that can't be read, or doesn't list the
// endpoint, leaves every filter to be asked about, and one that failed holds
// off its own reading for schemaRetryTTL (schemaFailedRecently).
//
// A scope (checkScopeFilters) is the exception: an unchecked filter NetBox
// ignores would widen it to every address, and an alert rule join against
// that without an error. Its check waits for NetBox's answers to
// scopeDeadline, and takes no kept answer NetBox couldn't give
// (filterAnswer.settled): it asks again. Nor does it take as it stands one
// that NetBox applies a custom field's filter, as the field may have gone
// since: it asks again, falling back on that answer (askSettled). A schema never read is waited on no
// longer than namesWait, as NetBox may take longer to build it than that
// deadline; past it, the named filters are asked about, as without a schema.
// A filter NetBox hasn't settled by the deadline, unanswered, or answered
// with a failure or with rows changing between reads, is refused as
// unchecked, after any filter NetBox ignores or value it would drop; NetBox
// out of reach, refusing the token or without the branch fails the scope as
// its listing would have (uncheckedError). Its question carries on, so the next
// evaluation can take its answer.
func (p *Provider) checkFilters(ctx context.Context, objectType string, filters []provider.Filter, asked []*filterFlight, scope bool) error {
	deadline := time.Now().Add(p.checkWait(ctx))
	ask := p.askIgnored
	if scope {
		deadline = p.scopeDeadline(ctx)
		ask = p.askSettled
	}
	type param struct {
		key     string
		values  []string
		flight  *filterFlight
		refused bool
		boolean bool          // the schema types it boolean
		early   *filterFlight // asked by the caller (askAhead)
	}
	if err := emptyFamilyConflict(objectType, filters); err != nil {
		return err
	}
	var params []param
	var named bool
	sent := url.Values{} // each row's values, as given
	for i, f := range filters {
		key, values, ok := filterParam(f)
		if !ok {
			continue
		}
		sent[key] = append(sent[key], values...)
		if responseParam(key) {
			continue
		}
		q := param{key: key, values: values}
		if i < len(asked) {
			q.early = asked[i]
		}
		switch {
		case !strings.HasPrefix(key, cfPrefix):
			named = true
		case q.early != nil:
			q.flight = q.early
		default:
			q.flight = ask(ctx, objectType, key, values)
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
			// namesWait at most, a scope's too: NetBox may build the schema
			// for longer than a scope's deadline.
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
			typ, isDeclared := declared[q.key]
			switch {
			case q.flight != nil:
			case isDeclared && typ == "boolean":
				params[i].boolean = true
				vs := sent[q.key]
				if ownReading(objectType, q.key) == readsEither && takesOneBoolean(readsSelect, vs) != takesOneBoolean(readsWidget, vs) {
					params[i].flight = ask(ctx, objectType, q.key, q.values)
				}
			case isDeclared:
			case declared != nil && negatesResponseParam(q.key):
				// The schema lists the endpoint, and it isn't declared.
				params[i].refused = true
			case q.early != nil:
				params[i].flight = q.early
			case slow && !known && !scope:
				params[i].flight = p.keptIgnored(ctx, objectType, q.key, q.values)
			default:
				// A scope's, the schema still being read, is asked about, as
				// without a schema, rather than sent unchecked.
				params[i].flight = ask(ctx, objectType, q.key, q.values)
			}
		}
	}
	var unchecked error // a scope's first, refused once no filter is refused otherwise
	for _, q := range params {
		if q.refused {
			return &unknownFilterError{objectType: objectType, param: q.key}
		}
		reading, unsure := readsNoBoolean, false
		if q.boolean {
			reading = ownReading(objectType, q.key)
		}
		a := filterAnswer{settled: true}
		if q.flight != nil {
			// A filter the schema declares is asked only how it reads.
			a = q.flight.wait(ctx, deadline)
			switch {
			case a.ignored && !q.boolean:
				return &unknownFilterError{objectType: objectType, param: q.key}
			case a.reading != readsNoBoolean:
				reading, unsure = a.reading, a.unsure && !q.boolean
			}
		}
		if reading != readsNoBoolean && !takesOneBoolean(reading, sent[q.key]) {
			// One whose answers ran out may be a filter NetBox doesn't have:
			// NetBox ignores the value either way, but it isn't claimed boolean.
			return &unknownFilterError{objectType: objectType, param: q.key, notABoolean: !unsure, ignoredValue: unsure}
		}
		if scope && !a.settled && unchecked == nil {
			unchecked = uncheckedError(objectType, q.key, a.failure)
		}
	}
	return unchecked
}

// emptyFamilyConflict refuses an empty-family row on a field beside another
// row that sends its parameter another value, as "has any value" beside "is
// empty" does: only the last is sent (buildFilterValues), and NetBox would
// read only that one. No reading is needed to say so, so a caller runs it
// before anything is asked (checkFilters, Query).
func emptyFamilyConflict(objectType string, filters []provider.Filter) error {
	sent := url.Values{}
	empties := map[string]bool{} // the parameters empty-family rows send
	for _, f := range filters {
		if key, values, ok := filterParam(f); ok {
			sent[key] = append(sent[key], values...)
			empties[key] = empties[key] || isEmptyFamily(f.Operator)
		}
	}
	for _, f := range filters {
		if key, _, ok := filterParam(f); ok && empties[key] && !takesOneBoolean(readsSelect, sent[key]) {
			return &unknownFilterError{objectType: objectType, param: key, notABoolean: true}
		}
	}
	return nil
}

// ownReading is how a boolean filter on objectType reads its value as far as
// NetBox's code says: as its own do (readsSelect) for a custom field, which
// NetBox builds whatever the model (CustomField.to_filter), and on an
// endpoint NetBox serves; a plugin's own filter may read otherwise
// (readsEither) until NetBox's answers place it (booleanVerdict).
func ownReading(objectType, key string) booleanReading {
	if strings.HasPrefix(key, cfPrefix) || !strings.HasPrefix(objectType, "plugins/") {
		return readsSelect
	}
	return readsEither
}

// booleanReading is how a boolean filter reads its value.
type booleanReading int

const (
	// readsNoBoolean is a filter that isn't boolean.
	readsNoBoolean booleanReading = iota
	// readsSelect is django-filter's BooleanFilter, as every NetBox filter is:
	// Django's NullBooleanSelect (selectBooleans).
	readsSelect
	// readsWidget is django-filter's REST framework BooleanFilter, as a
	// plugin's may be: BooleanWidget, which lowercases the value
	// (widgetBooleans).
	readsWidget
	// readsEither is a boolean filter NetBox's answers couldn't place.
	readsEither
)

// selectBooleans are the values readsSelect takes, and what each means;
// widgetBooleans, readsWidget's, lowercased. A boolean filter reads any other,
// 1 and 0 for readsSelect, 2 and 3 for readsWidget, as no value, and drops
// the filter.
var (
	selectBooleans = map[string]bool{"true": true, "True": true, "2": true, "false": false, "False": false, "3": false}
	widgetBooleans = map[string]bool{"true": true, "1": true, "false": false, "0": false}
)

// takesOneBoolean is whether a boolean filter reading as r takes values, as
// sent, as one true or false: each one it reads, and all meaning the same, as
// NetBox reads only the last. One NetBox's answers couldn't place
// (readsEither) takes them if either reading does.
func takesOneBoolean(r booleanReading, values []string) bool {
	if r == readsEither {
		return takesOneBoolean(readsSelect, values) || takesOneBoolean(readsWidget, values)
	}
	var first bool
	for i, v := range values {
		b, ok := selectBooleans[v]
		if r == readsWidget {
			b, ok = widgetBooleans[strings.ToLower(v)]
		}
		switch {
		case !ok:
			return false
		case i == 0:
			first = b
		case b != first:
			return false
		}
	}
	return true
}

// askAhead puts to NetBox, without waiting for the answers, the questions
// checkFilters asks without waiting on the schema, and returns them by row:
// about each custom-field filter (cf_), and about each named one that a schema
// already read, expired or not (cachedSchemaParams), doesn't declare, or every
// named one while a failed read holds off the next (schemaFailedRecently). A
// caller that waits on something else first, as Query waits on the schema for
// a nested column, starts them before it and gives them to checkFilters
// (asked), which waits on them: the time spent waiting, a slow read of an
// expired schema's successor among it, is time NetBox has had to answer, and
// an answer that isn't kept (verdictOpen) is still this call's.
func (p *Provider) askAhead(ctx context.Context, objectType string, filters []provider.Filter) []*filterFlight {
	asked := make([]*filterFlight, len(filters))
	declared, known, _ := p.cachedSchemaParams(ctx, objectType)
	known = known || p.schemaFailedRecently(ctx)
	for i, f := range filters {
		key, values, ok := filterParam(f)
		if !ok || responseParam(key) {
			continue
		}
		if !strings.HasPrefix(key, cfPrefix) {
			if _, isDeclared := declared[key]; !known || isDeclared || (declared != nil && negatesResponseParam(key)) {
				continue
			}
		}
		asked[i] = p.askIgnored(ctx, objectType, key, values)
	}
	return asked
}

// cachedSchemaParams is the query parameters objectType declares in the last
// schema read on ctx's branch, with their types, and whether there is one and it hasn't
// expired. An expired one is known for schemaStaleKeep past its expiry, as
// long as runSchemaFetch keeps it beside another branch's read. Past that it
// isn't, even while reads fail and nothing replaces it: an upgrade may have
// dropped a parameter it lists, and the check asks NetBox instead.
func (p *Provider) cachedSchemaParams(ctx context.Context, objectType string) (params map[string]string, known, fresh bool) {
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
// Only an answer that NetBox ignores it refuses anything (verdict), and how a
// boolean filter reads, its values (takesOneBoolean). Answers are kept for
// cacheTTL per branch (a negation's per value too), so a rule refused on every
// evaluation doesn't ask again each time. One NetBox can't give, a request
// failing or the rows changing between reads, is kept for schemaRetryTTL only,
// so it isn't asked on every query but a filter it ignores isn't sent
// unchecked for long; one it was too slow to give, for cacheTTL, so the
// requests that took too long aren't sent again each minute, bar a boolean's
// reading (booleanVerdict). A scope takes neither, and asks again
// (askSettled), as it does past a custom field's that NetBox applies
// (recheck). One the rows as they stand can't give isn't kept: the next
// call asks again. At most maxKeptAnswers are kept, under a key of
// one length (ignoredKey).
func (p *Provider) askIgnored(ctx context.Context, objectType, key string, values []string) *filterFlight {
	return p.ignoredFlight(ctx, objectType, key, values, true, false)
}

// keptIgnored is askIgnored without asking: a kept answer, or a question
// already in progress, and nil otherwise.
func (p *Provider) keptIgnored(ctx context.Context, objectType, key string, values []string) *filterFlight {
	return p.ignoredFlight(ctx, objectType, key, values, false, false)
}

// askSettled is askIgnored for a scope, which sends no filter unchecked: a
// kept answer NetBox couldn't give (filterAnswer.settled) isn't taken, and
// NetBox is asked again, or the question in progress joined.
//
// Nor is a kept answer that NetBox applies a custom field's filter taken as
// it stands (recheck): the field may have been deleted since, or unassigned
// from the object type, and NetBox then ignores the filter, which would widen
// the scope to every row until the answer expired. NetBox is asked again, and
// the kept answer is the fallback (orKept): taken when NetBox hasn't settled
// the new one within the wait a table's check has (checkWait), so a slow or
// failing NetBox doesn't refuse, nor hold to its deadline, a scope it
// answered minutes ago. It is taken too when the rows as they stand can't
// give the new one (filterAnswer.open), as on an empty table: a boolean's
// reading would be lost, and any value sent. One NetBox couldn't answer again,
// or answered later than checkWait, is then taken without asking for
// schemaRetryTTL (ignoredParam.recheckAfter).
func (p *Provider) askSettled(ctx context.Context, objectType, key string, values []string) *filterFlight {
	return p.ignoredFlight(ctx, objectType, key, values, true, true)
}

// ignoredFlight is askIgnored, keptIgnored when ask is false, and askSettled
// when settled is true.
func (p *Provider) ignoredFlight(ctx context.Context, objectType, key string, values []string, ask, settled bool) *filterFlight {
	ctx, branch := p.client.pinBranch(ctx)
	_, negated := positiveParam(key)
	var kept []string // the values the answer is kept by: a negation's
	if negated {
		kept = values
	}
	cacheKey := ignoredKey(branch, objectType, key, kept)
	p.mu.Lock()
	defer p.mu.Unlock()
	var fallback *filterAnswer // the kept answer a scope asks again past (recheck)
	if v, ok := p.ignoredParams[cacheKey]; ok && time.Now().Before(v.until) && (v.settled || !settled) {
		if !settled || !recheck(key, v.filterAnswer) || time.Now().Before(v.recheckAfter) {
			f := &filterFlight{done: make(chan struct{}), answer: v.filterAnswer}
			close(f.done)
			return f
		}
		fallback = &v.filterAnswer
	}
	// A recheck may join a question already in flight. That question is a
	// recheck too, timed and reading rows as they stand (askNetBox): while a
	// settled answer is kept, only a scope asking past it starts one.
	f := p.filterFlights[cacheKey]
	if f == nil && !ask {
		return nil
	}
	if f == nil {
		f = p.askNetBox(ctx, cacheKey, objectType, key, values, fallback != nil)
	}
	if fallback != nil {
		return f.orKept(*fallback, time.Now().Add(p.checkWait(ctx)))
	}
	return f
}

// recheck reports whether a scope asks NetBox again about key though a, an
// answer NetBox gave, is kept: a custom field's filter it applies, as the
// field may have gone since (askSettled). One NetBox ignores is refused on
// its kept answer, as a field created meanwhile is, which fails safe; a
// filter that isn't a custom field changes only with NetBox's version.
func recheck(key string, a filterAnswer) bool {
	return strings.HasPrefix(key, cfPrefix) && !a.ignored
}

// askNetBox starts askIgnored's question about key under cacheKey, joined by
// every query asking it until it lands. fresh is a question asked again past
// a kept answer (recheck): it reads whether the table has rows as they stand
// (rowsExist), not as another check saw them. Callers hold p.mu.
func (p *Provider) askNetBox(ctx context.Context, cacheKey, objectType, key string, values []string, fresh bool) *filterFlight {
	positive, negated := positiveParam(key)
	f := &filterFlight{done: make(chan struct{})}
	if p.filterFlights == nil {
		p.filterFlights = map[string]*filterFlight{}
	}
	p.filterFlights[cacheKey] = f
	go func() {
		start := time.Now()
		fctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), p.objectTypeFetchBudget())
		defer cancel()
		failed := &checkFailure{}
		fctx = context.WithValue(fctx, checkFailureKey{}, failed)
		var v verdict
		reading := readsNoBoolean
		if negated {
			v = p.negationVerdict(fctx, objectType, key, positive, values)
		} else {
			v, reading = p.positiveVerdict(fctx, objectType, key, fresh)
		}
		a := filterAnswer{ignored: v == verdictIgnored, reading: reading, unsure: v == verdictUnknown && reading != readsNoBoolean, settled: v != verdictUnknown, open: v == verdictOpen}
		if v == verdictUnknown {
			a.failure = failed.err
		}
		p.mu.Lock()
		delete(p.filterFlights, cacheKey)
		// An answer NetBox gave, kept, isn't replaced by one it couldn't give
		// when asked again (recheck): the next scope still falls back on it,
		// without asking for schemaRetryTTL, so a slow or failing NetBox isn't
		// asked on every evaluation. One it gave later than a scope waits
		// (namesWait) is taken that long without asking too, or each
		// evaluation would wait for it in vain: the answer kept, or, for one
		// the rows couldn't give (verdictOpen), which isn't, the one before.
		slow := fresh && time.Since(start) > p.namesWait()
		prior, ok := p.ignoredParams[cacheKey]
		given := ok && prior.settled && time.Now().Before(prior.until)
		if given && (v == verdictUnknown || v == verdictOpen && slow) {
			prior.recheckAfter = time.Now().Add(schemaRetryTTL)
			p.ignoredParams[cacheKey] = prior
		} else if v != verdictOpen {
			if p.ignoredParams == nil {
				p.ignoredParams = map[string]ignoredParam{}
			}
			dropExpired(p.ignoredParams, time.Now(), func(v ignoredParam) time.Time { return v.until })
			if _, ok := p.ignoredParams[cacheKey]; !ok && len(p.ignoredParams) >= maxKeptAnswers {
				dropKeptAnswer(p.ignoredParams)
			}
			// A boolean whose reading NetBox didn't give, too slow or not,
			// is kept briefly: unplaced, it takes 1 and 0, which NetBox's own
			// booleans drop.
			ttl := cacheTTL
			if v == verdictUnknown && (fctx.Err() == nil || reading == readsEither) {
				ttl = schemaRetryTTL
			}
			kept := ignoredParam{filterAnswer: a, until: time.Now().Add(ttl)}
			if slow {
				kept.recheckAfter = time.Now().Add(schemaRetryTTL)
			}
			p.ignoredParams[cacheKey] = kept
		}
		p.mu.Unlock()
		f.answer = a
		close(f.done)
	}()
	return f
}

// maxKeptAnswers is the most answers askIgnored keeps at once. Each is a
// filter a query named, so a user chooses how many there are; past it, one
// makes room (dropKeptAnswer), and is asked again when next named, as one
// that expired is. Past it with as many answers that refuse something, as
// only a flood of filters NetBox ignores gives, those make room too, and an
// answer that refuses nothing is kept until the next.
const maxKeptAnswers = 4096

// dropKeptAnswer deletes the kept answer in m that is least missed (missedLess).
// Callers hold p.mu.
func dropKeptAnswer(m map[string]ignoredParam) {
	var drop string
	var least ignoredParam
	found := false
	for k, v := range m {
		if !found || missedLess(v, least) {
			drop, least, found = k, v, true
		}
	}
	if found {
		delete(m, drop)
	}
}

// missedLess reports whether a kept answer a is missed less than b: one that
// refuses nothing before one that refuses something (filterAnswer.refuses),
// as a call that can't ask (keptIgnored) sends a filter it has no answer for
// unchecked, and then the one expiring sooner.
func missedLess(a, b ignoredParam) bool {
	if a.refuses() != b.refuses() {
		return !a.refuses()
	}
	return a.until.Before(b.until)
}

// ignoredKey is the key askIgnored keeps key's answer by, with values (a
// negation's): a digest, so a long name or value list a query sends isn't
// kept whole, of each part with its length, so lists that join alike stay
// apart. A nil values (a positive form) is kept apart from an empty one.
func ignoredKey(branch, objectType, key string, values []string) string {
	h := sha256.New()
	for _, s := range []string{branch, objectType, key} {
		_, _ = fmt.Fprintf(h, "%d:%s", len(s), s)
	}
	if values != nil {
		_, _ = fmt.Fprintf(h, "%d", len(values))
		for _, s := range values {
			_, _ = fmt.Fprintf(h, ",%d:%s", len(s), s)
		}
	}
	return string(h.Sum(nil))
}

// verdict is what NetBox's answers say of a parameter.
type verdict int

const (
	// verdictOpen is an answer the rows as they stand can't give: there are
	// none, or none holds the value a negation names. The filter narrows
	// nothing NetBox would have, so it is sent, and the next call asks again.
	verdictOpen verdict = iota
	// verdictUnknown is an answer NetBox can't give: a request failed or ran
	// out of time, or the rows changed between its reads. The filter is sent.
	verdictUnknown
	// verdictApplied is NetBox applying the parameter.
	verdictApplied
	// verdictBoolean is NetBox applying it as a boolean filter, which drops a
	// value it can't read (booleanReading).
	verdictBoolean
	// verdictIgnored is NetBox ignoring it.
	verdictIgnored
)

// filterFlight is one askIgnored question; answer is set before done closes.
// One a scope asks again past a kept answer (orKept) is its question's, with
// that answer to fall back on.
type filterFlight struct {
	done   chan struct{}
	answer filterAnswer
	// question, kept and keptBy are orKept's: the question asked again, whose
	// answer this is once done closes, the kept answer, and when it is taken
	// if NetBox hasn't answered.
	question *filterFlight
	kept     *filterAnswer
	keptBy   time.Time
}

// orKept is f, a question asked again past kept, an answer NetBox gave
// (recheck), for one caller: its answer if NetBox settles it by by, else kept.
func (f *filterFlight) orKept(kept filterAnswer, by time.Time) *filterFlight {
	return &filterFlight{done: f.done, question: f, kept: &kept, keptBy: by}
}

// landed is f's answer once done has closed: its question's (orKept), unless
// NetBox couldn't give that one, or its rows as they stand couldn't (open),
// and an answer it gave before is kept.
func (f *filterFlight) landed() filterAnswer {
	a := f.answer
	if f.question != nil {
		a = f.question.answer
	}
	if (!a.settled || a.open) && f.kept != nil {
		return *f.kept
	}
	return a
}

// filterAnswer is what NetBox's answers say of one parameter (askIgnored).
type filterAnswer struct {
	ignored bool           // NetBox ignores it
	reading booleanReading // how it reads as a boolean filter, if it may be one
	// unsure is a reading taken for want of answers (verdictUnknown): NetBox
	// may ignore the filter instead.
	unsure bool
	// settled is an answer NetBox gave: any verdict but verdictUnknown, which
	// a request failing or running out of time, or the rows changing between
	// reads, leaves. One that hasn't landed by the wait's deadline isn't
	// either. A scope refuses a filter whose answer isn't (checkFilters).
	settled bool
	// open is an answer the rows as they stand couldn't give (verdictOpen):
	// the filter narrows nothing NetBox has, so it is sent, and isn't kept.
	// Asked again past a kept answer (orKept), the kept one is taken.
	open bool
	// failure is the first of its requests' failures that wasn't running out
	// of time, if one is why it isn't settled (checkFailure). A scope fails
	// with it when its listing would have too (listingFailure), and is refused
	// with its status otherwise.
	failure error
}

// checkFailure is the first failure of one question's requests (askIgnored)
// that wasn't running out of time. The question's requests run one after
// another, on its own goroutine, so it isn't locked.
type checkFailure struct{ err error }

// checkFailureKey carries a question's checkFailure on its context.
type checkFailureKey struct{}

// noteFailure keeps err on ctx's checkFailure, when ctx has one and err is
// the first of the question's failures that wasn't running out of time.
func noteFailure(ctx context.Context, err error) {
	if f, ok := ctx.Value(checkFailureKey{}).(*checkFailure); ok && f.err == nil && err != nil && !timedOut(err) {
		f.err = err
	}
}

// timedOut reports whether err is a request running out of time, or given up.
func timedOut(err error) bool {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	netErr, ok := errors.AsType[net.Error](err)
	return ok && netErr.Timeout()
}

// listingFailure reports whether err, a failure that wasn't running out of
// time (noteFailure), is one the scope's listing would fail with too, and say
// more of than a status: a request that failed on its way, which isn't
// classified, or a status NetBox gives any request to the endpoint, such as a
// token it refuses or a branch it doesn't have, classified more closely than
// as a failure (ErrorKindUpstream) or a bad request (ErrorKindBadRequest).
func listingFailure(err error) bool {
	if err == nil {
		return false
	}
	u := provider.Classify(err)
	return u == nil || (u.Kind != provider.ErrorKindUpstream && u.Kind != provider.ErrorKindBadRequest)
}

// refuses reports whether a may refuse a filter: NetBox ignores it, or reads
// it as a boolean, which refuses a value NetBox drops (takesOneBoolean).
func (a filterAnswer) refuses() bool { return a.ignored || a.reading != readsNoBoolean }

// wait is f's answer by deadline. One that hasn't landed by then, or by the
// time ctx ends, is taken as applied and not boolean, and not settled: the
// filter is sent unchecked, bar a scope's, and f carries on to fill the
// cache. One with a kept answer to fall back on (orKept) waits no later than
// its keptBy, and takes that answer then.
func (f *filterFlight) wait(ctx context.Context, deadline time.Time) filterAnswer {
	if f.kept != nil && f.keptBy.Before(deadline) {
		deadline = f.keptBy
	}
	t := time.NewTimer(time.Until(deadline))
	defer t.Stop()
	select {
	case <-f.done:
		return f.landed()
	case <-t.C:
	case <-ctx.Done():
	}
	select {
	case <-f.done:
		return f.landed()
	default:
		if f.kept != nil {
			log.DefaultLogger.Debug("netbox: a filter check asked again is still waiting on NetBox; the answer it gave before is taken")
			return *f.kept
		}
		log.DefaultLogger.Debug("netbox: a filter check is still waiting on NetBox; the filter is unchecked")
		return filterAnswer{}
	}
}

// ignoredParam is askIgnored's kept answer about one parameter.
type ignoredParam struct {
	filterAnswer
	until time.Time
	// recheckAfter is when a scope next asks NetBox again about it (recheck),
	// after NetBox couldn't answer again: until then it is taken as kept.
	recheckAfter time.Time
}

// positiveVerdict is what NetBox's answers say of key, a parameter that isn't
// a negation, each answer read for its first row (firstRow).
//
// NetBox answers a parameter it ignores with every row, whatever the value,
// so with the first of every row. One it applies answers a value no row holds
// (probeValue) with a 400 naming it, as it validates the value, or with no
// rows, which says so once rows are known to exist (rowsExist), or with
// another first row. A first row removed between the two reads, or a row
// added that a NetBox before 4.6 answers first, parts them too, so the probe
// is read again: still on its row, the filter is applied; on every row's
// first now, it is judged as one that answered it.
//
// A boolean filter drops a value it can't read and answers every row too, so
// true and false are sent next. Either answering another first row, or none,
// is NetBox applying it as a boolean filter (verdictBoolean), as no row is
// both: one that drops a value it can't read, so its values are judged on
// each call (checkFilters), as it reads them (booleanVerdict). Both answering
// the first of every row is NetBox ignoring it, unless that row turned from
// true to false between the two: true is read again, and answers another row
// then. A first row removed meanwhile leaves the reading as NetBox's code
// says (booleanVerdict).
func (p *Provider) positiveVerdict(ctx context.Context, objectType, key string, fresh bool) (verdict, booleanReading) {
	id, invalid, ok := p.firstRow(ctx, objectType, url.Values{key: {probeValue}}, key)
	switch {
	case !ok:
		return verdictUnknown, readsNoBoolean
	case invalid:
		return verdictApplied, readsNoBoolean
	case id == "":
		return p.rowsExist(ctx, objectType, fresh), readsNoBoolean
	}
	first, _, ok := p.firstRow(ctx, objectType, url.Values{}, "")
	switch {
	case !ok:
		return verdictUnknown, readsNoBoolean
	case first == "":
		return verdictOpen, readsNoBoolean
	case id != first:
		again, invalid, ok := p.firstRow(ctx, objectType, url.Values{key: {probeValue}}, key)
		switch {
		case !ok:
			return verdictUnknown, readsNoBoolean
		case invalid || again == id:
			return verdictApplied, readsNoBoolean
		case again != first:
			return verdictUnknown, readsNoBoolean
		}
	}
	// The probe answered every row: the filter is ignored, or boolean, and
	// either way NetBox drops a value no boolean of its kind reads.
	for _, v := range []string{"true", "false", "true"} {
		id, invalid, ok := p.firstRow(ctx, objectType, url.Values{key: {v}}, key)
		switch {
		case !ok:
			return verdictUnknown, ownReading(objectType, key)
		case invalid:
			return verdictApplied, readsNoBoolean
		case id != first:
			return p.booleanVerdict(ctx, objectType, key, v == "true", id, first)
		}
	}
	return verdictIgnored, readsNoBoolean
}

// booleanVerdict is what NetBox's answers say of key, a filter whose answer
// to true (or false) has id for its first row, not first, every row's: a
// boolean filter, and how it reads its value. NetBox's own drop 1 and 0
// (readsSelect) and answer every row; a plugin's REST framework one reads 1
// as true and 0 as false (readsWidget). For a plugin's own filter
// (ownReading), one request, 1 for true or 0 for false, tells them apart, and
// true (or false) is read again after it; an answer to it that is neither
// leaves the reading open (readsEither).
//
// Every row's first is read again last. An answer changed meanwhile, or one
// not given, says nothing of how it reads: the filter is ignored or boolean,
// as the probe answered every row, and either way NetBox drops a value no
// boolean of its kind reads, so it reads as ownReading says, kept briefly
// (verdictUnknown). An ignored filter would have answered a new first row to
// true, false and 1 alike.
func (p *Provider) booleanVerdict(ctx context.Context, objectType, key string, asTrue bool, id, first string) (verdict, booleanReading) {
	own := ownReading(objectType, key)
	reading := own
	if own == readsEither {
		v, digit := "false", "0"
		if asTrue {
			v, digit = "true", "1"
		}
		got, invalid, ok := p.firstRow(ctx, objectType, url.Values{key: {digit}}, key)
		if !ok {
			return verdictUnknown, own
		}
		again, _, ok := p.firstRow(ctx, objectType, url.Values{key: {v}}, key)
		switch {
		case !ok || again != id:
			return verdictUnknown, own
		case invalid:
		case got == id:
			reading = readsWidget
		case got == first:
			reading = readsSelect
		}
	}
	if again, _, ok := p.firstRow(ctx, objectType, url.Values{}, ""); !ok || again != first {
		return verdictUnknown, own
	}
	return verdictBoolean, reading
}

// firstRow is the identity of the first row q matches on objectType's list
// endpoint (rowIdentity), or "" for none, read brief from start=0. NetBox 4.6
// and later then pages by cursor: it doesn't count, and answers in primary-key
// order, so rows added meanwhile come last. An older one ignores start, as any
// parameter it doesn't know, and answers in its own order, counted, as it
// answers every listing. The same query answers the same first row either way.
// invalid reports a 400 that names blame, NetBox refusing that parameter's
// value; ok is false for any other failure.
func (p *Provider) firstRow(ctx context.Context, objectType string, q url.Values, blame string) (id string, invalid, ok bool) {
	q.Set("brief", "true")
	res, err := p.fetchList(ctx, objectType, q, 1, true)
	if bad, named := badRequestNaming(err, blame); bad {
		if !named {
			noteFailure(ctx, err)
		}
		return "", named, named
	}
	if err != nil {
		noteFailure(ctx, err)
		return "", false, false
	}
	if len(res.rows) == 0 {
		return "", false, true
	}
	if id = rowIdentity(res.rows[0]); id == "" {
		return "", false, false
	}
	return id, false, true
}

// rowIdentity is what tells a row apart for the check: its id, as JSON, or,
// on an endpoint whose rows have none, the properties that stay put (rowKeys)
// it carries, each after a NUL. "" is a row that has none of them, or isn't a
// JSON object. Two reads of one shape (firstRow's) give one row one identity;
// reads of different shapes are compared with sameRow.
func rowIdentity(raw json.RawMessage) string {
	var row map[string]json.RawMessage
	if json.Unmarshal(raw, &row) != nil {
		return ""
	}
	if id := row["id"]; len(id) > 0 && string(id) != "null" {
		return string(id)
	}
	var keys strings.Builder
	for _, k := range rowKeys {
		if v := row[k]; len(v) > 0 && string(v) != "null" {
			keys.WriteString("\x00" + k + "=" + string(v))
		}
	}
	return keys.String()
}

// rowKeys are the properties that tell apart rows with no id (rowIdentity):
// package, as installed plugins have, and name, as the background queues and
// workers have, whose other properties count jobs and change as they run.
var rowKeys = []string{"package", "name"}

// sameRow is whether identities a and b (rowIdentity) are of one row: by id,
// or, for rows with none, by the first of rowKeys both carry, as a row read
// brief, projected or whole may carry different ones.
func sameRow(a, b string) bool {
	if !strings.HasPrefix(a, "\x00") || !strings.HasPrefix(b, "\x00") {
		return a != "" && a == b
	}
	keysOf := func(s string) map[string]string {
		m := map[string]string{}
		for _, kv := range strings.Split(s[1:], "\x00") {
			k, v, _ := strings.Cut(kv, "=")
			m[k] = v
		}
		return m
	}
	ka, kb := keysOf(a), keysOf(b)
	for _, k := range rowKeys {
		va, inA := ka[k]
		vb, inB := kb[k]
		if inA && inB {
			return va == vb
		}
	}
	return false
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
// has none (verdictOpen), or a read that failed (verdictUnknown), isn't. fresh
// reads the rows as they stand all the same, and one that finds none drops
// what was kept: a scope asking again past a kept answer (askNetBox) mustn't
// take an empty table for one NetBox applies the filter to.
func (p *Provider) rowsExist(ctx context.Context, objectType string, fresh bool) verdict {
	ctx, branch := p.client.pinBranch(ctx)
	key := branch + "\x00" + objectType
	p.mu.Lock()
	until, ok := p.rowsSeenUntil[key]
	p.mu.Unlock()
	if !fresh && ok && time.Now().Before(until) {
		return verdictApplied
	}
	id, _, ok := p.firstRow(ctx, objectType, url.Values{}, "")
	switch {
	case !ok:
		return verdictUnknown
	case id == "":
		p.mu.Lock()
		delete(p.rowsSeenUntil, key)
		p.mu.Unlock()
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
// answer its first row. Rows removed or added between the reads part them
// too, so the positive form is read again: still on its row, the negation
// dropped it; on the two's row now, the negation changed nothing, and is
// judged as one that kept it. But NetBox builds __n as an exact match
// whatever the positive form's lookup, so beside a case-blind one (serial) it
// drops only the rows holding the value exactly: a __n that keeps the first
// row is read further (exactNegationVerdict). A 400 there is the negation's,
// as the positive form alone was taken, when it names the negation: NetBox
// reads it.
//
// A positive form that refuses the values, naming itself, matches no rows to
// judge by. The negation is sent alone instead. NetBox builds it from the
// same filter, so applied, it refuses those values too, naming itself;
// answered, it is ignored, and would have listed every row.
//
// A long negation is asked in parts (negationParts), until one's positive
// form matches a row.
func (p *Provider) negationVerdict(ctx context.Context, objectType, key, positive string, values []string) verdict {
	for _, part := range negationParts(key, positive, values) {
		if v := p.negationPartVerdict(ctx, objectType, key, positive, part); v != verdictOpen {
			return v
		}
	}
	return verdictOpen
}

// negationProbeFloor is the request length, in bytes of query, a negation is
// always asked whole within (negationParts): far below the request line any
// front end NetBox runs behind takes.
const negationProbeFloor = 2048

// negationParts splits a negation's values into the parts it is asked with,
// each sent beside its positive form, which doubles its length: no longer,
// together, than the negation alone with every value, as the listing sends it,
// or negationProbeFloor. A probe longer than the listing could be refused as
// too long where the listing isn't, leaving a negation NetBox ignores
// unchecked. A value too long to share a part is one of its own, and is still
// sent doubled: a front end that refuses it leaves the answer unknown, the
// filter sent unchecked and a scope refused (checkFilters), but one that
// takes it gives an answer.
func negationParts(key, positive string, values []string) [][]string {
	budget := max(len(url.Values{key: values}.Encode()), negationProbeFloor)
	var parts [][]string
	var part []string
	size := 0
	for _, v := range values {
		n := len(url.Values{positive: {v}, key: {v}}.Encode()) + 1 // and its &
		if len(part) > 0 && size+n > budget {
			parts = append(parts, part)
			part, size = nil, 0
		}
		part = append(part, v)
		size += n
	}
	return append(parts, part)
}

// negationPartVerdict is negationVerdict's answer for one part of the values
// (negationParts): verdictOpen when no row matches its positive form, and the
// next part is asked.
func (p *Provider) negationPartVerdict(ctx context.Context, objectType, key, positive string, values []string) verdict {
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
	case invalid:
		return verdictApplied
	case id != first:
		again, refused, ok := p.firstRow(ctx, objectType, url.Values{positive: values}, positive)
		switch {
		case !ok || refused:
			return verdictUnknown
		case again == first:
			return verdictApplied
		case again != id:
			return verdictUnknown
		case again == "":
			return verdictOpen
		}
		first = again
	}
	if strings.HasSuffix(key, "__n") {
		return p.exactNegationVerdict(ctx, objectType, key, positive, values, first)
	}
	return verdictIgnored
}

// exactNegationVerdict settles a __n that kept the first row its positive form
// matches, kept. NetBox builds __n as an exact match whatever the positive
// form's lookup, and the other negations with the same lookup as theirs. So
// beside a case-blind positive form (serial) that is also the negation applied
// to values the row doesn't hold exactly. The row is read. Holding one of the
// values exactly, it would have been dropped: the negation is ignored. Holding
// other text, the two are asked again with that text, which the row holds
// exactly: applied, the negation drops it, and they answer another first row,
// or none; ignored, they answer it, the first of the rows the positive form
// matches. Holding no text (a number, a reference, a choice, null, or a field
// it doesn't have), the positive form matched it exactly, and holding empty
// text, the positive form matched it as it matches every row: ignored. The
// rows changing meanwhile says nothing of how NetBox reads the negation
// (verdictUnknown): a row read that isn't kept, or, when the two asked with
// its text answer another, a positive form no longer answering it first.
func (p *Provider) exactNegationVerdict(ctx context.Context, objectType, key, positive string, values []string, kept string) verdict {
	row, held, text, ok := p.heldText(ctx, objectType, positive, url.Values{positive: values})
	switch {
	case !ok || !sameRow(row, kept):
		return verdictUnknown
	case !text || held == "" || slices.Contains(values, held):
		return verdictIgnored
	}
	id, invalid, ok := p.firstRow(ctx, objectType, url.Values{positive: {held}, key: {held}}, key)
	switch {
	case !ok:
		return verdictUnknown
	case invalid:
		return verdictApplied
	case !sameRow(id, row):
		again, refused, ok := p.firstRow(ctx, objectType, url.Values{positive: {held}}, positive)
		if !ok || refused || !sameRow(again, row) {
			return verdictUnknown
		}
		return verdictApplied
	}
	return verdictIgnored
}

// heldText is the identity of the first row q matches on objectType, read as
// firstRow reads it (rowIdentity), and the text it holds in field, read from
// custom_fields for a custom field (cf_). text is false when it holds none
// there: a number, an object, null, or no such property. The row is read
// projected to field (?fields=): NetBox answers one naming no property with an
// empty object, and an older one ignores it and serializes the whole row. One
// that refuses it (projectionRejected), as NetBox fails a name that looks like
// a relation it can't find, is read again whole, as is a row with no id the
// projection leaves nothing to tell apart by (rowKeys). ok is false when no
// row could be read.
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
	if err == nil && len(res.rows) > 0 && q.Has(fieldsParam) && rowIdentity(res.rows[0]) == "" {
		// A row with no id, projected to field, has nothing left to tell it
		// apart by (rowKeys): it is read whole.
		q.Del(fieldsParam)
		res, err = p.fetchList(ctx, objectType, q, 1, true)
	}
	if err != nil || len(res.rows) == 0 {
		noteFailure(ctx, err)
		return "", "", false, false
	}
	var row map[string]json.RawMessage
	if json.Unmarshal(res.rows[0], &row) != nil {
		return "", "", false, false
	}
	id = rowIdentity(res.rows[0])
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
// before it was sent (checkFilters); or, notAFilter, a parameter that shapes
// the answer given as a scope's filter (checkScopeFilters); or, notABoolean,
// a boolean filter given values NetBox wouldn't read as one true or false
// (takesOneBoolean); or, ignoredValue, one of those that may instead be a
// filter NetBox doesn't have, its answers having run out; or, unchecked, a
// scope's filter NetBox hasn't settled in time (checkFilters, scope). The
// values aren't kept: they are the user's data, and Error reaches the log.
type unknownFilterError struct {
	objectType, param                                string
	notAFilter, notABoolean, ignoredValue, unchecked bool
	status                                           int // an unchecked one's: the HTTP status NetBox failed the check with
}

// uncheckedError is a scope's refusal of param, a filter NetBox didn't
// settle, with failure, the first of its question's that wasn't running out
// of time (filterAnswer.failure). One the listing would fail with too is
// returned as it is (listingFailure): NetBox out of reach, refusing the token,
// or without the branch. Another, which may be the check's own, gives its
// status.
func uncheckedError(objectType, param string, failure error) error {
	if listingFailure(failure) {
		return failure
	}
	e := &unknownFilterError{objectType: objectType, param: param, unchecked: true}
	if apiErr, ok := errors.AsType[*APIError](failure); ok {
		e.status = apiErr.Status
	}
	return e
}

func (e *unknownFilterError) Error() string {
	switch {
	case e.notAFilter:
		return fmt.Sprintf("netbox: %q isn't a filter on %s", e.param, e.objectType)
	case e.notABoolean:
		return fmt.Sprintf("netbox: %s reads %q as a single true or false; NetBox ignores another value, or all but the last of several", e.objectType, e.param)
	case e.ignoredValue:
		return fmt.Sprintf("netbox: %s ignores %q with this value: it has no such filter, or one that reads only a single true or false", e.objectType, e.param)
	case e.unchecked && e.status != 0:
		return fmt.Sprintf("netbox: the check of %q on %s failed with HTTP %d; the scope isn't listed with it unchecked", e.param, e.objectType, e.status)
	case e.unchecked:
		return fmt.Sprintf("netbox: NetBox didn't settle %q on %s; the scope isn't listed with it unchecked", e.param, e.objectType)
	}
	return fmt.Sprintf("netbox: %s has no filter %q; NetBox ignores it", e.objectType, e.param)
}

// Classification reports it as the query's: it can't be answered as written.
// An unchecked one isn't known to be (ErrorKindUncheckedFilter).
func (e *unknownFilterError) Classification() *provider.UpstreamError {
	kind := provider.ErrorKindUnknownFilter
	switch {
	case e.unchecked:
		kind = provider.ErrorKindUncheckedFilter
	case e.notAFilter:
		kind = provider.ErrorKindNotAFilter
	case e.notABoolean:
		kind = provider.ErrorKindNotABoolean
	case e.ignoredValue:
		kind = provider.ErrorKindIgnoredValue
	}
	return &provider.UpstreamError{Kind: kind, Filter: logSafe(e.param), ObjectType: e.objectType, Status: e.status}
}
