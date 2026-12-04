package connector

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/conductorone/baton-grafana/pkg/grafana"
	"github.com/grpc-ecosystem/go-grpc-middleware/logging/zap/ctxzap"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
)

// warnCapture is a minimal in-test zapcore.Core that records every entry
// written at Warn level — the unavailability warns (sync fails; C1 retains the
// last successful sync state) — without pulling in zap/zaptest/observer, which
// is not vendored.
type warnCapture struct {
	mu      sync.Mutex
	entries []zapcore.Entry
	fields  []map[string]string
}

func (c *warnCapture) Enabled(zapcore.Level) bool { return true }

func (c *warnCapture) With(fields []zapcore.Field) zapcore.Core {
	return &withCapture{c, fields}
}

// withCapture keeps the same sink as its parent so writes through
// logger.With(...) still land in the parent's capture, per the zapcore.Core
// With contract.
type withCapture struct {
	sink   *warnCapture
	fields []zapcore.Field
}

func (w *withCapture) Enabled(lvl zapcore.Level) bool { return w.sink.Enabled(lvl) }

func (w *withCapture) With(fields []zapcore.Field) zapcore.Core {
	return &withCapture{w.sink, append(append([]zapcore.Field(nil), w.fields...), fields...)}
}

func (w *withCapture) Check(ent zapcore.Entry, ce *zapcore.CheckedEntry) *zapcore.CheckedEntry {
	if w.Enabled(ent.Level) {
		return ce.AddCore(ent, w)
	}
	return ce
}

func (w *withCapture) Write(ent zapcore.Entry, fields []zapcore.Field) error {
	all := make([]zapcore.Field, 0, len(w.fields)+len(fields))
	all = append(all, w.fields...)
	all = append(all, fields...)
	return w.sink.Write(ent, all)
}

func (w *withCapture) Sync() error { return w.sink.Sync() }

func (c *warnCapture) Check(ent zapcore.Entry, ce *zapcore.CheckedEntry) *zapcore.CheckedEntry {
	if c.Enabled(ent.Level) {
		return ce.AddCore(ent, c)
	}
	return ce
}

func (c *warnCapture) Write(ent zapcore.Entry, fields []zapcore.Field) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	m := make(map[string]string, len(fields))
	for _, f := range fields {
		if f.String != "" {
			m[f.Key] = f.String
		}
	}
	c.entries = append(c.entries, ent)
	c.fields = append(c.fields, m)
	return nil
}

func (c *warnCapture) Sync() error { return nil }

func (c *warnCapture) all() ([]zapcore.Entry, []map[string]string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.entries, c.fields
}

// observeCtx returns a context whose zap logger records warns into captured.
func observeCtx(captured *warnCapture) context.Context {
	return ctxzap.ToContext(context.Background(), zap.New(captured))
}

// assertSkipWarn checks exactly one WARN with msg and the three D6 fields.
func assertSkipWarn(t *testing.T, captured *warnCapture, msg, resourceType, endpoint string) {
	t.Helper()
	// The client layer logs its own warns on a 404 (e.g. base-http-client);
	// assert the builder's own skip warn by message, and that it appears
	// exactly once.
	entries, fields := captured.all()
	var matches []int
	for i, e := range entries {
		if e.Message == msg {
			matches = append(matches, i)
		}
	}
	if len(matches) != 1 {
		t.Fatalf("expected exactly one WARN %q, got %d: %v", msg, len(matches), entries)
	}
	idx := matches[0]
	if entries[idx].Level != zapcore.WarnLevel {
		t.Fatalf("expected WARN level for %q, got %s", msg, entries[idx].Level)
	}
	want := map[string]string{
		"resource_type": resourceType,
		"endpoint":      endpoint,
		"effect":        "sync failed; prior state retained",
	}
	got := fields[idx]
	for k, v := range want {
		if got[k] != v {
			t.Fatalf("warn field %s: want %q, got %q (fields %v)", k, v, got[k], got)
		}
	}
}

// everyPath404Server answers 404 with a JSON error body on every path — the
// shape an OSS instance answers on /api/access-control/*, or an instance
// without service accounts on /api/serviceaccounts/search.
func everyPath404Server(t *testing.T) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusNotFound, map[string]string{"message": "Not found"})
	}))
}

// On deployments without an access-control API the roles List answers 404. The
// builder must keep returning the error (never an empty successful List, which
// would wipe previously synced roles), annotate the results, and also warn
// locally so the failure is visible in the connector's own logs.
func TestRoleList404WarnsAndReturnsError(t *testing.T) {
	ts := everyPath404Server(t)
	defer ts.Close()

	client := newCloudClientForTest(t, ts)
	builder := newRoleBuilder(client)
	logs := &warnCapture{}
	ctx := observeCtx(logs)

	resources, results, err := builder.List(ctx, nil, syncAttrs(""))
	if err == nil {
		t.Fatal("expected error on 404")
	}
	if !errors.Is(err, grafana.ErrRBACUnavailable) {
		t.Fatalf("expected ErrRBACUnavailable, got: %v", err)
	}
	if resources != nil {
		t.Fatalf("expected nil resources (never an empty successful List), got %d", len(resources))
	}
	if results == nil || results.Annotations == nil {
		t.Fatalf("expected results with annotations, got results=%v annotations=%v", results, results.Annotations)
	}
	assertSkipWarn(t, logs, "Grafana access-control API is unavailable", resourceTypeRole.GetId(), grafana.AccessControlRolesPath)
}

// Mirror of the roles case for service accounts: an instance without service
// accounts answers 404 on /api/serviceaccounts/search, which maps to
// ErrServiceAccountsUnavailable at the client and warns here while the error
// return stays unchanged.
func TestServiceAccountList404WarnsAndReturnsError(t *testing.T) {
	ts := everyPath404Server(t)
	defer ts.Close()

	client := newCloudClientForTest(t, ts)
	builder := newServiceAccountBuilder(client, false)
	logs := &warnCapture{}
	ctx := observeCtx(logs)

	resources, results, err := builder.List(ctx, nil, syncAttrs(""))
	if err == nil {
		t.Fatal("expected error on 404")
	}
	if !errors.Is(err, grafana.ErrServiceAccountsUnavailable) {
		t.Fatalf("expected ErrServiceAccountsUnavailable, got: %v", err)
	}
	if resources != nil {
		t.Fatalf("expected nil resources (never an empty successful List), got %d", len(resources))
	}
	if results == nil || results.Annotations == nil {
		t.Fatalf("expected results with annotations, got results=%v annotations=%v", results, results.Annotations)
	}
	assertSkipWarn(t, logs, "service accounts search API is unavailable", builder.resourceType.GetId(), grafana.SearchServiceAccountsPath)
}

// When both endpoints are present, neither List is affected: no error, no
// sentinel in the chain, and resources emitted for both types.
func TestRoleAndServiceAccountListUnaffectedWhenPresent(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case grafana.SearchServiceAccountsPath:
			writeJSON(w, http.StatusOK, map[string]any{
				"totalCount": 1,
				"page":       1,
				"perPage":    50,
				"serviceAccounts": []map[string]any{
					{"id": 9, "name": "sa-ci", "login": "sa-9", "role": "Viewer"},
				},
			})
		case grafana.AccessControlRolesPath:
			writeJSON(w, http.StatusOK, []map[string]any{
				{
					"name":        "plugins:grafana-irm-app:fixed:irm:admin",
					"displayName": "IRM Admin",
					"group":       "IRM",
					"global":      true,
				},
			})
		default:
			t.Errorf("unexpected request path: %s", r.URL.Path)
			writeJSON(w, http.StatusNotFound, map[string]string{"message": "Not found"})
		}
	}))
	defer ts.Close()

	client := newCloudClientForTest(t, ts)
	logs := &warnCapture{}
	ctx := observeCtx(logs)

	roles, roleResults, err := newRoleBuilder(client).List(ctx, nil, syncAttrs(""))
	if err != nil {
		t.Fatalf("role List: %v", err)
	}
	if errors.Is(err, grafana.ErrRBACUnavailable) || errors.Is(err, grafana.ErrServiceAccountsUnavailable) {
		t.Fatalf("sentinel in chain on healthy endpoints: %v", err)
	}
	if len(roles) == 0 {
		t.Fatal("expected role resources")
	}
	if roleResults == nil || roleResults.Annotations == nil {
		t.Fatal("expected role results with annotations")
	}

	sas, saResults, err := newServiceAccountBuilder(client, false).List(ctx, nil, syncAttrs(""))
	if err != nil {
		t.Fatalf("service account List: %v", err)
	}
	if errors.Is(err, grafana.ErrRBACUnavailable) || errors.Is(err, grafana.ErrServiceAccountsUnavailable) {
		t.Fatalf("sentinel in chain on healthy endpoints: %v", err)
	}
	if len(sas) == 0 {
		t.Fatal("expected service account resources")
	}
	if saResults == nil || saResults.Annotations == nil {
		t.Fatal("expected service account results with annotations")
	}
	entries, fields := logs.all()
	for i, e := range entries {
		if e.Level != zapcore.WarnLevel {
			continue
		}
		if e.Message == "Grafana access-control API is unavailable" ||
			e.Message == "service accounts search API is unavailable" {
			t.Fatalf("expected no unavailability warns on healthy endpoints (AC-3), got: %s", e.Message)
		}
		if fields[i]["effect"] != "" {
			t.Fatalf("expected no effect-annotated warns on healthy endpoints (AC-3), got: %s (effect=%s)", e.Message, fields[i]["effect"])
		}
	}
}
