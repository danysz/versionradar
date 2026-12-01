package appstore

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/danysz/versionradar/backend/core"
)

func TestVerifyAndParse(t *testing.T) {
	body := []byte(`{"data":{"type":"x","attributes":{"newValue":"REJECTED","appVersionId":"v1"}}}`)
	m := hmac.New(sha256.New, []byte("s"))
	m.Write(body)
	r := httptest.NewRequest("POST", "/", nil)
	if (Plugin{}).VerifyWebhook(r, body, "s") == nil {
		t.Fatal("unsigned accepted")
	}
	r.Header.Set("X-Apple-Signature", "hmacsha256="+hex.EncodeToString(m.Sum(nil)))
	if err := (Plugin{}).VerifyWebhook(r, body, "s"); err != nil {
		t.Fatal(err)
	}
	if ev, _ := (Plugin{}).ParseWebhook(body, nil); ev.Status != "failed" || ev.Version != "v1" {
		t.Fatalf("%+v", ev)
	}
}

func TestTokenSignature(t *testing.T) {
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	der, _ := x509.MarshalPKCS8PrivateKey(key)
	tok, err := token("iss", "kid", string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})))
	if err != nil {
		t.Fatal(err)
	}
	parts := strings.Split(tok, ".")
	sig, _ := base64.RawURLEncoding.DecodeString(parts[2])
	sum := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if len(sig) != 64 || !ecdsa.Verify(&key.PublicKey, sum[:], new(big.Int).SetBytes(sig[:32]), new(big.Int).SetBytes(sig[32:])) {
		t.Fatal("bad JWT signature")
	}
}

func testPrivateKeyPEM(t *testing.T) string {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))
}

func withMockBaseURL(t *testing.T, url string) {
	t.Helper()
	prev := baseURL
	baseURL = url
	t.Cleanup(func() { baseURL = prev })
}

func TestCheckStatusNumericSortAndStates(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/apps/6441234567/appStoreVersions" || r.URL.Query().Get("limit") != "50" {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": []map[string]any{
				{"id": "v1", "attributes": map[string]any{"versionString": "1.0.0", "appStoreState": "READY_FOR_SALE", "createdDate": "2026-01-01T10:00:00Z"}},
				{"id": "v2", "attributes": map[string]any{"versionString": "1.0.1", "appStoreState": "READY_FOR_REVIEW", "createdDate": "2026-01-02T10:00:00Z"}},
				{"id": "v3", "attributes": map[string]any{"versionString": "1.0.2", "appStoreState": "ACCEPTED", "createdDate": "2026-01-03T10:00:00Z"}},
				{"id": "v4", "attributes": map[string]any{"versionString": "1.0.3", "appStoreState": "DEVELOPER_REMOVED_FROM_SALE", "createdDate": "2026-01-04T10:00:00Z"}},
				{"id": "v5", "attributes": map[string]any{"versionString": "1.0.4", "appStoreState": "IN_REVIEW", "createdDate": "2026-01-05T10:00:00Z"}},
				{"id": "v6", "attributes": map[string]any{"versionString": "1.0.5", "appStoreState": "WAITING_FOR_REVIEW", "createdDate": "2026-01-06T10:00:00Z"}},
			},
		})
	}))
	defer srv.Close()
	withMockBaseURL(t, srv.URL)

	cfg := map[string]any{
		"issuer_id":   "iss",
		"key_id":      "kid",
		"private_key": testPrivateKeyPEM(t),
		"targets": []any{
			map[string]any{"product": "prod-1", "app_id": "6441234567"},
		},
	}
	evs, err := (Plugin{}).CheckStatus(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	if len(evs) != 5 {
		t.Fatalf("expected 5 newest versions, got %d: %+v", len(evs), evs)
	}
	if evs[0].Version != "1.0.5" || evs[0].Status != core.StatusInProgress || evs[0].Stage != "waiting_for_review" || evs[0].Progress != 40 {
		t.Fatalf("unexpected newest event: %+v", evs[0])
	}
	if evs[2].Version != "1.0.3" || evs[2].Status != core.StatusFailed || evs[2].Stage != "removed_from_sale" {
		t.Fatalf("unexpected removed event: %+v", evs[2])
	}
	if evs[3].Version != "1.0.2" || evs[3].Stage != "approved" || evs[3].Progress != 85 {
		t.Fatalf("unexpected accepted event: %+v", evs[3])
	}
	if evs[4].Version != "1.0.1" || evs[4].Stage != "ready_for_review" || evs[4].Progress != 55 {
		t.Fatalf("unexpected ready_for_review event: %+v", evs[4])
	}
}

func TestCheckStatusBundleIDResolution(t *testing.T) {
	var sawLookup, sawVersions bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/apps":
			if r.URL.Query().Get("filter[bundleId]") == "com.example.myapp" && r.URL.Query().Get("limit") == "1" {
				sawLookup = true
				_ = json.NewEncoder(w).Encode(map[string]any{
					"data": []map[string]any{{"id": "99887766"}},
				})
				return
			}
		case "/v1/apps/99887766/appStoreVersions":
			sawVersions = true
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": []map[string]any{
					{"id": "ver-1", "attributes": map[string]any{"versionString": "2.1.0", "appStoreState": "WAITING_FOR_REVIEW", "createdDate": "2026-02-01T12:00:00Z"}},
				},
			})
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()
	withMockBaseURL(t, srv.URL)

	cfg := map[string]any{
		"issuer_id":   "iss",
		"key_id":      "kid",
		"private_key": testPrivateKeyPEM(t),
		"targets": []any{
			map[string]any{"product": "prod-bundle", "app_id": "com.example.myapp"},
		},
	}
	evs, err := (Plugin{}).CheckStatus(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	if !sawLookup || !sawVersions {
		t.Fatalf("expected bundle lookup and versions fetch, got lookup=%v versions=%v", sawLookup, sawVersions)
	}
	if len(evs) != 1 || evs[0].ProductID != "prod-bundle" || evs[0].Version != "2.1.0" || evs[0].Stage != "waiting_for_review" {
		t.Fatalf("unexpected events: %+v", evs)
	}
}

func TestCheckStatusPerAppErrorIsolation(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/apps/111111/appStoreVersions":
			http.NotFound(w, r)
		case "/v1/apps/222222/appStoreVersions":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": []map[string]any{
					{"id": "ver-ok", "attributes": map[string]any{"versionString": "3.0.0", "appStoreState": "WAITING_FOR_REVIEW", "createdDate": "2026-03-01T09:00:00Z"}},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	withMockBaseURL(t, srv.URL)

	cfg := map[string]any{
		"issuer_id":   "iss",
		"key_id":      "kid",
		"private_key": testPrivateKeyPEM(t),
		"targets": []any{
			map[string]any{"product": "prod-bad", "app_id": "111111"},
			map[string]any{"product": "prod-good", "app_id": "222222"},
		},
	}
	evs, err := (Plugin{}).CheckStatus(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	if len(evs) != 2 {
		t.Fatalf("expected 2 events (1 error, 1 success), got %d: %+v", len(evs), evs)
	}
	if evs[0].ProductID != "prod-bad" || evs[0].ExternalID != "appstore-error:111111" || evs[0].Status != core.StatusFailed || evs[0].Stage != "error" {
		t.Fatalf("unexpected error event for target 1: %+v", evs[0])
	}
	if evs[1].ProductID != "prod-good" || evs[1].Status != core.StatusInProgress || evs[1].Stage != "waiting_for_review" || evs[1].Progress != 40 {
		t.Fatalf("unexpected event for target 2: %+v", evs[1])
	}
}
