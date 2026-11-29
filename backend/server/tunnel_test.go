package server

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	pbcore "github.com/pocketbase/pocketbase/core"
)

func TestParseTunnelURL(t *testing.T) {
	cases := []struct {
		name  string
		input string
		want  string
	}{
		{
			name: "standard cloudflared quick tunnel banner",
			input: `2026-11-29T19:00:00Z INF +--------------------------------------------------------------------------------------------+
2026-11-29T19:00:00Z INF |  Your quick Tunnel has been created! Visit it at (it may take some time to be reachable):  |
2026-11-29T19:00:00Z INF |  https://gentle-river-42-radar.trycloudflare.com                                           |
2026-11-29T19:00:00Z INF +--------------------------------------------------------------------------------------------+`,
			want: "https://gentle-river-42-radar.trycloudflare.com",
		},
		{
			name:  "single line with alphanumeric and hyphen subdomain",
			input: "INF |  https://a1-b2-c3.trycloudflare.com  |",
			want:  "https://a1-b2-c3.trycloudflare.com",
		},
		{
			name:  "ignores http non-https URL",
			input: "http://plain-http.trycloudflare.com",
			want:  "",
		},
		{
			name:  "ignores unrelated cloudflare URL",
			input: "INF Requesting new quick Tunnel on trycloudflare.com...",
			want:  "",
		},
		{
			name:  "ignores empty input",
			input: "",
			want:  "",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := ParseTunnelURL(tc.input); got != tc.want {
				t.Fatalf("ParseTunnelURL() = %q, want %q", got, tc.want)
			}
		})
	}
}

func makeTestTGZ(t *testing.T, name string, data []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	gw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gw)
	if err := tw.WriteHeader(&tar.Header{
		Name: name,
		Mode: 0755,
		Size: int64(len(data)),
	}); err != nil {
		t.Fatalf("tar WriteHeader: %v", err)
	}
	if _, err := tw.Write(data); err != nil {
		t.Fatalf("tar Write: %v", err)
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("tar Close: %v", err)
	}
	if err := gw.Close(); err != nil {
		t.Fatalf("gzip Close: %v", err)
	}
	return buf.Bytes()
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func TestTunnelManagerBinaryResolutionAndDownload(t *testing.T) {
	t.Run("prefers LookPath over dataDir and homeDir", func(t *testing.T) {
		dataDir := t.TempDir()
		homeDir := t.TempDir()

		mgr := NewTunnelManager(dataDir, nil)
		mgr.goos = "linux"
		mgr.goarch = "amd64"
		mgr.lookPathFn = func(file string) (string, error) {
			if file != "cloudflared" {
				t.Fatalf("expected LookPath(\"cloudflared\"), got %q", file)
			}
			return "/usr/local/bin/cloudflared", nil
		}
		mgr.homeDirFn = func() (string, error) { return homeDir, nil }

		got, err := mgr.resolveOrDownloadBinary(context.Background())
		if err != nil {
			t.Fatalf("resolveOrDownloadBinary failed: %v", err)
		}
		if got != "/usr/local/bin/cloudflared" {
			t.Fatalf("got %q, want %q", got, "/usr/local/bin/cloudflared")
		}
	})

	t.Run("falls back to dataDir/bin before homeDir", func(t *testing.T) {
		dataDir := t.TempDir()
		homeDir := t.TempDir()

		dataBin := filepath.Join(dataDir, "bin", "cloudflared")
		if err := os.MkdirAll(filepath.Dir(dataBin), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(dataBin, []byte("bin"), 0755); err != nil {
			t.Fatal(err)
		}

		homeBin := filepath.Join(homeDir, ".versionradar", "bin", "cloudflared")
		if err := os.MkdirAll(filepath.Dir(homeBin), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(homeBin, []byte("home-bin"), 0755); err != nil {
			t.Fatal(err)
		}

		mgr := NewTunnelManager(dataDir, nil)
		mgr.goos = "linux"
		mgr.goarch = "amd64"
		mgr.lookPathFn = func(string) (string, error) { return "", exec.ErrNotFound }
		mgr.homeDirFn = func() (string, error) { return homeDir, nil }

		got, err := mgr.resolveOrDownloadBinary(context.Background())
		if err != nil {
			t.Fatalf("resolveOrDownloadBinary failed: %v", err)
		}
		if got != dataBin {
			t.Fatalf("got %q, want %q", got, dataBin)
		}
	})

	t.Run("falls back to $HOME/.versionradar/bin", func(t *testing.T) {
		dataDir := t.TempDir()
		homeDir := t.TempDir()

		homeBin := filepath.Join(homeDir, ".versionradar", "bin", "cloudflared")
		if err := os.MkdirAll(filepath.Dir(homeBin), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(homeBin, []byte("home-bin"), 0755); err != nil {
			t.Fatal(err)
		}

		mgr := NewTunnelManager(dataDir, nil)
		mgr.goos = "linux"
		mgr.goarch = "amd64"
		mgr.lookPathFn = func(string) (string, error) { return "", exec.ErrNotFound }
		mgr.homeDirFn = func() (string, error) { return homeDir, nil }

		got, err := mgr.resolveOrDownloadBinary(context.Background())
		if err != nil {
			t.Fatalf("resolveOrDownloadBinary failed: %v", err)
		}
		if got != homeBin {
			t.Fatalf("got %q, want %q", got, homeBin)
		}
	})

	t.Run("auto-downloads per platform when missing", func(t *testing.T) {
		tgzPayload := makeTestTGZ(t, "./cloudflared", []byte("darwin-cloudflared-binary"))
		rawLinuxPayload := []byte("linux-cloudflared-binary")
		rawWinPayload := []byte("windows-cloudflared-binary")

		client := &http.Client{
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				var body []byte
				status := http.StatusOK
				switch r.URL.Path {
				case "/cloudflared-darwin-arm64.tgz", "/cloudflared-darwin-amd64.tgz":
					body = tgzPayload
				case "/cloudflared-linux-amd64", "/cloudflared-linux-arm64":
					body = rawLinuxPayload
				case "/cloudflared-windows-amd64.exe":
					body = rawWinPayload
				default:
					status = http.StatusNotFound
				}
				return &http.Response{
					StatusCode: status,
					Body:       io.NopCloser(bytes.NewReader(body)),
					Header:     make(http.Header),
				}, nil
			}),
		}

		cases := []struct {
			goos     string
			goarch   string
			wantFile string
			wantBody []byte
		}{
			{"darwin", "arm64", "cloudflared", []byte("darwin-cloudflared-binary")},
			{"darwin", "amd64", "cloudflared", []byte("darwin-cloudflared-binary")},
			{"linux", "amd64", "cloudflared", rawLinuxPayload},
			{"linux", "arm64", "cloudflared", rawLinuxPayload},
			{"windows", "amd64", "cloudflared.exe", rawWinPayload},
		}

		for _, tc := range cases {
			t.Run(tc.goos+"/"+tc.goarch, func(t *testing.T) {
				dataDir := t.TempDir()
				homeDir := t.TempDir()

				mgr := NewTunnelManager(dataDir, nil)
				mgr.goos = tc.goos
				mgr.goarch = tc.goarch
				mgr.releaseBaseURL = "https://example.test"
				mgr.httpClient = client
				mgr.lookPathFn = func(string) (string, error) { return "", exec.ErrNotFound }
				mgr.homeDirFn = func() (string, error) { return homeDir, nil }

				got, err := mgr.resolveOrDownloadBinary(context.Background())
				if err != nil {
					t.Fatalf("resolveOrDownloadBinary failed: %v", err)
				}
				wantPath := filepath.Join(dataDir, "bin", tc.wantFile)
				if got != wantPath {
					t.Fatalf("got path %q, want %q", got, wantPath)
				}
				content, err := os.ReadFile(got)
				if err != nil {
					t.Fatalf("read downloaded binary: %v", err)
				}
				if !bytes.Equal(content, tc.wantBody) {
					t.Fatalf("downloaded content = %q, want %q", content, tc.wantBody)
				}
				info, err := os.Stat(got)
				if err != nil {
					t.Fatalf("stat downloaded binary: %v", err)
				}
				if runtime.GOOS != "windows" && info.Mode().Perm() != 0755 {
					t.Fatalf("expected mode 0755, got %o", info.Mode().Perm())
				}
			})
		}
	})
}

// TestTunnelHelperProcess acts as a mock cloudflared subprocess for Start/Stop lifecycle tests.
func TestTunnelHelperProcess(t *testing.T) {
	if os.Getenv("GO_WANT_TUNNEL_HELPER") != "1" {
		return
	}

	mode := os.Getenv("TUNNEL_HELPER_MODE")
	if mode == "fail" {
		fmt.Fprintln(os.Stderr, "ERR simulated startup failure")
		os.Exit(2)
	}

	// Emit banner on stderr and extra traffic on both stdout and stderr to exercise pipe draining.
	fmt.Fprintln(os.Stderr, "2026-11-29T19:00:00Z INF +--------------------------------------------------------------------------------------------+")
	fmt.Fprintln(os.Stderr, "2026-11-29T19:00:00Z INF |  Your quick Tunnel has been created! Visit it at (it may take some time to be reachable):  |")
	fmt.Fprintln(os.Stderr, "2026-11-29T19:00:00Z INF |  https://mock-quick-tunnel-99.trycloudflare.com                                            |")
	fmt.Fprintln(os.Stderr, "2026-11-29T19:00:00Z INF +--------------------------------------------------------------------------------------------+")

	// Write enough output across stdout/stderr to verify pipes are continuously drained without deadlocking.
	padding := strings.Repeat("x", 1024)
	for i := 0; i < 128; i++ {
		fmt.Fprintf(os.Stdout, "stdout-log-%d %s\n", i, padding)
		fmt.Fprintf(os.Stderr, "stderr-log-%d %s\n", i, padding)
	}

	// Wait for interrupt signal to simulate a long-lived tunnel process.
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt)
	<-sigCh
	os.Exit(0)
}

func TestTunnelManagerStartStopLifecycle(t *testing.T) {
	t.Run("Stop when idle is a no-op", func(t *testing.T) {
		mgr := NewTunnelManager(t.TempDir(), nil)
		if err := mgr.Stop(); err != nil {
			t.Fatalf("expected nil from Stop() when not running, got %v", err)
		}
	})

	t.Run("starts mock cloudflared, parses URL, drains pipes, and stops cleanly", func(t *testing.T) {
		dataDir := t.TempDir()
		binPath := filepath.Join(dataDir, "bin", cloudflaredBinaryName(runtime.GOOS))
		if err := os.MkdirAll(filepath.Dir(binPath), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(binPath, []byte("mock"), 0755); err != nil {
			t.Fatal(err)
		}

		var gotBin string
		var gotArgs []string
		var cmdMu sync.Mutex

		mgr := NewTunnelManager(dataDir, nil)
		mgr.lookPathFn = func(string) (string, error) { return "", exec.ErrNotFound }
		mgr.commandContextFn = func(ctx context.Context, name string, args ...string) *exec.Cmd {
			cmdMu.Lock()
			gotBin = name
			gotArgs = append([]string(nil), args...)
			cmdMu.Unlock()

			cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=TestTunnelHelperProcess")
			cmd.Env = append(os.Environ(), "GO_WANT_TUNNEL_HELPER=1")
			return cmd
		}

		urlCh := make(chan string, 4)
		var urlCount atomic.Int32
		startErrCh := make(chan error, 1)

		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()

		go func() {
			startErrCh <- mgr.Start(ctx, "127.0.0.1:18899", func(u string) {
				urlCount.Add(1)
				urlCh <- u
			})
		}()

		select {
		case gotURL := <-urlCh:
			if gotURL != "https://mock-quick-tunnel-99.trycloudflare.com" {
				t.Fatalf("got URL %q, want %q", gotURL, "https://mock-quick-tunnel-99.trycloudflare.com")
			}
		case err := <-startErrCh:
			t.Fatalf("Start exited unexpectedly before emitting URL: %v", err)
		case <-ctx.Done():
			t.Fatalf("timed out waiting for tunnel URL")
		}

		cmdMu.Lock()
		if gotBin != binPath {
			cmdMu.Unlock()
			t.Fatalf("command binary = %q, want %q", gotBin, binPath)
		}
		wantArgs := []string{"tunnel", "--no-autoupdate", "--url", "http://127.0.0.1:18899"}
		if !slices.Equal(gotArgs, wantArgs) {
			cmdMu.Unlock()
			t.Fatalf("command args = %v, want %v", gotArgs, wantArgs)
		}
		cmdMu.Unlock()

		// Starting a second time while running should fail cleanly.
		if err := mgr.Start(ctx, "127.0.0.1:18899", nil); err == nil {
			t.Fatal("expected error when calling Start while already running")
		}

		if err := mgr.Stop(); err != nil {
			t.Fatalf("Stop() returned error: %v", err)
		}

		select {
		case err := <-startErrCh:
			if err != nil {
				t.Fatalf("expected Start() to return nil after Stop(), got %v", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for Start() to exit after Stop()")
		}

		if n := urlCount.Load(); n != 1 {
			t.Fatalf("expected onURL to be called once, got %d", n)
		}
	})

	t.Run("returns error when cloudflared exits non-zero unexpectedly", func(t *testing.T) {
		dataDir := t.TempDir()
		binPath := filepath.Join(dataDir, "bin", cloudflaredBinaryName(runtime.GOOS))
		if err := os.MkdirAll(filepath.Dir(binPath), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(binPath, []byte("mock"), 0755); err != nil {
			t.Fatal(err)
		}

		mgr := NewTunnelManager(dataDir, nil)
		mgr.lookPathFn = func(string) (string, error) { return "", exec.ErrNotFound }
		mgr.commandContextFn = func(ctx context.Context, name string, args ...string) *exec.Cmd {
			cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=TestTunnelHelperProcess")
			cmd.Env = append(os.Environ(), "GO_WANT_TUNNEL_HELPER=1", "TUNNEL_HELPER_MODE=fail")
			return cmd
		}

		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		err := mgr.Start(ctx, "127.0.0.1:18899", nil)
		if err == nil {
			t.Fatal("expected non-nil error when mock cloudflared exits with status 2")
		}
		var exitErr *exec.ExitError
		if !errors.As(err, &exitErr) {
			t.Fatalf("expected *exec.ExitError, got %T (%v)", err, err)
		}
	})
}

func TestTunnelFlagRegistrationAndTerminateHook(t *testing.T) {
	t.Setenv("VR_ENCRYPTION_KEY", base64.StdEncoding.EncodeToString([]byte(strings.Repeat("k", 32))))

	origArgs := os.Args
	os.Args = []string{"versionradar", "--dir=" + t.TempDir()}
	t.Cleanup(func() { os.Args = origArgs })

	app, _, err := New(Options{})
	if err != nil {
		t.Fatalf("server.New failed: %v", err)
	}

	tunnelFlag := app.RootCmd.PersistentFlags().Lookup("tunnel")
	if tunnelFlag == nil {
		t.Fatal("expected --tunnel persistent flag to be registered on app.RootCmd")
	}
	if tunnelFlag.DefValue != "true" {
		t.Fatalf("expected --tunnel default value to be \"true\", got %q", tunnelFlag.DefValue)
	}
	if err := app.RootCmd.PersistentFlags().Set("tunnel", "false"); err != nil {
		t.Fatalf("failed to set --tunnel=false: %v", err)
	}

	if err := app.Bootstrap(); err != nil {
		t.Fatalf("app.Bootstrap failed: %v", err)
	}
	t.Cleanup(func() { _ = app.ResetBootstrapState() })

	if err := app.OnTerminate().Trigger(&pbcore.TerminateEvent{App: app}, func(e *pbcore.TerminateEvent) error {
		return nil
	}); err != nil {
		t.Fatalf("OnTerminate hook failed: %v", err)
	}
}
