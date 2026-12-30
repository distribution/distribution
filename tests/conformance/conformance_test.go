//go:build conformance

// Package conformance runs the upstream OCI Distribution Spec v1.1 conformance
// suite against a local distribution server. It requires Docker and is gated
// behind the "conformance" build tag so it does not run in default test suites
// or block CI.
package conformance_test

import (
	"context"
	"embed"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/distribution/distribution/v3/configuration"
	"github.com/distribution/distribution/v3/registry/handlers"
	_ "github.com/distribution/distribution/v3/registry/storage/driver/filesystem"
	_ "github.com/distribution/distribution/v3/registry/storage/driver/inmemory"
	"go.yaml.in/yaml/v2"
)

const conformanceImage = "distribution-oci-conformance:local"

//go:embed assets/Dockerfile assets/oci-conformance.yaml
var assets embed.FS

var (
	buildImageOnce sync.Once
	buildImageErr  error
)

func TestOCIConformance(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping OCI conformance tests in short mode")
	}

	t.Run("inmemory", func(t *testing.T) {
		cfg := baseConfig()
		cfg.Storage["inmemory"] = configuration.Parameters{}
		runConformance(t, "inmemory", cfg)
	})

	t.Run("filesystem", func(t *testing.T) {
		cfg := baseConfig()
		cfg.Storage["filesystem"] = configuration.Parameters{
			"rootdirectory": t.TempDir(),
		}
		runConformance(t, "filesystem", cfg)
	})
}

func baseConfig() *configuration.Configuration {
	cfg := &configuration.Configuration{
		Version: configuration.CurrentVersion,
		Storage: configuration.Storage{
			"delete": configuration.Parameters{
				"enabled": true,
			},
			"cache": configuration.Parameters{
				"blobdescriptor": "inmemory",
			},
		},
	}
	cfg.Log.Level = configuration.Loglevel("warn")
	cfg.HTTP.Secret = "conformance-test-secret"
	return cfg
}

func runConformance(t *testing.T, name string, cfg *configuration.Configuration) {
	t.Helper()

	assetsDir := t.TempDir()
	if err := writeAssets(assetsDir); err != nil {
		t.Fatalf("preparing conformance assets: %v", err)
	}
	requireDocker(t, assetsDir)
	buildConformanceImage(t, assetsDir)

	port := startRegistry(t, cfg)

	resultsDir, err := createResultsDir(name)
	if err != nil {
		t.Fatalf("creating conformance results directory: %v", err)
	}
	t.Logf("OCI conformance reports: %s", resultsDir)

	runID := strconv.FormatInt(time.Now().UnixNano(), 36)
	args := []string{
		"run", "--rm",
		"--add-host=host.docker.internal:host-gateway",
		"-v", filepath.Join(assetsDir, "oci-conformance.yaml") + ":/work/oci-conformance.yaml:ro,z",
		"-v", resultsDir + ":/results:z",
		"-e", fmt.Sprintf("OCI_REGISTRY=host.docker.internal:%d", port),
		"-e", "OCI_REPO1=conformance/" + name + "/" + runID + "/repo1",
		"-e", "OCI_REPO2=conformance/" + name + "/" + runID + "/repo2",
	}
	if currentUser, err := user.Current(); err == nil && currentUser.Uid != "" && currentUser.Gid != "" {
		args = append(args, "--user", currentUser.Uid+":"+currentUser.Gid)
	}
	args = append(args, conformanceImage)

	runCtx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	output, err := runCommand(runCtx, assetsDir, "docker", args...)
	t.Logf("OCI conformance output for %s:\n%s", name, output)
	if err != nil {
		t.Fatalf("OCI conformance failed for %s: %v; reports: %s", name, err, resultsDir)
	}
}

// startRegistry starts the registry under test and returns its TCP port.
// If OCI_CONFORMANCE_REGISTRY_BIN is set, it runs that binary, otherwise it serves the
// handlers in-process.
func startRegistry(t *testing.T, cfg *configuration.Configuration) int {
	t.Helper()

	// Docker must reach this test server through the host gateway.
	var listenConfig net.ListenConfig
	listener, err := listenConfig.Listen(t.Context(), "tcp4", "0.0.0.0:0")
	if err != nil {
		t.Fatalf("listening for registry server: %v", err)
	}
	port := listener.Addr().(*net.TCPAddr).Port

	if bin := os.Getenv("OCI_CONFORMANCE_REGISTRY_BIN"); bin != "" {
		// Release the port so the external binary can bind it.
		_ = listener.Close()
		startRegistryBinary(t, bin, cfg, port)
	} else {
		startRegistryInProcess(t, cfg, listener)
	}
	waitForRegistry(t, fmt.Sprintf("http://127.0.0.1:%d/v2/", port))
	return port
}

func startRegistryInProcess(t *testing.T, cfg *configuration.Configuration, listener net.Listener) {
	t.Helper()

	app := handlers.NewApp(t.Context(), cfg)
	t.Cleanup(func() {
		if err := app.Shutdown(); err != nil {
			t.Errorf("shutting down registry app: %v", err)
		}
	})

	httpServer := &http.Server{
		Handler:           app,
		ReadHeaderTimeout: 30 * time.Second,
		IdleTimeout:       120 * time.Second,
	}
	serveErr := make(chan error, 1)
	go func() {
		serveErr <- httpServer.Serve(listener)
	}()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := httpServer.Shutdown(ctx); err != nil {
			t.Errorf("shutting down HTTP server: %v", err)
			_ = httpServer.Close()
		}
		select {
		case err := <-serveErr:
			if err != nil && !errors.Is(err, http.ErrServerClosed) {
				t.Errorf("serving registry: %v", err)
			}
		case <-time.After(time.Second):
			t.Error("timed out waiting for HTTP server to stop")
		}
	})
}

// startRegistryBinary runs an installed registry binary on the given port.
func startRegistryBinary(t *testing.T, bin string, cfg *configuration.Configuration, port int) {
	t.Helper()

	cfg.HTTP.Addr = fmt.Sprintf("0.0.0.0:%d", port)
	data, err := yaml.Marshal(cfg)
	if err != nil {
		t.Fatalf("marshaling registry configuration: %v", err)
	}
	configPath := filepath.Join(t.TempDir(), "config.yml")
	if err := os.WriteFile(configPath, data, 0o600); err != nil {
		t.Fatalf("writing registry configuration: %v", err)
	}

	cmd := exec.Command(bin, "serve", configPath)
	cmd.Stdout = os.Stderr
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		t.Fatalf("starting %s: %v", bin, err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Signal(syscall.SIGTERM)
		_ = cmd.Wait()
	})
}

func writeAssets(dir string) error {
	for _, name := range []string{"Dockerfile", "oci-conformance.yaml"} {
		data, err := assets.ReadFile("assets/" + name)
		if err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(dir, name), data, 0o600); err != nil {
			return err
		}
	}
	return nil
}

func createResultsDir(name string) (string, error) {
	resultsRoot := os.Getenv("OCI_CONFORMANCE_RESULTS")
	if resultsRoot == "" {
		resultsRoot = "results"
	} else if !filepath.IsAbs(resultsRoot) {
		return "", fmt.Errorf("OCI_CONFORMANCE_RESULTS must be an absolute path")
	}
	base, err := filepath.Abs(filepath.Join(resultsRoot, name))
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(base, 0o750); err != nil {
		return "", err
	}
	return os.MkdirTemp(base, "run-")
}

func requireDocker(t *testing.T, root string) {
	t.Helper()
	if output, err := runCommand(context.Background(), root, "docker", "version"); err != nil {
		t.Fatalf("Docker is required for conformance tests: %v\n%s", err, output)
	}
}

func buildConformanceImage(t *testing.T, root string) {
	t.Helper()
	buildImageOnce.Do(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
		defer cancel()
		output, err := runCommand(ctx, root, "docker", "build",
			"-f", "Dockerfile",
			"-t", conformanceImage,
			".",
		)
		if err != nil {
			buildImageErr = fmt.Errorf("building OCI conformance image: %w\n%s", err, output)
		}
	})
	if buildImageErr != nil {
		t.Fatal(buildImageErr)
	}
}

func waitForRegistry(t *testing.T, registryURL string) {
	t.Helper()
	client := &http.Client{Timeout: time.Second}
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, registryURL, nil)
	if err != nil {
		t.Fatalf("creating registry readiness request: %v", err)
	}
	deadline := time.Now().Add(30 * time.Second)
	var lastErr error
	for time.Now().Before(deadline) {
		resp, err := client.Do(req)
		if err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return
			}
			lastErr = fmt.Errorf("status %s", resp.Status)
		} else {
			lastErr = err
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for registry %s: %v", registryURL, lastErr)
}

func runCommand(ctx context.Context, dir, name string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Dir = dir
	output, err := cmd.CombinedOutput()
	if err != nil {
		return string(output), fmt.Errorf("%s %s: %w", name, strings.Join(args, " "), err)
	}
	return string(output), nil
}
