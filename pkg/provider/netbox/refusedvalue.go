package netbox

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/netboxlabs/netboxlabs-grafana-datasource/pkg/provider"
)

// rangeSuffixes are the parameters django-filter splits a range filter into.
// A value it can't read is named by the range (time), not the bound sent
// (time_after).
var rangeSuffixes = []string{"_after", "_before", "_min", "_max"}

// refusedFilter reports a 400 NetBox answered naming one of the query's own
// filters as that filter's refused value (refusedValueError), so the reader is
// sent to the value: an id of "abc", a site_id that isn't one. Only a filter
// the user set counts. Any other 400 (a proxy's page, a gateway's
// {"message": …}, one naming a parameter the plugin sets itself) and every
// other error is returned as it is: the filters may be fine.
func refusedFilter(err error, objectType string, filters []provider.Filter) error {
	if u := provider.Classify(err); u == nil || u.Kind != provider.ErrorKindBadRequest {
		return err
	}
	var apiErr *APIError
	if !errors.As(err, &apiErr) {
		return err
	}
	sent := buildFilterValues(filters)
	for _, blamed := range fieldErrors(apiErr.Body) {
		if param, ok := sentFilter(sent, blamed); ok {
			return &refusedValueError{objectType: objectType, param: param, err: err}
		}
	}
	return err
}

// fieldErrors returns the top-level keys of a JSON object body whose value is a
// list, as DRF and django-filter give a field's errors ({"status": ["Select a
// valid choice. …"]}). A gateway's {"status": 400, "title": …} names no
// parameter, whatever its keys are called. Like blamedParams it reads as far as
// the body goes, which snippet cut: a list cut short still counts.
func fieldErrors(body string) []string {
	dec := json.NewDecoder(strings.NewReader(body))
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		return nil
	}
	var params []string
	for {
		tok, err := dec.Token()
		if err != nil {
			return params
		}
		key, ok := tok.(string)
		if !ok {
			return params
		}
		first, err := dec.Token()
		if err != nil {
			return params
		}
		depth := 0
		switch first {
		case json.Delim('['):
			params = append(params, key)
			depth = 1
		case json.Delim('{'):
			depth = 1
		}
		// The rest of the value, nested lists and objects included.
		for depth > 0 {
			tok, err := dec.Token()
			if err != nil {
				return params
			}
			switch tok {
			case json.Delim('['), json.Delim('{'):
				depth++
			case json.Delim(']'), json.Delim('}'):
				depth--
			}
		}
	}
}

// sentFilter is the parameter of sent that NetBox naming blamed is about:
// blamed itself, or the bound of the range it names. With more than one bound
// sent, either may be the one refused, so it's the range, blamed. A response
// parameter (responseParam) is never the filters': the plugin sets its own.
func sentFilter(sent url.Values, blamed string) (string, bool) {
	if responseParam(blamed) {
		return "", false
	}
	if sent.Has(blamed) {
		return blamed, true
	}
	var bounds []string
	for _, s := range rangeSuffixes {
		if sent.Has(blamed + s) {
			bounds = append(bounds, blamed+s)
		}
	}
	switch len(bounds) {
	case 0:
		return "", false
	case 1:
		return bounds[0], true
	}
	return blamed, true
}

// refusedValueError is a 400 NetBox answered naming param, a filter of the
// query on objectType, as it does a value it can't read. The values aren't
// kept: they are the user's data, and Error reaches the log.
type refusedValueError struct {
	objectType, param string
	err               error
}

func (e *refusedValueError) Error() string {
	return fmt.Sprintf("netbox: %s refused the value of %q: %v", e.objectType, e.param, e.err)
}

func (e *refusedValueError) Unwrap() error { return e.err }

// Classification reports it as the query's: the value is what has to change.
func (e *refusedValueError) Classification() *provider.UpstreamError {
	return &provider.UpstreamError{Kind: provider.ErrorKindRefusedValue, Status: http.StatusBadRequest,
		Filter: logSafe(e.param), ObjectType: e.objectType}
}
