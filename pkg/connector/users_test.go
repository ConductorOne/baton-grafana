package connector

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/conductorone/baton-grafana/pkg/grafana"
	v2 "github.com/conductorone/baton-sdk/pb/c1/connector/v2"
	rs "github.com/conductorone/baton-sdk/pkg/types/resource"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/structpb"
)

func TestListCloud_CreatesUserResources(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/org/users", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, []grafana.UserByOrgResponse{
			{
				ID:    42,
				Login: "alice",
				Email: "alice@example.com",
				Name:  "Alice Smith",
				Role:  roleViewer,
			},
		})
	})
	ts := httptest.NewServer(mux)
	defer ts.Close()

	builder := newUserBuilder(newCloudClientForTest(t, ts))
	resources, results, err := builder.List(context.Background(), nil, syncAttrs(""))
	if err != nil {
		t.Fatalf("List returned unexpected error: %v", err)
	}
	if nextToken := nextPageToken(results); nextToken != "" {
		t.Errorf("expected empty next token (no pagination in Cloud mode), got %q", nextToken)
	}
	if len(resources) != 1 {
		t.Fatalf("expected 1 resource, got %d", len(resources))
	}

	r := resources[0]
	if r.Id.Resource != "42" {
		t.Errorf("expected resource ID '42', got %q", r.Id.Resource)
	}
	if r.DisplayName != "alice" {
		// userResource uses Login as the display name
		t.Errorf("expected display name 'alice' (Login), got %q", r.DisplayName)
	}
}

func TestListCloud_DisabledUserHasDisabledStatus(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/org/users", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, []grafana.UserByOrgResponse{
			{ID: 99, Login: "bob", Email: "bob@example.com", Role: roleViewer, IsDisabled: true},
		})
	})
	ts := httptest.NewServer(mux)
	defer ts.Close()

	builder := newUserBuilder(newCloudClientForTest(t, ts))
	resources, _, err := builder.List(context.Background(), nil, syncAttrs(""))
	if err != nil {
		t.Fatalf("List returned unexpected error: %v", err)
	}
	if len(resources) != 1 {
		t.Fatalf("expected 1 resource, got %d", len(resources))
	}

	status := rs.GetStatus(resources[0])
	if status == nil || status.GetStatus() != v2.Status_RESOURCE_STATUS_DISABLED {
		t.Errorf("expected RESOURCE_STATUS_DISABLED for disabled user, got %v", status)
	}
}

// A default Grafana Cloud instance with the basic login form disabled rejects
// invites for brand-new external users with HTTP 400. The connector must surface an
// actionable error tagged with grafana.ErrExternalUserLoginDisabled, not an opaque 400.
func TestCreateAccountCloud_LoginDisabledReturnsActionableError(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/org/invites", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusBadRequest, grafana.GrafanaError{
			ErrorMessage: "Cannot invite external user when login is disabled.",
		})
	})
	ts := httptest.NewServer(mux)
	defer ts.Close()

	profile, err := structpb.NewStruct(map[string]any{
		profileFieldEmail:    "jane.doe@example.com",
		profileFieldFullName: "Jane Doe",
	})
	if err != nil {
		t.Fatalf("structpb.NewStruct: %v", err)
	}

	builder := newUserBuilder(newCloudClientForTest(t, ts))
	_, _, _, err = builder.CreateAccount(context.Background(), &v2.AccountInfo{Profile: profile}, nil)
	if err == nil {
		t.Fatal("expected CreateAccount to fail when login is disabled, got nil error")
	}
	if !errors.Is(err, grafana.ErrExternalUserLoginDisabled) {
		t.Errorf("expected error to wrap grafana.ErrExternalUserLoginDisabled, got %v", err)
	}
	if !strings.Contains(err.Error(), "SCIM") {
		t.Errorf("expected actionable error mentioning SCIM, got %v", err)
	}
	// The failure is a terminal configuration prerequisite, not a transient error.
	if code := status.Code(err); code != codes.InvalidArgument {
		t.Errorf("expected gRPC status codes.InvalidArgument, got %v", code)
	}
}

// TestCreateAccountCloud_Non400WithSameMessageIsNotTagged guards the 400 status
// gate: an error that carries the "login is disabled" phrase but is NOT a 400
// (e.g. a 500) must fall through to the generic path, not be mis-tagged as
// ErrExternalUserLoginDisabled.
func TestCreateAccountCloud_Non400WithSameMessageIsNotTagged(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/org/invites", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusInternalServerError, grafana.GrafanaError{
			ErrorMessage: "Cannot invite external user when login is disabled.",
		})
	})
	ts := httptest.NewServer(mux)
	defer ts.Close()

	profile, err := structpb.NewStruct(map[string]any{
		profileFieldEmail:    "jane.doe@example.com",
		profileFieldFullName: "Jane Doe",
	})
	if err != nil {
		t.Fatalf("structpb.NewStruct: %v", err)
	}

	builder := newUserBuilder(newCloudClientForTest(t, ts))
	_, _, _, err = builder.CreateAccount(context.Background(), &v2.AccountInfo{Profile: profile}, nil)
	if err == nil {
		t.Fatal("expected CreateAccount to fail on a 500, got nil error")
	}
	if errors.Is(err, grafana.ErrExternalUserLoginDisabled) {
		t.Errorf("a non-400 error must not be tagged ErrExternalUserLoginDisabled, got %v", err)
	}
}

// TestListCloud_ExternalSyncMirrorsNativeFlag exercises the Cloud List path.
// The org-users endpoint returns the authoritative native IsExternallySynced
// flag, so is_externally_synced must mirror it exactly even when every user
// carries authLabels:["grafana.com"]. The fixture includes both native values
// with the same auth label to distinguish the two signals.
func TestListCloud_ExternalSyncMirrorsNativeFlag(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/org/users", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, []grafana.UserByOrgResponse{
			{ID: 1, Login: "brad.thater", Email: "brad@example.com", Role: roleAdmin, IsExternallySynced: true, AuthLabels: []string{"grafana.com"}},
			{ID: 2, Login: "svc_scim", Email: "scim@example.com", Role: roleAdmin, IsExternallySynced: true, AuthLabels: []string{"grafana.com"}},
			{ID: 3, Login: "alice.instance", Email: "alice@example.com", Role: roleAdmin, IsExternallySynced: false, AuthLabels: []string{"grafana.com"}},
			{ID: 4, Login: "bob.instance", Email: "bob@example.com", Role: roleAdmin, IsExternallySynced: false, AuthLabels: []string{"grafana.com"}},
		})
	})
	ts := httptest.NewServer(mux)
	defer ts.Close()

	builder := newUserBuilder(newCloudClientForTest(t, ts))
	resources, _, err := builder.List(context.Background(), nil, syncAttrs(""))
	if err != nil {
		t.Fatalf("List returned unexpected error: %v", err)
	}
	if len(resources) != 4 {
		t.Fatalf("expected 4 resources, got %d", len(resources))
	}

	// is_externally_synced mirrors the native flag verbatim: instance-managed admins
	// report false even though they carry grafana.com auth labels.
	want := map[string]bool{"1": true, "2": true, "3": false, "4": false}
	for _, r := range resources {
		fields := rs.GetProfile(r).GetFields()
		if _, present := fields["is_externally_synced"]; !present {
			t.Errorf("user %s (%s): is_externally_synced missing; Cloud org-users always returns the flag", r.Id.Resource, r.DisplayName)
			continue
		}
		if got := fields["is_externally_synced"].GetBoolValue(); got != want[r.Id.Resource] {
			t.Errorf("user %s (%s): is_externally_synced = %v, want %v", r.Id.Resource, r.DisplayName, got, want[r.Id.Resource])
		}
	}
}

// TestListSelfHosted_OmitsExternalSyncFromRawJSON pins the JSON-to-*bool half of the
// contract that the *bool exists for: it drives the self-hosted List path
// against a raw /api/users body that OMITS the isExternallySynced key (the real
// shape). The key's absence must decode to a nil
// pointer, so userResource leaves is_externally_synced off the profile. auth_labels
// is unaffected and remains present when returned.
func TestListSelfHosted_OmitsExternalSyncFromRawJSON(t *testing.T) {
	mux := http.NewServeMux()
	// Bare /api/users array with NO isExternallySynced key on any object.
	mux.HandleFunc("/api/users", func(w http.ResponseWriter, r *http.Request) {
		writeRaw(w, http.StatusOK, `[
			{"id":1,"login":"admin","email":"admin@localhost","name":"","isAdmin":true,"isDisabled":false,"authLabels":[]},
			{"id":2,"login":"sso.user","email":"sso@localhost","name":"SSO User","isDisabled":false,"authLabels":["Generic OAuth"]}
		]`)
	})
	ts := httptest.NewServer(mux)
	defer ts.Close()

	builder := newUserBuilder(newSelfHostedClientForTest(t, ts))
	resources, _, err := builder.List(context.Background(), nil, syncAttrs(""))
	if err != nil {
		t.Fatalf("List returned unexpected error: %v", err)
	}
	if len(resources) != 2 {
		t.Fatalf("expected 2 resources, got %d", len(resources))
	}

	wantAuthLabels := map[string]string{"1": "", "2": "Generic OAuth"}
	for _, r := range resources {
		fields := rs.GetProfile(r).GetFields()
		if _, present := fields["is_externally_synced"]; present {
			t.Errorf("user %s: is_externally_synced must be absent when /api/users omits the key (nil *bool), got present", r.Id.Resource)
		}
		if got := fields["auth_labels"].GetStringValue(); got != wantAuthLabels[r.Id.Resource] {
			t.Errorf("user %s: auth_labels = %q, want %q", r.Id.Resource, got, wantAuthLabels[r.Id.Resource])
		}
	}
}

// Grafana's /api/users endpoint is 1-based and treats page=0 as page=1.
// Pagination must therefore request pages 1, 2, 3, … exactly once.
func TestListSelfHosted_PaginationNoDoubleFetch(t *testing.T) {
	const (
		perPage    = int(ResourcesPageSize)
		totalUsers = perPage*2 + 9
	)

	var requestedPages []string
	mux := http.NewServeMux()
	mux.HandleFunc("/api/users", func(w http.ResponseWriter, r *http.Request) {
		page := r.URL.Query().Get("page")
		requestedPages = append(requestedPages, page)

		// Grafana is 1-based; an absent page param is treated as page one.
		pnum := 1
		if page != "" {
			p, err := strconv.Atoi(page)
			if err != nil {
				t.Errorf("server received non-numeric page %q", page)
			}
			pnum = p
		}

		start := (pnum - 1) * perPage
		users := make([]grafana.User, 0, perPage)
		for id := start + 1; id <= start+perPage && id <= totalUsers; id++ {
			users = append(users, grafana.User{
				ID:    id,
				Login: fmt.Sprintf("user%d", id),
				Email: fmt.Sprintf("user%d@localhost", id),
			})
		}
		writeJSON(w, http.StatusOK, users)
	})
	ts := httptest.NewServer(mux)
	defer ts.Close()

	builder := newUserBuilder(newSelfHostedClientForTest(t, ts))

	// Feed each returned token back into List until it is empty.
	seen := map[string]bool{}
	pageToken := ""
	pages := 0
	for {
		pages++
		if pages > 10 {
			t.Fatal("pagination did not terminate within 10 pages")
		}
		resources, results, err := builder.List(context.Background(), nil, syncAttrs(pageToken))
		if err != nil {
			t.Fatalf("List returned unexpected error: %v", err)
		}
		for _, r := range resources {
			if seen[r.Id.Resource] {
				t.Errorf("user %s returned more than once (duplicate fetch)", r.Id.Resource)
			}
			seen[r.Id.Resource] = true
		}
		pageToken = nextPageToken(results)
		if pageToken == "" {
			break
		}
	}

	if len(seen) != totalUsers {
		t.Errorf("expected %d unique users, got %d", totalUsers, len(seen))
	}

	// The core assertion: every page requested exactly once, starting at 1. Before the fix
	// this was ["", "1", "2", "3"] — page one fetched twice (absent + explicit page=1).
	wantPages := []string{"1", "2", "3"}
	if len(requestedPages) != len(wantPages) {
		t.Fatalf("expected pages %v to each be requested exactly once, got %v", wantPages, requestedPages)
	}
	for i, want := range wantPages {
		if requestedPages[i] != want {
			t.Errorf("request %d: expected page=%q, got page=%q (full sequence %v)", i, want, requestedPages[i], requestedPages)
		}
	}
}

func TestListCloud_ReturnsEmptyForEmptyOrg(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/org/users", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, []grafana.UserByOrgResponse{})
	})
	ts := httptest.NewServer(mux)
	defer ts.Close()

	builder := newUserBuilder(newCloudClientForTest(t, ts))
	resources, results, err := builder.List(context.Background(), nil, syncAttrs(""))
	if err != nil {
		t.Fatalf("List returned unexpected error: %v", err)
	}
	if len(resources) != 0 {
		t.Errorf("expected 0 resources, got %d", len(resources))
	}
	if nextToken := nextPageToken(results); nextToken != "" {
		t.Errorf("expected empty next token, got %q", nextToken)
	}
}

// T1: a Cloud org-user with lastSeenAt set must carry a Last Login user trait
// parsed from the RFC3339 timestamp.
func TestListCloud_UserWithLastSeenAtGetsLastLoginTrait(t *testing.T) {
	want := time.Date(2026, 1, 15, 10, 30, 0, 0, time.UTC)
	mux := http.NewServeMux()
	mux.HandleFunc("/api/org/users", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, []grafana.UserByOrgResponse{
			{ID: 7, Login: "carol", Email: "carol@example.com", Role: roleViewer, LastSeenAt: "2026-01-15T10:30:00Z"},
		})
	})
	ts := httptest.NewServer(mux)
	defer ts.Close()

	builder := newUserBuilder(newCloudClientForTest(t, ts))
	resources, _, err := builder.List(context.Background(), nil, syncAttrs(""))
	if err != nil {
		t.Fatalf("List returned unexpected error: %v", err)
	}
	if len(resources) != 1 {
		t.Fatalf("expected 1 resource, got %d", len(resources))
	}

	ut, gerr := rs.GetUserTrait(resources[0])
	if gerr != nil {
		t.Fatalf("GetUserTrait: %v", gerr)
	}
	got := ut.GetLastLogin()
	if got == nil {
		t.Fatal("expected Last Login trait on user with lastSeenAt set, got nil")
	}
	if !got.AsTime().Equal(want) {
		t.Errorf("last login = %v, want %v", got.AsTime(), want)
	}
	// Regression guard: rebuilding the trait slice must keep the email trait.
	emails := ut.GetEmails()
	if len(emails) != 1 || emails[0].GetAddress() != "carol@example.com" || !emails[0].GetIsPrimary() {
		t.Errorf("email trait lost or wrong after trait-slice rebuild: %v", emails)
	}
}

// T2: an empty lastSeenAt must NOT fabricate a Last Login trait.
func TestListCloud_EmptyLastSeenAtOmitsLastLoginTrait(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/org/users", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, []grafana.UserByOrgResponse{
			{ID: 8, Login: "dave", Email: "dave@example.com", Role: roleViewer},
		})
	})
	ts := httptest.NewServer(mux)
	defer ts.Close()

	builder := newUserBuilder(newCloudClientForTest(t, ts))
	resources, _, err := builder.List(context.Background(), nil, syncAttrs(""))
	if err != nil {
		t.Fatalf("List returned unexpected error: %v", err)
	}
	if len(resources) != 1 {
		t.Fatalf("expected 1 resource, got %d", len(resources))
	}
	ut, gerr := rs.GetUserTrait(resources[0])
	if gerr != nil {
		t.Fatalf("GetUserTrait: %v", gerr)
	}
	if trait := ut.GetLastLogin(); trait != nil {
		t.Errorf("expected no Last Login trait for empty lastSeenAt, got %v", trait.AsTime())
	}
}

// T3: self-hosted /api/users raw JSON — one user with lastSeenAt, one omitting
// the key — proves the listSelfHosted call site mirrors the Cloud behavior.
func TestListSelfHosted_LastSeenAtRawJSON(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/users", func(w http.ResponseWriter, r *http.Request) {
		writeRaw(w, http.StatusOK, `[
			{"id":1,"login":"seen","email":"seen@localhost","isDisabled":false,"lastSeenAt":"2026-02-01T08:00:00Z"},
			{"id":2,"login":"unseen","email":"unseen@localhost","isDisabled":false}
		]`)
	})
	ts := httptest.NewServer(mux)
	defer ts.Close()

	builder := newUserBuilder(newSelfHostedClientForTest(t, ts))
	resources, _, err := builder.List(context.Background(), nil, syncAttrs(""))
	if err != nil {
		t.Fatalf("List returned unexpected error: %v", err)
	}
	if len(resources) != 2 {
		t.Fatalf("expected 2 resources, got %d", len(resources))
	}

	wantSeen := time.Date(2026, 2, 1, 8, 0, 0, 0, time.UTC)
	for _, r := range resources {
		ut, gerr := rs.GetUserTrait(r)
		if gerr != nil {
			t.Fatalf("GetUserTrait: %v", gerr)
		}
		trait := ut.GetLastLogin()
		if r.Id.Resource == "1" {
			if trait == nil || !trait.AsTime().Equal(wantSeen) {
				t.Errorf("user 1: last login = %v, want %v", trait, wantSeen)
			}
		} else if trait != nil {
			t.Errorf("user %s: expected no Last Login trait when lastSeenAt key omitted, got %v", r.Id.Resource, trait.AsTime())
		}
	}
}

// T4: an unparseable non-empty lastSeenAt must not fail the sync or the page —
// the resource is still returned, the trait is merely omitted.
func TestListCloud_UnparseableLastSeenAtDoesNotFailSync(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/org/users", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, []grafana.UserByOrgResponse{
			{ID: 9, Login: "erin", Email: "erin@example.com", Role: roleViewer, LastSeenAt: "not-a-timestamp"},
		})
	})
	ts := httptest.NewServer(mux)
	defer ts.Close()

	builder := newUserBuilder(newCloudClientForTest(t, ts))
	resources, _, err := builder.List(context.Background(), nil, syncAttrs(""))
	if err != nil {
		t.Fatalf("List must not fail on an unparseable per-user lastSeenAt: %v", err)
	}
	if len(resources) != 1 || resources[0].Id.Resource != "9" {
		t.Fatalf("expected the user resource to still be returned, got %v", resources)
	}
	ut, gerr := rs.GetUserTrait(resources[0])
	if gerr != nil {
		t.Fatalf("GetUserTrait: %v", gerr)
	}
	if trait := ut.GetLastLogin(); trait != nil {
		t.Errorf("expected no Last Login trait for unparseable lastSeenAt, got %v", trait.AsTime())
	}
}

// Grafana's legacy zero-time "never seen" default parses as valid
// RFC3339 but must not produce a Last Login trait. Modern Grafana instead
// seeds a real creation-time-minus-10-years timestamp (see the createdAt
// sentinel tests below).
func TestListSelfHosted_ZeroTimeLastSeenAtOmitsTrait(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/users", func(w http.ResponseWriter, r *http.Request) {
		writeRaw(w, http.StatusOK, `[
			{"id":3,"login":"never","email":"never@localhost","isDisabled":false,"lastSeenAt":"0001-01-01T00:00:00Z"}
		]`)
	})
	ts := httptest.NewServer(mux)
	defer ts.Close()

	builder := newUserBuilder(newSelfHostedClientForTest(t, ts))
	resources, _, err := builder.List(context.Background(), nil, syncAttrs(""))
	if err != nil {
		t.Fatalf("List returned unexpected error: %v", err)
	}
	if len(resources) != 1 {
		t.Fatalf("expected 1 resource, got %d", len(resources))
	}
	ut, gerr := rs.GetUserTrait(resources[0])
	if gerr != nil {
		t.Fatalf("GetUserTrait: %v", gerr)
	}
	if trait := ut.GetLastLogin(); trait != nil {
		t.Errorf("zero-time lastSeenAt must omit the Last Login trait, got %v", trait.AsTime())
	}
}

// Grafana seeds LastSeenAt = timeNow().AddDate(-10, 0, 0) at user creation
// (upstream pkg/services/user/userimpl/legacy_user.go), so a never-seen user
// returns a real RFC3339 timestamp ~10 years before their "created" value.
// The connector must omit the Last Login trait for it rather than fabricate a
// "last login ~10 years ago".
func TestListSelfHosted_NeverSeenSentinelOmitsTrait(t *testing.T) {
	created := time.Now().UTC().Add(-time.Hour)
	sentinel := created.AddDate(-10, 0, 0)
	mux := http.NewServeMux()
	mux.HandleFunc("/api/users", func(w http.ResponseWriter, r *http.Request) {
		writeRaw(w, http.StatusOK, fmt.Sprintf(`[
			{"id":4,"login":"fresh","email":"fresh@localhost","isDisabled":false,"lastSeenAt":"%s","created":"%s"}
		]`, sentinel.Format(time.RFC3339), created.Format(time.RFC3339)))
	})
	ts := httptest.NewServer(mux)
	defer ts.Close()

	builder := newUserBuilder(newSelfHostedClientForTest(t, ts))
	resources, _, err := builder.List(context.Background(), nil, syncAttrs(""))
	if err != nil {
		t.Fatalf("List returned unexpected error: %v", err)
	}
	if len(resources) != 1 {
		t.Fatalf("expected 1 resource, got %d", len(resources))
	}
	ut, gerr := rs.GetUserTrait(resources[0])
	if gerr != nil {
		t.Fatalf("GetUserTrait: %v", gerr)
	}
	if trait := ut.GetLastLogin(); trait != nil {
		t.Errorf("never-seen sentinel lastSeenAt (before createdAt) must omit the Last Login trait, got %v", trait.AsTime())
	}
}

// A lastSeenAt a few seconds BEFORE createdAt is a real login kept despite HA
// inter-node clock skew (last_seen_at written by whichever node served the
// request, created by the node that made the account) — well inside the 24h
// sentinel window, so the Last Login trait must be EMITTED.
func TestListSelfHosted_ClockSkewLoginKeepsTrait(t *testing.T) {
	created := time.Now().UTC().Add(-time.Hour)
	seen := created.Add(-5 * time.Second)
	mux := http.NewServeMux()
	mux.HandleFunc("/api/users", func(w http.ResponseWriter, r *http.Request) {
		writeRaw(w, http.StatusOK, fmt.Sprintf(`[
			{"id":6,"login":"skewed","email":"skewed@localhost","isDisabled":false,"lastSeenAt":"%s","created":"%s"}
		]`, seen.Format(time.RFC3339), created.Format(time.RFC3339)))
	})
	ts := httptest.NewServer(mux)
	defer ts.Close()

	builder := newUserBuilder(newSelfHostedClientForTest(t, ts))
	resources, _, err := builder.List(context.Background(), nil, syncAttrs(""))
	if err != nil {
		t.Fatalf("List returned unexpected error: %v", err)
	}
	if len(resources) != 1 {
		t.Fatalf("expected 1 resource, got %d", len(resources))
	}
	ut, gerr := rs.GetUserTrait(resources[0])
	if gerr != nil {
		t.Fatalf("GetUserTrait: %v", gerr)
	}
	trait := ut.GetLastLogin()
	if trait == nil {
		t.Fatal("skewed real login (lastSeenAt within sentinel window) must keep the Last Login trait, got nil")
	}
	// Grafana serializes lastSeenAt as RFC3339 (second precision).
	if !trait.AsTime().Equal(seen.Truncate(time.Second)) {
		t.Errorf("Last Login = %v, want %v", trait.AsTime(), seen.Truncate(time.Second))
	}
}

// A lastSeenAt AFTER the account's createdAt is a real login and must keep the
// Last Login trait.
func TestListSelfHosted_RealLoginKeepsTrait(t *testing.T) {
	created := time.Now().UTC().Add(-720 * time.Hour)
	seen := created.AddDate(0, 0, 1)
	mux := http.NewServeMux()
	mux.HandleFunc("/api/users", func(w http.ResponseWriter, r *http.Request) {
		writeRaw(w, http.StatusOK, fmt.Sprintf(`[
			{"id":5,"login":"active","email":"active@localhost","isDisabled":false,"lastSeenAt":"%s","created":"%s"}
		]`, seen.Format(time.RFC3339), created.Format(time.RFC3339)))
	})
	ts := httptest.NewServer(mux)
	defer ts.Close()

	builder := newUserBuilder(newSelfHostedClientForTest(t, ts))
	resources, _, err := builder.List(context.Background(), nil, syncAttrs(""))
	if err != nil {
		t.Fatalf("List returned unexpected error: %v", err)
	}
	if len(resources) != 1 {
		t.Fatalf("expected 1 resource, got %d", len(resources))
	}
	ut, gerr := rs.GetUserTrait(resources[0])
	if gerr != nil {
		t.Fatalf("GetUserTrait: %v", gerr)
	}
	trait := ut.GetLastLogin()
	if trait == nil {
		t.Fatal("expected a Last Login trait for lastSeenAt after createdAt")
	}
	if want := seen.Truncate(time.Second); !trait.AsTime().Equal(want) && trait.AsTime().Sub(want).Abs() > time.Second {
		t.Errorf("last login = %v, want ~%v", trait.AsTime(), want)
	}
}

// The sentinel guard must not fire when Grafana returns no "created" value.
func TestListSelfHosted_CreatedAtAbsentKeepsCurrentBehavior(t *testing.T) {
	seen := time.Now().UTC().Add(-24 * time.Hour)
	mux := http.NewServeMux()
	mux.HandleFunc("/api/users", func(w http.ResponseWriter, r *http.Request) {
		writeRaw(w, http.StatusOK, fmt.Sprintf(`[
			{"id":6,"login":"nocreated","email":"nc@localhost","isDisabled":false,"lastSeenAt":"%s"}
		]`, seen.Format(time.RFC3339)))
	})
	ts := httptest.NewServer(mux)
	defer ts.Close()

	builder := newUserBuilder(newSelfHostedClientForTest(t, ts))
	resources, _, err := builder.List(context.Background(), nil, syncAttrs(""))
	if err != nil {
		t.Fatalf("List returned unexpected error: %v", err)
	}
	ut, gerr := rs.GetUserTrait(resources[0])
	if gerr != nil {
		t.Fatalf("GetUserTrait: %v", gerr)
	}
	if trait := ut.GetLastLogin(); trait == nil {
		t.Error("createdAt absent: lastSeenAt must still produce a Last Login trait")
	}
}

// The sentinel guard must not fire when "created" is unparseable — degrade to
// the previous behavior and keep the trait.
func TestListSelfHosted_CreatedAtUnparseableKeepsCurrentBehavior(t *testing.T) {
	seen := time.Now().UTC().Add(-24 * time.Hour)
	mux := http.NewServeMux()
	mux.HandleFunc("/api/users", func(w http.ResponseWriter, r *http.Request) {
		writeRaw(w, http.StatusOK, fmt.Sprintf(`[
			{"id":7,"login":"badcreated","email":"bc@localhost","isDisabled":false,"lastSeenAt":"%s","created":"not-a-time"}
		]`, seen.Format(time.RFC3339)))
	})
	ts := httptest.NewServer(mux)
	defer ts.Close()

	builder := newUserBuilder(newSelfHostedClientForTest(t, ts))
	resources, _, err := builder.List(context.Background(), nil, syncAttrs(""))
	if err != nil {
		t.Fatalf("List returned unexpected error: %v", err)
	}
	ut, gerr := rs.GetUserTrait(resources[0])
	if gerr != nil {
		t.Fatalf("GetUserTrait: %v", gerr)
	}
	if trait := ut.GetLastLogin(); trait == nil {
		t.Error("createdAt unparseable: lastSeenAt must still produce a Last Login trait")
	}
}

// Cloud path: /api/org/users returns "created" too; the never-seen sentinel is
// detected the same way.
func TestListCloud_NeverSeenSentinelOmitsTrait(t *testing.T) {
	created := time.Now().UTC().Add(-time.Hour)
	sentinel := created.AddDate(-10, 0, 0)
	mux := http.NewServeMux()
	mux.HandleFunc("/api/org/users", func(w http.ResponseWriter, r *http.Request) {
		writeRaw(w, http.StatusOK, fmt.Sprintf(`[
			{"userId":8,"orgId":1,"login":"cloudfresh","email":"cf@localhost","isDisabled":false,"lastSeenAt":"%s","created":"%s"}
		]`, sentinel.Format(time.RFC3339), created.Format(time.RFC3339)))
	})
	ts := httptest.NewServer(mux)
	defer ts.Close()

	builder := newUserBuilder(newCloudClientForTest(t, ts))
	resources, _, err := builder.List(context.Background(), nil, syncAttrs(""))
	if err != nil {
		t.Fatalf("List returned unexpected error: %v", err)
	}
	if len(resources) != 1 {
		t.Fatalf("expected 1 resource, got %d", len(resources))
	}
	ut, gerr := rs.GetUserTrait(resources[0])
	if gerr != nil {
		t.Fatalf("GetUserTrait: %v", gerr)
	}
	if trait := ut.GetLastLogin(); trait != nil {
		t.Errorf("never-seen sentinel lastSeenAt (before createdAt) must omit the Last Login trait, got %v", trait.AsTime())
	}
}
