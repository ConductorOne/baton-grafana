package connector

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/conductorone/baton-grafana/pkg/grafana"
)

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
// locally so the skip is visible in the connector's own logs.
func TestRoleList404WarnsAndSkipsUnchanged(t *testing.T) {
	ts := everyPath404Server(t)
	defer ts.Close()

	client := newCloudClientForTest(t, ts)
	builder := newRoleBuilder(client)

	resources, results, err := builder.List(context.Background(), nil, syncAttrs(""))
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
}

// Mirror of the roles case for service accounts: an instance without service
// accounts answers 404 on /api/serviceaccounts/search, which maps to
// ErrServiceAccountsUnavailable at the client and warns here while the error
// return stays unchanged.
func TestServiceAccountList404WarnsAndSkipsUnchanged(t *testing.T) {
	ts := everyPath404Server(t)
	defer ts.Close()

	client := newCloudClientForTest(t, ts)
	builder := newServiceAccountBuilder(client, false)

	resources, results, err := builder.List(context.Background(), nil, syncAttrs(""))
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
}

// When both endpoints are present, neither List is affected: no error, no
// sentinel in the chain, and resources emitted for both types.
func TestRoleAndServiceAccountListUnaffectedWhenPresent(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case grafana.SearchServiceAccountsPath:
			writeJSON(w, http.StatusOK, map[string]any{
				"totalCount":     1,
				"page":           1,
				"perPage":        50,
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
	ctx := context.Background()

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
}
