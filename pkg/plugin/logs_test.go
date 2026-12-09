package plugin

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/grafana/grafana-plugin-sdk-go/backend"
	"github.com/grafana/grafana-plugin-sdk-go/backend/log"

	"github.com/netboxlabs/netboxlabs-grafana-datasource/pkg/provider/netbox"
)

// recordingLogger stands in for log.DefaultLogger: it keeps every record as
// the text a logger would write (an error argument is rendered by its Error())
// and passes it on to the logger it replaced, so test output is unchanged.
type recordingLogger struct {
	next    log.Logger
	mu      sync.Mutex
	records []string
}

func (l *recordingLogger) record(level, msg string, args ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.records = append(l.records, fmt.Sprintf("%s %s %v", level, msg, args))
}

func (l *recordingLogger) Debug(msg string, args ...any) {
	l.record("DEBUG", msg, args...)
	l.next.Debug(msg, args...)
}

func (l *recordingLogger) Info(msg string, args ...any) {
	l.record("INFO", msg, args...)
	l.next.Info(msg, args...)
}

func (l *recordingLogger) Warn(msg string, args ...any) {
	l.record("WARN", msg, args...)
	l.next.Warn(msg, args...)
}

func (l *recordingLogger) Error(msg string, args ...any) {
	l.record("ERROR", msg, args...)
	l.next.Error(msg, args...)
}

func (l *recordingLogger) With(...any) log.Logger                 { return l }
func (l *recordingLogger) Level() log.Level                       { return log.Debug }
func (l *recordingLogger) FromContext(context.Context) log.Logger { return l }

// take returns the records kept so far and starts a new list.
func (l *recordingLogger) take() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := l.records
	l.records = nil
	return out
}

// recorder is log.DefaultLogger for every test in this package. TestMain
// installs it before any test runs and it is never swapped: some provider
// reads finish in the background after the call that started them returns,
// and any later write to log.DefaultLogger would race with their logging. It
// passes every record on, so tests that don't read it are unaffected.
var recorder *recordingLogger

func TestMain(m *testing.M) {
	recorder = &recordingLogger{next: log.DefaultLogger}
	log.DefaultLogger = recorder
	os.Exit(m.Run())
}

// captureLogs drops what the recorder kept before, and returns it.
func captureLogs(t *testing.T) *recordingLogger {
	t.Helper()
	recorder.take()
	return recorder
}

// TestLogsCarryNoNetBoxResponseBody: Grafana's catalog review of 1.1.0 asked
// that the NetBox response body not be logged. Every path the reviewer named
// logs an upstream error at WARN: Save & test, a panel query, and the query
// editor's resource calls. Each is driven here through the real NetBox client
// against a NetBox that refuses every request with a body carrying a marker,
// and a filter value carrying another. No record may carry either, and the
// records must still say which status NetBox answered.
func TestLogsCarryNoNetBoxResponseBody(t *testing.T) {
	const bodyMarker = "BODY-MARKER-7f3a"
	const queryMarker = "QUERY-MARKER-91c2"
	query := `{"queryType":"objects","objectType":"dcim/devices","limit":100,` +
		`"filters":[{"field":"name","operator":"","value":"` + queryMarker + `"}]}`

	for _, status := range []int{http.StatusBadRequest, http.StatusForbidden, http.StatusNotFound} {
		t.Run(strconv.Itoa(status), func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(status)
				_, _ = fmt.Fprintf(w, `{"detail":"%s","name":["%s"]}`, bodyMarker, bodyMarker)
			}))
			defer srv.Close()
			logs := captureLogs(t)
			d := newTestDatasource(netbox.New(srv.URL, "t", srv.Client()))
			ctx := context.Background()

			if _, err := d.CheckHealth(ctx, &backend.CheckHealthRequest{}); err != nil {
				t.Fatalf("CheckHealth: %v", err)
			}
			if _, err := d.QueryData(ctx, &backend.QueryDataRequest{
				Queries: []backend.DataQuery{{RefID: "A", JSON: []byte(query)}},
			}); err != nil {
				t.Fatalf("QueryData: %v", err)
			}
			for _, path := range []string{
				"/object-types",
				"/fields?type=dcim/devices",
				"/filter-fields?type=dcim/devices",
				"/field-values?type=dcim/devices&field=name&q=" + queryMarker,
			} {
				d.newRouter().ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, path, nil))
			}

			records := logs.take()
			if len(records) == 0 {
				t.Fatal("nothing was logged: the test no longer reaches the log sites")
			}
			sawStatus := false
			for _, r := range records {
				if strings.Contains(r, bodyMarker) {
					t.Errorf("a log record carries the NetBox response body:\n%s", r)
				}
				if strings.Contains(r, queryMarker) {
					t.Errorf("a log record carries the request's query string:\n%s", r)
				}
				if strings.Contains(r, "netbox API "+strconv.Itoa(status)) {
					sawStatus = true
				}
			}
			if !sawStatus {
				t.Errorf("no log record names the HTTP status %d:\n%s", status, strings.Join(records, "\n"))
			}
		})
	}
}
