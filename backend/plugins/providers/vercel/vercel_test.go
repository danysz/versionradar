package vercel

import (
	"context"
	"crypto/hmac"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/danysz/versionradar/backend/core"
)

type rtFunc func(*http.Request) (*http.Response, error)

func (f rtFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestVerifyParseAndCheckStatus(t *testing.T) {
	p := Plugin{}
	body := []byte(`{"type":"deployment.succeeded","createdAt":1700000000000,"payload":{"target":"production","deployment":{"id":"dpl_1","meta":{"githubCommitSha":"abcdef1234567890","githubCommitMessage":"Ship v2"}}}}`)
	mac := hmac.New(sha1.New, []byte("sec"))
	mac.Write(body)
	r := httptest.NewRequest(http.MethodPost, "/", nil)
	r.Header.Set("x-vercel-signature", hex.EncodeToString(mac.Sum(nil)))
	if err := p.VerifyWebhook(r, body, "sec"); err != nil {
		t.Fatal(err)
	}
	ev, err := p.ParseWebhook(body, nil)
	if err != nil || ev.Status != core.StatusSuccess || ev.Version != "abcdef1" || ev.CommitSHA != "abcdef1234567890" {
		t.Fatalf("unexpected webhook event: %+v %v", ev, err)
	}

	orig := core.DefaultClient
	defer func() { core.DefaultClient = orig }()
	core.DefaultClient = &http.Client{
		Transport: rtFunc(func(req *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: 200,
				Body:       io.NopCloser(strings.NewReader(`{"deployments":[{"uid":"dpl_2","readyState":"BUILDING","target":"production","created":1700000001000,"meta":{"githubCommitSha":"1234567890ab"}}],"pagination":{}}`)),
			}, nil
		}),
	}
	evs, err := p.CheckStatus(context.Background(), map[string]any{
		"api_token": "tok",
		"targets":   []any{map[string]any{"product": "p1", "project_id": "prj_1"}},
	})
	if err != nil || len(evs) != 1 || evs[0].Status != core.StatusInProgress || evs[0].Version != "1234567" {
		t.Fatalf("unexpected poll events: %+v %v", evs, err)
	}
}

func TestNormalizeProjectID(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"prj_1", "prj_1"},
		{"  my-web-app/ ", "my-web-app"},
		{"https://vercel.com/my-team/my-web-app/deployments", "my-web-app"},
		{"https://www.vercel.com/my-team/my-web-app/", "my-web-app"},
	}
	for _, tc := range cases {
		if got := normalizeProjectID(tc.in); got != tc.want {
			t.Fatalf("normalizeProjectID(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestCheckStatusMissingToken(t *testing.T) {
	p := Plugin{}
	_, err := p.CheckStatus(context.Background(), map[string]any{
		"api_token": "   ",
		"targets":   []any{map[string]any{"product": "p1", "project_id": "prj_1"}},
	})
	if err == nil {
		t.Fatal("expected error for blank api_token")
	}
}

func TestCheckStatusTargetFilterAndErrorIsolation(t *testing.T) {
	orig := core.DefaultClient
	defer func() { core.DefaultClient = orig }()

	var seenTargetQuery string
	core.DefaultClient = &http.Client{
		Transport: rtFunc(func(req *http.Request) (*http.Response, error) {
			q := req.URL.Query()
			if q.Get("projectId") == "missing-proj" {
				return &http.Response{
					StatusCode: 404,
					Body:       io.NopCloser(strings.NewReader(`{"error":{"code":"not_found"}}`)),
				}, nil
			}
			seenTargetQuery = q.Get("target")
			return &http.Response{
				StatusCode: 200,
				Body: io.NopCloser(strings.NewReader(`{"deployments":[
					{"uid":"dpl_prev","readyState":"READY","target":"preview","created":1700000001000,"meta":{"githubCommitSha":"aaaa1111"}},
					{"uid":"dpl_prod","readyState":"READY","target":"production","created":1700000002000,"meta":{"githubCommitSha":"bbbb2222"}}
				]}`)),
			}, nil
		}),
	}

	p := Plugin{}
	evs, err := p.CheckStatus(context.Background(), map[string]any{
		"api_token": "tok",
		"targets": []any{
			map[string]any{"product": "p-err", "project_id": "missing-proj"},
			map[string]any{"product": "p-ok", "project_id": "https://vercel.com/team/my-web-app/deployments", "target": "production"},
		},
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if seenTargetQuery != "production" {
		t.Fatalf("expected target=production query param, got %q", seenTargetQuery)
	}
	if len(evs) != 2 {
		t.Fatalf("expected 2 events (1 error + 1 production), got %d: %+v", len(evs), evs)
	}
	if evs[0].ProductID != "p-err" || evs[0].ExternalID != "vercel-error:missing-proj" || evs[0].Status != core.StatusFailed || evs[0].Stage != "error" || evs[0].Progress != 100 || evs[0].Timestamp.IsZero() {
		t.Fatalf("unexpected error event: %+v", evs[0])
	}
	if evs[1].ProductID != "p-ok" || evs[1].ExternalID != "dpl_prod" || evs[1].Status != core.StatusSuccess || evs[1].Message != "production deployment" {
		t.Fatalf("unexpected production event: %+v", evs[1])
	}
}

func TestConnectWebhookResolvesProjectName(t *testing.T) {
	orig := core.DefaultClient
	defer func() { core.DefaultClient = orig }()

	var gotProjectLookup bool
	var gotWebhookPayload struct {
		URL        string   `json:"url"`
		Events     []string `json:"events"`
		ProjectIDs []string `json:"projectIds"`
	}
	core.DefaultClient = &http.Client{
		Transport: rtFunc(func(req *http.Request) (*http.Response, error) {
			if req.Method == http.MethodGet && req.URL.Path == "/v9/projects/my-web-app" {
				if req.URL.Query().Get("teamId") != "team_1" {
					t.Fatalf("expected teamId=team_1 on project lookup, got %q", req.URL.RawQuery)
				}
				gotProjectLookup = true
				return &http.Response{
					StatusCode: 200,
					Body:       io.NopCloser(strings.NewReader(`{"id":"prj_resolved"}`)),
				}, nil
			}
			if req.Method == http.MethodPost && req.URL.Path == "/v1/webhooks" {
				if err := json.NewDecoder(req.Body).Decode(&gotWebhookPayload); err != nil {
					t.Fatal(err)
				}
				return &http.Response{
					StatusCode: 200,
					Body:       io.NopCloser(strings.NewReader(`{"id":"hook_123"}`)),
				}, nil
			}
			t.Fatalf("unexpected request: %s %s", req.Method, req.URL.String())
			return nil, nil
		}),
	}

	p := Plugin{}
	id, err := p.ConnectWebhook(
		context.Background(),
		map[string]any{"api_token": "tok", "team_id": "team_1"},
		map[string]any{"project_id": "https://vercel.com/my-team/my-web-app/settings"},
		"https://hooks.example.com/vercel",
		"sec",
	)
	if err != nil {
		t.Fatalf("ConnectWebhook failed: %v", err)
	}
	if id != "hook_123" || !gotProjectLookup {
		t.Fatalf("unexpected result id=%q lookup=%v", id, gotProjectLookup)
	}
	if len(gotWebhookPayload.ProjectIDs) != 1 || gotWebhookPayload.ProjectIDs[0] != "prj_resolved" {
		t.Fatalf("expected projectIds [prj_resolved], got %+v", gotWebhookPayload.ProjectIDs)
	}
}
