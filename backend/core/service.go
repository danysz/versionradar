package core

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"flag"
	"io"
	"net/http"
	"os"
	"sync"
	"time"

	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/apis"
	"github.com/pocketbase/pocketbase/core"
	"github.com/pocketbase/pocketbase/tools/types"
)

const (
	APIPrefix   = "/api/v1"
	maxBodySize = 1 << 20
)

type Service struct {
	App                core.App
	Registry           *Registry
	Sources            *SourceRegistry
	Strategies         *StrategyRegistry
	Notifiers          *NotifierRegistry
	Entitlements       EntitlementChecker
	Cipher             *Cipher
	publicURLMu        sync.RWMutex
	PublicURL          string        // optional override (env VR_PUBLIC_URL)
	SourcePollInterval time.Duration // cooldown between source checks for radars without webhooks (default 25s)
}

func (s *Service) GetPublicURL() string {
	s.publicURLMu.RLock()
	defer s.publicURLMu.RUnlock()
	return s.PublicURL
}

func (s *Service) SetPublicURL(url string) {
	s.publicURLMu.Lock()
	defer s.publicURLMu.Unlock()
	s.PublicURL = url
}

func (s *Service) entitlements() EntitlementChecker {
	if s.Entitlements != nil {
		return s.Entitlements
	}
	return CommunityEntitlements{}
}

// Bind registers the v1 routes and the products / user_plugins lifecycle hooks.
func (s *Service) Bind(app core.App) {
	app.OnServe().BindFunc(func(se *core.ServeEvent) error {
		if err := s.ensureAdmin(); err != nil {
			return err
		}
		if err := s.ensureAuth(); err != nil {
			return err
		}
		g := se.Router.Group(APIPrefix)
		g.GET("/plugins", s.listPlugins)
		g.POST("/webhooks/{userId}/{pluginName}", s.handleWebhook)
		// Credentials go through here, not the records API: config_json is a hidden field and PocketBase
		// refuses client writes to hidden fields.
		g.POST("/plugins/{pluginName}/config", s.saveConfig).Bind(apis.RequireAuth("users"))
		// Manual poll for both deployment providers and Git version sources.
		g.POST("/sync", func(e *core.RequestEvent) error {
			n, srcN, problems, err := s.SyncUser(e.Auth.Id)
			if err != nil {
				return err
			}
			return e.JSON(http.StatusOK, map[string]any{
				"events":   n,
				"sources":  srcN,
				"problems": problems,
			})
		}).Bind(apis.RequireAuth("users"))
		// Webhook automation endpoints (one-click connect + fallback CLI script plans).
		g.GET("/webhooks/plans", s.webhookPlans).Bind(apis.RequireAuth("users"))
		g.POST("/webhooks/connect-all", s.connectAllWebhooks).Bind(apis.RequireAuth("users"))
		g.POST("/radars/{radarId}/webhook/connect", s.connectRadarWebhook).Bind(apis.RequireAuth("users"))
		return se.Next()
	})

	// Fixed 5-minute poll for providers and Git sources.
	app.Cron().MustAdd("vr-poll", "*/5 * * * *", s.SyncAll)

	// Adaptive active build watcher + immediate startup sync once serving starts.
	app.OnServe().BindFunc(func(se *core.ServeEvent) error {
		if flag.Lookup("test.v") == nil {
			go s.StartAdaptiveWatcher(nil, 10*time.Second)
			go func() {
				time.Sleep(500 * time.Millisecond)
				s.SyncAll()
			}()
		}
		return se.Next()
	})

	// A product is a "radar" when plugin_name is set: it follows the provider resource described by target,
	// and optionally checks the latest expected version from a Git source + VersionStrategy plugin.
	validateRadar := func(e *core.RecordEvent) error {
		if n := e.Record.GetString("plugin_name"); n != "" {
			p, ok := s.Registry.Get(n)
			if !ok {
				return apis.NewBadRequestError("unknown plugin", nil)
			}
			var user *core.Record
			if uid := e.Record.GetString("user"); uid != "" {
				user, _ = s.App.FindRecordById("users", uid)
			}
			if !s.entitlements().CanUsePlugin(user, n, PluginTier(p)) {
				return apis.NewForbiddenError("This provider requires VersionRadar Pro", nil)
			}
		}
		if t := e.Record.GetString("target"); t != "" {
			var m map[string]any
			if json.Unmarshal([]byte(t), &m) != nil {
				return apis.NewBadRequestError("target must be a JSON object", nil)
			}
		}
		if sp := e.Record.GetString("source_plugin"); sp != "" {
			if _, ok := s.Sources.Get(sp); !ok {
				return apis.NewBadRequestError("unknown source plugin", nil)
			}
		}
		if st := e.Record.GetString("source_target"); st != "" {
			var m map[string]any
			if json.Unmarshal([]byte(st), &m) != nil {
				return apis.NewBadRequestError("source_target must be a JSON object", nil)
			}
		}
		if vs := e.Record.GetString("version_strategy"); vs != "" {
			if _, ok := s.Strategies.Get(vs); !ok {
				return apis.NewBadRequestError("unknown version strategy", nil)
			}
		}
		if vc := e.Record.GetString("version_config"); vc != "" {
			var m map[string]any
			if json.Unmarshal([]byte(vc), &m) != nil {
				return apis.NewBadRequestError("version_config must be a JSON object", nil)
			}
		}
		return e.Next()
	}
	app.OnRecordCreate("products").BindFunc(validateRadar)
	app.OnRecordUpdate("products").BindFunc(validateRadar)

	app.OnRecordCreate("user_plugins").BindFunc(func(e *core.RecordEvent) error {
		name := e.Record.GetString("plugin_name")
		ver, ok := s.pluginVersion(name)
		if !ok {
			return apis.NewBadRequestError("unknown plugin", nil)
		}
		if e.Record.GetString("webhook_secret") == "" {
			b := make([]byte, 24)
			rand.Read(b)
			e.Record.Set("webhook_secret", hex.EncodeToString(b))
		}
		e.Record.Set("plugin_version", ver)
		return s.encryptConfig(e.Record, e.Next)
	})
	app.OnRecordUpdate("user_plugins").BindFunc(func(e *core.RecordEvent) error {
		return s.encryptConfig(e.Record, e.Next)
	})

	app.OnRecordAfterCreateSuccess("users").BindFunc(func(e *core.RecordEvent) error {
		s.seedDefaultRadar(e.Record)
		return e.Next()
	})

	app.OnRecordAfterCreateSuccess(core.CollectionNameSuperusers).BindFunc(func(e *core.RecordEvent) error {
		s.syncSuperuserToUser(e.Record)
		return e.Next()
	})
	app.OnRecordAfterUpdateSuccess(core.CollectionNameSuperusers).BindFunc(func(e *core.RecordEvent) error {
		s.syncSuperuserToUser(e.Record)
		return e.Next()
	})
}

func (s *Service) pluginVersion(name string) (string, bool) {
	if p, ok := s.Registry.Get(name); ok {
		return p.Version(), true
	}
	if sp, ok := s.Sources.Get(name); ok {
		return sp.Version(), true
	}
	if np, ok := s.Notifiers.Get(name); ok {
		return np.Version(), true
	}
	return "", false
}

func (s *Service) pluginConfigFields(name string) ([]Field, string, bool) {
	if p, ok := s.Registry.Get(name); ok {
		return p.ConfigFields(), PluginTier(p), true
	}
	if sp, ok := s.Sources.Get(name); ok {
		return sp.ConfigFields(), PluginTier(sp), true
	}
	if np, ok := s.Notifiers.Get(name); ok {
		return np.ConfigFields(), PluginTier(np), true
	}
	return nil, "", false
}

// encryptConfig encrypts plaintext config_json before it reaches SQLite.
func (s *Service) encryptConfig(r *core.Record, next func() error) error {
	if v := r.GetString("config_json"); v != "" && !IsEncrypted(v) {
		if !json.Valid([]byte(v)) {
			return apis.NewBadRequestError("config_json must be valid JSON", nil)
		}
		enc, err := s.Cipher.Encrypt(v)
		if err != nil {
			return err
		}
		r.Set("config_json", enc)
	}
	return next()
}

func (s *Service) listPlugins(e *core.RequestEvent) error {
	type item struct {
		Name               string  `json:"name"`
		Kind               string  `json:"kind"`
		Tier               string  `json:"tier"`
		Locked             bool    `json:"locked,omitempty"`
		Version            string  `json:"version"`
		ConfigFields       []Field `json:"config_fields"`
		TargetFields       []Field `json:"target_fields,omitempty"`
		WebhookSupported   bool    `json:"webhook_supported"`
		WebhookAutomatable bool    `json:"webhook_automatable"`
		InstalledVersion   string  `json:"installed_version,omitempty"`
		Enabled            *bool   `json:"enabled,omitempty"`
	}
	type strategyItem struct {
		Name         string  `json:"name"`
		Tier         string  `json:"tier"`
		Label        string  `json:"label"`
		Description  string  `json:"description"`
		ConfigFields []Field `json:"config_fields"`
	}

	ent := s.entitlements()
	attachUserState := func(it *item) {
		it.Locked = !ent.CanUsePlugin(e.Auth, it.Name, it.Tier)
		if e.Auth == nil {
			return
		}
		if r, err := s.App.FindFirstRecordByFilter("user_plugins",
			"user = {:u} && plugin_name = {:n}", map[string]any{"u": e.Auth.Id, "n": it.Name}); err == nil {
			en := r.GetBool("is_enabled")
			it.InstalledVersion, it.Enabled = r.GetString("plugin_version"), &en
		}
	}

	items := []item{}
	for _, p := range s.Registry.List() {
		it := item{
			Name:         p.Name(),
			Kind:         "provider",
			Tier:         PluginTier(p),
			Version:      p.Version(),
			ConfigFields: p.ConfigFields(),
			TargetFields: p.TargetFields(),
		}
		if wa, ok := p.(WebhookAutomator); ok {
			plan := wa.WebhookPlan("", "", nil)
			it.WebhookSupported = plan.Supported
			it.WebhookAutomatable = plan.Automatable
		}
		attachUserState(&it)
		items = append(items, it)
	}

	sources := []item{}
	for _, sp := range s.Sources.List() {
		it := item{
			Name:         sp.Name(),
			Kind:         "source",
			Tier:         PluginTier(sp),
			Version:      sp.Version(),
			ConfigFields: sp.ConfigFields(),
			TargetFields: sp.TargetFields(),
		}
		if wa, ok := sp.(WebhookAutomator); ok {
			plan := wa.WebhookPlan("", "", nil)
			it.WebhookSupported = plan.Supported
			it.WebhookAutomatable = plan.Automatable
		}
		attachUserState(&it)
		sources = append(sources, it)
	}

	notifiers := []item{}
	for _, np := range s.Notifiers.List() {
		it := item{
			Name:         np.Name(),
			Kind:         "notifier",
			Tier:         PluginTier(np),
			Version:      np.Version(),
			ConfigFields: np.ConfigFields(),
		}
		attachUserState(&it)
		notifiers = append(notifiers, it)
	}

	strats := []strategyItem{}
	for _, st := range s.Strategies.List() {
		strats = append(strats, strategyItem{
			Name:         st.Name(),
			Tier:         PluginTier(st),
			Label:        st.Label(),
			Description:  st.Description(),
			ConfigFields: st.ConfigFields(),
		})
	}

	return e.JSON(http.StatusOK, map[string]any{
		"api_version":        "v1",
		"edition":            ent.Edition(),
		"plugins":            items,
		"sources":            sources,
		"notifiers":          notifiers,
		"version_strategies": strats,
	})
}

// handleWebhook: POST /api/v1/webhooks/{userId}/{pluginName}?product={productId}
// Handles both deployment provider webhooks and Git source (GitHub/GitLab) push/tag webhooks.
func (s *Service) handleWebhook(e *core.RequestEvent) error {
	notFound := apis.NewNotFoundError("", nil) // same answer for every miss, no enumeration
	pluginName := e.Request.PathValue("pluginName")
	userID := e.Request.PathValue("userId")

	if sp, ok := s.Sources.Get(pluginName); ok {
		return s.handleSourceWebhook(e, sp, userID)
	}

	p, ok := s.Registry.Get(pluginName)
	if !ok {
		return notFound
	}
	up, err := s.App.FindFirstRecordByFilter("user_plugins",
		"user = {:u} && plugin_name = {:n} && is_enabled = true",
		map[string]any{"u": userID, "n": p.Name()})
	if err != nil {
		return notFound
	}
	body, err := io.ReadAll(http.MaxBytesReader(e.Response, e.Request.Body, maxBodySize))
	if err != nil {
		return apis.NewBadRequestError("body too large", nil)
	}
	if err := p.VerifyWebhook(e.Request, body, up.GetString("webhook_secret")); err != nil {
		return apis.NewUnauthorizedError("invalid webhook credentials", nil)
	}
	product, err := s.App.FindFirstRecordByFilter("products", "(id = {:p} || name = {:p}) && user = {:u}",
		map[string]any{"p": e.Request.URL.Query().Get("product"), "u": up.GetString("user")})
	if err != nil {
		return apis.NewBadRequestError("unknown product", nil)
	}
	cfg := s.decryptPluginConfig(up)
	ev, err := p.ParseWebhook(body, cfg)
	if err != nil {
		return apis.NewBadRequestError("unparseable payload: "+err.Error(), nil)
	}
	if err := s.Dispatch(product.Id, ev); err != nil {
		return err
	}
	if !product.GetBool("webhook_connected") {
		product.Set("webhook_connected", true)
		_ = s.App.Save(product)
	}
	return e.JSON(http.StatusAccepted, map[string]string{"status": "accepted"})
}

func (s *Service) handleSourceWebhook(e *core.RequestEvent, sp SourcePlugin, userID string) error {
	notFound := apis.NewNotFoundError("", nil)
	up, err := s.App.FindFirstRecordByFilter("user_plugins",
		"user = {:u} && plugin_name = {:n}",
		map[string]any{"u": userID, "n": sp.Name()})
	if err != nil {
		return notFound
	}
	body, err := io.ReadAll(http.MaxBytesReader(e.Response, e.Request.Body, maxBodySize))
	if err != nil {
		return apis.NewBadRequestError("body too large", nil)
	}
	if err := sp.VerifyWebhook(e.Request, body, up.GetString("webhook_secret")); err != nil {
		return apis.NewUnauthorizedError("invalid webhook credentials", nil)
	}
	if _, _, err := sp.ParsePushWebhook(body); err != nil {
		return apis.NewBadRequestError("unparseable payload: "+err.Error(), nil)
	}

	var radars []*core.Record
	if pid := e.Request.URL.Query().Get("product"); pid != "" {
		if prod, perr := s.App.FindFirstRecordByFilter("products", "(id = {:p} || name = {:p}) && user = {:u}",
			map[string]any{"p": pid, "u": userID}); perr == nil {
			radars = append(radars, prod)
		}
	} else {
		radars, _ = s.App.FindAllRecords("products", dbx.HashExp{"user": userID, "source_plugin": sp.Name()})
	}
	updated := 0
	for _, r := range radars {
		if err := s.SyncRadarSource(r); err == nil {
			updated++
		}
	}
	return e.JSON(http.StatusAccepted, map[string]any{"status": "accepted", "radars_updated": updated})
}

func (s *Service) decryptPluginConfig(up *core.Record) map[string]any {
	cfg := map[string]any{}
	if up == nil {
		return cfg
	}
	if v := up.GetString("config_json"); v != "" {
		if plain, err := s.Cipher.Decrypt(v); err == nil {
			_ = json.Unmarshal([]byte(plain), &cfg)
		}
	}
	return cfg
}

// Dispatch saves the event as a deployment (updating the existing row when ExternalID matches),
// pushes realtime updates via PocketBase, and fires enabled NotifierPlugins on status transitions.
func (s *Service) Dispatch(productID string, ev *DeploymentEvent) error {
	col, err := s.App.FindCollectionByNameOrId("deployments")
	if err != nil {
		return err
	}
	var r *core.Record
	prevStatus := ""
	if ev.ExternalID != "" {
		r, _ = s.App.FindFirstRecordByFilter("deployments", "product = {:p} && platform = {:pl} && external_id = {:e}",
			map[string]any{"p": productID, "pl": ev.Platform, "e": ev.ExternalID})
	}
	if r == nil {
		r = core.NewRecord(col)
		r.Set("product", productID)
		r.Set("platform", ev.Platform)
		r.Set("external_id", ev.ExternalID)
		r.Set("timestamp", types.NowDateTime())
	} else {
		prevStatus = r.GetString("status")
		r.Set("timestamp", types.NowDateTime())
	}
	if !ev.Timestamp.IsZero() {
		dt, _ := types.ParseDateTime(ev.Timestamp)
		r.Set("timestamp", dt)
	}
	r.Set("status", ev.Status)
	if ev.Version != "" {
		r.Set("version", ev.Version)
	}
	if ev.CommitSHA != "" {
		r.Set("commit_sha", ev.CommitSHA)
	}
	if ev.Stage != "" {
		r.Set("stage", ev.Stage)
	}
	if ev.Progress > 0 {
		p := ev.Progress
		if p > 100 {
			p = 100
		}
		r.Set("progress", p)
	} else if ev.Status == StatusSuccess || ev.Status == StatusFailed {
		r.Set("progress", 100)
	}
	r.Set("message", ev.Message)
	if err := s.App.Save(r); err != nil {
		return err
	}

	// Notify on new status transitions only (avoid spamming on repeated polls of the same state).
	if prevStatus != ev.Status && s.Notifiers != nil && len(s.Notifiers.List()) > 0 {
		if prod, perr := s.App.FindRecordById("products", productID); perr == nil {
			eventName := "deployment_started"
			if ev.Status == StatusSuccess {
				eventName = "deployment_succeeded"
			} else if ev.Status == StatusFailed {
				eventName = "deployment_failed"
			}
			ts := ev.Timestamp
			if ts.IsZero() {
				ts = time.Now().UTC()
			}
			s.notifyUser(prod.GetString("user"), Notification{
				Event:         eventName,
				RadarID:       prod.Id,
				RadarName:     prod.GetString("name"),
				Platform:      ev.Platform,
				Status:        ev.Status,
				Version:       r.GetString("version"),
				LatestVersion: prod.GetString("latest_version"),
				Stage:         r.GetString("stage"),
				Message:       ev.Message,
				Timestamp:     ts,
			})
		}
	}
	return nil
}

// ensureAdmin creates the first superuser from VR_ADMIN_EMAIL / VR_ADMIN_PASSWORD when that email does not exist yet.
func (s *Service) ensureAdmin() error {
	email, pass := os.Getenv("VR_ADMIN_EMAIL"), os.Getenv("VR_ADMIN_PASSWORD")
	if email == "" || pass == "" {
		return nil
	}
	if existing, err := s.App.FindAuthRecordByEmail(core.CollectionNameSuperusers, email); err == nil {
		s.syncSuperuserToUser(existing)
		return nil
	}
	col, err := s.App.FindCachedCollectionByNameOrId(core.CollectionNameSuperusers)
	if err != nil {
		return err
	}
	r := core.NewRecord(col)
	r.SetEmail(email)
	r.SetPassword(pass)
	if err := s.App.Save(r); err != nil {
		return err
	}
	s.syncSuperuserToUser(r)
	return nil
}

// syncSuperuserToUser mirrors a superuser's email and password hash into the users auth collection
// so the admin can log into the VersionRadar dashboard with the same credentials.
func (s *Service) syncSuperuserToUser(superRecord *core.Record) {
	if superRecord == nil {
		return
	}
	usersCol, err := s.App.FindCollectionByNameOrId("users")
	if err != nil {
		return
	}
	email := superRecord.Email()
	if email == "" {
		return
	}
	hash := superRecord.GetString("password:hash")
	tokenKey := superRecord.TokenKey()

	user, _ := s.App.FindAuthRecordByEmail("users", email)
	if user == nil {
		user = core.NewRecord(usersCol)
		user.SetEmail(email)
	}
	if !user.IsNew() &&
		user.Verified() &&
		user.GetString("password:hash") == hash &&
		(tokenKey == "" || user.TokenKey() == tokenKey) {
		return
	}
	user.SetVerified(true)
	if hash != "" {
		user.SetRaw("password", hash)
	}
	if tokenKey != "" {
		user.SetRaw("tokenKey", tokenKey)
	} else if user.TokenKey() == "" {
		user.RefreshTokenKey()
	}
	_ = s.App.SaveNoValidate(user)
	s.seedDefaultRadar(user)
}

// seedDefaultRadar creates default self-tracking radars ("VersionRadar", "VersionRadar Website",
// and "VersionRadar Pro") and enables their required plugins when a newly created user has no
// products yet and the required plugins are registered.
func (s *Service) seedDefaultRadar(user *core.Record) {
	if user == nil || user.Id == "" || s.Registry == nil {
		return
	}

	count, err := s.App.CountRecords("products", dbx.HashExp{"user": user.Id})
	if err != nil || count > 0 {
		return
	}

	prodCol, err := s.App.FindCollectionByNameOrId("products")
	if err != nil {
		return
	}

	ensurePlugin := func(pluginName string) bool {
		if _, err := s.App.FindFirstRecordByFilter("user_plugins", "user = {:u} && plugin_name = {:n}",
			map[string]any{"u": user.Id, "n": pluginName}); err == nil {
			return true
		}
		upCol, err := s.App.FindCollectionByNameOrId("user_plugins")
		if err != nil {
			return false
		}
		up := core.NewRecord(upCol)
		up.Set("user", user.Id)
		up.Set("plugin_name", pluginName)
		up.Set("is_enabled", true)
		up.Set("config_json", "{}")
		if err := s.App.Save(up); err != nil {
			s.App.Logger().Warn("seed: save user_plugins failed", "user", user.Id, "plugin", pluginName, "err", err)
			return false
		}
		return true
	}

	createRadar := func(fields map[string]any) bool {
		prod := core.NewRecord(prodCol)
		prod.Set("user", user.Id)
		for k, v := range fields {
			prod.Set(k, v)
		}
		if err := s.App.Save(prod); err != nil {
			s.App.Logger().Warn("seed: save product failed", "user", user.Id, "name", fields["name"], "err", err)
			return false
		}
		return true
	}

	hasSource := func(name string) bool {
		if s.Sources == nil {
			return false
		}
		_, ok := s.Sources.Get(name)
		return ok
	}
	hasStrategy := func(name string) bool {
		if s.Strategies == nil {
			return false
		}
		_, ok := s.Strategies.Get(name)
		return ok
	}

	seeded := false

	if _, ok := s.Registry.Get("github_actions"); ok &&
		hasSource("github") && hasStrategy("git_branch_commit") {
		if ensurePlugin("github_actions") {
			if createRadar(map[string]any{
				"name":             "VersionRadar",
				"description":      "Self-tracking radar for VersionRadar releases and CI workflow",
				"plugin_name":      "github_actions",
				"target":           `{"repo":"danysz/versionradar"}`,
				"source_plugin":    "github",
				"source_target":    `{"repo":"danysz/versionradar"}`,
				"version_strategy": "git_branch_commit",
				"version_config":   `{"branch":"main"}`,
			}) {
				seeded = true
			}
		}
	}

	if _, ok := s.Registry.Get("http_probe"); ok && ensurePlugin("http_probe") {
		websiteRadar := map[string]any{
			"name":        "VersionRadar Website",
			"description": "VersionRadar homepage on Cloudflare Pages (versionradar.app)",
			"plugin_name": "http_probe",
			"target":      `{"url":"https://versionradar.app","regex":"nav-version-badge\">([^<]+)<"}`,
		}
		if hasSource("github") && hasStrategy("git_file") {
			websiteRadar["source_plugin"] = "github"
			websiteRadar["source_target"] = `{"repo":"danysz/versionradar"}`
			websiteRadar["version_strategy"] = "git_file"
			websiteRadar["version_config"] = `{"branch":"main","file_path":"website/index.html","regex":"nav-version-badge\">([^<]+)<"}`
		}

		proRadar := map[string]any{
			"name":        "VersionRadar Pro",
			"description": "VersionRadar Pro API health monitor (api.versionradar.app)",
			"plugin_name": "http_probe",
			"target":      `{"url":"http://127.0.0.1:18899/api/v1/version","json_path":"version","commit_path":"commit"}`,
		}
		if hasSource("github") && hasStrategy("git_tag") {
			proRadar["source_plugin"] = "github"
			proRadar["source_target"] = `{"repo":"danysz/versionradar"}`
			proRadar["version_strategy"] = "git_tag"
			proRadar["version_config"] = `{"tag_prefix":"v"}`
		}

		for _, r := range []map[string]any{websiteRadar, proRadar} {
			if createRadar(r) {
				seeded = true
			}
		}
	}

	if seeded && flag.Lookup("test.v") == nil {
		go func(uid string) {
			_, _, _, _ = s.SyncUser(uid)
		}(user.Id)
	}
}

// ensureAuth enables local email/password sign-in and sign-up, and configures Google OAuth2 when credentials are provided.
func (s *Service) ensureAuth() error {
	c, err := s.App.FindCollectionByNameOrId("users")
	if err != nil {
		return err
	}
	c.PasswordAuth.Enabled = true
	c.CreateRule = types.Pointer("")

	id, secret := os.Getenv("VR_GOOGLE_CLIENT_ID"), os.Getenv("VR_GOOGLE_CLIENT_SECRET")
	c.OAuth2.Enabled = id != "" && secret != ""
	c.OAuth2.Providers = nil
	if c.OAuth2.Enabled {
		c.OAuth2.Providers = []core.OAuth2ProviderConfig{{Name: "google", ClientId: id, ClientSecret: secret}}
	}
	return s.App.Save(c)
}

// saveConfig: POST /api/v1/plugins/{pluginName}/config {"is_enabled": bool?, "config": {...}?}
// Creates the user's plugin record if needed and stores the credentials encrypted.
func (s *Service) saveConfig(e *core.RequestEvent) error {
	name := e.Request.PathValue("pluginName")
	fields, tier, ok := s.pluginConfigFields(name)
	if !ok {
		return apis.NewNotFoundError("", nil)
	}
	if !s.entitlements().CanUsePlugin(e.Auth, name, tier) {
		return apis.NewForbiddenError("This plugin requires VersionRadar Pro", nil)
	}
	var body struct {
		IsEnabled *bool          `json:"is_enabled"`
		Config    map[string]any `json:"config"`
	}
	if err := e.BindBody(&body); err != nil {
		return apis.NewBadRequestError("invalid body", err)
	}
	rec, err := s.App.FindFirstRecordByFilter("user_plugins", "user = {:u} && plugin_name = {:n}",
		map[string]any{"u": e.Auth.Id, "n": name})
	if err != nil {
		col, err := s.App.FindCollectionByNameOrId("user_plugins")
		if err != nil {
			return err
		}
		rec = core.NewRecord(col)
		rec.Set("user", e.Auth.Id)
		rec.Set("plugin_name", name)
	}
	if body.Config != nil {
		for _, f := range fields {
			if f.Optional {
				continue
			}
			if v, exists := body.Config[f.Key]; !exists || v == nil || v == "" {
				return apis.NewBadRequestError(f.Label+" is required", nil)
			}
		}
		raw, _ := json.Marshal(body.Config)
		rec.Set("config_json", string(raw)) // encrypted by the user_plugins save hook
	}
	if body.IsEnabled != nil {
		rec.Set("is_enabled", *body.IsEnabled)
	}
	if err := s.App.Save(rec); err != nil {
		return err
	}
	return e.JSON(http.StatusOK, map[string]string{"status": "saved"})
}
