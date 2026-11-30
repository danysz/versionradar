package core_test

import (
	"context"
	"encoding/base64"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	pbcore "github.com/pocketbase/pocketbase/core"
	"github.com/pocketbase/pocketbase/tests"
	"github.com/pocketbase/pocketbase/tools/types"

	"github.com/danysz/versionradar/backend/core"
	_ "github.com/danysz/versionradar/backend/pb_migrations"
	"github.com/danysz/versionradar/backend/strategies"
)

type fakePlugin struct {
	core.Stub
	got []map[string]any
}

func (*fakePlugin) Name() string    { return "cloudflare" }
func (*fakePlugin) Version() string { return "9.9.9" }
func (f *fakePlugin) CheckStatus(_ context.Context, cfg map[string]any) ([]core.DeploymentEvent, error) {
	f.got = core.Targets(cfg)
	var out []core.DeploymentEvent
	for _, t := range f.got {
		out = append(out, core.DeploymentEvent{
			ProductID:  core.Str(t, "product"),
			ExternalID: "d-" + core.Str(t, "project"),
			Platform:   "cloudflare",
			Status:     core.StatusSuccess,
			Version:    core.Str(t, "project"),
			Stage:      "deploy",
			Progress:   100,
		})
	}
	out = append(out, core.DeploymentEvent{ProductID: "someone-elses", ExternalID: "x", Platform: "cloudflare", Status: core.StatusFailed})
	return out, nil
}

type fakeRepo struct{}

func (fakeRepo) ListTags(context.Context) ([]core.GitTag, error) {
	return []core.GitTag{
		{Name: "v1.2.0", CommitSHA: "1111111aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"},
		{Name: "v1.10.0", CommitSHA: "abcdef1234567890abcdef1234567890abcdef12"},
		{Name: "v1.9.5", CommitSHA: "2222222bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"},
	}, nil
}
func (fakeRepo) BranchHead(context.Context, string) (core.GitCommit, error) {
	return core.GitCommit{SHA: "abcdef1234567890abcdef1234567890abcdef12"}, nil
}
func (fakeRepo) ReadFile(context.Context, string, string) ([]byte, error) {
	return []byte("name: app\nversion: 2.3.4+5\n"), nil
}

type fakeSource struct{ core.SourceStub }

func (fakeSource) Name() string          { return "github" }
func (fakeSource) Version() string       { return "1.0.0" }
func (fakeSource) ConfigFields() []core.Field { return nil }
func (fakeSource) TargetFields() []core.Field { return nil }
func (fakeSource) OpenRepo(context.Context, map[string]any, map[string]any) (core.RepoClient, error) {
	return fakeRepo{}, nil
}

// Each of a user's radars for a plugin becomes one target; events only land in the user's own radars,
// and Git version sources resolve latest_version / latest_commit onto the radar record.
func TestSyncUserBuildsTargetsFromRadarsAndSyncsGitSource(t *testing.T) {
	app, err := tests.NewTestApp()
	if err != nil {
		t.Fatal(err)
	}
	defer app.Cleanup()
	cipher, _ := core.NewCipher(base64.StdEncoding.EncodeToString([]byte(strings.Repeat("k", 32))))
	fp := &fakePlugin{}
	svc := &core.Service{
		App:        app,
		Registry:   core.NewRegistry(fp),
		Sources:    core.NewSourceRegistry(fakeSource{}),
		Strategies: core.NewStrategyRegistry(strategies.All()...),
		Cipher:     cipher,
	}
	svc.Bind(app)

	users, _ := app.FindCollectionByNameOrId("users")
	u := pbcore.NewRecord(users)
	u.SetEmail("a@b.co")
	u.SetPassword("password123")
	if err := app.Save(u); err != nil {
		t.Fatal(err)
	}
	products, _ := app.FindCollectionByNameOrId("products")
	var firstRadarID string
	for i, p := range []string{"site", "app"} {
		r := pbcore.NewRecord(products)
		r.Set("user", u.Id)
		r.Set("name", p)
		r.Set("plugin_name", "cloudflare")
		r.Set("target", `{"account_id":"a","project":"`+p+`"}`)
		if i == 0 {
			r.Set("source_plugin", "github")
			r.Set("source_target", `{"repo":"org/site"}`)
			r.Set("version_strategy", "git_tag")
			r.Set("version_config", `{"tag_prefix":"v"}`)
		}
		if err := app.Save(r); err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			firstRadarID = r.Id
		}
	}
	ups, _ := app.FindCollectionByNameOrId("user_plugins")
	up := pbcore.NewRecord(ups)
	up.Set("user", u.Id)
	up.Set("plugin_name", "cloudflare")
	up.Set("is_enabled", true)
	up.Set("config_json", `{"api_token":"t"}`)
	if err := app.Save(up); err != nil {
		t.Fatal(err)
	}

	n, srcN, _, err := svc.SyncUser(u.Id)
	if err != nil || n != 2 || srcN != 1 || len(fp.got) != 2 {
		t.Fatalf("events=%d sources=%d targets=%d err=%v", n, srcN, len(fp.got), err)
	}
	deps, _ := app.FindAllRecords("deployments")
	if len(deps) != 2 {
		t.Fatalf("deployments=%d", len(deps))
	}
	if deps[0].GetInt("progress") != 100 || deps[0].GetString("stage") != "deploy" {
		t.Fatalf("stage/progress not saved: %+v", deps[0])
	}
	// Git source resolved highest semver tag v1.10.0 (beating v1.9.5)
	radar, err := app.FindRecordById("products", firstRadarID)
	if err != nil {
		t.Fatal(err)
	}
	if radar.GetString("latest_version") != "v1.10.0" || !strings.HasPrefix(radar.GetString("latest_commit"), "abcdef1") {
		t.Fatalf("unexpected git latest: ver=%q commit=%q err=%q",
			radar.GetString("latest_version"), radar.GetString("latest_commit"), radar.GetString("source_error"))
	}

	// second sync updates the same rows (ExternalID dedupe)
	if _, _, _, err := svc.SyncUser(u.Id); err != nil {
		t.Fatal(err)
	}
	if deps, _ = app.FindAllRecords("deployments"); len(deps) != 2 {
		t.Fatalf("after resync deployments=%d", len(deps))
	}
}

func TestSyncActiveBuilds(t *testing.T) {
	app, err := tests.NewTestApp()
	if err != nil {
		t.Fatal(err)
	}
	defer app.Cleanup()
	cipher, _ := core.NewCipher(base64.StdEncoding.EncodeToString([]byte(strings.Repeat("k", 32))))
	fp := &fakePlugin{}
	svc := &core.Service{
		App:        app,
		Registry:   core.NewRegistry(fp),
		Sources:    core.NewSourceRegistry(),
		Strategies: core.NewStrategyRegistry(),
		Cipher:     cipher,
	}
	svc.Bind(app)

	users, _ := app.FindCollectionByNameOrId("users")
	u := pbcore.NewRecord(users)
	u.SetEmail("active@b.co")
	u.SetPassword("password123")
	if err := app.Save(u); err != nil {
		t.Fatal(err)
	}

	ups, _ := app.FindCollectionByNameOrId("user_plugins")
	up := pbcore.NewRecord(ups)
	up.Set("user", u.Id)
	up.Set("plugin_name", "cloudflare")
	up.Set("is_enabled", true)
	up.Set("config_json", `{"api_token":"t"}`)
	if err := app.Save(up); err != nil {
		t.Fatal(err)
	}

	products, _ := app.FindCollectionByNameOrId("products")
	activeRadar := pbcore.NewRecord(products)
	activeRadar.Set("user", u.Id)
	activeRadar.Set("name", "active-site")
	activeRadar.Set("plugin_name", "cloudflare")
	activeRadar.Set("target", `{"account_id":"a","project":"active-site"}`)
	if err := app.Save(activeRadar); err != nil {
		t.Fatal(err)
	}

	idleRadar := pbcore.NewRecord(products)
	idleRadar.Set("user", u.Id)
	idleRadar.Set("name", "idle-site")
	idleRadar.Set("plugin_name", "cloudflare")
	idleRadar.Set("target", `{"account_id":"a","project":"idle-site"}`)
	if err := app.Save(idleRadar); err != nil {
		t.Fatal(err)
	}

	depsCol, _ := app.FindCollectionByNameOrId("deployments")
	idleDep := pbcore.NewRecord(depsCol)
	idleDep.Set("product", idleRadar.Id)
	idleDep.Set("platform", "cloudflare")
	idleDep.Set("external_id", "d-idle-site")
	idleDep.Set("status", core.StatusSuccess)
	idleDep.Set("timestamp", types.NowDateTime())
	if err := app.Save(idleDep); err != nil {
		t.Fatal(err)
	}

	// No active builds yet -> zero overhead, provider is not polled.
	n, err := svc.SyncActiveBuilds()
	if err != nil || n != 0 || fp.got != nil {
		t.Fatalf("expected no-op sync, got n=%d got=%v err=%v", n, fp.got, err)
	}

	// Seed an in_progress deployment on activeRadar.
	activeDep := pbcore.NewRecord(depsCol)
	activeDep.Set("product", activeRadar.Id)
	activeDep.Set("platform", "cloudflare")
	activeDep.Set("external_id", "d-active-site")
	activeDep.Set("status", core.StatusInProgress)
	activeDep.Set("stage", "building")
	activeDep.Set("timestamp", types.NowDateTime())
	if err := app.Save(activeDep); err != nil {
		t.Fatal(err)
	}

	n, err = svc.SyncActiveBuilds()
	if err != nil || n != 1 || len(fp.got) != 1 || core.Str(fp.got[0], "product") != activeRadar.Id {
		t.Fatalf("expected only activeRadar polled, got n=%d got=%v err=%v", n, fp.got, err)
	}

	// fakePlugin updates d-active-site to StatusSuccess; subsequent SyncActiveBuilds should be a no-op.
	updatedDep, err := app.FindRecordById("deployments", activeDep.Id)
	if err != nil || updatedDep.GetString("status") != core.StatusSuccess {
		t.Fatalf("expected deployment updated to success, got status=%q err=%v", updatedDep.GetString("status"), err)
	}
	fp.got = nil
	n, err = svc.SyncActiveBuilds()
	if err != nil || n != 0 || fp.got != nil {
		t.Fatalf("expected no-op after build finished, got n=%d got=%v err=%v", n, fp.got, err)
	}

	// Commit mismatch on idleRadar (latest_commit != newest deployment's commit_sha) also triggers polling.
	idleDep.Set("commit_sha", "1111111111111111111111111111111111111111")
	if err := app.Save(idleDep); err != nil {
		t.Fatal(err)
	}
	idleRadar.Set("latest_commit", "2222222222222222222222222222222222222222")
	if err := app.Save(idleRadar); err != nil {
		t.Fatal(err)
	}

	n, err = svc.SyncActiveBuilds()
	if err != nil || n != 1 || len(fp.got) != 1 || core.Str(fp.got[0], "product") != idleRadar.Id {
		t.Fatalf("expected commit-mismatched radar polled, got n=%d got=%v err=%v", n, fp.got, err)
	}

	// If a successful deployment for latest_commit already exists even when a newer deployment
	// has a different commit (e.g. a delayed release workflow for an older tag), SyncActiveBuilds
	// should consider it up to date and skip polling.
	matchedDep := pbcore.NewRecord(depsCol)
	matchedDep.Set("product", idleRadar.Id)
	matchedDep.Set("platform", "cloudflare")
	matchedDep.Set("external_id", "d-idle-matched")
	matchedDep.Set("status", core.StatusSuccess)
	matchedDep.Set("commit_sha", "2222222222222222222222222222222222222222")
	matchedDep.Set("timestamp", types.NowDateTime().Add(-time.Minute))
	if err := app.Save(matchedDep); err != nil {
		t.Fatal(err)
	}
	newerOtherDep := pbcore.NewRecord(depsCol)
	newerOtherDep.Set("product", idleRadar.Id)
	newerOtherDep.Set("platform", "cloudflare")
	newerOtherDep.Set("external_id", "d-idle-older-tag")
	newerOtherDep.Set("status", core.StatusSuccess)
	newerOtherDep.Set("commit_sha", "3333333333333333333333333333333333333333")
	newerOtherDep.Set("timestamp", types.NowDateTime().Add(time.Minute))
	if err := app.Save(newerOtherDep); err != nil {
		t.Fatal(err)
	}
	fp.got = nil
	n, err = svc.SyncActiveBuilds()
	if err != nil || n != 0 || fp.got != nil {
		t.Fatalf("expected radar with existing matching success deployment to be skipped, got n=%d got=%v err=%v", n, fp.got, err)
	}

	// StartAdaptiveWatcher stops cleanly when stopCh is closed.
	stopCh := make(chan struct{})
	done := make(chan struct{})
	go func() {
		svc.StartAdaptiveWatcher(stopCh, 5*time.Millisecond)
		close(done)
	}()
	close(stopCh)
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("StartAdaptiveWatcher did not stop on stopCh close")
	}
}

type publicPollPlugin struct {
	core.Stub
	name    string
	needTok bool
	gotCfgs []map[string]any
}

func (p *publicPollPlugin) Name() string    { return p.name }
func (p *publicPollPlugin) Version() string { return "1.0.0" }
func (p *publicPollPlugin) CheckStatus(_ context.Context, cfg map[string]any) ([]core.DeploymentEvent, error) {
	p.gotCfgs = append(p.gotCfgs, cfg)
	if p.needTok && core.Str(cfg, "token") == "" {
		return nil, errors.New("token required")
	}
	var out []core.DeploymentEvent
	for _, t := range core.Targets(cfg) {
		out = append(out, core.DeploymentEvent{
			ProductID:  core.Str(t, "product"),
			ExternalID: "run-1",
			Platform:   p.name,
			Status:     core.StatusSuccess,
			Version:    "abc1234",
		})
	}
	return out, nil
}

func TestPollEmptyConfigSupportsPublicPluginsAndPropagatesErrors(t *testing.T) {
	app, err := tests.NewTestApp()
	if err != nil {
		t.Fatal(err)
	}
	defer app.Cleanup()

	cipher, _ := core.NewCipher(base64.StdEncoding.EncodeToString([]byte(strings.Repeat("k", 32))))
	pubPlugin := &publicPollPlugin{name: "public_ci"}
	privPlugin := &publicPollPlugin{name: "private_ci", needTok: true}
	svc := &core.Service{
		App:        app,
		Registry:   core.NewRegistry(pubPlugin, privPlugin),
		Sources:    core.NewSourceRegistry(),
		Strategies: core.NewStrategyRegistry(),
		Cipher:     cipher,
	}
	svc.Bind(app)

	users, _ := app.FindCollectionByNameOrId("users")
	u := pbcore.NewRecord(users)
	u.SetEmail("public@b.co")
	u.SetPassword("password123")
	if err := app.Save(u); err != nil {
		t.Fatal(err)
	}

	products, _ := app.FindCollectionByNameOrId("products")
	pubRadar := pbcore.NewRecord(products)
	pubRadar.Set("user", u.Id)
	pubRadar.Set("name", "pub-repo")
	pubRadar.Set("plugin_name", "public_ci")
	pubRadar.Set("target", `{"repo":"danysz/versionradar"}`)
	if err := app.Save(pubRadar); err != nil {
		t.Fatal(err)
	}

	privRadar := pbcore.NewRecord(products)
	privRadar.Set("user", u.Id)
	privRadar.Set("name", "priv-app")
	privRadar.Set("plugin_name", "private_ci")
	privRadar.Set("target", `{"app":"x"}`)
	if err := app.Save(privRadar); err != nil {
		t.Fatal(err)
	}

	ups, _ := app.FindCollectionByNameOrId("user_plugins")
	// Empty config_json "" should still invoke CheckStatus with empty config map.
	upPub := pbcore.NewRecord(ups)
	upPub.Set("user", u.Id)
	upPub.Set("plugin_name", "public_ci")
	upPub.Set("is_enabled", true)
	if err := app.Save(upPub); err != nil {
		t.Fatal(err)
	}

	upPriv := pbcore.NewRecord(ups)
	upPriv.Set("user", u.Id)
	upPriv.Set("plugin_name", "private_ci")
	upPriv.Set("is_enabled", true)
	upPriv.Set("config_json", "{}")
	if err := app.Save(upPriv); err != nil {
		t.Fatal(err)
	}

	n, _, problems, err := svc.SyncUser(u.Id)
	if err != nil {
		t.Fatalf("SyncUser failed: %v", err)
	}
	if n != 1 {
		t.Fatalf("expected 1 deployment event from public_ci, got %d", n)
	}
	if len(pubPlugin.gotCfgs) != 1 {
		t.Fatalf("expected public_ci CheckStatus called once, got %d", len(pubPlugin.gotCfgs))
	}
	if _, hasToken := pubPlugin.gotCfgs[0]["token"]; hasToken {
		t.Fatalf("expected no token in empty config, got %+v", pubPlugin.gotCfgs[0])
	}
	if len(problems) != 1 || !strings.Contains(problems[0], "private_ci: token required") {
		t.Fatalf("expected private_ci error propagated in problems, got %+v", problems)
	}
}

type mutableRepo struct {
	sha string
}

func (r *mutableRepo) ListTags(context.Context) ([]core.GitTag, error) { return nil, nil }
func (r *mutableRepo) BranchHead(context.Context, string) (core.GitCommit, error) {
	return core.GitCommit{SHA: r.sha}, nil
}
func (r *mutableRepo) ReadFile(context.Context, string, string) ([]byte, error) { return nil, nil }

type mutableSource struct {
	core.SourceStub
	mu        sync.Mutex
	commits   map[string]string
	openCalls map[string]int
}

func (*mutableSource) Name() string               { return "github" }
func (*mutableSource) Version() string            { return "1.0.0" }
func (*mutableSource) ConfigFields() []core.Field { return nil }
func (*mutableSource) TargetFields() []core.Field { return nil }
func (s *mutableSource) OpenRepo(_ context.Context, _, target map[string]any) (core.RepoClient, error) {
	repoName := core.Str(target, "repo")
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.openCalls == nil {
		s.openCalls = map[string]int{}
	}
	s.openCalls[repoName]++
	return &mutableRepo{sha: s.commits[repoName]}, nil
}

func (s *mutableSource) setCommit(repo, sha string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.commits[repo] = sha
}

func (s *mutableSource) calls(repo string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.openCalls[repo]
}

type queuedBuildPlugin struct {
	core.Stub
	mu        sync.Mutex
	pollCalls int
	polledIDs []string
	nextBuild map[string]core.DeploymentEvent
}

func (*queuedBuildPlugin) Name() string    { return "cloudflare" }
func (*queuedBuildPlugin) Version() string { return "1.0.0" }
func (p *queuedBuildPlugin) CheckStatus(_ context.Context, cfg map[string]any) ([]core.DeploymentEvent, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.pollCalls++
	var out []core.DeploymentEvent
	for _, t := range core.Targets(cfg) {
		pid := core.Str(t, "product")
		p.polledIDs = append(p.polledIDs, pid)
		if ev, ok := p.nextBuild[pid]; ok {
			ev.ProductID = pid
			out = append(out, ev)
		}
	}
	return out, nil
}

func (p *queuedBuildPlugin) calls() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.pollCalls
}

func TestSyncActiveBuildsChecksUnconnectedSourcesAndThrottles(t *testing.T) {
	app, err := tests.NewTestApp()
	if err != nil {
		t.Fatal(err)
	}
	defer app.Cleanup()

	cipher, _ := core.NewCipher(base64.StdEncoding.EncodeToString([]byte(strings.Repeat("k", 32))))
	src := &mutableSource{
		commits: map[string]string{
			"org/no-hook":   "1111111111111111111111111111111111111111",
			"org/with-hook": "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
		},
	}
	prov := &queuedBuildPlugin{
		nextBuild: map[string]core.DeploymentEvent{},
	}
	svc := &core.Service{
		App:        app,
		Registry:   core.NewRegistry(prov),
		Sources:    core.NewSourceRegistry(src),
		Strategies: core.NewStrategyRegistry(strategies.All()...),
		Cipher:     cipher,
	}
	svc.Bind(app)

	users, _ := app.FindCollectionByNameOrId("users")
	u := pbcore.NewRecord(users)
	u.SetEmail("unconnected@b.co")
	u.SetPassword("password123")
	if err := app.Save(u); err != nil {
		t.Fatal(err)
	}

	ups, _ := app.FindCollectionByNameOrId("user_plugins")
	up := pbcore.NewRecord(ups)
	up.Set("user", u.Id)
	up.Set("plugin_name", "cloudflare")
	up.Set("is_enabled", true)
	up.Set("config_json", `{"api_token":"t"}`)
	if err := app.Save(up); err != nil {
		t.Fatal(err)
	}

	products, _ := app.FindCollectionByNameOrId("products")
	noHookRadar := pbcore.NewRecord(products)
	noHookRadar.Set("user", u.Id)
	noHookRadar.Set("name", "no-hook-site")
	noHookRadar.Set("plugin_name", "cloudflare")
	noHookRadar.Set("target", `{"account_id":"a","project":"no-hook-site"}`)
	noHookRadar.Set("source_plugin", "github")
	noHookRadar.Set("source_target", `{"repo":"org/no-hook"}`)
	noHookRadar.Set("version_strategy", "git_branch_commit")
	noHookRadar.Set("version_config", `{"branch":"main"}`)
	noHookRadar.Set("source_webhook_connected", false)
	noHookRadar.Set("latest_version", "1111111")
	noHookRadar.Set("latest_commit", "1111111111111111111111111111111111111111")
	if err := app.Save(noHookRadar); err != nil {
		t.Fatal(err)
	}

	hookRadar := pbcore.NewRecord(products)
	hookRadar.Set("user", u.Id)
	hookRadar.Set("name", "hook-site")
	hookRadar.Set("plugin_name", "cloudflare")
	hookRadar.Set("target", `{"account_id":"a","project":"hook-site"}`)
	hookRadar.Set("source_plugin", "github")
	hookRadar.Set("source_target", `{"repo":"org/with-hook"}`)
	hookRadar.Set("version_strategy", "git_branch_commit")
	hookRadar.Set("version_config", `{"branch":"main"}`)
	hookRadar.Set("source_webhook_connected", true)
	hookRadar.Set("latest_version", "aaaaaaa")
	hookRadar.Set("latest_commit", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
	if err := app.Save(hookRadar); err != nil {
		t.Fatal(err)
	}

	depsCol, _ := app.FindCollectionByNameOrId("deployments")
	for _, item := range []struct {
		radarID string
		extID   string
		sha     string
		ver     string
	}{
		{noHookRadar.Id, "d-no-hook-1", "1111111111111111111111111111111111111111", "1111111"},
		{hookRadar.Id, "d-hook-1", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "aaaaaaa"},
	} {
		dep := pbcore.NewRecord(depsCol)
		dep.Set("product", item.radarID)
		dep.Set("platform", "cloudflare")
		dep.Set("external_id", item.extID)
		dep.Set("status", core.StatusSuccess)
		dep.Set("version", item.ver)
		dep.Set("commit_sha", item.sha)
		dep.Set("timestamp", types.NowDateTime())
		if err := app.Save(dep); err != nil {
			t.Fatal(err)
		}
	}

	// 1. First SyncActiveBuilds checks unconnected source (never checked yet) and skips webhook-connected radar.
	// Commit hasn't changed on org/no-hook, so provider plugin is not polled.
	n, err := svc.SyncActiveBuilds()
	if err != nil {
		t.Fatalf("SyncActiveBuilds failed: %v", err)
	}
	if n != 0 || prov.calls() != 0 {
		t.Fatalf("expected no provider poll when commit unchanged, got n=%d calls=%d", n, prov.calls())
	}
	if src.calls("org/no-hook") != 1 || src.calls("org/with-hook") != 0 {
		t.Fatalf("unexpected source calls: no-hook=%d with-hook=%d", src.calls("org/no-hook"), src.calls("org/with-hook"))
	}

	// 2. Push a new commit on org/no-hook, but call SyncActiveBuilds immediately within the ~25s cooldown:
	// source is NOT re-checked yet to avoid rate-limit hammering.
	newSHA := "2222222222222222222222222222222222222222"
	src.setCommit("org/no-hook", newSHA)
	prov.mu.Lock()
	prov.nextBuild[noHookRadar.Id] = core.DeploymentEvent{
		ExternalID: "d-no-hook-2",
		Platform:   "cloudflare",
		Status:     core.StatusInProgress,
		Version:    "2222222",
		CommitSHA:  newSHA,
		Stage:      "queued",
		Progress:   10,
	}
	prov.mu.Unlock()

	if _, err := svc.SyncActiveBuilds(); err != nil {
		t.Fatalf("SyncActiveBuilds cooldown check failed: %v", err)
	}
	if src.calls("org/no-hook") != 1 {
		t.Fatalf("expected source check throttled within cooldown, got calls=%d", src.calls("org/no-hook"))
	}

	// 3. Once cooldown elapses (~30s), SyncActiveBuilds checks the source, detects the new commit,
	// updates latest_commit/latest_version, and immediately polls the provider plugin to capture the queued build.
	refetched, err := app.FindRecordById("products", noHookRadar.Id)
	if err != nil {
		t.Fatal(err)
	}
	refetched.Set("latest_checked_at", types.NowDateTime().Add(-30*time.Second))
	if err := app.Save(refetched); err != nil {
		t.Fatal(err)
	}

	n, err = svc.SyncActiveBuilds()
	if err != nil {
		t.Fatalf("SyncActiveBuilds after cooldown failed: %v", err)
	}
	if src.calls("org/no-hook") != 2 || src.calls("org/with-hook") != 0 {
		t.Fatalf("expected source re-checked only for unconnected radar, got no-hook=%d with-hook=%d",
			src.calls("org/no-hook"), src.calls("org/with-hook"))
	}
	if n != 1 || prov.calls() != 1 {
		t.Fatalf("expected immediate provider poll capturing 1 event, got n=%d calls=%d", n, prov.calls())
	}

	updatedRadar, err := app.FindRecordById("products", noHookRadar.Id)
	if err != nil {
		t.Fatal(err)
	}
	if updatedRadar.GetString("latest_commit") != newSHA || updatedRadar.GetString("latest_version") != "2222222" {
		t.Fatalf("expected radar updated to new commit/version, got commit=%q version=%q",
			updatedRadar.GetString("latest_commit"), updatedRadar.GetString("latest_version"))
	}

	newestDeps, err := app.FindRecordsByFilter("deployments", "product = {:p}", "-timestamp", 1, 0, map[string]any{"p": noHookRadar.Id})
	if err != nil || len(newestDeps) != 1 {
		t.Fatalf("expected newest deployment, got len=%d err=%v", len(newestDeps), err)
	}
	if newestDeps[0].GetString("external_id") != "d-no-hook-2" ||
		newestDeps[0].GetString("status") != core.StatusInProgress ||
		newestDeps[0].GetString("stage") != "queued" ||
		newestDeps[0].GetString("commit_sha") != newSHA {
		t.Fatalf("unexpected captured deployment: %+v", newestDeps[0])
	}
}

func TestStartAdaptiveWatcherDetectsNewCommitForUnconnectedSource(t *testing.T) {
	app, err := tests.NewTestApp()
	if err != nil {
		t.Fatal(err)
	}
	defer app.Cleanup()

	cipher, _ := core.NewCipher(base64.StdEncoding.EncodeToString([]byte(strings.Repeat("k", 32))))
	src := &mutableSource{
		commits: map[string]string{
			"org/watch": "1111111111111111111111111111111111111111",
		},
	}
	prov := &queuedBuildPlugin{
		nextBuild: map[string]core.DeploymentEvent{},
	}
	svc := &core.Service{
		App:                app,
		Registry:           core.NewRegistry(prov),
		Sources:            core.NewSourceRegistry(src),
		Strategies:         core.NewStrategyRegistry(strategies.All()...),
		Cipher:             cipher,
		SourcePollInterval: 15 * time.Millisecond,
	}
	svc.Bind(app)

	users, _ := app.FindCollectionByNameOrId("users")
	u := pbcore.NewRecord(users)
	u.SetEmail("watch@b.co")
	u.SetPassword("password123")
	if err := app.Save(u); err != nil {
		t.Fatal(err)
	}

	ups, _ := app.FindCollectionByNameOrId("user_plugins")
	up := pbcore.NewRecord(ups)
	up.Set("user", u.Id)
	up.Set("plugin_name", "cloudflare")
	up.Set("is_enabled", true)
	up.Set("config_json", `{"api_token":"t"}`)
	if err := app.Save(up); err != nil {
		t.Fatal(err)
	}

	products, _ := app.FindCollectionByNameOrId("products")
	radar := pbcore.NewRecord(products)
	radar.Set("user", u.Id)
	radar.Set("name", "watch-site")
	radar.Set("plugin_name", "cloudflare")
	radar.Set("target", `{"account_id":"a","project":"watch-site"}`)
	radar.Set("source_plugin", "github")
	radar.Set("source_target", `{"repo":"org/watch"}`)
	radar.Set("version_strategy", "git_branch_commit")
	radar.Set("version_config", `{"branch":"main"}`)
	radar.Set("latest_version", "1111111")
	radar.Set("latest_commit", "1111111111111111111111111111111111111111")
	radar.Set("latest_checked_at", types.NowDateTime())
	if err := app.Save(radar); err != nil {
		t.Fatal(err)
	}

	depsCol, _ := app.FindCollectionByNameOrId("deployments")
	dep := pbcore.NewRecord(depsCol)
	dep.Set("product", radar.Id)
	dep.Set("platform", "cloudflare")
	dep.Set("external_id", "d-watch-1")
	dep.Set("status", core.StatusSuccess)
	dep.Set("version", "1111111")
	dep.Set("commit_sha", "1111111111111111111111111111111111111111")
	dep.Set("timestamp", types.NowDateTime())
	if err := app.Save(dep); err != nil {
		t.Fatal(err)
	}

	newSHA := "3333333333333333333333333333333333333333"
	src.setCommit("org/watch", newSHA)
	prov.mu.Lock()
	prov.nextBuild[radar.Id] = core.DeploymentEvent{
		ExternalID: "d-watch-2",
		Platform:   "cloudflare",
		Status:     core.StatusInProgress,
		Version:    "3333333",
		CommitSHA:  newSHA,
		Stage:      "building",
		Progress:   25,
	}
	prov.mu.Unlock()

	stopCh := make(chan struct{})
	done := make(chan struct{})
	go func() {
		svc.StartAdaptiveWatcher(stopCh, 5*time.Millisecond)
		close(done)
	}()

	deadline := time.Now().Add(2 * time.Second)
	captured := false
	for time.Now().Before(deadline) {
		if _, derr := app.FindFirstRecordByFilter("deployments", "product = {:p} && external_id = 'd-watch-2'", map[string]any{"p": radar.Id}); derr == nil {
			captured = true
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	close(stopCh)
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("StartAdaptiveWatcher did not stop cleanly")
	}
	if !captured {
		t.Fatal("expected StartAdaptiveWatcher to detect new commit and capture queued/in_progress deployment")
	}
}

func TestDispatchUpdatesTimestampOnExistingDeployment(t *testing.T) {
	app, err := tests.NewTestApp()
	if err != nil {
		t.Fatal(err)
	}
	defer app.Cleanup()

	svc := &core.Service{
		App:      app,
		Registry: core.NewRegistry(&fakePlugin{}),
	}
	svc.Bind(app)

	users, _ := app.FindCollectionByNameOrId("users")
	u := pbcore.NewRecord(users)
	u.SetEmail("dispatch@b.co")
	u.SetPassword("password123")
	if err := app.Save(u); err != nil {
		t.Fatal(err)
	}

	products, _ := app.FindCollectionByNameOrId("products")
	prod := pbcore.NewRecord(products)
	prod.Set("user", u.Id)
	prod.Set("name", "probe-site")
	prod.Set("plugin_name", "cloudflare")
	if err := app.Save(prod); err != nil {
		t.Fatal(err)
	}

	oldTS := time.Now().UTC().Add(-1 * time.Hour).Truncate(time.Second)
	if err := svc.Dispatch(prod.Id, &core.DeploymentEvent{
		ExternalID: "probe:https://example.com/health",
		Platform:   "http_probe",
		Status:     core.StatusFailed,
		Stage:      "unreachable",
		Message:    "timeout",
		Timestamp:  oldTS,
	}); err != nil {
		t.Fatal(err)
	}

	// Update with zero Timestamp: should refresh timestamp to Now instead of keeping oldTS.
	if err := svc.Dispatch(prod.Id, &core.DeploymentEvent{
		ExternalID: "probe:https://example.com/health",
		Platform:   "http_probe",
		Status:     core.StatusSuccess,
		Version:    "1.2.3",
		Stage:      "live",
		Message:    "HTTP 200 OK",
	}); err != nil {
		t.Fatal(err)
	}

	deps, err := app.FindRecordsByFilter("deployments", "product = {:p}", "-timestamp", 10, 0, map[string]any{"p": prod.Id})
	if err != nil || len(deps) != 1 {
		t.Fatalf("expected 1 deployment record, got len=%d err=%v", len(deps), err)
	}
	if deps[0].GetString("status") != core.StatusSuccess {
		t.Fatalf("expected status %q, got %q", core.StatusSuccess, deps[0].GetString("status"))
	}
	updatedTS := deps[0].GetDateTime("timestamp").Time()
	if !updatedTS.After(oldTS) {
		t.Fatalf("expected updated timestamp (%v) to be after old timestamp (%v)", updatedTS, oldTS)
	}
}
