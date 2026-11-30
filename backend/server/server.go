// Package server exposes a reusable bootstrap helper so both the open-source Community binary
// and the private Pro repository can wire plugins, sources, strategies, notifiers, and entitlements
// without duplicating server setup.
package server

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"flag"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/pocketbase/pocketbase"
	pbcore "github.com/pocketbase/pocketbase/core"

	"github.com/danysz/versionradar/backend/core"
	_ "github.com/danysz/versionradar/backend/pb_migrations"
	"github.com/danysz/versionradar/backend/plugins/providers/appstore"
	"github.com/danysz/versionradar/backend/plugins/providers/cloudflare"
	"github.com/danysz/versionradar/backend/plugins/providers/firebase"
	"github.com/danysz/versionradar/backend/plugins/providers/gcp"
	"github.com/danysz/versionradar/backend/plugins/providers/githubactions"
	"github.com/danysz/versionradar/backend/plugins/providers/gitlabci"
	"github.com/danysz/versionradar/backend/plugins/providers/googleplay"
	"github.com/danysz/versionradar/backend/plugins/providers/heroku"
	"github.com/danysz/versionradar/backend/plugins/providers/httpprobe"
	"github.com/danysz/versionradar/backend/plugins/providers/neon"
	"github.com/danysz/versionradar/backend/plugins/providers/netlify"
	"github.com/danysz/versionradar/backend/plugins/providers/render"
	"github.com/danysz/versionradar/backend/plugins/providers/supabase"
	"github.com/danysz/versionradar/backend/plugins/providers/vercel"
	"github.com/danysz/versionradar/backend/sources/git"
	"github.com/danysz/versionradar/backend/sources/github"
	"github.com/danysz/versionradar/backend/sources/gitlab"
	"github.com/danysz/versionradar/backend/strategies"
)

// Options lets an edition (Community or Pro) register extra plugins and custom entitlements.
type Options struct {
	ExtraProviders  []core.ProviderPlugin
	ExtraSources    []core.SourcePlugin
	ExtraStrategies []core.VersionStrategy
	ExtraNotifiers  []core.NotifierPlugin
	Entitlements    core.EntitlementChecker
	PublicURL       string
	CustomUIFS      fs.FS
}

// CommunityProviders returns the built-in open-source deployment provider plugins.
func CommunityProviders() []core.ProviderPlugin {
	return []core.ProviderPlugin{
		cloudflare.Plugin{},
		firebase.Plugin{},
		gcp.Plugin{},
		googleplay.Plugin{},
		appstore.Plugin{},
		heroku.Plugin{},
		httpprobe.Plugin{},
		vercel.Plugin{},
		netlify.Plugin{},
		githubactions.Plugin{},
		gitlabci.Plugin{},
		render.Plugin{},
		supabase.Plugin{},
		neon.Plugin{},
	}
}

// CommunitySources returns the built-in open-source Git source plugins.
func CommunitySources() []core.SourcePlugin {
	return []core.SourcePlugin{
		github.Plugin{},
		gitlab.Plugin{},
		git.Plugin{},
	}
}

type proProviderStub struct {
	core.Stub
	name         string
	version      string
	targetFields []core.Field
}

func (s proProviderStub) Name() string               { return s.name }
func (s proProviderStub) Version() string            { return s.version }
func (s proProviderStub) Tier() string               { return core.TierPro }
func (s proProviderStub) TargetFields() []core.Field { return s.targetFields }

type proNotifierStub struct {
	name    string
	version string
}

func (s proNotifierStub) Name() string               { return s.name }
func (s proNotifierStub) Version() string            { return s.version }
func (s proNotifierStub) Tier() string               { return core.TierPro }
func (s proNotifierStub) ConfigFields() []core.Field { return nil }
func (s proNotifierStub) Notify(context.Context, map[string]any, core.Notification) error {
	return core.ErrNotImplemented
}

// ProStubProviders returns metadata-only Pro provider stubs so Community Edition advertises
// Pro providers as locked capabilities in GET /api/v1/plugins.
func ProStubProviders() []core.ProviderPlugin {
	return []core.ProviderPlugin{
		proProviderStub{
			name:    "gcp_cloudrun",
			version: "1.0.0",
			targetFields: []core.Field{
				{Key: "project", Label: "Google Cloud Project ID", Help: "GCP Project ID hosting the Cloud Run service"},
				{Key: "service", Label: "Cloud Run Service Name", Help: "Service name (e.g. my-service)"},
				{Key: "region", Label: "Region", Help: "e.g. us-central1, europe-west1", Default: "us-central1"},
			},
		},
		proProviderStub{
			name:    "testflight",
			version: "1.0.0",
			targetFields: []core.Field{
				{Key: "app_id", Label: "Apple App ID", Help: "Numeric App Store Connect Apple ID (Adam ID)"},
			},
		},
	}
}

// ProStubNotifiers returns metadata-only Pro notifier stubs so Community Edition advertises
// Pro notifiers as locked capabilities in GET /api/v1/plugins.
func ProStubNotifiers() []core.NotifierPlugin {
	return []core.NotifierPlugin{
		proNotifierStub{name: "slack", version: "1.0.0"},
		proNotifierStub{name: "discord", version: "1.0.0"},
		proNotifierStub{name: "telegram", version: "1.0.0"},
	}
}

// DefaultHTTPAddr is the default TCP listen address when serving locally.
const DefaultHTTPAddr = "127.0.0.1:18899"

// ResolveDefaultHTTPAddr resolves the HTTP listen address for `serve` when --http is not provided.
// Precedence: VR_HTTP (prepending 127.0.0.1: if port-only), then PORT (as 127.0.0.1:$PORT), then DefaultHTTPAddr.
func ResolveDefaultHTTPAddr(getenv func(string) string) string {
	if getenv == nil {
		getenv = os.Getenv
	}
	if vrHTTP := strings.TrimSpace(getenv("VR_HTTP")); vrHTTP != "" {
		if isPortOnly(vrHTTP) {
			return "127.0.0.1:" + vrHTTP
		}
		return vrHTTP
	}
	if port := strings.TrimSpace(getenv("PORT")); port != "" {
		return "127.0.0.1:" + strings.TrimPrefix(port, ":")
	}
	return DefaultHTTPAddr
}

func isPortOnly(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// EnsureServeHTTPArg injects --http=<resolved> into args when the `serve` subcommand
// is invoked without an explicit --http flag.
func EnsureServeHTTPArg(args []string, getenv func(string) string) []string {
	if len(args) < 2 {
		return args
	}

	rootValueFlags := map[string]bool{
		"--dir":           true,
		"--encryptionEnv": true,
		"--queryTimeout":  true,
		"--public-url":    true,
	}
	serveValueFlags := map[string]bool{
		"--http":    true,
		"--https":   true,
		"--origins": true,
	}

	serveIdx := -1
	for i := 1; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			break
		}
		if strings.HasPrefix(arg, "-") {
			if rootValueFlags[arg] {
				i++
			}
			continue
		}
		if arg == "serve" {
			serveIdx = i
		}
		break
	}
	if serveIdx == -1 {
		return args
	}

	hasDomainArg := false
	for i := serveIdx + 1; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			break
		}
		if arg == "--http" || strings.HasPrefix(arg, "--http=") {
			return args
		}
		if arg == "-h" || arg == "--help" {
			return args
		}
		if strings.HasPrefix(arg, "-") {
			if rootValueFlags[arg] || serveValueFlags[arg] {
				i++
			}
			continue
		}
		hasDomainArg = true
	}

	if getenv == nil {
		getenv = os.Getenv
	}
	if hasDomainArg && strings.TrimSpace(getenv("VR_HTTP")) == "" && strings.TrimSpace(getenv("PORT")) == "" {
		return args
	}

	resolved := ResolveDefaultHTTPAddr(getenv)
	out := make([]string, 0, len(args)+1)
	out = append(out, args[:serveIdx+1]...)
	out = append(out, "--http="+resolved)
	out = append(out, args[serveIdx+1:]...)
	return out
}

// New constructs a configured PocketBase app + core.Service ready to call app.Start().
func New(opts Options) (*pocketbase.PocketBase, *core.Service, error) {
	os.Args = EnsureServeHTTPArg(os.Args, os.Getenv)
	app := pocketbase.New()
	var publicURLFlag string
	var noOpenFlag bool
	var tunnelEnabled bool
	app.RootCmd.PersistentFlags().StringVar(&publicURLFlag, "public-url", "", "Public URL for webhooks (e.g. https://xyz.trycloudflare.com)")
	app.RootCmd.PersistentFlags().BoolVar(&noOpenFlag, "no-open", false, "Disable automatically opening the browser on serve")
	app.RootCmd.PersistentFlags().BoolVar(&tunnelEnabled, "tunnel", true, "Automatically start a Cloudflare Quick Tunnel when no --public-url is set")

	encKey := os.Getenv("VR_ENCRYPTION_KEY")
	if encKey == "" {
		var err error
		encKey, err = resolveOrGenerateKey(app.DataDir(), app.Logger())
		if err != nil {
			return nil, nil, err
		}
	}
	cipher, err := core.NewCipher(encKey)
	if err != nil {
		return nil, nil, err
	}
	providers := append(CommunityProviders(), ProStubProviders()...)
	providers = append(providers, opts.ExtraProviders...)
	sources := append(CommunitySources(), opts.ExtraSources...)
	strats := append(strategies.All(), opts.ExtraStrategies...)
	notifiers := append(ProStubNotifiers(), opts.ExtraNotifiers...)

	publicURL := opts.PublicURL
	if publicURL == "" {
		publicURL = os.Getenv("VR_PUBLIC_URL")
	}

	svc := &core.Service{
		App:          app,
		Cipher:       cipher,
		Registry:     core.NewRegistry(providers...),
		Sources:      core.NewSourceRegistry(sources...),
		Strategies:   core.NewStrategyRegistry(strats...),
		Notifiers:    core.NewNotifierRegistry(notifiers...),
		Entitlements: opts.Entitlements,
		PublicURL:    publicURL,
	}
	tunnelMgr := NewTunnelManager(app.DataDir(), app.Logger())
	tunnelCtx, cancelTunnel := context.WithCancel(context.Background())

	app.OnServe().BindFunc(func(se *pbcore.ServeEvent) error {
		if publicURLFlag != "" {
			svc.SetPublicURL(strings.TrimRight(publicURLFlag, "/"))
		}
		se.Router.GET(core.APIPrefix+"/version", func(e *pbcore.RequestEvent) error {
			return e.JSON(http.StatusOK, map[string]string{
				"version": "v0.1.0",
				"commit":  "c49299a",
				"status":  "ok",
				"app":     "VersionRadar",
			})
		})
		if err := se.Next(); err != nil {
			return err
		}
		if tunnelEnabled && svc.GetPublicURL() == "" && flag.Lookup("test.v") == nil {
			listenAddr := resolveTunnelListenAddr(se)
			go func() {
				if err := tunnelMgr.Start(tunnelCtx, listenAddr, func(url string) {
					svc.SetPublicURL(url)
					app.Logger().Info("Cloudflare Quick Tunnel ready: " + url)
				}); err != nil && tunnelCtx.Err() == nil {
					app.Logger().Warn("Cloudflare Quick Tunnel exited", "error", err)
				}
			}()
		}
		if flag.Lookup("test.v") == nil && !noOpenFlag {
			go func() {
				time.Sleep(400 * time.Millisecond)
				openBrowser(resolveBrowseURL(app, se, svc.GetPublicURL()))
			}()
		}
		return nil
	})
	app.OnTerminate().BindFunc(func(te *pbcore.TerminateEvent) error {
		cancelTunnel()
		if err := tunnelMgr.Stop(); err != nil {
			app.Logger().Warn("Failed to stop Cloudflare Quick Tunnel", "error", err)
		}
		return te.Next()
	})
	registerBranding(app)
	svc.Bind(app)
	if err := RegisterUI(app, opts.CustomUIFS); err != nil {
		return nil, nil, err
	}
	return app, svc, nil
}

func resolveTunnelListenAddr(se *pbcore.ServeEvent) string {
	if se != nil && se.Server != nil && se.Server.Addr != "" {
		host, port, err := net.SplitHostPort(se.Server.Addr)
		if err == nil && port != "" {
			if host == "" || host == "0.0.0.0" || host == "::" {
				host = "127.0.0.1"
			}
			return net.JoinHostPort(host, port)
		}
		return se.Server.Addr
	}
	return DefaultHTTPAddr
}

func resolveBrowseURL(app pbcore.App, se *pbcore.ServeEvent, publicURL string) string {
	base := "http://" + DefaultHTTPAddr
	if se != nil && se.Server != nil && se.Server.Addr != "" {
		host, port, err := net.SplitHostPort(se.Server.Addr)
		if err == nil {
			if host == "" || host == "0.0.0.0" || host == "::" {
				host = "127.0.0.1"
			}
			switch port {
			case "https", "443":
				base = "https://" + net.JoinHostPort(host, port)
			case "http":
				base = "http://" + host
			default:
				if port != "" {
					base = "http://" + net.JoinHostPort(host, port)
				}
			}
		}
	} else if publicURL != "" {
		base = strings.TrimRight(publicURL, "/")
	}
	count, _ := app.CountRecords(pbcore.CollectionNameSuperusers)
	if count == 0 {
		return base + "/_/"
	}
	return base + "/"
}

func openBrowser(url string) {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "windows":
		cmd = exec.Command("rundll32", "url.dll,FileProtocolHandler", url)
	case "darwin":
		cmd = exec.Command("open", url)
	default:
		cmd = exec.Command("xdg-open", url)
	}
	_ = cmd.Start()
}

// resolveOrGenerateKey loads the persisted base64 encryption key from dataDir/encryption.key,
// or generates, persists (0600), and returns a new 32-byte key if none exists yet.
func resolveOrGenerateKey(dataDir string, logger *slog.Logger) (string, error) {
	if err := os.MkdirAll(dataDir, 0700); err != nil {
		return "", err
	}
	keyPath := filepath.Join(dataDir, "encryption.key")
	data, err := os.ReadFile(keyPath)
	if err == nil {
		return strings.TrimSpace(string(data)), nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}

	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	key := base64.StdEncoding.EncodeToString(raw)
	if err := os.WriteFile(keyPath, []byte(key), 0600); err != nil {
		return "", err
	}
	if logger != nil {
		logger.Info("No VR_ENCRYPTION_KEY set: generated and persisted key to " + keyPath)
	}
	return key, nil
}
