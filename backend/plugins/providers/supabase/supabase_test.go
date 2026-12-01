package supabase

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/danysz/versionradar/backend/core"
)

type rtFunc func(*http.Request) (*http.Response, error)

func (f rtFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestCheckStatusMigrationsAndFunctions(t *testing.T) {
	_ = httptest.NewRequest
	orig := core.DefaultClient
	defer func() { core.DefaultClient = orig }()

	core.DefaultClient = &http.Client{
		Transport: rtFunc(func(r *http.Request) (*http.Response, error) {
			if r.Header.Get("Authorization") != "Bearer sbp_tok" {
				return &http.Response{StatusCode: 401, Body: io.NopCloser(strings.NewReader(""))}, nil
			}
			switch r.URL.Path {
			case "/v1/projects/abcdefghijklmnopqrst/database/migrations":
				return &http.Response{
					StatusCode: 200,
					Body:       io.NopCloser(strings.NewReader(`[{"version":"20261101120000","name":"init"},{"version":"20261125153000","name":"add_radars_index"}]`)),
				}, nil
			case "/v1/projects/abcdefghijklmnopqrst/functions":
				return &http.Response{
					StatusCode: 200,
					Body:       io.NopCloser(strings.NewReader(`[{"id":"f1","slug":"send-email","status":"ACTIVE","version":7,"updated_at":1700000000000}]`)),
				}, nil
			default:
				return &http.Response{StatusCode: 404, Body: io.NopCloser(strings.NewReader(""))}, nil
			}
		}),
	}

	p := Plugin{}
	evs, err := p.CheckStatus(context.Background(), map[string]any{
		"access_token": "sbp_tok",
		"targets": []any{
			map[string]any{"product": "r1", "project_ref": "abcdefghijklmnopqrst", "resource": "migrations"},
			map[string]any{"product": "r2", "project_ref": "abcdefghijklmnopqrst", "resource": "functions", "function_slug": "send-email"},
		},
	})
	if err != nil || len(evs) != 3 {
		t.Fatalf("unexpected events: %+v err=%v", evs, err)
	}
	if evs[0].Version != "20261125153000" || evs[0].Message != "add_radars_index" {
		t.Fatalf("newest migration should sort first: %+v", evs[0])
	}
	if evs[2].Version != "v7" || evs[2].Status != core.StatusSuccess {
		t.Fatalf("unexpected function event: %+v", evs[2])
	}
}

func TestNormalizeProjectRef(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{in: "  abcdefghijklmnopqrst/ ", want: "abcdefghijklmnopqrst"},
		{in: "https://abcdefghijklmnopqrst.supabase.co", want: "abcdefghijklmnopqrst"},
		{in: "https://abcdefghijklmnopqrst.supabase.co/", want: "abcdefghijklmnopqrst"},
		{in: "https://supabase.com/dashboard/project/abcdefghijklmnopqrst/sql", want: "abcdefghijklmnopqrst"},
		{in: "https://supabase.com/dashboard/project/abcdefghijklmnopqrst/editor", want: "abcdefghijklmnopqrst"},
	}
	for _, tc := range cases {
		if got := normalizeProjectRef(tc.in); got != tc.want {
			t.Fatalf("normalizeProjectRef(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestCheckStatusMissingToken(t *testing.T) {
	p := Plugin{}
	_, err := p.CheckStatus(context.Background(), map[string]any{
		"access_token": "   ",
		"targets": []any{
			map[string]any{"product": "r1", "project_ref": "abcdefghijklmnopqrst"},
		},
	})
	if err == nil {
		t.Fatal("expected error for blank access_token, got nil")
	}
}

func TestCheckStatusProjectAndErrorIsolation(t *testing.T) {
	orig := core.DefaultClient
	defer func() { core.DefaultClient = orig }()

	core.DefaultClient = &http.Client{
		Transport: rtFunc(func(r *http.Request) (*http.Response, error) {
			if r.Header.Get("Authorization") != "Bearer sbp_tok" {
				return &http.Response{StatusCode: 401, Body: io.NopCloser(strings.NewReader(""))}, nil
			}
			switch r.URL.Path {
			case "/v1/projects/proj2ref":
				return &http.Response{
					StatusCode: 200,
					Body:       io.NopCloser(strings.NewReader(`{"id":"proj2ref","name":"Prod DB","status":"ACTIVE_HEALTHY","region":"us-east-1","database":{"version":"15.1.1.78"}}`)),
				}, nil
			default:
				return &http.Response{StatusCode: 404, Body: io.NopCloser(strings.NewReader(`{"message":"not found"}`))}, nil
			}
		}),
	}

	p := Plugin{}
	evs, err := p.CheckStatus(context.Background(), map[string]any{
		"access_token": "sbp_tok",
		"targets": []any{
			map[string]any{"product": "r1", "project_ref": "missingref", "resource": "migrations"},
			map[string]any{"product": "r2", "project_ref": "https://supabase.com/dashboard/project/proj2ref", "resource": "project"},
		},
	})
	if err != nil {
		t.Fatalf("expected nil err with per-target error isolation, got %v", err)
	}
	if len(evs) != 2 {
		t.Fatalf("expected 2 events, got %d: %+v", len(evs), evs)
	}
	if evs[0].ProductID != "r1" || evs[0].ExternalID != "supabase-error:missingref" || evs[0].Status != core.StatusFailed || evs[0].Stage != "error" {
		t.Fatalf("unexpected error event for target 1: %+v", evs[0])
	}
	if evs[1].ProductID != "r2" || evs[1].Status != core.StatusSuccess || evs[1].Stage != "healthy" || evs[1].Progress != 100 || evs[1].Timestamp.IsZero() {
		t.Fatalf("unexpected project event for target 2: %+v", evs[1])
	}
}

func TestCheckStatusFunctionStatusesAndEmptyRef(t *testing.T) {
	orig := core.DefaultClient
	defer func() { core.DefaultClient = orig }()

	core.DefaultClient = &http.Client{
		Transport: rtFunc(func(r *http.Request) (*http.Response, error) {
			if r.URL.Path == "/v1/projects/projfn/functions" {
				return &http.Response{
					StatusCode: 200,
					Body: io.NopCloser(strings.NewReader(`[
						{"id":"f1","slug":"fn-active","status":"ACTIVE","version":1,"updated_at":1700000000000},
						{"id":"f2","slug":"fn-deploying","status":"DEPLOYING","version":2,"updated_at":1700000000000},
						{"id":"f3","slug":"fn-removing","status":"REMOVING","version":3,"updated_at":1700000000000},
						{"id":"f4","slug":"fn-other","status":"THROTTLED","version":4,"updated_at":1700000000000}
					]`)),
				}, nil
			}
			return &http.Response{StatusCode: 404, Body: io.NopCloser(strings.NewReader(""))}, nil
		}),
	}

	p := Plugin{}
	evs, err := p.CheckStatus(context.Background(), map[string]any{
		"access_token": "sbp_tok",
		"targets": []any{
			map[string]any{"product": "r-empty", "project_ref": "   "},
			map[string]any{"product": "r-fns", "project_ref": "projfn", "resource": "functions"},
		},
	})
	if err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if len(evs) != 5 {
		t.Fatalf("expected 5 events, got %d: %+v", len(evs), evs)
	}
	if evs[0].ExternalID != "supabase-error:r-empty" || evs[0].Status != core.StatusFailed || evs[0].Message != "project_ref is required" || evs[0].Timestamp.IsZero() {
		t.Fatalf("unexpected empty ref event: %+v", evs[0])
	}
	if evs[1].Status != core.StatusSuccess || evs[1].Progress != 100 {
		t.Fatalf("unexpected ACTIVE function event: %+v", evs[1])
	}
	if evs[2].Status != core.StatusInProgress || evs[2].Progress != 55 {
		t.Fatalf("unexpected DEPLOYING function event: %+v", evs[2])
	}
	if evs[3].Status != core.StatusInProgress || evs[3].Progress != 55 {
		t.Fatalf("unexpected REMOVING function event: %+v", evs[3])
	}
	if evs[4].Status != core.StatusFailed || evs[4].Progress != 100 {
		t.Fatalf("unexpected fallback function event: %+v", evs[4])
	}
}
