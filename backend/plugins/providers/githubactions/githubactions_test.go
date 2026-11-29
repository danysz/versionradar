package githubactions

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/danysz/versionradar/backend/core"
)

type rtFunc func(*http.Request) (*http.Response, error)

func (f rtFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestWebhookAndPoll(t *testing.T) {
	p := Plugin{}
	body := []byte(`{"action":"completed","workflow_run":{"id":101,"name":"Deploy","head_branch":"main","head_sha":"abcdef1234567890","status":"completed","conclusion":"success","display_title":"Release v3"}}`)
	mac := hmac.New(sha256.New, []byte("s3c"))
	mac.Write(body)
	r := httptest.NewRequest(http.MethodPost, "/", nil)
	r.Header.Set("X-Hub-Signature-256", "sha256="+hex.EncodeToString(mac.Sum(nil)))
	if err := p.VerifyWebhook(r, body, "s3c"); err != nil {
		t.Fatal(err)
	}
	ev, err := p.ParseWebhook(body, nil)
	if err != nil || ev.Status != core.StatusSuccess || ev.Version != "abcdef1" || ev.ExternalID != "101" {
		t.Fatalf("unexpected webhook: %+v %v", ev, err)
	}

	orig := core.DefaultClient
	defer func() { core.DefaultClient = orig }()
	core.DefaultClient = &http.Client{
		Transport: rtFunc(func(req *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: 200,
				Body:       io.NopCloser(strings.NewReader(`{"workflow_runs":[{"id":202,"name":"CI","head_sha":"112233445566","status":"in_progress"}]}`)),
			}, nil
		}),
	}
	evs, err := p.CheckStatus(context.Background(), map[string]any{
		"token":   "tok",
		"targets": []any{map[string]any{"product": "p1", "repo": "org/app", "workflow": "ci.yml"}},
	})
	if err != nil || len(evs) != 1 || evs[0].Status != core.StatusInProgress || evs[0].Version != "1122334" {
		t.Fatalf("unexpected poll: %+v %v", evs, err)
	}
}

func TestConfigFieldsTokenOptional(t *testing.T) {
	p := Plugin{}
	fields := p.ConfigFields()
	if len(fields) != 1 {
		t.Fatalf("expected 1 config field, got %d", len(fields))
	}
	f := fields[0]
	if f.Key != "token" || !f.Optional || !f.Secret {
		t.Fatalf("unexpected token field: %+v", f)
	}
	wantHelp := "Optional for public repos. Fine-grained PAT with Actions: Read for private repos (add Webhooks: Write for 1-click connect)"
	if f.Help != wantHelp {
		t.Fatalf("unexpected help text: got %q, want %q", f.Help, wantHelp)
	}
}

func TestCheckStatusUnauthenticated(t *testing.T) {
	p := Plugin{}
	orig := core.DefaultClient
	defer func() { core.DefaultClient = orig }()

	var authHeaders []string
	core.DefaultClient = &http.Client{
		Transport: rtFunc(func(req *http.Request) (*http.Response, error) {
			authHeaders = append(authHeaders, req.Header.Get("Authorization"))
			return &http.Response{
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(strings.NewReader(`{"workflow_runs":[{"id":303,"name":"Release","head_sha":"fedcba987654","status":"completed","conclusion":"success"}]}`)),
			}, nil
		}),
	}

	for _, cfg := range []map[string]any{
		{"targets": []any{map[string]any{"product": "p1", "repo": "danysz/versionradar"}}},
		{"token": "", "targets": []any{map[string]any{"product": "p1", "repo": "danysz/versionradar"}}},
	} {
		evs, err := p.CheckStatus(context.Background(), cfg)
		if err != nil || len(evs) != 1 || evs[0].Status != core.StatusSuccess || evs[0].ExternalID != "303" {
			t.Fatalf("unexpected unauthenticated poll result: %+v %v", evs, err)
		}
	}
	for i, h := range authHeaders {
		if h != "" {
			t.Fatalf("request %d unexpectedly sent Authorization header %q", i, h)
		}
	}
}

func TestConnectWebhookRequiresToken(t *testing.T) {
	p := Plugin{}
	orig := core.DefaultClient
	defer func() { core.DefaultClient = orig }()

	called := 0
	var gotAuth string
	core.DefaultClient = &http.Client{
		Transport: rtFunc(func(req *http.Request) (*http.Response, error) {
			called++
			gotAuth = req.Header.Get("Authorization")
			return &http.Response{
				StatusCode: http.StatusCreated,
				Body:       io.NopCloser(strings.NewReader(`{"id":42}`)),
			}, nil
		}),
	}

	target := map[string]any{"repo": "danysz/versionradar"}
	for _, cfg := range []map[string]any{{}, {"token": ""}, {"token": "   "}} {
		id, err := p.ConnectWebhook(context.Background(), cfg, target, "https://example.com/hook", "sec")
		if err == nil || err.Error() != "GitHub token with Webhooks: Write permission is required to auto-connect" {
			t.Fatalf("expected missing token error, got id=%q err=%v", id, err)
		}
	}
	if called != 0 {
		t.Fatalf("expected 0 HTTP requests without token, got %d", called)
	}

	id, err := p.ConnectWebhook(context.Background(), map[string]any{"token": "pat123"}, target, "https://example.com/hook", "sec")
	if err != nil || id != "42" || gotAuth != "Bearer pat123" {
		t.Fatalf("unexpected ConnectWebhook result: id=%q auth=%q err=%v", id, gotAuth, err)
	}
}
