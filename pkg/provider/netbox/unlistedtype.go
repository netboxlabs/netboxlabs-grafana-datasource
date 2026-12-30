package netbox

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/netboxlabs/netboxlabs-grafana-datasource/pkg/provider"
)

// unlistedType says what a listing's 404 (err) is about by asking NetBox's API
// index. NetBox answers a path it doesn't serve with 404, which alone can't
// tell a mistyped object type, the query's to fix, from a datasource URL with
// no NetBox API behind it. The index above the object type is read, and the
// one above that when it 404s too, up to the API root:
//
//   - an index that doesn't list the next step of the path makes the type one
//     NetBox doesn't have (unknownTypeError);
//   - the root 404ing too makes the URL the datasource's (apiMissingError);
//   - an index that lists it, or can't be read, leaves err as it was: the 404
//     then can't say which.
//
// Only the listing's own 404 is about its object type: another request's is
// about another endpoint. The index is NetBox's code, the same on every
// branch, so it is read from main, as discover reads it. It is read only for a
// query that has already failed, and in the common case once.
func (p *Provider) unlistedType(ctx context.Context, err error, objectType string) error {
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.Status != http.StatusNotFound || !sameEndpoint(apiErr.URL, p.client.apiURL(objectType, nil)) {
		return err
	}
	ctx = context.WithValue(ctx, noBranchResolveKey{}, struct{}{})
	steps := strings.Split(objectType, "/")
	for i := len(steps) - 1; i >= 0; i-- {
		index, ierr := p.urlMap(ctx, p.client.apiURL(strings.Join(steps[:i], "/"), nil))
		if ierr == nil {
			if _, listed := index[steps[i]]; listed {
				return err
			}
			return &unknownTypeError{objectType: logSafe(objectType), err: err}
		}
		var missing *APIError
		if !errors.As(ierr, &missing) || missing.Status != http.StatusNotFound {
			return err
		}
	}
	return &apiMissingError{err: err}
}

// sameEndpoint reports whether two request URLs address one endpoint, their
// queries aside.
func sameEndpoint(a, b string) bool {
	ua, errA := url.Parse(a)
	ub, errB := url.Parse(b)
	return errA == nil && errB == nil && ua.Path == ub.Path
}

// unknownTypeError is an object type a query names that NetBox's API index
// doesn't list (unlistedType): the query's to fix, so a bad request. The type
// is logSafe'd where the error is made: it is free text from the editor, and
// this string reaches a log record.
type unknownTypeError struct {
	objectType string
	err        error
}

func (e *unknownTypeError) Error() string {
	return fmt.Sprintf("netbox: NetBox's API doesn't list the object type %q", e.objectType)
}

func (e *unknownTypeError) Unwrap() error { return e.err }

// Classification carries no type count, unlike an annotation's unknown type
// (UnknownObjectTypeError): the index lists the types of one app, not all.
func (e *unknownTypeError) Classification() *provider.UpstreamError {
	return &provider.UpstreamError{Kind: provider.ErrorKindUnknownObjectType, Status: http.StatusNotFound, ObjectType: e.objectType}
}

// apiMissingError is a listing's 404 where NetBox's API root answered 404 too
// (unlistedType): there is no NetBox API at the datasource's URL, which is what
// has to change.
type apiMissingError struct{ err error }

func (e *apiMissingError) Error() string {
	return "netbox: no NetBox API at the datasource's URL: its API root answered 404"
}

func (e *apiMissingError) Unwrap() error { return e.err }

func (e *apiMissingError) Classification() *provider.UpstreamError {
	return &provider.UpstreamError{Kind: provider.ErrorKindNotFound, Status: http.StatusNotFound, APIMissing: true}
}
