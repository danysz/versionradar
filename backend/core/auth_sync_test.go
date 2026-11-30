package core_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/apis"
	pbcore "github.com/pocketbase/pocketbase/core"
	"github.com/pocketbase/pocketbase/tests"
	"github.com/pocketbase/pocketbase/tools/router"

	"github.com/danysz/versionradar/backend/core"
	_ "github.com/danysz/versionradar/backend/pb_migrations"
	"github.com/danysz/versionradar/backend/strategies"
)

func newAuthTestApp(t *testing.T) (*tests.TestApp, http.Handler) {
	t.Helper()

	app, err := tests.NewTestApp(t.TempDir())
	if err != nil {
		t.Fatalf("failed to create test app: %v", err)
	}
	t.Cleanup(app.Cleanup)

	cipher, err := core.NewCipher(base64.StdEncoding.EncodeToString([]byte(strings.Repeat("k", 32))))
	if err != nil {
		t.Fatalf("failed to create cipher: %v", err)
	}

	svc := &core.Service{
		App:        app,
		Cipher:     cipher,
		Registry:   core.NewRegistry(),
		Sources:    core.NewSourceRegistry(),
		Strategies: core.NewStrategyRegistry(),
		Notifiers:  core.NewNotifierRegistry(),
	}
	svc.Bind(app)

	pbRouter, err := apis.NewRouter(app)
	if err != nil {
		t.Fatalf("failed to create router: %v", err)
	}

	var handler http.Handler
	serveEvent := &pbcore.ServeEvent{App: app, Router: pbRouter}
	if err := app.OnServe().Trigger(serveEvent, func(e *pbcore.ServeEvent) error {
		var buildErr error
		handler, buildErr = e.Router.BuildMux()
		return buildErr
	}); err != nil {
		t.Fatalf("OnServe failed: %v", err)
	}

	return app, handler
}

func authWithPassword(t *testing.T, handler http.Handler, email, password string) (int, string, string) {
	t.Helper()

	body, err := json.Marshal(map[string]string{
		"identity": email,
		"password": password,
	})
	if err != nil {
		t.Fatalf("failed to marshal login payload: %v", err)
	}

	req := httptest.NewRequest(http.MethodPost, "/api/collections/users/auth-with-password", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	var resp struct {
		Token string `json:"token"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &resp)
	return rec.Code, resp.Token, rec.Body.String()
}

func TestSuperuserSyncToUsersAndPasswordAuth(t *testing.T) {
	// Ensure password auth works by default without VR_DEV_PASSWORD_AUTH or Google OAuth env vars.
	t.Setenv("VR_DEV_PASSWORD_AUTH", "")
	t.Setenv("VR_GOOGLE_CLIENT_ID", "")
	t.Setenv("VR_GOOGLE_CLIENT_SECRET", "")

	app, handler := newAuthTestApp(t)

	usersCol, err := app.FindCollectionByNameOrId("users")
	if err != nil {
		t.Fatalf("failed to find users collection: %v", err)
	}
	if !usersCol.PasswordAuth.Enabled {
		t.Fatal("expected users PasswordAuth.Enabled to be true by default")
	}
	if usersCol.CreateRule == nil || *usersCol.CreateRule != "" {
		t.Fatalf("expected users CreateRule to be empty string pointer for local signup, got %v", usersCol.CreateRule)
	}

	superCol, err := app.FindCollectionByNameOrId(pbcore.CollectionNameSuperusers)
	if err != nil {
		t.Fatalf("failed to find superusers collection: %v", err)
	}

	email := "admin@versionradar.local"
	pass1 := "super-secret-password-1"
	super := pbcore.NewRecord(superCol)
	super.SetEmail(email)
	super.SetPassword(pass1)
	if err := app.Save(super); err != nil {
		t.Fatalf("failed to save superuser: %v", err)
	}

	user, err := app.FindAuthRecordByEmail("users", email)
	if err != nil {
		t.Fatalf("expected synced user record for %s, got error: %v", email, err)
	}
	if !user.Verified() {
		t.Fatal("expected synced user to be verified")
	}
	superHash := super.GetString("password:hash")
	userHash := user.GetString("password:hash")
	if superHash == "" || userHash != superHash {
		t.Fatalf("expected synced user password hash %q to match superuser hash %q", userHash, superHash)
	}
	if !user.ValidatePassword(pass1) {
		t.Fatal("expected synced user ValidatePassword to succeed with initial password")
	}

	status, token, rawBody := authWithPassword(t, handler, email, pass1)
	if status != http.StatusOK || token == "" {
		t.Fatalf("expected HTTP 200 and non-empty token for synced user login, got status=%d token=%q body=%s", status, token, rawBody)
	}

	// Updating the superuser password should sync the new hash into users.
	pass2 := "updated-super-secret-2"
	super.SetPassword(pass2)
	if err := app.Save(super); err != nil {
		t.Fatalf("failed to update superuser password: %v", err)
	}

	oldStatus, _, _ := authWithPassword(t, handler, email, pass1)
	if oldStatus == http.StatusOK {
		t.Fatal("expected old password to fail after superuser password update")
	}
	newStatus, newToken, newBody := authWithPassword(t, handler, email, pass2)
	if newStatus != http.StatusOK || newToken == "" {
		t.Fatalf("expected HTTP 200 and non-empty token after password update, got status=%d token=%q body=%s", newStatus, newToken, newBody)
	}
}

func TestEnsureAdminSyncsToUsers(t *testing.T) {
	email := "envadmin@versionradar.local"
	pass := "env-admin-pass-123"
	t.Setenv("VR_ADMIN_EMAIL", email)
	t.Setenv("VR_ADMIN_PASSWORD", pass)

	app, handler := newAuthTestApp(t)

	super, err := app.FindAuthRecordByEmail(pbcore.CollectionNameSuperusers, email)
	if err != nil {
		t.Fatalf("expected ensureAdmin to create superuser: %v", err)
	}
	user, err := app.FindAuthRecordByEmail("users", email)
	if err != nil {
		t.Fatalf("expected ensureAdmin to sync superuser to users: %v", err)
	}
	if user.GetString("password:hash") != super.GetString("password:hash") {
		t.Fatal("expected synced user password hash to match ensureAdmin superuser")
	}

	status, token, rawBody := authWithPassword(t, handler, email, pass)
	if status != http.StatusOK || token == "" {
		t.Fatalf("expected HTTP 200 and token for ensureAdmin user, got status=%d token=%q body=%s", status, token, rawBody)
	}
}

type stubGHActions struct{ core.Stub }

func (stubGHActions) Name() string    { return "github_actions" }
func (stubGHActions) Version() string { return "1.0.0" }

type stubHTTPProbe struct{ core.Stub }

func (stubHTTPProbe) Name() string    { return "http_probe" }
func (stubHTTPProbe) Version() string { return "1.0.0" }

type stubGitHubSource struct{ core.SourceStub }

func (stubGitHubSource) Name() string          { return "github" }
func (stubGitHubSource) Version() string       { return "1.0.0" }
func (stubGitHubSource) ConfigFields() []core.Field { return nil }
func (stubGitHubSource) TargetFields() []core.Field { return nil }
func (stubGitHubSource) OpenRepo(context.Context, map[string]any, map[string]any) (core.RepoClient, error) {
	return nil, nil
}

func TestAutoSeedDefaultVersionRadar(t *testing.T) {
	app, err := tests.NewTestApp(t.TempDir())
	if err != nil {
		t.Fatalf("failed to create test app: %v", err)
	}
	defer app.Cleanup()

	cipher, err := core.NewCipher(base64.StdEncoding.EncodeToString([]byte(strings.Repeat("k", 32))))
	if err != nil {
		t.Fatalf("failed to create cipher: %v", err)
	}

	svc := &core.Service{
		App:        app,
		Cipher:     cipher,
		Registry:   core.NewRegistry(stubGHActions{}, stubHTTPProbe{}),
		Sources:    core.NewSourceRegistry(stubGitHubSource{}),
		Strategies: core.NewStrategyRegistry(strategies.All()...),
		Notifiers:  core.NewNotifierRegistry(),
	}
	svc.Bind(app)

	assertSeeded := func(t *testing.T, userID string) {
		t.Helper()
		products, err := app.FindAllRecords("products", dbx.HashExp{"user": userID})
		if err != nil {
			t.Fatalf("failed to query products: %v", err)
		}
		if len(products) != 3 {
			t.Fatalf("expected 3 seeded products, got %d", len(products))
		}
		byName := map[string]*pbcore.Record{}
		for _, p := range products {
			byName[p.GetString("name")] = p
		}

		p := byName["VersionRadar"]
		if p == nil ||
			p.GetString("description") != "Self-tracking radar for VersionRadar releases and CI workflow" ||
			p.GetString("plugin_name") != "github_actions" ||
			p.GetString("target") != `{"repo":"danysz/versionradar"}` ||
			p.GetString("source_plugin") != "github" ||
			p.GetString("source_target") != `{"repo":"danysz/versionradar"}` ||
			p.GetString("version_strategy") != "git_branch_commit" ||
			p.GetString("version_config") != `{"branch":"main"}` {
			t.Fatalf("unexpected seeded VersionRadar product: %v", p)
		}

		w := byName["VersionRadar Website"]
		if w == nil ||
			w.GetString("plugin_name") != "http_probe" ||
			w.GetString("target") != `{"url":"https://versionradar.app","regex":"nav-version-badge\">([^<]+)<"}` ||
			w.GetString("source_plugin") != "github" ||
			w.GetString("source_target") != `{"repo":"danysz/versionradar"}` ||
			w.GetString("version_strategy") != "git_file" ||
			w.GetString("version_config") != `{"branch":"main","file_path":"website/index.html","regex":"nav-version-badge\">([^<]+)<"}` {
			t.Fatalf("unexpected seeded VersionRadar Website product: %v", w)
		}

		pro := byName["VersionRadar Pro"]
		if pro == nil ||
			pro.GetString("plugin_name") != "http_probe" ||
			pro.GetString("target") != `{"url":"http://127.0.0.1:18899/api/v1/version","json_path":"version","commit_path":"commit"}` ||
			pro.GetString("source_plugin") != "github" ||
			pro.GetString("source_target") != `{"repo":"danysz/versionradar"}` ||
			pro.GetString("version_strategy") != "git_tag" ||
			pro.GetString("version_config") != `{"tag_prefix":"v"}` {
			t.Fatalf("unexpected seeded VersionRadar Pro product: %v", pro)
		}

		for _, pluginName := range []string{"github_actions", "http_probe"} {
			up, err := app.FindFirstRecordByFilter("user_plugins", "user = {:u} && plugin_name = {:n}",
				map[string]any{"u": userID, "n": pluginName})
			if err != nil {
				t.Fatalf("expected seeded user_plugins record for %s: %v", pluginName, err)
			}
			if !up.GetBool("is_enabled") {
				t.Fatalf("expected seeded %s user_plugin to be enabled", pluginName)
			}
			plain, err := cipher.Decrypt(up.GetString("config_json"))
			if err != nil || plain != "{}" {
				t.Fatalf("expected decrypted %s config_json to be \"{}\", got %q (err=%v)", pluginName, plain, err)
			}
		}
	}

	// 1. Superuser creation syncs to users and auto-seeds VersionRadar radar.
	superCol, err := app.FindCollectionByNameOrId(pbcore.CollectionNameSuperusers)
	if err != nil {
		t.Fatalf("failed to find superusers collection: %v", err)
	}
	super := pbcore.NewRecord(superCol)
	super.SetEmail("seed-admin@versionradar.local")
	super.SetPassword("super-secret-password-1")
	if err := app.Save(super); err != nil {
		t.Fatalf("failed to save superuser: %v", err)
	}

	adminUser, err := app.FindAuthRecordByEmail("users", "seed-admin@versionradar.local")
	if err != nil {
		t.Fatalf("expected synced user for superuser: %v", err)
	}
	assertSeeded(t, adminUser.Id)

	// Updating superuser does not duplicate the seeded product.
	super.SetPassword("super-secret-password-2")
	if err := app.Save(super); err != nil {
		t.Fatalf("failed to update superuser: %v", err)
	}
	assertSeeded(t, adminUser.Id)

	// 2. Direct user creation (e.g. signup) also auto-seeds when the user has 0 products.
	usersCol, err := app.FindCollectionByNameOrId("users")
	if err != nil {
		t.Fatalf("failed to find users collection: %v", err)
	}
	regular := pbcore.NewRecord(usersCol)
	regular.SetEmail("signup@versionradar.local")
	regular.SetPassword("signup-password-123")
	if err := app.Save(regular); err != nil {
		t.Fatalf("failed to save regular user: %v", err)
	}
	assertSeeded(t, regular.Id)
}

type stubProProvider struct{ core.Stub }

func (stubProProvider) Name() string    { return "gcp_cloudrun" }
func (stubProProvider) Version() string { return "1.0.0" }
func (stubProProvider) Tier() string    { return core.TierPro }

type allowAllEntitlements struct{}

func (allowAllEntitlements) Edition() string                                { return core.TierPro }
func (allowAllEntitlements) CanUsePlugin(*pbcore.Record, string, string) bool { return true }
func (allowAllEntitlements) CanAutoConnectWebhook(*pbcore.Record) bool        { return true }
func (allowAllEntitlements) MaxRadars(*pbcore.Record) int                     { return 0 }

func TestValidateRadarProEntitlement(t *testing.T) {
	newService := func(t *testing.T, ent core.EntitlementChecker) (*tests.TestApp, *pbcore.Record) {
		t.Helper()
		app, err := tests.NewTestApp(t.TempDir())
		if err != nil {
			t.Fatalf("failed to create test app: %v", err)
		}
		t.Cleanup(app.Cleanup)

		cipher, err := core.NewCipher(base64.StdEncoding.EncodeToString([]byte(strings.Repeat("k", 32))))
		if err != nil {
			t.Fatalf("failed to create cipher: %v", err)
		}

		svc := &core.Service{
			App:          app,
			Cipher:       cipher,
			Registry:     core.NewRegistry(stubHTTPProbe{}, stubProProvider{}),
			Sources:      core.NewSourceRegistry(),
			Strategies:   core.NewStrategyRegistry(),
			Notifiers:    core.NewNotifierRegistry(),
			Entitlements: ent,
		}
		svc.Bind(app)

		usersCol, err := app.FindCollectionByNameOrId("users")
		if err != nil {
			t.Fatalf("failed to find users collection: %v", err)
		}
		u := pbcore.NewRecord(usersCol)
		u.SetEmail("radar-entitlement@versionradar.local")
		u.SetPassword("password123456")
		if err := app.Save(u); err != nil {
			t.Fatalf("failed to save user: %v", err)
		}
		return app, u
	}

	t.Run("Community blocks creating or updating radar with Pro provider", func(t *testing.T) {
		app, user := newService(t, nil)
		prodCol, err := app.FindCollectionByNameOrId("products")
		if err != nil {
			t.Fatalf("failed to find products collection: %v", err)
		}

		proRadar := pbcore.NewRecord(prodCol)
		proRadar.Set("user", user.Id)
		proRadar.Set("name", "Cloud Run App")
		proRadar.Set("plugin_name", "gcp_cloudrun")
		err = app.Save(proRadar)
		if err == nil {
			t.Fatal("expected error saving radar with Pro provider in Community mode")
		}
		var apiErr *router.ApiError
		if !errors.As(err, &apiErr) || apiErr.Status != http.StatusForbidden {
			t.Fatalf("expected 403 ApiError, got %v", err)
		}

		commRadar := pbcore.NewRecord(prodCol)
		commRadar.Set("user", user.Id)
		commRadar.Set("name", "HTTP Probe App")
		commRadar.Set("plugin_name", "http_probe")
		if err := app.Save(commRadar); err != nil {
			t.Fatalf("expected community provider radar to save, got %v", err)
		}

		commRadar.Set("plugin_name", "gcp_cloudrun")
		err = app.Save(commRadar)
		if err == nil {
			t.Fatal("expected error updating radar to Pro provider in Community mode")
		}
		if !errors.As(err, &apiErr) || apiErr.Status != http.StatusForbidden {
			t.Fatalf("expected 403 ApiError on update, got %v", err)
		}
	})

	t.Run("Entitled user can create and update radar with Pro provider", func(t *testing.T) {
		app, user := newService(t, allowAllEntitlements{})
		prodCol, err := app.FindCollectionByNameOrId("products")
		if err != nil {
			t.Fatalf("failed to find products collection: %v", err)
		}

		proRadar := pbcore.NewRecord(prodCol)
		proRadar.Set("user", user.Id)
		proRadar.Set("name", "Cloud Run App")
		proRadar.Set("plugin_name", "gcp_cloudrun")
		if err := app.Save(proRadar); err != nil {
			t.Fatalf("expected entitled user to save Pro provider radar, got %v", err)
		}

		proRadar.Set("name", "Cloud Run App Updated")
		if err := app.Save(proRadar); err != nil {
			t.Fatalf("expected entitled user to update Pro provider radar, got %v", err)
		}
	})
}
