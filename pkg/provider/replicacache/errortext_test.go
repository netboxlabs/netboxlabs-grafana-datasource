package replicacache

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/netboxlabs/netboxlabs-grafana-datasource/pkg/provider"
)

// The plugin logs an upstream error by its Error() text, and Grafana's catalog
// review of 1.1.0 asked that logs carry no upstream response body. The client's
// error text is where that holds for this mode: the status and the request's
// scheme, host and path, and nothing the service sent back. The query string
// goes too, since it carries the filters the user typed.
const errBodyMarker = "BODY-MARKER-7f3a"

// devicesQuery reads dcim/devices. Its row request always has a query string
// (limit=, expand=), which is what the checks below look for.
func devicesQuery() provider.QuerySpec {
	return provider.QuerySpec{ObjectType: "dcim/devices"}
}

// leaks reports the part of an error's text that should not be there: the
// response body, or the request's query string.
func leaks(s string) string {
	switch {
	case strings.Contains(s, errBodyMarker):
		return "the response body"
	case strings.Contains(s, "limit="), strings.Contains(s, "expand="):
		return "the query string"
	}
	return ""
}

func TestAPIErrorNamesRequestWithoutQueryOrBody(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   string
	}{
		{"error field", http.StatusBadRequest, `{"error":"unknown column: ` + errBodyMarker + `"}`},
		{"other body", http.StatusBadGateway, `<html>` + errBodyMarker + `</html>`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(withSchema(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()

			_, err := New(srv.URL, "t", "nb", srv.Client()).Query(context.Background(), devicesQuery())
			var apiErr *APIError
			if !errors.As(err, &apiErr) {
				t.Fatalf("want an *APIError, got %v", err)
			}
			want := regexp.MustCompile(`^replica-cache API ` + strconv.Itoa(tc.status) +
				` for ` + regexp.QuoteMeta(srv.URL) + `/v1/[a-z_/-]+$`)
			if !want.MatchString(apiErr.Error()) {
				t.Errorf("Error() = %q, want status, scheme, host and path only", apiErr.Error())
			}
			if l := leaks(err.Error()); l != "" {
				t.Errorf("error text carries %s: %q", l, err.Error())
			}
			// The body stays on the error for this package's own checks.
			if !strings.Contains(apiErr.Body, errBodyMarker) {
				t.Errorf("Body = %q, want the response kept on the struct", apiErr.Body)
			}
		})
	}
}

// The service's message still drives classification after it left Error():
// a row route that has received nothing reads as not replicated.
func TestServiceMessageStillClassifiesWithoutBeingInErrorText(t *testing.T) {
	srv := httptest.NewServer(withSchema(func(w http.ResponseWriter, r *http.Request) {
		writeErr(w, http.StatusNotFound, "no data received for this entity")
	}))
	defer srv.Close()

	_, err := New(srv.URL, "t", "nb", srv.Client()).Query(context.Background(), devicesQuery())
	if u := provider.Classify(err); u == nil || u.Kind != provider.ErrorKindNotReplicated {
		t.Errorf("got %+v, want not-replicated", u)
	}
	if strings.Contains(err.Error(), "no data received") {
		t.Errorf("error text carries the service's message: %q", err.Error())
	}
}

func TestTransportErrorsLeaveOutQuery(t *testing.T) {
	t.Run("connection dropped", func(t *testing.T) {
		srv := httptest.NewServer(withSchema(func(w http.ResponseWriter, r *http.Request) {
			conn, _, err := w.(http.Hijacker).Hijack()
			if err == nil {
				_ = conn.Close()
			}
		}))
		defer srv.Close()

		_, err := New(srv.URL, "t", "nb", srv.Client()).Query(context.Background(), devicesQuery())
		var ue *url.Error
		if !errors.As(err, &ue) {
			t.Fatalf("want the *url.Error kept as the cause, got %v", err)
		}
		if l := leaks(err.Error()); l != "" {
			t.Errorf("error text carries %s: %q", l, err.Error())
		}
		if !strings.Contains(err.Error(), srv.URL+"/v1/") {
			t.Errorf("error text should still name the request: %q", err.Error())
		}
	})

	t.Run("undecodable 200", func(t *testing.T) {
		srv := httptest.NewServer(withSchema(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`not json ` + errBodyMarker))
		}))
		defer srv.Close()

		_, err := New(srv.URL, "t", "nb", srv.Client()).Query(context.Background(), devicesQuery())
		if err == nil {
			t.Fatal("an undecodable body must be an error")
		}
		if l := leaks(err.Error()); l != "" {
			t.Errorf("error text carries %s: %q", l, err.Error())
		}
	})

	t.Run("malformed URL", func(t *testing.T) {
		_, err := New("http://cache.example.com/%zz", "t", "nb", http.DefaultClient).
			Query(context.Background(), devicesQuery())
		var ue *url.Error
		if !errors.As(err, &ue) {
			t.Fatalf("want the *url.Error kept as the cause, got %v", err)
		}
		if !strings.Contains(err.Error(), unparseableURL) {
			t.Errorf("error text = %q, want the URL shown as %s", err.Error(), unparseableURL)
		}
	})
}

func TestRequestURL(t *testing.T) {
	for in, want := range map[string]string{
		"https://cache.example.com/v1/dcim/devices?filter%5Bname%5D=x&cursor=abc": "https://cache.example.com/v1/dcim/devices",
		"https://user:secret@cache.example.com:8443/v1/dcim/sites#frag":           "https://cache.example.com:8443/v1/dcim/sites",
		"http://cache.example.com/%zz/v1/dcim/devices":                            unparseableURL,
	} {
		if got := requestURL(in); got != want {
			t.Errorf("requestURL(%q) = %q, want %q", in, got, want)
		}
	}
}
