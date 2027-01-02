package replicacache

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/netboxlabs/netboxlabs-grafana-datasource/pkg/provider"
)

const (
	// pageSize is the rows requested per upstream call: the service's maximum
	// page, above which it answers 400 "limit N exceeds the maximum page size
	// of 1000". Larger limits are reached with the cursor.
	pageSize = 1000

	// defaultLimit is the row count for a query that does not ask for one. It
	// matches the NetBox provider's default so switching Mode does not silently
	// change how much a saved panel returns.
	defaultLimit = 1000

	// MaxLimit is the most rows a single Query will return, reached by walking
	// the cursor over several pages. It is this provider's own ceiling and is
	// reported on every Result (provider.Result.MaxRows) rather than read off a
	// package constant by the plugin layer.
	MaxLimit = 10000

	// maxSnippet bounds the upstream text an APIError keeps for this package's
	// own checks. That text reaches neither user-facing strings (see
	// APIError.Classification) nor logs (see APIError.Error); the bound keeps
	// what a failed request holds on to small.
	maxSnippet = 300

	// queryBudget is the longest request this datasource sends: 16 KB of
	// query string. It is ours, not the replica's — the local replica answered
	// a 36 KB query, and the edge in front of the service rejects about 50 KB
	// with a 431 — and keeps every request well inside both.
	queryBudget = 16 << 10

	// cursorReserve is the part of the budget kept for what each page adds to
	// a request, limit= and cursor=. The cursor carries the last row's sort
	// value: 130 to 200 bytes measured on the demo replica, about 250 under a
	// 64-character device name, about 440 under a 200-character description.
	cursorReserve = 1 << 10
)

// Client is a thin authenticated HTTP client for the replica-cache read API.
//
// The underlying *http.Client is supplied by the caller: in production it comes
// from the Grafana SDK built against the datasource instance settings, so
// proxy, TLS and timeout configuration are honoured without this package
// knowing about any of it.
type Client struct {
	base     string // base URL without trailing slash
	token    string
	netboxID string
	http     *http.Client
}

// NewClient builds a replica-cache client. base is the service root; a trailing
// slash or "/v1" suffix is tolerated and normalized away, because both are
// plausible things to paste out of a browser.
func NewClient(base, token, netboxID string, httpClient *http.Client) *Client {
	base = strings.TrimRight(strings.TrimSpace(base), "/")
	base = strings.TrimSuffix(base, "/v1")
	if httpClient == nil {
		httpClient = http.DefaultClient
	}
	return &Client{
		base:     base,
		token:    token,
		netboxID: strings.TrimSpace(netboxID),
		http:     httpClient,
	}
}

// BaseURL returns the service root URL.
func (c *Client) BaseURL() string { return c.base }

// APIError is a non-2xx response from replica-cache.
//
// Body and Message are evidence for this package's own checks (Classification,
// the cursor restart, the schema route's 404) and go no further: Error() leaves
// them out, because Error() is what the plugin logs, and a log line should not
// carry what the service sent back. Grafana's catalog review of 1.1.0 asked for
// exactly that. The NetBox client follows the same rule.
type APIError struct {
	Status int
	URL    string
	// Body is the response snippet.
	Body string
	// Message is the "error" field the service returns on a failure
	// ({"error":"unknown column: foo"}), when the body was JSON in that shape.
	// It is upstream text and is treated as untrusted, bounded like Body.
	Message string
}

func (e *APIError) Error() string {
	return fmt.Sprintf("replica-cache API %d for %s", e.Status, requestURL(e.URL))
}

// unparseableURL stands in for a URL that does not parse, which requestURL
// cannot trim and so does not repeat.
const unparseableURL = "(unparseable URL)"

// requestURL is rawURL as it appears in error text: scheme, host and path. The
// query string is left out because it carries the filters the user typed, and
// so are userinfo and the fragment. The host stays, since it is the
// datasource's own setting and says which cache failed.
func requestURL(rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil {
		return unparseableURL
	}
	return (&url.URL{Scheme: u.Scheme, Host: u.Host, Path: u.Path, RawPath: u.RawPath}).String()
}

// trimURLError rewrites the URL a *url.Error carries (net/http returns one from
// NewRequest and Do) to requestURL's form. The error keeps its type and cause.
func trimURLError(err error) error {
	var ue *url.Error
	if errors.As(err, &ue) {
		ue.URL = requestURL(ue.URL)
	}
	return err
}

// Classification reports this failure in the seam's backend-agnostic terms.
//
// The status meanings come from the service's own published spec:
//
//	400  invalid request — in practice an unknown column, an unsupported filter
//	     operator, or an unparseable primary key
//	401  missing or invalid API token
//	403  the NBC-Netbox-ID header does not match the tenant bound to the token
//	404  no such endpoint
//	500  server error
//
// 403 classifies as auth rather than as a generic refusal because its only
// documented cause is a credential/tenant mismatch, which is the same thing the
// reader has to go fix.
func (e *APIError) Classification() *provider.UpstreamError {
	c := &provider.UpstreamError{Status: e.Status, Kind: provider.ErrorKindUpstream}
	switch e.Status {
	case 400:
		// Not known to be the query's: the request may carry what the plugin
		// built (a cursor, a page size, a lookup's ids), and a 400 that isn't
		// the service's own {"error": …} may be a proxy's. Query tells a 400
		// over one of its own filters' columns (refusedFilter).
		c.Kind = provider.ErrorKindBadRequest
		c.Detail = "Replica cache rejected this query (HTTP 400). Check the filters and try again."
	case 401, 403:
		c.Kind = provider.ErrorKindAuth
		// Names THIS backend's settings. The shared wording says to check the
		// NetBox API token and URL, which this mode does not use at all — so it
		// would send a reader to fix a field that has no bearing on the failure.
		// 403 is a tenant/token mismatch, so the instance ID is as likely to be
		// wrong as the token.
		c.Detail = "Replica cache rejected the credentials. Check the API token and the NetBox instance ID."
	case 404:
		// Two different 404s. An entity the replica is configured for but has
		// received nothing for says so in the body; the provider normally
		// pre-empts it from the catalogue, but the catalogue can be minutes
		// stale, so the route's own answer classifies the same way.
		if strings.Contains(e.Message, "no data received") {
			c.Kind = provider.ErrorKindNotReplicated
			c.Detail = notReplicatedDetail(e.entity())
			if e.filtersTags() {
				// Either table may be the one with nothing: the replica joins
				// the assignments, and its 404 does not say which.
				c.Detail = fmt.Sprintf("%s, or the tag assignments its tag_id filter reads, has received no data on this replica (not replicated, or empty in NetBox — the cache cannot tell).", e.entity())
			}
			break
		}
		c.Kind = provider.ErrorKindNotFound
		c.Detail = "Replica cache has no such endpoint. Check the replica-cache URL, and that this object type is one the cache serves."
	case 500, 502, 503, 504:
		c.Detail = fmt.Sprintf("Replica cache returned HTTP %d. The cache is reachable but could not answer; this is not a NetBox failure.", e.Status)
	default:
		// Every remaining status still needs to name the right service. Without
		// this, a 429, 405 or 413 kept an empty Detail and both renderers fell
		// through to "NetBox returned HTTP 429" — pointing at a connection this
		// mode may not even have configured.
		c.Detail = fmt.Sprintf("Replica cache returned HTTP %d for this request. The cache is reachable but did not answer it; this is not a NetBox failure.", e.Status)
	}
	return c
}

// entity is the object type the failed URL addressed, for a message that
// names it. Empty when the URL was not a list route. The route is the last
// /v1/ of the path: the replica's base URL may have one of its own.
func (e *APIError) entity() string {
	u, err := url.Parse(e.URL)
	if err != nil {
		return ""
	}
	i := strings.LastIndex(u.Path, "/v1/")
	if i < 0 {
		return ""
	}
	return u.Path[i+len("/v1/"):]
}

// TransportError is a request that never reached the service — the host is
// unreachable, TLS failed, or it timed out.
//
// It exists to be CLASSIFIED. An ordinary wrapped error is unclassified, and
// the plugin layer's fallback for that is "Cannot reach NetBox", which points
// an operator at the NetBox connection when the thing that failed was the
// cache. Carrying our own sentence is the difference between a useful message
// and one that sends them to the wrong setting.
type TransportError struct {
	Op  string
	Err error
	// Message overrides the default guidance, for a failure that is not about
	// reachability — a 200 whose body will not parse, say.
	Message string
}

func (e *TransportError) Error() string { return e.Op + ": " + e.Err.Error() }
func (e *TransportError) Unwrap() error { return e.Err }

// Classification reports an unreachable cache, naming the setting to check.
// Status stays 0: nothing answered, so there is no code to report.
func (e *TransportError) Classification() *provider.UpstreamError {
	if e.Message != "" {
		return &provider.UpstreamError{Kind: provider.ErrorKindUpstream, Detail: e.Message}
	}
	return &provider.UpstreamError{
		Kind:        provider.ErrorKindUpstream,
		Detail:      "Cannot reach replica-cache. Check the replica-cache URL and that the service is reachable from Grafana.",
		Unreachable: "replica-cache",
	}
}

// maxBodyBytes caps a single response. The same 64 MiB the NetBox client uses.
// A var so that a test can lower it rather than allocate the real limit.
var maxBodyBytes int64 = 64 << 20

// errOversizedBody and errMissingCount are the protocol violations the client
// refuses outright, kept as sentinels so tests can name what they assert.
var (
	errOversizedBody         = errors.New("response exceeds 64 MiB")
	errMalformedEnvelope     = errors.New(`response envelope is missing "count" or "results"`)
	errMalformedRow          = errors.New("result row is not an object")
	errRowWithoutID          = errors.New("result row has no usable id")
	errDuplicateRow          = errors.New("the same object id appeared twice")
	errRowWithoutField       = errors.New("row is missing the column it was projected onto")
	errMalformedCustomFields = errors.New("custom field data could not be read")
	errInconsistentCount     = errors.New("page holds more rows than its reported total")
	errCursorNotAdvancing    = errors.New("pagination cursor repeated")
	errEmptyCatalogue        = errors.New("catalogue lists no object types")
)

// errorBody is the service's failure shape: {"error": "unknown column: foo"}.
type errorBody struct {
	Error string `json:"error"`
}

// listPage is one page of a list response. Rows stay as raw JSON so that key
// order survives into the flattened output.
// Count and Results are pointers so that an envelope MISSING either is
// distinguishable from one reporting zero rows. The difference matters: Total
// feeds the count query's single number and the "showing N of M" truncation
// notice, which is suppressed when Total is zero. Decoded as plain values, a
// proxy or error page answering {"results":[...]} would present a truncated
// table as the whole population, and one answering {"count":0} would report no
// matches — indistinguishable from a real empty answer, including to an alert
// rule evaluating it.
type listPage struct {
	Count      *int               `json:"count"`
	NextCursor string             `json:"next_cursor"`
	Results    *[]json.RawMessage `json:"results"`
	// DataAsOf is the instant this response reflects: everything committed at
	// or before it is here. Per response, unlike the catalogue's copy, which
	// is up to ten minutes old.
	DataAsOf *string `json:"data_as_of"`
}

// rows is Results with the presence check already done by listOnce.
func (p listPage) rows() []json.RawMessage {
	if p.Results == nil {
		return nil
	}
	return *p.Results
}

// get performs an authenticated GET and returns the decoded body.
//
// Both headers are always sent. NBC-Netbox-ID is not optional: without it the
// service answers 400, so omitting it when unset would turn a misconfigured
// datasource into a puzzling bad-request rather than something HealthCheck can
// explain.
func (c *Client) get(ctx context.Context, path string, q url.Values, out interface{}) error {
	raw := c.base + path
	if len(q) > 0 {
		raw += "?" + q.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, raw, nil)
	if err != nil {
		// A URL that will not parse fails here, before anything is sent, and
		// unclassified it renders as "Cannot reach NetBox" — wrong twice over:
		// nothing was attempted, and the setting at fault is the cache's own.
		return &TransportError{
			Op:      "building a request for " + requestURL(raw),
			Err:     trimURLError(err),
			Message: "The replica-cache URL could not be used to build a request. Check it for typos — a stray percent sign or an unclosed bracket is enough.",
		}
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("NBC-Netbox-ID", c.netboxID)
	req.Header.Set("Accept", "application/json")

	resp, err := c.http.Do(req)
	if err != nil {
		return &TransportError{Op: "requesting " + requestURL(raw), Err: trimURLError(err)}
	}
	defer func() { _ = resp.Body.Close() }()

	// Read one byte past the cap so that an oversized body is rejected rather
	// than silently truncated into a parse error. Matches the NetBox client's
	// limit; without it a single upstream response could exhaust the backend.
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBodyBytes+1))
	if err != nil {
		// A body that stops mid-read is the same class of failure: the service
		// never finished answering.
		return &TransportError{Op: "reading response from " + requestURL(raw), Err: err}
	}
	if int64(len(body)) > maxBodyBytes {
		return &TransportError{
			Op:      "reading response from " + requestURL(raw),
			Err:     errOversizedBody,
			Message: "Replica cache returned a response larger than 64 MiB. Narrow the query with filters or a smaller limit.",
		}
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		apiErr := &APIError{Status: resp.StatusCode, URL: raw, Body: snippet(body)}
		var eb errorBody
		if json.Unmarshal(body, &eb) == nil {
			apiErr.Message = truncate(strings.TrimSpace(eb.Error))
		}
		return apiErr
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(body, out); err != nil {
		// A 200 carrying something we cannot parse is the service's problem, not
		// the network's — but left unclassified it renders through the plugin's
		// fallback as "Couldn't reach NetBox", which is wrong twice over: we
		// reached it, and it was not NetBox.
		return &TransportError{
			Op:      "decoding response from " + requestURL(raw),
			Err:     err,
			Message: "Replica cache returned a response that could not be read. The service is reachable but answered with something unexpected.",
		}
	}
	return nil
}

// listOnce fetches a single page for an entity.
func (c *Client) listOnce(ctx context.Context, entity string, q url.Values, cursor string) (listPage, error) {
	params := url.Values{}
	for k, vs := range q {
		for _, v := range vs {
			params.Add(k, v)
		}
	}
	if cursor != "" {
		params.Set("cursor", cursor)
	}
	var page listPage
	// url.Values.Encode percent-encodes the brackets in filter[col], which the
	// service requires: a literal "[" is rejected by the edge before it reaches
	// the API.
	if err := c.get(ctx, "/v1/"+entity, params, &page); err != nil {
		return listPage{}, err
	}
	if page.Count != nil && page.Results != nil {
		// Presence is not enough: the two members have to agree. A page holding
		// more rows than the total it reports, or a negative total, is
		// internally contradictory — and the shape that matters is
		// {"count":0,"results":[{…}]}, which a count query would report as no
		// matches while the truncation guard reads Total==0 as "unavailable"
		// rather than as a reason to refuse. An alert would then evaluate a
		// response that contradicts itself.
		if n := *page.Count; n < 0 || len(*page.Results) > n {
			return listPage{}, &TransportError{
				Op:      "reading response from " + requestURL(c.base+"/v1/"+entity),
				Err:     errInconsistentCount,
				Message: "Replica cache returned a response whose row count contradicts its total. The service is reachable but answered with something unexpected.",
			}
		}
	}
	if page.Count == nil || page.Results == nil {
		// Valid JSON in the wrong shape — an intermediary's error page, or a
		// different service behind the URL. Accepting it would report zero for
		// count queries and quietly drop the truncation notice.
		return listPage{}, &TransportError{
			Op:      "reading response from " + requestURL(c.base+"/v1/"+entity),
			Err:     errMalformedEnvelope,
			Message: "Replica cache returned a response in an unexpected shape. Check that the replica-cache URL points at the service and not at a proxy or error page.",
		}
	}
	return page, nil
}

// list walks the cursor until it has limit rows, the pages run out, or the
// context is done.
//
// The returned count is the service's own total for the filter, which is
// independent of limit and of how many pages were walked. It is what
// provider.Result.Total carries, and alerting reads it, so it is taken from the
// FIRST page and never recomputed from len(rows) — those two numbers answer
// different questions and conflating them would report a truncated page as the
// whole population. The instant is the first page's data_as_of, nil when the
// page carries none or one this client cannot read.
func (c *Client) list(ctx context.Context, entity string, q url.Values, limit int) ([]json.RawMessage, int, *time.Time, error) {
	if limit <= 0 {
		limit = defaultLimit
	}
	if limit > MaxLimit {
		limit = MaxLimit
	}
	w, err := c.walk(ctx, entity, q, scan{want: limit})
	if err != nil {
		return nil, 0, nil, err
	}
	return w.rows, w.total, w.asOf, nil
}

// scan shapes a walk. With no keep, it is list's: every row counts and pages
// are sized by the rows still wanted. With keep, rows are tested as they
// arrive — a filter the replica cannot express — and every page is a full one,
// since how many of the next page will be kept is unknown: sized by the rows
// still wanted, a walk one row short would read the rest one row at a time.
type scan struct {
	// keep reports whether a row is part of the answer; nil keeps every row.
	keep func(json.RawMessage) (bool, error)
	// want is how many kept rows to return.
	want int
	// countAll keeps reading after want rows are kept, to count every match.
	countAll bool
	// scanCap stops the walk once this many rows have been read; 0 is none.
	scanCap int
}

type walked struct {
	rows []json.RawMessage
	// total is the service's count for the query sent (see list), which with
	// keep is the rows read from, not the rows kept.
	total int
	asOf  *time.Time
	// scanned is how many rows were read and matched how many of them keep
	// accepted, including any past want.
	scanned, matched int
	// exhausted says every row the query sent matches was read, so matched is
	// exact.
	exhausted bool
}

// walker is a cursor walk's progress. A walk stopped by scanCap can be
// taken further with a larger one, from where it stopped, instead of starting
// over (walkOn).
type walker struct {
	rows []json.RawMessage
	// total is the first page's count, which is what Result.Total carries.
	// maxTotal is the largest count any page reported, which is what the
	// rows are validated against — see the check below the append.
	total    int
	maxTotal int
	cursor   string
	first    bool
	// restarted records the one restart a refused cursor is allowed.
	restarted bool
	asOf      *time.Time
	// seenCursors is every cursor already followed, so a service that
	// repeats one is caught rather than walked in circles.
	seenCursors      map[string]bool
	scanned, matched int
	exhausted        bool
}

func newWalker() *walker { return &walker{first: true, seenCursors: map[string]bool{}} }

func (w *walker) result() walked {
	// The LARGEST count seen, not the first. Both are the service's own answer,
	// but a stale one understates: with a first page of 9,999, later pages
	// reporting 10,001 and a limit of 10,000, returning 9,999 beside 10,000 rows
	// makes isTruncated read len(Rows) >= Total and report a complete answer, so
	// an alert evaluates a subset as the whole population. maxTotal can only be
	// larger, so this can only make truncation MORE visible, never less.
	return walked{rows: w.rows, total: max(w.total, w.maxTotal), asOf: w.asOf, scanned: w.scanned, matched: w.matched, exhausted: w.exhausted}
}

// walk is the cursor walk behind list and behind filters the replica cannot
// express. A restart after a refused cursor starts the whole scan over, so no
// row is tested or counted twice.
func (c *Client) walk(ctx context.Context, entity string, q url.Values, s scan) (walked, error) {
	return c.walkOn(ctx, entity, q, s, newWalker())
}

// walkOn takes w further. Every call on one walker passes the same query and
// scan but for scanCap. Each call has its own restart after a refused cursor,
// as each call was its own walk before it could be resumed.
//
// A query past the budget is refused before the first page, so nothing is
// sent: every page of a walk shares the base query, so the budget is decided
// once, never page by page, and a walk is not refused partway.
func (c *Client) walkOn(ctx context.Context, entity string, q url.Values, s scan, w *walker) (walked, error) {
	if w.first && !fitsBudget(q) {
		return walked{}, overBudget(q)
	}
	w.restarted = false
	for !w.exhausted && (s.countAll || len(w.rows) < s.want) && (s.scanCap == 0 || w.scanned < s.scanCap) {
		want := pageSize
		if s.keep == nil {
			want = min(want, s.want-len(w.rows))
		}
		if s.scanCap > 0 {
			want = min(want, s.scanCap-w.scanned)
		}
		pq := url.Values{}
		for k, vs := range q {
			for _, v := range vs {
				pq.Add(k, v)
			}
		}
		pq.Set("limit", strconv.Itoa(want))

		page, err := c.listOnce(ctx, entity, pq, w.cursor)
		if err != nil {
			// A cursor is minted against the catalogue, and when the catalogue
			// changes underneath a walk the service refuses the next page with
			// a 400 that begins "cursor" ("cursor does not belong to this
			// walk"). The walk starts over from the first page once; a second
			// refusal is returned as it is, or a service that keeps refusing
			// would be walked forever.
			var apiErr *APIError
			if w.cursor != "" && !w.restarted && errors.As(err, &apiErr) && apiErr.Status == 400 && strings.HasPrefix(apiErr.Message, "cursor") {
				*w = *newWalker()
				w.restarted = true
				continue
			}
			return walked{}, err
		}
		if w.first {
			w.total = *page.Count
			w.first = false
			if page.DataAsOf != nil {
				if t, ok := parseDataAsOf(*page.DataAsOf); ok {
					w.asOf = &t
				}
			}
		}
		if n := *page.Count; n > w.maxTotal {
			w.maxTotal = n
		}
		for _, r := range page.rows() {
			w.scanned++
			if s.keep != nil {
				ok, err := s.keep(r)
				if err != nil {
					return walked{}, err
				}
				if !ok {
					continue
				}
			}
			w.matched++
			if len(w.rows) < s.want {
				w.rows = append(w.rows, r)
			}
		}

		// Pages that individually agree with their own count can still
		// contradict each other: two one-row pages each reporting count 1 hand
		// back two rows for a total of one, and the truncation guard only looks
		// for the opposite inequality, so an alert would evaluate the extra row
		// as authoritative.
		//
		// The comparison is against the LARGEST count seen, not the first. The
		// first page's total goes stale by design: this mirrors a database being
		// written to, cursor paging does not freeze a snapshot, and rows
		// inserted mid-walk legitimately push the running count past a total
		// that was correct when it was read. In that case the later pages' own
		// counts have grown to cover them, so the check passes. A service
		// contradicting itself has no such growth, and is refused.
		if w.scanned > w.maxTotal {
			return walked{}, &TransportError{
				Op:      "reading response from " + requestURL(c.base+"/v1/"+entity),
				Err:     errInconsistentCount,
				Message: "Replica cache returned more rows than any page's total said existed. The service is reachable but answered with something unexpected.",
			}
		}

		// A page that comes back empty or without a cursor is the end of the
		// result set. Both conditions are needed: the service omits the cursor on
		// the last page, and a zero-row page with a cursor would otherwise spin.
		if page.NextCursor == "" || len(page.rows()) == 0 {
			w.exhausted = true
			break
		}
		// A cursor that does not advance would re-fetch the same page until the
		// limit was reached, handing back one row duplicated and another never
		// seen — and passing every count check on the way, since the duplicates
		// are real rows and the totals agree. It is also the only shape here
		// that could spin: the loop's other exits are an empty page and an
		// absent cursor.
		if w.seenCursors[page.NextCursor] {
			return walked{}, &TransportError{
				Op:      "reading response from " + requestURL(c.base+"/v1/"+entity),
				Err:     errCursorNotAdvancing,
				Message: "Replica cache returned the same pagination cursor twice, so the results would repeat rather than continue. The service is reachable but answered with something unexpected.",
			}
		}
		w.seenCursors[page.NextCursor] = true
		w.cursor = page.NextCursor
	}
	// A walk stopped by scanCap after reading as many rows as the service
	// counted has read them all, though a keyset-paged service may still have
	// handed out a cursor with the last page.
	if !w.first && w.scanned >= w.maxTotal {
		w.exhausted = true
	}
	return w.result(), nil
}

// fitsBudget reports whether a request's base query — its filters, expand=,
// fields= and sort=, encoded, without the limit= and cursor= a page adds —
// leaves the page its reserve within the budget. It is asked once per request
// or walk, before the first page, never per page: every page of a walk shares
// the base query. A read split into several requests can size each with it,
// so that none is refused partway.
func fitsBudget(q url.Values) bool {
	base := make(url.Values, len(q))
	for k, vs := range q {
		if k != "limit" && k != "cursor" {
			base[k] = vs
		}
	}
	return len(base.Encode())+cursorReserve <= queryBudget
}

// overBudget refuses a request past the budget, naming the filter that made it
// long — the one with the longest value — by the replica's column, with how
// many values it carries: the client does not know the name the user gave the
// filter, which is often a related object's (a site's slugs, sent as the ids
// they name).
func overBudget(q url.Values) error {
	var key, value string
	for _, k := range slices.Sorted(maps.Keys(q)) {
		for _, v := range q[k] {
			if strings.HasPrefix(k, "filter[") && len(v) > len(value) {
				key, value = k, v
			}
		}
	}
	detail := fmt.Sprintf("This query is too long to send to replica-cache: its request would pass the %d KB this datasource sends at once. Filter on fewer values.", queryBudget>>10)
	if column, _, ok := strings.Cut(strings.TrimPrefix(key, "filter["), "]"); ok {
		detail = fmt.Sprintf("This query is too long to send to replica-cache: the filter on %s carries %s, which takes the request past the %d KB this datasource sends at once. Select fewer values, or filter on something that matches fewer objects.",
			column, valueCount(len(strings.Split(value, ","))), queryBudget>>10)
	}
	return &UnsupportedError{Feature: tooLongFeature, Detail: detail}
}

// tooLongFeature is overBudget's subject. A read that sizes its own requests
// (a batch of ids) splits one that comes back refused for it: the refusal is
// made before that request is sent (a negated read may have counted first).
const tooLongFeature = "a request this long"

// isTooLong reports overBudget's refusal.
func isTooLong(err error) bool {
	var u *UnsupportedError
	return errors.As(err, &u) && u.Feature == tooLongFeature
}

// valueCount is how many values a filter carries, in words: one value, 3,000
// values.
func valueCount(n int) string {
	if n == 1 {
		return "one value"
	}
	return thousands(n) + " values"
}

func truncate(s string) string {
	if len(s) <= maxSnippet {
		return s
	}
	return s[:maxSnippet] + "…"
}

func snippet(b []byte) string {
	return truncate(strings.TrimSpace(string(b)))
}
