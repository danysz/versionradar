package googleplay

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/danysz/versionradar/backend/core"
)

func withMockPlayAPI(t *testing.T, srv *httptest.Server) {
	t.Helper()
	prevBase := baseURL
	prevClient := httpClient
	baseURL = srv.URL
	httpClient = func(_ context.Context, _ map[string]any) (*http.Client, error) {
		return srv.Client(), nil
	}
	t.Cleanup(func() {
		baseURL = prevBase
		httpClient = prevClient
	})
}

func TestCheckStatusMultiTrackOrderingAndRollout(t *testing.T) {
	var deleted bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/androidpublisher/v3/applications/com.example.app/edits":
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "edit-1"})
		case r.Method == http.MethodGet && r.URL.Path == "/androidpublisher/v3/applications/com.example.app/edits/edit-1/tracks":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"tracks": []map[string]any{
					{
						"track": "production",
						"releases": []map[string]any{
							{
								"name":         "1.2.0",
								"status":       "inProgress",
								"versionCodes": []string{"120"},
								"userFraction": 0.25,
							},
							{
								"name":         "1.1.0",
								"status":       "completed",
								"versionCodes": []string{"110"},
							},
						},
					},
					{
						"track": "internal",
						"releases": []map[string]any{
							{
								"name":         "1.3.0-rc1",
								"status":       "draft",
								"versionCodes": []string{"130"},
							},
						},
					},
				},
			})
		case r.Method == http.MethodDelete && r.URL.Path == "/androidpublisher/v3/applications/com.example.app/edits/edit-1":
			deleted = true
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	withMockPlayAPI(t, srv)

	cfg := map[string]any{
		"targets": []any{
			map[string]any{"product": "prod-1", "package_name": "com.example.app"},
		},
	}
	evs, err := (Plugin{}).CheckStatus(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	if !deleted {
		t.Fatal("expected edit to be deleted after fetching tracks")
	}
	if len(evs) != 3 {
		t.Fatalf("expected 3 events, got %d: %+v", len(evs), evs)
	}

	// Sorted ascending by track priority (internal < production), then status priority (completed < inProgress).
	if evs[0].Stage != "internal:draft" || evs[0].Progress != 20 || evs[0].Status != core.StatusInProgress {
		t.Fatalf("expected internal:draft first, got %+v", evs[0])
	}
	if evs[1].Stage != "production:completed" || evs[1].Progress != 100 || evs[1].Status != core.StatusSuccess {
		t.Fatalf("expected production:completed second, got %+v", evs[1])
	}
	if evs[2].Stage != "production:inProgress" || evs[2].Progress != 25 || evs[2].Status != core.StatusInProgress {
		t.Fatalf("expected production:inProgress last, got %+v", evs[2])
	}
	if !strings.Contains(evs[2].Message, "(25% rollout)") {
		t.Fatalf("expected rollout percentage in message, got %q", evs[2].Message)
	}
	if !evs[2].Timestamp.After(evs[1].Timestamp) || !evs[1].Timestamp.After(evs[0].Timestamp) {
		t.Fatalf("expected strictly increasing timestamps so production:inProgress is newest: %v, %v, %v",
			evs[0].Timestamp, evs[1].Timestamp, evs[2].Timestamp)
	}
}

func TestCheckStatusTrackFiltering(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/androidpublisher/v3/applications/com.example.app/edits":
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "edit-2"})
		case r.Method == http.MethodGet && r.URL.Path == "/androidpublisher/v3/applications/com.example.app/edits/edit-2/tracks":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"tracks": []map[string]any{
					{
						"track": "internal",
						"releases": []map[string]any{
							{"name": "2.0.0-internal", "status": "draft", "versionCodes": []string{"200"}},
						},
					},
					{
						"track": "beta",
						"releases": []map[string]any{
							{"name": "1.9.0-beta", "status": "completed", "versionCodes": []string{"190"}},
						},
					},
					{
						"track": "production",
						"releases": []map[string]any{
							{"name": "1.8.0", "status": "completed", "versionCodes": []string{"180"}},
						},
					},
				},
			})
		case r.Method == http.MethodDelete:
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	withMockPlayAPI(t, srv)

	cfg := map[string]any{
		"targets": []any{
			map[string]any{"product": "prod-1", "package_name": "com.example.app", "track": "production"},
		},
	}
	evs, err := (Plugin{}).CheckStatus(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	if len(evs) != 1 {
		t.Fatalf("expected 1 filtered event, got %d: %+v", len(evs), evs)
	}
	if evs[0].Stage != "production:completed" || evs[0].Version != "1.8.0" {
		t.Fatalf("unexpected filtered event: %+v", evs[0])
	}
}

func TestCheckStatusPerAppErrorIsolation(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/androidpublisher/v3/applications/com.example.missing/edits":
			http.NotFound(w, r)
		case r.Method == http.MethodPost && r.URL.Path == "/androidpublisher/v3/applications/com.example.ok/edits":
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "edit-ok"})
		case r.Method == http.MethodGet && r.URL.Path == "/androidpublisher/v3/applications/com.example.ok/edits/edit-ok/tracks":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"tracks": []map[string]any{
					{
						"track": "production",
						"releases": []map[string]any{
							{"name": "3.0.0", "status": "completed", "versionCodes": []string{"300"}},
						},
					},
				},
			})
		case r.Method == http.MethodDelete:
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	withMockPlayAPI(t, srv)

	cfg := map[string]any{
		"targets": []any{
			map[string]any{"product": "prod-bad", "package_name": "com.example.missing"},
			map[string]any{"product": "prod-ok", "package_name": "com.example.ok"},
		},
	}
	evs, err := (Plugin{}).CheckStatus(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	if len(evs) != 2 {
		t.Fatalf("expected 2 events (1 error, 1 success), got %d: %+v", len(evs), evs)
	}
	if evs[0].ProductID != "prod-bad" || evs[0].ExternalID != "googleplay-error:com.example.missing" || evs[0].Status != core.StatusFailed || evs[0].Stage != "error" || evs[0].Progress != 100 {
		t.Fatalf("unexpected error event for target 1: %+v", evs[0])
	}
	if evs[1].ProductID != "prod-ok" || evs[1].Status != core.StatusSuccess || evs[1].Version != "3.0.0" || evs[1].Stage != "production:completed" {
		t.Fatalf("unexpected event for target 2: %+v", evs[1])
	}
}
