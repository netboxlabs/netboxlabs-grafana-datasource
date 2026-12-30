package netbox

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"strings"
	"sync"
	"time"

	"github.com/netboxlabs/netboxlabs-grafana-datasource/pkg/provider"
)

// Client is a thin authenticated HTTP client for the NetBox REST API. The
// underlying *http.Client is supplied by the caller — in production it is built
// from the Grafana SDK (backend/httpclient) using the datasource instance
// settings, so Grafana's proxy/TLS/timeout config and Private Data Source
// Connect (PDC) are honored automatically.
type Client struct {
	base   string   // base URL without trailing slash, e.g. https://netbox.example.com
	origin *url.URL // base, parsed once: the only scheme and host a request may go to
	token  string
	http   *http.Client

	// branchNames/branchIDs cache the netbox-branching branch list so the Branch
	// field can accept a name or a schema id. Both empty after a failed fetch, in
	// which case values pass through. branchingAbsent records that the list
	// answered 404: netbox-branching is not installed, NetBox ignores the
	// header, and every value means main.
	branchMu        sync.Mutex
	branchNames     map[string]string // branch name -> schema id
	branchIDs       map[string]bool   // known schema ids
	branchingAbsent bool
	branchExpiry    time.Time
	// branchReadAt is when the branch list was last read, branchFailedAt when
	// a read last failed, and branchComplete whether the last read was of the
	// whole list (branchMissing).
	branchReadAt, branchFailedAt time.Time
	branchComplete               bool
	// branchForbidden records that the latest read of the branch list was
	// refused for a permission the token's user lacks (permissionDenied): a
	// name can't be resolved, nor a refusal checked.
	branchForbidden bool
}

// NewClient builds a NetBox API client over the given HTTP client. base may
// include or omit a trailing "/api"; it is normalized to the instance root.
//
// The client gets its own copy of httpClient with a redirect policy that
// refuses any hop off the configured origin: a redirect is a URL the server
// chose, like `next`, and Go keeps Authorization when only the scheme changes,
// so a 301 to http:// on the same host would send the token in clear text. The
// copy shares httpClient's transport, so Grafana's proxy, TLS and PDC settings
// still apply, and the caller's client is left as it was.
func NewClient(base, token string, httpClient *http.Client) *Client {
	base = strings.TrimRight(strings.TrimSpace(base), "/")
	base = strings.TrimSuffix(base, "/api")
	if httpClient == nil {
		httpClient = http.DefaultClient
	}
	c := &Client{base: base, token: token}
	if u, err := url.Parse(base); err == nil && u.Host != "" {
		c.origin = u
	}
	hc := *httpClient
	follow := hc.CheckRedirect
	hc.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if !c.onOrigin(req.URL) && !c.httpsUpgrade(req.URL) {
			return errOffOrigin
		}
		if follow != nil {
			return follow(req, via)
		}
		if len(via) >= 10 { // net/http's own limit when CheckRedirect is nil
			return errTooManyRedirects
		}
		return nil
	}
	c.http = &hc
	return c
}

// BaseURL returns the instance root URL.
func (c *Client) BaseURL() string { return c.base }

// v2TokenPrefix is the NetBox v2 (hashed) API token prefix (TOKEN_PREFIX). v2
// tokens authenticate with the "Bearer" scheme; classic v1 tokens use "Token".
const v2TokenPrefix = "nbt_"

// authHeader returns the Authorization header value for a NetBox API token,
// auto-detecting the token version. A user may also paste a value that already
// includes the scheme ("Bearer …"/"Token …"); that is passed through verbatim.
func authHeader(token string) string {
	token = strings.TrimSpace(token)
	if strings.HasPrefix(token, "Bearer ") || strings.HasPrefix(token, "Token ") {
		return token
	}
	if strings.HasPrefix(token, v2TokenPrefix) {
		return "Bearer " + token
	}
	return "Token " + token
}

// apiURL builds an absolute API URL from a path relative to /api, with optional
// query parameters.
func (c *Client) apiURL(path string, query url.Values) string {
	path = strings.Trim(path, "/")
	u := c.base + "/api/"
	if path != "" {
		u += path + "/"
	}
	if len(query) > 0 {
		u += "?" + query.Encode()
	}
	return u
}

// apiRootPath is the path of the API root, the configured URL's path included:
// "/api/" at a host's root, "/netbox/api/" under a BASE_PATH of netbox/.
func (c *Client) apiRootPath() string {
	u, err := url.Parse(c.apiURL("", nil))
	if err != nil {
		return "/api/"
	}
	return u.Path
}

// nextPageURL is the URL of the page after current, given the `next` link
// NetBox returned with it.
//
// Only the query is taken from `next`: it is where NetBox puts the paging state
// (offset, or start for cursor paging) beside the filters it was sent. Scheme,
// host, port and path stay those of current, which was built from the
// configured URL. NetBox writes `next` from the request as it arrived
// (USE_X_FORWARDED_HOST, SECURE_PROXY_SSL_HEADER), so behind a proxy that does
// not pass X-Forwarded-Proto/-Host it names plain http or the proxy's upstream
// host — and the page request carries the API token.
//
// An empty link ends the walk, as it always did, and so does one with no query:
// NetBox's always carries the paging state, and rebuilding one without it
// would be this page's path with no query, the whole unfiltered collection.
func (c *Client) nextPageURL(current, next string) (string, error) {
	if strings.TrimSpace(next) == "" {
		return "", nil
	}
	cur, err := url.Parse(current)
	if err != nil {
		return "", fmt.Errorf("parse page URL: %w", trimURLError(err))
	}
	nx, err := url.Parse(next)
	if err != nil {
		return "", fmt.Errorf("parse NetBox's next link: %w", trimURLError(err))
	}
	if nx.RawQuery == "" {
		return "", nil
	}
	cur.RawQuery = nx.RawQuery
	cur.Fragment = ""
	return cur.String(), nil
}

// onOrigin reports whether u is within the configured URL: its scheme, host and
// port (a scheme's default port spelled out or not), and under its path. It is
// the line getBytes and every redirect hold: the token goes nowhere else.
func (c *Client) onOrigin(u *url.URL) bool {
	return c.origin != nil && u != nil &&
		strings.EqualFold(u.Scheme, c.origin.Scheme) &&
		strings.EqualFold(u.Hostname(), c.origin.Hostname()) &&
		effectivePort(u) == effectivePort(c.origin) &&
		c.underBasePath(u)
}

// underBasePath reports whether u's path is the configured URL's path or below
// it. On a shared host the prefix is what marks out NetBox: configured as
// https://example.com/netbox, https://example.com/other is another application.
// Both paths are cleaned first, so a dot segment cannot climb out of the prefix.
func (c *Client) underBasePath(u *url.URL) bool {
	base := path.Clean("/" + c.origin.Path)
	if base == "/" {
		return true
	}
	p := path.Clean("/" + u.Path)
	return p == base || strings.HasPrefix(p, base+"/")
}

// httpsUpgrade reports whether u is the configured host over https while the
// configured URL is plain http: the redirect an http:// NetBox commonly answers
// with. It keeps the token on the same host and takes it off the wire in clear,
// and it worked before redirects were checked at all.
//
// Only the standard pair is an upgrade, http's port 80 to https's 443. Go keeps
// the Authorization header across a same-host redirect whatever the port, so
// any other port would hand the token to whatever listens there; a NetBox on
// another https port is configured with that https:// URL instead.
func (c *Client) httpsUpgrade(u *url.URL) bool {
	return c.origin != nil && u != nil &&
		strings.EqualFold(c.origin.Scheme, "http") && strings.EqualFold(u.Scheme, "https") &&
		effectivePort(c.origin) == "80" && effectivePort(u) == "443" &&
		strings.EqualFold(u.Hostname(), c.origin.Hostname()) &&
		c.underBasePath(u)
}

// effectivePort is u's port, or its scheme's default when none is written.
func effectivePort(u *url.URL) string {
	if p := u.Port(); p != "" {
		return p
	}
	switch strings.ToLower(u.Scheme) {
	case "https":
		return "443"
	case "http":
		return "80"
	}
	return ""
}

// errOffOrigin is a request refused because it would leave the configured
// NetBox: a redirect elsewhere (the client's redirect policy), or a URL handed
// to getBytes that no code path builds today — there so that one added later
// fails instead of sending the token away. It is permanent, never retried.
var errOffOrigin = errors.New("refusing to send a request outside the configured NetBox URL")

// errNotAbsoluteURL is getBytes refusing to send anything when the configured
// URL has no scheme or host: there is no origin to hold requests to.
var errNotAbsoluteURL = errors.New("the configured NetBox URL is not an absolute http(s) URL")

// errTooManyRedirects is net/http's own redirect limit, kept as a value so it is
// recognised as permanent.
var errTooManyRedirects = errors.New("stopped after 10 redirects")

// getJSON performs an authenticated GET and decodes the JSON body into out.
func (c *Client) getJSON(ctx context.Context, rawURL string, out interface{}) error {
	body, err := c.getBytes(ctx, rawURL)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(body, out); err != nil {
		return fmt.Errorf("decode %s: %w", requestURL(rawURL), err)
	}
	return nil
}

// getListPage fetches one page of a list endpoint, tolerating both the standard
// DRF paginated envelope ({count,next,results}) and endpoints that return a bare
// JSON array of objects (e.g. /api/plugins/installed-plugins/). A bare array is
// normalized to a single page: Results = the array, Next = nil, Count = len.
func (c *Client) getListPage(ctx context.Context, rawURL string) (listPage, error) {
	body, err := c.getBytes(ctx, rawURL)
	if err != nil {
		return listPage{}, err
	}
	var page listPage
	envErr := json.Unmarshal(body, &page)
	if envErr == nil {
		return page, nil
	}
	// Some endpoints return a bare JSON array instead of the envelope. There is
	// no pagination cursor, so Count = len(arr) assumes the array is the full
	// result set (true for known array endpoints, which ignore ?limit).
	var arr []json.RawMessage
	if json.Unmarshal(body, &arr) == nil {
		n := len(arr)
		return listPage{Count: &n, Results: arr}, nil
	}
	return listPage{}, fmt.Errorf("decode %s: %w", requestURL(rawURL), envErr)
}

// getBytes performs an authenticated GET and returns the raw response body.
func (c *Client) getBytes(ctx context.Context, rawURL string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, trimURLError(err)
	}
	if c.origin == nil {
		return nil, errNotAbsoluteURL
	}
	if !c.onOrigin(req.URL) {
		return nil, errOffOrigin
	}
	if c.token != "" {
		req.Header.Set("Authorization", authHeader(c.token))
	}
	req.Header.Set("Accept", "application/json")
	var branch string
	if ctx.Value(noBranchResolveKey{}) == nil {
		// A resolved value of "" means the default (main) branch — send no header.
		if _, branch = c.pinBranch(ctx); branch != "" {
			req.Header.Set("X-NetBox-Branch", branch)
		}
	}

	resp, err := c.http.Do(req)
	if err != nil {
		// http.Client.Do returns a *url.Error, which renders `Get "<URL>":
		// <cause>` with the URL trimmed (see requestURL). No rawURL in the
		// format string: that embedded the URL twice.
		return nil, fmt.Errorf("request failed: %w", trimURLError(err))
	}
	defer func() { _ = resp.Body.Close() }()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
	if err != nil {
		// io.ReadAll's error carries no URL of its own, so unlike the Do path
		// above this one has to name the request, through requestURL as
		// APIError does.
		return nil, fmt.Errorf("read body %s: %w", requestURL(rawURL), err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		apiErr := &APIError{Status: resp.StatusCode, URL: rawURL, Body: snippet(body)}
		if branch != "" && apiErr.invalidBranch() {
			apiErr.BranchMissing, apiErr.BranchListForbidden = c.branchMissing(ctx, provider.BranchFromContext(ctx), branch)
		}
		return nil, apiErr
	}
	return body, nil
}

// branchRecheckAge is how old a branch list read may be and still say that a
// branch NetBox refused is missing (branchMissing). Older, it is read again.
const branchRecheckAge = 5 * time.Second

// branchMissing reports whether a branch NetBox refused (raw, sent as sent)
// is one NetBox doesn't have: the branch list names it neither as a branch
// nor as a schema id. A list read before the refusal can't say: it may never
// have been read (resolveBranch then sends a name as it is) or may predate the
// branch. So it is read again, unless just read; the read is kept, so the
// next query sends a branch made meanwhile by its schema id. A list that
// can't be read says nothing, but one refused for a permission the token's
// user lacks says why the branch can't be checked: forbidden (branchForbidden).
func (c *Client) branchMissing(ctx context.Context, raw, sent string) (missing, forbidden bool) {
	c.branchMu.Lock()
	defer c.branchMu.Unlock()
	if time.Since(c.branchReadAt) > branchRecheckAge {
		// A read that just failed isn't tried again on each refusal, every
		// branch's resolution waiting on it: after branchRetryTTL, as there.
		if time.Since(c.branchFailedAt) < branchRetryTTL {
			return false, c.branchForbidden
		}
		names, ids, absent, complete, err := c.fetchBranches(ctx)
		if err != nil {
			c.branchReadFailed(ctx, err)
			return false, c.branchForbidden
		}
		c.keepBranches(names, ids, absent, complete)
	}
	// A list read in part may hold the branch in the part not read.
	if c.branchingAbsent || !c.branchComplete {
		return false, false
	}
	_, named := c.branchNames[raw]
	return !named && !c.branchIDs[raw] && !c.branchIDs[sent], false
}

// branchReadFailed records a branch list read that failed (err), unless the
// caller left (ctx ended): that says nothing of NetBox. Neither branchMissing
// nor resolveBranch reads the list again for branchRetryTTL, even should the
// cache expire meanwhile. branchForbidden says whether it was refused for a
// permission the token's user lacks: a read failing otherwise says nothing of
// the permission, which may have been given since. The caller holds branchMu.
func (c *Client) branchReadFailed(ctx context.Context, err error) {
	if ctx.Err() != nil {
		return
	}
	c.branchFailedAt = time.Now()
	if retry := c.branchFailedAt.Add(branchRetryTTL); c.branchExpiry.Before(retry) {
		c.branchExpiry = retry
	}
	c.branchForbidden = permissionDenied(err)
}

// permissionDeniedDetail is Django REST framework's detail for a request the
// user may not make, which NetBox answers with 403.
const permissionDeniedDetail = "You do not have permission to perform this action."

// permissionDenied reports whether err is NetBox refusing a request for a
// permission the token's user lacks: a 403 with permissionDeniedDetail.
// NetBox refuses an invalid token with 403 too ("Invalid token"), and a proxy
// may refuse a path; neither is a permission to give. A NetBox answering in
// another language isn't matched, and the refusal stays unexplained, as when
// the list can't be read.
func permissionDenied(err error) bool {
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.Status != http.StatusForbidden {
		return false
	}
	var body struct {
		Detail string `json:"detail"`
	}
	return json.Unmarshal([]byte(apiErr.Body), &body) == nil && body.Detail == permissionDeniedDetail
}

// keepBranches caches a branch list read for branchTTL. The caller holds
// branchMu.
func (c *Client) keepBranches(names map[string]string, ids map[string]bool, absent, complete bool) {
	c.branchNames, c.branchIDs, c.branchingAbsent, c.branchComplete = names, ids, absent, complete
	c.branchForbidden = false
	c.branchExpiry = time.Now().Add(branchTTL)
	c.branchReadAt = time.Now()
}

// branchTTL bounds how long the branch name -> schema id map is cached.
const branchTTL = 5 * time.Minute

// branchRetryTTL is a short negative cache after a transient branch-list failure
// (timeout/5xx), so a blip doesn't block resolution for the full branchTTL.
const branchRetryTTL = 15 * time.Second

// maxBranchPages caps branch-list pagination (50 pages of 1000 is far beyond any
// real deployment) so a malformed self-referential "next" can't loop forever.
const maxBranchPages = 50

// noBranchResolveKey marks a context whose requests must skip branch resolution
// and the X-NetBox-Branch header. It is set on the internal branch-list fetch so
// that fetch targets main and does not recurse back into resolveBranch (which
// would deadlock on branchMu). WithBranch can't clear an existing branch (a
// blank id is a no-op), so this flag is how the fetch opts out.
type noBranchResolveKey struct{}

// resolveBranch maps a Branch field value to a netbox-branching schema id.
// NetBox's X-NetBox-Branch header only accepts the schema id, but users expect
// to use the branch name: a name resolves to its schema id; a value that is
// already a schema id, or is unknown, passes through unchanged so NetBox makes
// the final call. Without netbox-branching every value resolves to main ("").
func (c *Client) resolveBranch(ctx context.Context, value string) string {
	// "" and "main"/"Main" mean the default branch (NetBox-branching's base, which
	// is addressed by sending NO header). NetBox does not list the default as a
	// branch, and branch names are not unique, so treat the reserved default
	// keyword as the base rather than trying to resolve it to a schema id.
	if value == "" || strings.EqualFold(value, "main") {
		return ""
	}
	c.branchMu.Lock()
	defer c.branchMu.Unlock()
	if c.branchNames == nil || time.Now().After(c.branchExpiry) {
		if names, ids, absent, complete, err := c.fetchBranches(ctx); err == nil {
			c.keepBranches(names, ids, absent, complete)
		} else {
			c.branchReadFailed(ctx, err)
			// Transient failure (timeout/5xx): keep any prior cache and retry
			// soon rather than blocking resolution for the full branchTTL.
			if c.branchNames == nil {
				c.branchNames, c.branchIDs = map[string]string{}, map[string]bool{}
			}
			c.branchExpiry = time.Now().Add(branchRetryTTL)
		}
	}
	// Without netbox-branching NetBox ignores the header and answers from main,
	// so the value IS main: no header, and main's cache entries. Passing it
	// through instead keyed a cache entry on whatever string a caller sent.
	if c.branchingAbsent {
		return ""
	}
	// A known schema id wins over a name: a branch name can collide with another
	// branch's schema id (both are short alphanumerics), and the schema id is the
	// canonical, unambiguous identifier, so honor it as-is first.
	if c.branchIDs[value] {
		return value
	}
	if id, ok := c.branchNames[value]; ok {
		return id
	}
	return value
}

// pinnedBranchKey carries a branch already resolved by pinBranch, so the
// requests made under it send exactly the branch their result is cached under.
type pinnedBranchKey struct{}

// pinnedBranch is the context value: the Branch value as the context carried
// it, and what it resolved to. The raw value is kept so a context re-scoped
// with provider.WithBranch after pinning is resolved afresh, not answered with
// the old pin.
type pinnedBranch struct{ raw, resolved string }

// pinBranch resolves the context's branch once and returns it with a context
// that carries it: "" for main, otherwise the branch's schema id. The per-branch
// caches key on it, and getBytes sends it as the header, so the key and the
// branch a fetch actually read cannot drift apart if the branch list refreshes
// in between. A name and its schema id share one key, and on a NetBox without
// netbox-branching every value is main, as NetBox treats it.
func (c *Client) pinBranch(ctx context.Context) (context.Context, string) {
	raw := provider.BranchFromContext(ctx)
	if p, ok := ctx.Value(pinnedBranchKey{}).(pinnedBranch); ok && p.raw == raw {
		return ctx, p.resolved
	}
	resolved := c.resolveBranch(ctx, raw)
	return context.WithValue(ctx, pinnedBranchKey{}, pinnedBranch{raw: raw, resolved: resolved}), resolved
}

// fetchBranches reads the branch list into a name -> schema id map and a set of
// known schema ids. The fetch carries no branch header (the list lives on main)
// and is flagged to skip resolution, so it does not recurse through
// resolveBranch. absent reports an authoritative 404 (netbox-branching is not
// installed); err is why the list could not be read, and the maps are then
// empty and callers pass values through. complete is false when only part
// of it may have been: past maxBranchPages, a page with no results (a {} or
// null an envelope doesn't refuse), an entry that names no schema id, or fewer
// entries than the last page counts, or no count.
func (c *Client) fetchBranches(ctx context.Context) (names map[string]string, ids map[string]bool, absent, complete bool, err error) {
	names = map[string]string{}
	ids = map[string]bool{}
	var skipped bool
	read := 0
	ctx = context.WithValue(ctx, noBranchResolveKey{}, struct{}{})
	next := c.apiURL("plugins/branching/branches", url.Values{"limit": {"1000"}})
	// Follow pagination so a name on a later page still resolves; the page cap
	// bounds a pathological self-referential "next".
	for i := 0; next != "" && i < maxBranchPages; i++ {
		page, err := c.getListPage(ctx, next)
		if err != nil {
			// 404 means branching isn't installed: an authoritative empty result
			// (cache it). Anything else is the caller's to record
			// (branchReadFailed): the list refused for a permission, or a
			// failure (5xx/timeout/network) to retry soon.
			var apiErr *APIError
			if errors.As(err, &apiErr) && apiErr.Status == http.StatusNotFound {
				return names, ids, true, true, nil
			}
			return names, ids, false, false, err
		}
		if page.Results == nil {
			skipped = true
		}
		read += len(page.Results)
		for _, raw := range page.Results {
			var b struct {
				Name     string `json:"name"`
				SchemaID string `json:"schema_id"`
			}
			if json.Unmarshal(raw, &b) != nil || b.SchemaID == "" {
				skipped = true
				continue
			}
			ids[b.SchemaID] = true
			if b.Name != "" {
				names[b.Name] = b.SchemaID
			}
		}
		if page.Next == nil {
			counted := page.Count != nil && read >= *page.Count
			return names, ids, false, !skipped && counted, nil
		}
		if next, err = c.nextPageURL(next, *page.Next); err != nil {
			return names, ids, false, false, err
		}
	}
	return names, ids, false, false, nil
}

// BranchingInstalled probes the netbox-branching branches endpoint to detect
// whether the plugin is installed. It reuses the exact signal fetchBranches /
// resolveBranch rely on (an authoritative 404 on that endpoint means branching
// is absent), so branch-field gating and branch resolution always agree.
// Returns (installed, conclusive):
//   - (true,  true):  the endpoint responded 2xx — branching is present.
//   - (false, true):  an authoritative 404 — branching is absent.
//   - (false, false): any other failure (5xx / auth / timeout / network) —
//     inconclusive; callers must not treat this as absent.
//
// The probe carries no branch header (targets main) and skips branch
// resolution via noBranchResolveKey, mirroring fetchBranches, so it cannot
// recurse into resolveBranch or deadlock on branchMu.
func (c *Client) BranchingInstalled(ctx context.Context) (installed bool, conclusive bool) {
	ctx = context.WithValue(ctx, noBranchResolveKey{}, struct{}{})
	_, err := c.getBytes(ctx, c.apiURL("plugins/branching/branches", url.Values{"limit": {"1"}}))
	if err == nil {
		return true, true
	}
	var apiErr *APIError
	if errors.As(err, &apiErr) && apiErr.Status == http.StatusNotFound {
		return false, true
	}
	return false, false
}

// APIError represents a non-2xx response from NetBox.
//
// Body is evidence for this package's own checks (Classification, which
// parameters a 400 blames) and goes no further: Error() leaves it out, because
// Error() is what the plugin logs, and a NetBox response body has no place in
// Grafana's logs. Grafana's catalog review of 1.1.0 asked for exactly that.
type APIError struct {
	Status int
	URL    string
	Body   string
	// BranchMissing is set on a refused branch (invalidBranch) when the branch
	// list, read after the refusal, has no such branch (branchMissing), and
	// BranchListForbidden when NetBox refuses the list for a permission the
	// token's user lacks (permissionDenied).
	BranchMissing, BranchListForbidden bool
}

// The answer the edge in front of a NetBox Cloud NetBox gives a request from
// an address that isn't on the NetBox's IP allow list: 403, with this error
// and reason. The request never reaches NetBox, whose own 403 carries a
// detail instead.
const (
	ipNotAllowedError  = "Access denied"
	ipNotAllowedReason = "IP not in allow list"
)

// ipNotAllowed reports whether e is that refusal. It says nothing about the
// token, which NetBox never saw. The edge's other refusals, such as its check
// failing, aren't matched: adding an address wouldn't help.
func (e *APIError) ipNotAllowed() bool {
	if e.Status != http.StatusForbidden {
		return false
	}
	var body struct {
		Error  string `json:"error"`
		Reason string `json:"reason"`
	}
	return json.Unmarshal([]byte(e.Body), &body) == nil && body.Error == ipNotAllowedError && body.Reason == ipNotAllowedReason
}

// allowListRefused reports whether err is an IP allow list's refusal
// (ipNotAllowed), however wrapped.
func allowListRefused(err error) bool {
	apiErr, ok := errors.AsType[*APIError](err)
	return ok && apiErr.ipNotAllowed()
}

// invalidBranch reports netbox-branching's 400 for a branch it doesn't take.
func (e *APIError) invalidBranch() bool {
	return e.Status == http.StatusBadRequest && strings.Contains(e.Body, "Invalid branch identifier")
}

// Error names the status and the request, through requestURL, and nothing
// NetBox sent back.
func (e *APIError) Error() string {
	return fmt.Sprintf("netbox API %d for %s", e.Status, requestURL(e.URL))
}

// unparseableURL stands in for a URL that doesn't parse, so an error doesn't
// print it (it may be a next link NetBox sent) or claim it was empty.
const unparseableURL = "(unparseable URL)"

// requestURL is how an error names the request it reports: scheme, host and
// path, which say which NetBox and which endpoint. The scheme and host are the
// datasource's own setting, except on a redirect the client refused, where
// they are the Location NetBox sent. The query string is left out: it is what
// the user typed into the query editor (on a batched IP-enrichment hop, ~6 KB
// of ?address= parameters), and in a next link it is text NetBox sent.
// Userinfo, a credential, and the fragment are left out with it. Nothing else
// ends up in an error's text, which is what the plugin logs.
func requestURL(rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil {
		return unparseableURL
	}
	return (&url.URL{Scheme: u.Scheme, Host: u.Host, Path: u.Path, RawPath: u.RawPath}).String()
}

// trimURLError trims the URL of a *url.Error in err (see requestURL). Both a
// failed request and a URL that doesn't parse come back as one, and its
// Error() prints the whole URL. The error keeps its type and its cause, which
// is what retries and classification read.
func trimURLError(err error) error {
	var ue *url.Error
	if errors.As(err, &ue) {
		ue.URL = requestURL(ue.URL)
	}
	return err
}

// snippet bounds what an APIError keeps of the body. The checks that read it
// look at the start (an error token, a validation object's keys), so 300
// characters is enough and a debug traceback isn't held in memory.
func snippet(b []byte) string {
	const max = 300
	s := strings.TrimSpace(string(b))
	if len(s) > max {
		return s[:max] + "…"
	}
	return s
}

// listPage is one page of a paginated NetBox list response. Results are kept as
// raw JSON so object key order is preserved for flattening.
type listPage struct {
	// Count is the number of objects matching the query, from the envelope.
	//
	// It is a POINTER because NetBox has two pagination modes and only one of
	// them answers the question. In the default offset mode the envelope always
	// carries a number. In cursor mode (?start=<pk>, NetBox 4.6+) NetBoxPagination
	// never calls .count() and serializes `"count": null` — "not answered", which
	// is a different statement from "nothing matched". Decoding both into a plain
	// int would collapse them into 0 and turn "how many devices are offline" into
	// zero with no error anywhere, so the two shapes are kept distinguishable at
	// the only place that can still tell them apart. Read it through total().
	Count   *int              `json:"count"`
	Next    *string           `json:"next"`
	Results []json.RawMessage `json:"results"`
}

// total returns the envelope's match count and whether the envelope reported one
// at all. known == false means the source declined to count (cursor mode); it is
// never the same as a reported zero.
func (p listPage) total() (int, bool) {
	if p.Count == nil {
		return 0, false
	}
	return *p.Count, true
}

// Classification reports this failure in the seam's backend-agnostic terms.
//
// The body inspection lives HERE, not in the plugin layer, because only this
// package knows what NetBox's bodies mean — and because the body must not cross
// the seam: it stays in this package, out of Error() and out of anything
// user-facing (see APIError). Everything this returns is safe to render.
func (e *APIError) Classification() *provider.UpstreamError {
	c := &provider.UpstreamError{Status: e.Status, Kind: provider.ErrorKindUpstream}
	switch e.Status {
	case 400:
		// netbox-branching rejects an unknown branch with this exact 400. The
		// Branch field accepts a branch name or schema id (names resolve to the
		// schema id); a 400 here means neither matched a branch the plugin knew
		// of, BranchMissing whether the branch list confirms there's none, and
		// BranchListForbidden whether the token's user may not read the list.
		if e.invalidBranch() {
			c.Kind = provider.ErrorKindInvalidBranch
			c.BranchMissing, c.BranchListForbidden = e.BranchMissing, e.BranchListForbidden
			return c
		}
		c.Kind = provider.ErrorKindBadRequest
	case 401, 403:
		c.Kind = provider.ErrorKindAuth
		if e.ipNotAllowed() {
			c.Kind = provider.ErrorKindIPNotAllowed
		}
	case 404:
		c.Kind = provider.ErrorKindNotFound
	case 405:
		c.Kind = provider.ErrorKindNotListable
	case 500:
		// QuerySetNotOrdered appears near the start of NetBox's error body, well
		// within snippet()'s 300-char cap. A longer body (e.g. a debug traceback)
		// could push the token past the cap; the match then falls through to the
		// generic upstream kind — still safe, just less specific.
		if strings.Contains(e.Body, "QuerySetNotOrdered") {
			c.Kind = provider.ErrorKindNotOrderable
		}
	}
	return c
}
