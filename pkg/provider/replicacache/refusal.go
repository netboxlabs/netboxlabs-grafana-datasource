package replicacache

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/netboxlabs/netboxlabs-grafana-datasource/pkg/provider"
)

// refusedFilter reports a 400 the replica answered to a read of the query's
// rows or counts as one of the query's filters' refusal (refusedFilterError),
// as NetBox mode reports a value NetBox refuses: the query is what has to
// change. Only the query's own reads are passed in, never a lookup's (a
// related name's, a tag's), which may read the same table.
//
// The request refused is the evidence: its URL carries what was sent. The
// column the replica names must be one the user wrote a filter on by name,
// among written: a column the vocabulary chose (a name moved onto another
// column, a related name resolved to ids, has_primary_ip's two, a choice made
// from a catalogue that may be stale) is the plugin's, and so is a column the
// request doesn't filter on (an expansion's, the sort's, a projected field's).
// And what the request sent on the column must be what the user's filters on
// it send as written (asWritten): a bound the plugin stepped, a value it
// normalized, an operator it chose, or ids a name beside them was resolved to
// are the plugin's. Then a column the replica hasn't got is the user's, the
// misspelling a catalogue with no columns for the table yet couldn't catch,
// and so is a value or an operator it refuses.
//
// Any other 400 is returned as it is, and so is every other error: one the
// provider built itself (a cursor, a page size), or one that isn't the
// service's own {"error": …} at all, a proxy's page.
func refusedFilter(err error, objectType string, written []provider.Filter) error {
	if u := provider.Classify(err); u == nil || u.Kind != provider.ErrorKindBadRequest {
		return err
	}
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.Status != http.StatusBadRequest || apiErr.entity() != objectType {
		return err
	}
	col, op, reason := refusedColumn(apiErr.Message)
	if col == "" {
		return err
	}
	request, perr := url.Parse(apiErr.URL)
	if perr != nil {
		return err
	}
	q := request.Query()
	var own []provider.Filter
	for _, f := range written {
		if f.Field == col {
			own = append(own, f)
		}
	}
	if len(own) == 0 || !filtersOn(q, col, "") {
		return err
	}
	if !asWritten(q, own, col, op) {
		return err
	}
	// The filter named is the one whose operator was refused, or the first that
	// sends anything on the column: a row with no value sends nothing.
	for _, f := range own {
		if op != "" && asWritten(q, []provider.Filter{f}, col, op) || op == "" && sendsOn(f, col) {
			return &refusedFilterError{objectType: objectType, filter: f, reason: reason, err: err}
		}
	}
	return err
}

// sendsOn reports whether f, sent as written, puts a parameter on column.
func sendsOn(f provider.Filter, column string) bool {
	built, err := buildFilterValues([]provider.Filter{f}, nil)
	if err != nil {
		return false
	}
	return filtersOn(built, column, "")
}

// asWritten reports whether every value q sends on column, under op where the
// replica named one ("" for every operator), is one own sends there under the
// same operator, built as the provider builds a request (buildFilterValues).
// Equality's eq and in are one operator: a batch of a list is still the list's.
// Filters the provider can't send as written (a negation, gte) send nothing
// as written, so nothing sent is theirs. Nor is an address the catalogue had
// sent by host, or normalized: equality is built as plain equality.
func asWritten(q url.Values, own []provider.Filter, column, op string) bool {
	if len(own) == 0 || !filtersOn(q, column, op) {
		return false
	}
	built, err := buildFilterValues(own, nil)
	if err != nil {
		return false
	}
	theirs := map[string]bool{}
	for k, vs := range built {
		if wire, ok := filterParam(k, column); ok {
			for _, v := range vs {
				for _, one := range strings.Split(v, ",") {
					theirs[equality(wire)+"="+one] = true
				}
			}
		}
	}
	for k, vs := range q {
		wire, ok := filterParam(k, column)
		if !ok || op != "" && equality(wire) != equality(op) {
			continue
		}
		for _, v := range vs {
			for _, one := range strings.Split(v, ",") {
				if !theirs[equality(wire)+"="+one] {
					return false
				}
			}
		}
	}
	return true
}

// filtersOn reports whether q filters on column, under op if one is given.
func filtersOn(q url.Values, column, op string) bool {
	for k := range q {
		if wire, ok := filterParam(k, column); ok && (op == "" || equality(wire) == equality(op)) {
			return true
		}
	}
	return false
}

// filterParam is the wire operator of k, a filter[column]__<op> parameter.
func filterParam(k, column string) (string, bool) {
	return strings.CutPrefix(k, "filter["+column+"]__")
}

// equality is op, with eq and in as one: setEquality sends one value as eq and
// several as in.
func equality(op string) string {
	if op == "eq" {
		return "in"
	}
	return op
}

// refusedColumn is the column a replica 400 names, the operator it names if
// any, and the reason a filter on the column can't be answered, empty when the
// replica says the value is what it couldn't read. The other two name a column
// the replica doesn't have, or doesn't take the operator on: the catalogue the
// request was checked against said otherwise, or had none for the table yet.
// The replica's own reason is upstream text and isn't kept.
//
//	invalid filter value for <column>[: <reason>]
//	unknown column: <column>
//	operator <op> requires a text column: <column> is <type>
func refusedColumn(message string) (column, op, reason string) {
	if rest, ok := strings.CutPrefix(message, "invalid filter value for "); ok {
		column, _, _ = strings.Cut(rest, ":")
	} else if rest, ok := strings.CutPrefix(message, "unknown column: "); ok {
		column, reason = rest, noSuchColumnReason
	} else if named, rest, ok := strings.Cut(message, " requires a text column: "); ok {
		if op, ok = strings.CutPrefix(named, "operator "); ok {
			column, _, _ = strings.Cut(rest, " is ")
			reason = "this replica takes that operator on text columns alone"
		}
	}
	return strings.TrimSpace(column), strings.TrimSpace(op), reason
}

// refusedFilterError is a 400 the replica answered naming the column filter put
// on a request for objectType. The value isn't kept, nor the replica's reason:
// the one is the user's data and the other upstream text, and Error reaches
// the log.
type refusedFilterError struct {
	objectType string
	filter     provider.Filter
	// reason is why the filter can't be answered: the replica has no such
	// column, or doesn't take the operator on it. Empty is a value the replica
	// couldn't read.
	reason string
	err    error
}

func (e *refusedFilterError) Error() string {
	what := "the filter"
	if e.reason == "" {
		what = "the value of"
	}
	return fmt.Sprintf("replica-cache: %s refused %s %q: %v", e.objectType, what, fieldLabel(e.filter), e.err)
}

func (e *refusedFilterError) Unwrap() error { return e.err }

// Classification reports it as the query's. A value is a refused value; a
// column the replica lacks is a filter this backend can't answer, said as
// validateFilters says it when the catalogue already knows.
func (e *refusedFilterError) Classification() *provider.UpstreamError {
	label := fieldLabel(e.filter)
	u := &provider.UpstreamError{Status: http.StatusBadRequest, Filter: label, ObjectType: e.objectType}
	if e.reason == "" {
		u.Kind = provider.ErrorKindRefusedValue
		u.Detail = fmt.Sprintf("Replica cache refused the value of %q on %s (HTTP 400). Check that filter's value and try again.", label, e.objectType)
		return u
	}
	u.Kind = provider.ErrorKindUnsupported
	u.Detail = (&UnsupportedFilterError{Field: label, Operator: operatorLabel(e.filter), Reason: e.reason}).Error()
	return u
}
