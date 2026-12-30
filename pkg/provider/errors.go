package provider

import (
	"errors"
	"fmt"
)

// ErrorKind names an upstream failure in terms the plugin layer can act on
// without knowing which backend produced it.
//
// It exists because the plugin layer used to type-assert on a CONCRETE backend's
// error (*netbox.APIError) and then substring-match that error's raw response
// body to tell "unknown branch" from an ordinary 400. That works exactly once:
// a second Provider implementation cannot satisfy it, and moving the body across
// the seam to let it try would put an upstream response body — a URL plus up to
// 300 characters of whatever the server said — where user-facing text is built.
//
// So the classification travels instead of the evidence. A provider inspects its
// own error however it likes, in the package that understands that backend, and
// reports one of these. The plugin layer switches on the result.
type ErrorKind string

const (
	// ErrorKindAuth is a rejected credential (HTTP 401/403).
	ErrorKindAuth ErrorKind = "auth"
	// ErrorKindIPNotAllowed is a request refused (403) in front of the
	// upstream because the address it came from isn't on the upstream's IP
	// allow list. The credential never reached the upstream, so it isn't the
	// one to check.
	ErrorKindIPNotAllowed ErrorKind = "ip-not-allowed"
	// ErrorKindNotFound is an addressable thing the upstream does not have (404).
	ErrorKindNotFound ErrorKind = "not-found"
	// ErrorKindBadRequest is a request the upstream refused as malformed (400)
	// with no more specific cause identified.
	ErrorKindBadRequest ErrorKind = "bad-request"
	// ErrorKindNotListable is an endpoint that exists but cannot be enumerated
	// (405) — an action endpoint rather than a queryable collection.
	ErrorKindNotListable ErrorKind = "not-listable"
	// ErrorKindNotOrderable is an endpoint that cannot be paginated because the
	// upstream cannot order it.
	ErrorKindNotOrderable ErrorKind = "not-orderable"
	// ErrorKindInvalidBranch is a branch identifier the upstream does not know.
	// BranchMissing says whether its branch list confirmed it has no such
	// branch; unset, the branch may exist and its name couldn't be checked.
	ErrorKindInvalidBranch ErrorKind = "invalid-branch"
	// ErrorKindUnknownObjectType is the USER's input, not an upstream failure:
	// an object type this instance does not report. It is separate from
	// ErrorKindNotFound because it is actionable in the query editor and should
	// be answered as a bad request rather than an outage.
	ErrorKindUnknownObjectType ErrorKind = "unknown-object-type"
	// ErrorKindUnsupported is a capability the configured backend does not have.
	// It is neither a failure nor bad input: the answer does not exist there, and
	// no retry or correction to the query will produce one. It is separate from
	// ErrorKindBadRequest because the remedy is different — the reader has to
	// point the query at a backend that can answer it, not fix the query.
	ErrorKindUnsupported ErrorKind = "unsupported"
	// ErrorKindNotReplicated is an object type the backend is configured to
	// serve but has received no data for — not replicated for this tenant, or
	// empty at the source; the backend cannot tell which. Retrying cannot fix
	// it; the query has to name a type the backend has data for.
	ErrorKindNotReplicated ErrorKind = "not-replicated"
	// ErrorKindIDFilterIgnored is a long id filter read in batches whose batch
	// matched more objects than it named ids, or returned a row that isn't one
	// of them: the upstream didn't apply the id filter to this object type, so
	// the batches would repeat rows. The query can't be answered as written.
	ErrorKindIDFilterIgnored ErrorKind = "id-filter-ignored"
	// ErrorKindTooManyIDs is an id filter naming more distinct ids than one
	// query reads (IDs of at most MaxIDs). Each batch of them is a request, so
	// the list is refused before any is sent.
	ErrorKindTooManyIDs ErrorKind = "too-many-ids"
	// ErrorKindUnknownFilter is a filter the upstream doesn't list for the
	// object type (Filter, ObjectType), refused before sending where an ignored
	// filter would widen the answer rather than fail it: NetBox answers a query
	// parameter it doesn't know with every row.
	ErrorKindUnknownFilter ErrorKind = "unknown-filter"
	// ErrorKindNotAFilter is a parameter that pages or shapes the upstream's
	// answer (ordering, offset, brief) given as a filter where it would cost
	// the answer rows (Filter, ObjectType): with no filter beside it, as it
	// narrows nothing, or one that skips rows or strips what is read.
	ErrorKindNotAFilter ErrorKind = "not-a-filter"
	// ErrorKindNotABoolean is a filter the upstream reads only as true or
	// false given another value (Filter, ObjectType): NetBox drops a value its
	// boolean filter can't read, and the filter with it, and answers every row.
	ErrorKindNotABoolean ErrorKind = "not-a-boolean"
	// ErrorKindIgnoredValue is a filter the upstream would ignore with the
	// value given (Filter, ObjectType): one it doesn't have, or a boolean one
	// that can't read the value, where its answers couldn't say which.
	ErrorKindIgnoredValue ErrorKind = "ignored-value"
	// ErrorKindUncheckedFilter is a filter of an IP-enrichment scope the
	// upstream didn't say in time whether it applies (Filter, ObjectType), or
	// whose answers couldn't settle it: Status, when it failed the check. A
	// scope is never listed with a filter unchecked: one the upstream ignores
	// would widen it to every address. It isn't known to be the query's.
	ErrorKindUncheckedFilter ErrorKind = "unchecked-filter"
	// ErrorKindRefusedValue is a filter of the query whose value the upstream
	// refused (400), naming the filter (Filter, ObjectType): an id of "abc", a
	// site_id that isn't one. A 400 that names none of the query's filters, such
	// as a proxy's page, is ErrorKindBadRequest.
	ErrorKindRefusedValue ErrorKind = "refused-value"
	// ErrorKindUpstream is any other identified upstream refusal. Status carries
	// the code; there is nothing more specific to say.
	ErrorKindUpstream ErrorKind = "upstream"
	// ErrorKindAnnotation is an annotation query that cannot be answered as
	// configured: its scope names nothing, or too much, or one of its options
	// needs something the upstream won't give. AnnotationReason says which. It
	// is answered as a bad request, because the query is what has to change.
	ErrorKindAnnotation ErrorKind = "annotation"
)

// The reasons an annotation query is refused (ErrorKindAnnotation). Each has its
// own user-facing message in the plugin layer.
const (
	// AnnotationReasonEmptyScope is a scope that was configured but came out
	// empty, usually an empty variable. It is never read as unscoped.
	AnnotationReasonEmptyScope = "empty-scope"
	// AnnotationReasonEmptyScopeType is a Scope type that was configured but
	// came out empty, usually an empty variable. It is never read as the
	// default type.
	AnnotationReasonEmptyScopeType = "empty-scope-type"
	// AnnotationReasonScopeTypeNotOne is a Scope type that isn't one object
	// type: a multi-value variable joined with commas, or $__all
	// (AnnotationValue).
	AnnotationReasonScopeTypeNotOne = "scope-type-not-one"
	// AnnotationReasonNoMatch is a scope name no object has (AnnotationValue).
	AnnotationReasonNoMatch = "no-match"
	// AnnotationReasonTooManyMatches is a scope name more than 20 objects share
	// (AnnotationValue).
	AnnotationReasonTooManyMatches = "too-many-matches"
	// AnnotationReasonNotAnID is a scope value matched by ID that isn't a
	// positive integer (AnnotationValue).
	AnnotationReasonNotAnID = "not-an-id"
	// AnnotationReasonNoNameFilter is a scope type whose list endpoint can't be
	// filtered by its name: the schema says so, or NetBox answered the lookup
	// with rows that match none of the names.
	AnnotationReasonNoNameFilter = "no-name-filter"
	// AnnotationReasonNoEndpoint is a scope type matched by name whose list
	// endpoint the instance doesn't report.
	AnnotationReasonNoEndpoint = "no-endpoint"
	// AnnotationReasonTooManyObjects is a scope of more than 100 objects
	// (AnnotationCount, or CountPastLimit).
	AnnotationReasonTooManyObjects = "too-many-objects"
	// AnnotationReasonUnknownField is a Changed-fields name no object type has
	// (AnnotationValue).
	AnnotationReasonUnknownField = "unknown-field"
	// AnnotationReasonUnknownCustomField is a Changed-fields cf_<name> that
	// isn't one of the instance's custom fields (AnnotationValue).
	AnnotationReasonUnknownCustomField = "unknown-custom-field"
	// AnnotationReasonUnknownAction is an Actions value that isn't create,
	// update or delete (AnnotationValue).
	AnnotationReasonUnknownAction = "unknown-action"
	// AnnotationReasonUntrackedField is a Changed-fields name the change log's
	// diff doesn't compare: created, last_updated or one starting with _
	// (AnnotationValue).
	AnnotationReasonUntrackedField = "untracked-field"
	// AnnotationReasonJournalForbidden is a journal read the API token isn't
	// allowed.
	AnnotationReasonJournalForbidden = "journal-forbidden"
	// AnnotationReasonJournalSlow is a journal read that ran past its time
	// budget (AnnotationCount = seconds).
	AnnotationReasonJournalSlow = "journal-slow"
	// AnnotationReasonObjectTypesUnreadable is an object-type list that couldn't
	// be read where its ids are needed to find related changes.
	AnnotationReasonObjectTypesUnreadable = "object-types-unreadable"
	// AnnotationReasonTooManyChildren is a scope with more interfaces or cables
	// than Include descendants will follow.
	AnnotationReasonTooManyChildren = "too-many-children"
	// AnnotationReasonDescendantTypesUnreadable is an object-type list that
	// couldn't be read where Include descendants needs it.
	AnnotationReasonDescendantTypesUnreadable = "descendant-types-unreadable"
	// AnnotationReasonDescendantsForbidden is a read of the scope's objects,
	// interfaces or cables the API token isn't allowed.
	AnnotationReasonDescendantsForbidden = "descendants-forbidden"
	// AnnotationReasonDescendantsSlow is a descendants read that ran past its
	// time budget (AnnotationCount = seconds).
	AnnotationReasonDescendantsSlow = "descendants-slow"
)

// UpstreamError is a provider's own classification of a failure it received.
//
// It deliberately carries NO response body and NO URL. Everything here is safe
// to render into a user-facing message; anything that is not safe stays inside
// the provider that produced it, where it is still available for logging and for
// the provider's own retry decisions.
type UpstreamError struct {
	// Kind is what went wrong, in backend-agnostic terms.
	Kind ErrorKind
	// Status is the upstream HTTP status when there was one, 0 otherwise.
	Status int
	// ObjectType is set for ErrorKindUnknownObjectType, the type the user asked
	// for, and for ErrorKindUnknownFilter, ErrorKindNotAFilter,
	// ErrorKindNotABoolean, ErrorKindIgnoredValue and ErrorKindRefusedValue, the
	// type the filter is on. Providers must bound it — it is free text from the
	// query editor and lands in a toast.
	ObjectType string
	// Filter is set only for ErrorKindUnknownFilter, ErrorKindNotAFilter,
	// ErrorKindNotABoolean, ErrorKindIgnoredValue and ErrorKindRefusedValue: the
	// query parameter as it would have been sent (field, with __<operator> when
	// there is one). It is free text from the query editor, so the plugin layer
	// bounds it.
	Filter string
	// BranchMissing is set only for ErrorKindInvalidBranch, when the upstream's
	// branch list, read after the refusal, has no such branch: the query is
	// what has to change.
	BranchMissing bool
	// BranchListForbidden is set only for ErrorKindInvalidBranch, when the
	// upstream refuses its branch list for a permission the datasource's
	// credentials lack: a branch name can't be turned into the id the upstream
	// takes, nor the branch checked. The query (by id) or the credentials have
	// to change.
	BranchListForbidden bool
	// APIMissing is set only for ErrorKindNotFound, when the upstream's API
	// root answered 404 too: the datasource's URL is what has to change.
	APIMissing bool
	// KnownTypes is set only for ErrorKindUnknownObjectType of an annotation:
	// how many types the instance does report, so the message can say how far
	// off the input was. It is 0 for a query's object type, which the
	// upstream's API index doesn't list.
	KnownTypes int
	// AnnotationReason is set only for ErrorKindAnnotation: one of the
	// AnnotationReason constants.
	AnnotationReason string
	// AnnotationValue is the scope value or field name the reason is about, when
	// it is about one. It is free text from the query editor or a dashboard
	// variable, so the plugin layer bounds it before display.
	AnnotationValue string
	// AnnotationCount is the object count for AnnotationReasonTooManyObjects,
	// or CountPastLimit when only that it passes the limit is known.
	AnnotationCount int
	// Detail is a complete, user-facing sentence the PROVIDER wrote about this
	// failure, used where the kind alone cannot say enough — today
	// ErrorKindUnsupported, where naming the missing capability and the way
	// around it is the whole value of the message.
	//
	// It must be authored by the provider, never copied from an upstream
	// response. Everything else on this struct is a classification precisely so
	// that no upstream text crosses the seam, and a field that carried a
	// response body here would undo that in one line. Providers must keep it
	// short; the plugin layer bounds it before display regardless.
	Detail string
	// Unreachable names the backend as the reader knows it ("replica-cache")
	// when the request never got an answer from it: the connection failed, or
	// the answer stopped partway. Empty when the backend answered. The provider
	// cannot see the route its requests take, and Detail can only assume they
	// go straight from Grafana; the plugin layer, which knows when they go
	// through Grafana's secure socks proxy, words the failure by that route
	// instead.
	Unreachable string
	// IDs and MaxIDs are set only for ErrorKindTooManyIDs: the distinct ids the
	// filter named, and the most one query reads.
	IDs, MaxIDs int
}

// CountPastLimit is the AnnotationCount of a too-many-objects refusal made as
// soon as the scope passed the limit, before the rest of it was looked up: its
// full count isn't known, only that it is more than the limit.
const CountPastLimit = -1

func (e *UpstreamError) Error() string {
	if e.Status != 0 {
		return fmt.Sprintf("upstream %s (HTTP %d)", e.Kind, e.Status)
	}
	return fmt.Sprintf("upstream %s", e.Kind)
}

// Classified is implemented by a provider's error types to report what kind of
// failure they represent. The plugin layer reaches it with errors.As, so a
// provider is free to wrap.
//
// A provider that classifies nothing is not broken: an error implementing
// neither this interface nor anything else is treated as a transport failure,
// which is the honest reading of "we never got an answer".
type Classified interface {
	error
	// Classification reports the failure in backend-agnostic terms. It must not
	// return nil; a type that cannot classify a particular instance should
	// report ErrorKindUpstream.
	Classification() *UpstreamError
}

// Classify reports how a provider classified an error, or nil when the error is
// unclassified — a transport failure, a context cancellation, anything that
// never reached the backend or never came back from it.
//
// Prefer this to asserting Classified directly. It is the only place that has to
// know a badly behaved implementation might return a nil classification despite
// the interface contract, and it turns that into the same "unclassified" answer
// as any other unrecognised error. The alternative is a nil dereference at each
// call site, which in a backend plugin takes the whole process down.
func Classify(err error) *UpstreamError {
	var c Classified
	if !errors.As(err, &c) {
		return nil
	}
	return c.Classification()
}
