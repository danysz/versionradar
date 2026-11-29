package server

import (
	"archive/tar"
	"bufio"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"time"
)

const defaultCloudflaredReleaseBaseURL = "https://github.com/cloudflare/cloudflared/releases/latest/download"

var tryCloudflareURLRe = regexp.MustCompile(`https://[a-zA-Z0-9-]+\.trycloudflare\.com`)

// ParseTunnelURL extracts the first trycloudflare.com Quick Tunnel URL from cloudflared output.
func ParseTunnelURL(output string) string {
	return tryCloudflareURLRe.FindString(output)
}

// TunnelManager manages the lifecycle of a Cloudflare Quick Tunnel (cloudflared) subprocess.
type TunnelManager struct {
	dataDir string
	logger  *slog.Logger

	mu            sync.Mutex
	running       bool
	stopRequested bool
	cmd           *exec.Cmd
	cancel        context.CancelFunc
	done          chan struct{}

	// Hooks for testability (default to standard library implementations).
	lookPathFn       func(file string) (string, error)
	homeDirFn        func() (string, error)
	httpClient       *http.Client
	releaseBaseURL   string
	goos             string
	goarch           string
	commandContextFn func(ctx context.Context, name string, arg ...string) *exec.Cmd
}

// NewTunnelManager constructs a TunnelManager that stores downloaded binaries under dataDir/bin.
func NewTunnelManager(dataDir string, logger *slog.Logger) *TunnelManager {
	return &TunnelManager{
		dataDir:          dataDir,
		logger:           logger,
		lookPathFn:       exec.LookPath,
		homeDirFn:        defaultHomeDir,
		httpClient:       &http.Client{Timeout: 5 * time.Minute},
		releaseBaseURL:   defaultCloudflaredReleaseBaseURL,
		goos:             runtime.GOOS,
		goarch:           runtime.GOARCH,
		commandContextFn: exec.CommandContext,
	}
}

func defaultHomeDir() (string, error) {
	if h := os.Getenv("HOME"); h != "" {
		return h, nil
	}
	return os.UserHomeDir()
}

func (m *TunnelManager) getGOOS() string {
	if m.goos != "" {
		return m.goos
	}
	return runtime.GOOS
}

func (m *TunnelManager) getGOARCH() string {
	if m.goarch != "" {
		return m.goarch
	}
	return runtime.GOARCH
}

func cloudflaredBinaryName(goos string) string {
	if goos == "windows" {
		return "cloudflared.exe"
	}
	return "cloudflared"
}

func isExecutableFile(path, goos string) bool {
	info, err := os.Stat(path)
	if err != nil || info.IsDir() || info.Size() == 0 {
		return false
	}
	if goos != "windows" && info.Mode()&0111 == 0 {
		return false
	}
	return true
}

func cloudflaredReleaseAsset(goos, goarch string) (asset string, isTGZ bool, err error) {
	switch goos {
	case "darwin":
		switch goarch {
		case "arm64":
			return "cloudflared-darwin-arm64.tgz", true, nil
		case "amd64":
			return "cloudflared-darwin-amd64.tgz", true, nil
		}
	case "linux":
		switch goarch {
		case "amd64":
			return "cloudflared-linux-amd64", false, nil
		case "arm64":
			return "cloudflared-linux-arm64", false, nil
		}
	case "windows":
		if goarch == "amd64" {
			return "cloudflared-windows-amd64.exe", false, nil
		}
	}
	return "", false, fmt.Errorf("unsupported platform for cloudflared auto-download: %s/%s", goos, goarch)
}

func (m *TunnelManager) resolveOrDownloadBinary(ctx context.Context) (string, error) {
	goos := m.getGOOS()
	goarch := m.getGOARCH()
	binName := cloudflaredBinaryName(goos)

	if m.lookPathFn != nil {
		if path, err := m.lookPathFn(binName); err == nil && path != "" {
			return path, nil
		}
	}

	if m.dataDir != "" {
		candidate := filepath.Join(m.dataDir, "bin", binName)
		if isExecutableFile(candidate, goos) {
			return candidate, nil
		}
	}

	if m.homeDirFn != nil {
		if home, err := m.homeDirFn(); err == nil && home != "" {
			candidate := filepath.Join(home, ".versionradar", "bin", binName)
			if isExecutableFile(candidate, goos) {
				return candidate, nil
			}
		}
	}

	if m.dataDir == "" {
		return "", errors.New("cannot download cloudflared: data directory is empty")
	}

	asset, isTGZ, err := cloudflaredReleaseAsset(goos, goarch)
	if err != nil {
		return "", err
	}

	baseURL := m.releaseBaseURL
	if baseURL == "" {
		baseURL = defaultCloudflaredReleaseBaseURL
	}
	downloadURL := strings.TrimRight(baseURL, "/") + "/" + asset

	binDir := filepath.Join(m.dataDir, "bin")
	if err := os.MkdirAll(binDir, 0755); err != nil {
		return "", fmt.Errorf("create bin directory: %w", err)
	}
	destPath := filepath.Join(binDir, binName)

	if m.logger != nil {
		m.logger.Info("Downloading cloudflared binary", "url", downloadURL, "dest", destPath)
	}

	client := m.httpClient
	if client == nil {
		client = &http.Client{Timeout: 5 * time.Minute}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, downloadURL, nil)
	if err != nil {
		return "", fmt.Errorf("build cloudflared download request: %w", err)
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("download cloudflared: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("download cloudflared: unexpected HTTP status %d", resp.StatusCode)
	}

	tmpFile, err := os.CreateTemp(binDir, "cloudflared-download-*")
	if err != nil {
		return "", fmt.Errorf("create temp file for cloudflared: %w", err)
	}
	tmpPath := tmpFile.Name()
	cleanupTmp := true
	defer func() {
		if cleanupTmp {
			_ = os.Remove(tmpPath)
		}
	}()

	if isTGZ {
		err = extractCloudflaredFromTGZ(resp.Body, tmpFile)
	} else {
		_, err = io.Copy(tmpFile, resp.Body)
	}
	if err != nil {
		_ = tmpFile.Close()
		return "", fmt.Errorf("write cloudflared binary: %w", err)
	}
	if err := tmpFile.Close(); err != nil {
		return "", fmt.Errorf("close cloudflared binary: %w", err)
	}
	if err := os.Chmod(tmpPath, 0755); err != nil {
		return "", fmt.Errorf("chmod cloudflared binary: %w", err)
	}
	if err := os.Rename(tmpPath, destPath); err != nil {
		return "", fmt.Errorf("install cloudflared binary: %w", err)
	}
	cleanupTmp = false
	if err := os.Chmod(destPath, 0755); err != nil {
		return "", fmt.Errorf("chmod installed cloudflared binary: %w", err)
	}

	return destPath, nil
}

func extractCloudflaredFromTGZ(r io.Reader, dst io.Writer) error {
	gzr, err := gzip.NewReader(r)
	if err != nil {
		return fmt.Errorf("open gzip stream: %w", err)
	}
	defer gzr.Close()

	tr := tar.NewReader(gzr)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return fmt.Errorf("read tar archive: %w", err)
		}
		if hdr.Typeflag == tar.TypeReg && filepath.Base(hdr.Name) == "cloudflared" {
			if _, err := io.Copy(dst, tr); err != nil {
				return fmt.Errorf("extract cloudflared from tar: %w", err)
			}
			return nil
		}
	}
	return errors.New("cloudflared binary not found in archive")
}

// Start resolves or downloads cloudflared, starts a Quick Tunnel pointing to http://<listenAddr>,
// invokes onURL once the trycloudflare.com URL appears on stdout/stderr, and waits until exit or Stop.
func (m *TunnelManager) Start(ctx context.Context, listenAddr string, onURL func(string)) error {
	if ctx == nil {
		ctx = context.Background()
	}

	m.mu.Lock()
	if m.running {
		m.mu.Unlock()
		return errors.New("tunnel manager is already running")
	}
	runCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	m.running = true
	m.stopRequested = false
	m.cancel = cancel
	m.done = done
	m.mu.Unlock()

	defer func() {
		cancel()
		m.mu.Lock()
		m.running = false
		m.cmd = nil
		m.cancel = nil
		m.done = nil
		m.mu.Unlock()
		close(done)
	}()

	binPath, err := m.resolveOrDownloadBinary(runCtx)
	if err != nil {
		return err
	}

	targetURL := "http://" + strings.TrimPrefix(listenAddr, "http://")
	cmdFactory := m.commandContextFn
	if cmdFactory == nil {
		cmdFactory = exec.CommandContext
	}
	cmd := cmdFactory(runCtx, binPath, "tunnel", "--no-autoupdate", "--url", targetURL)
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		if m.getGOOS() == "windows" {
			return cmd.Process.Kill()
		}
		return cmd.Process.Signal(os.Interrupt)
	}
	cmd.WaitDelay = 3 * time.Second

	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return fmt.Errorf("tunnel stdout pipe: %w", err)
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return fmt.Errorf("tunnel stderr pipe: %w", err)
	}

	m.mu.Lock()
	if m.stopRequested || runCtx.Err() != nil {
		stopped := m.stopRequested
		m.mu.Unlock()
		if stopped {
			return nil
		}
		return runCtx.Err()
	}
	if err := cmd.Start(); err != nil {
		m.mu.Unlock()
		return fmt.Errorf("start cloudflared: %w", err)
	}
	m.cmd = cmd
	m.mu.Unlock()

	var urlOnce sync.Once
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		drainAndScanTunnelPipe(stdout, &urlOnce, onURL)
	}()
	go func() {
		defer wg.Done()
		drainAndScanTunnelPipe(stderr, &urlOnce, onURL)
	}()

	wg.Wait()
	waitErr := cmd.Wait()

	m.mu.Lock()
	stopped := m.stopRequested
	m.mu.Unlock()
	if stopped {
		return nil
	}
	return waitErr
}

func drainAndScanTunnelPipe(r io.Reader, once *sync.Once, onURL func(string)) {
	br := bufio.NewReaderSize(r, 64*1024)
	for {
		line, err := br.ReadString('\n')
		if len(line) > 0 {
			if match := ParseTunnelURL(line); match != "" {
				once.Do(func() {
					if onURL != nil {
						onURL(match)
					}
				})
			}
		}
		if err != nil {
			return
		}
	}
}

// Stop terminates the running cloudflared subprocess cleanly and waits for it to exit.
func (m *TunnelManager) Stop() error {
	m.mu.Lock()
	if !m.running {
		m.mu.Unlock()
		return nil
	}
	m.stopRequested = true
	cancel := m.cancel
	done := m.done
	cmd := m.cmd
	m.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	if done == nil {
		return nil
	}

	timer := time.NewTimer(3 * time.Second)
	defer timer.Stop()

	select {
	case <-done:
		return nil
	case <-timer.C:
		m.mu.Lock()
		if m.cmd != nil {
			cmd = m.cmd
		}
		m.mu.Unlock()
		if cmd != nil && cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
		<-done
		return nil
	}
}
