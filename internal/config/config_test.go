package config_test

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/rishab/taskify/internal/config"
)

func TestInitAndFindProjectRoot(t *testing.T) {
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, ".git"), 0o755); err != nil {
		t.Fatalf("mkdir .git: %v", err)
	}
	subdir := filepath.Join(root, "a", "b")
	if err := os.MkdirAll(subdir, 0o755); err != nil {
		t.Fatalf("mkdir subdir: %v", err)
	}

	// Before tasks.duckdb exists, FindProjectRoot must return false.
	if found, ok := config.FindProjectRoot(subdir); ok || found != "" {
		t.Fatalf("expected FindProjectRoot to return false before init, got (%q, %v)", found, ok)
	}

	gotRoot, err := config.InitProject(subdir)
	if err != nil {
		t.Fatalf("InitProject first call: %v", err)
	}
	if gotRoot != root {
		t.Fatalf("expected resolved root %q, got %q", root, gotRoot)
	}

	paths := config.Paths(root)
	if paths.Dir != filepath.Join(root, ".taskify") ||
		paths.DB != filepath.Join(root, ".taskify", "tasks.duckdb") ||
		paths.Config != filepath.Join(root, ".taskify", "config.json") ||
		paths.Socket != filepath.Join(root, ".taskify", "taskify.sock") ||
		paths.PID != filepath.Join(root, ".taskify", "taskify.pid") {
		t.Fatalf("unexpected ProjectPaths: %+v", paths)
	}

	rawCfg, err := os.ReadFile(paths.Config)
	if err != nil {
		t.Fatalf("read config.json: %v", err)
	}
	var parsed map[string]any
	if err := json.Unmarshal(rawCfg, &parsed); err != nil {
		t.Fatalf("unmarshal config.json: %v", err)
	}
	if parsed["permission_audits"] != false ||
		parsed["sync_mode"] != "soft" ||
		parsed["idle_timeout_minutes"] != float64(15) ||
		parsed["default_claim_ttl_minutes"] != float64(30) {
		t.Fatalf("unexpected default config.json contents: %s", string(rawCfg))
	}

	// Calling InitProject a second time must be idempotent for .gitignore.
	if _, err := config.InitProject(subdir); err != nil {
		t.Fatalf("InitProject second call: %v", err)
	}
	gitignoreBytes, err := os.ReadFile(filepath.Join(root, ".gitignore"))
	if err != nil {
		t.Fatalf("read .gitignore: %v", err)
	}
	if count := strings.Count(string(gitignoreBytes), ".taskify/"); count != 1 {
		t.Fatalf("expected .taskify/ exactly once in .gitignore, got %d in %q", count, string(gitignoreBytes))
	}

	// Still false until tasks.duckdb exists.
	if _, ok := config.FindProjectRoot(subdir); ok {
		t.Fatalf("expected FindProjectRoot false when tasks.duckdb missing")
	}

	// Create tasks.duckdb and verify FindProjectRoot locates root from subdir.
	if err := os.WriteFile(paths.DB, []byte{}, 0o644); err != nil {
		t.Fatalf("create dummy tasks.duckdb: %v", err)
	}
	found, ok := config.FindProjectRoot(subdir)
	if !ok || found != root {
		t.Fatalf("expected FindProjectRoot(%q) = (%q, true), got (%q, %v)", subdir, root, found, ok)
	}
}

func TestInitProjectNonGitFallback(t *testing.T) {
	dir := t.TempDir()
	gotRoot, err := config.InitProject(dir)
	if err != nil {
		t.Fatalf("InitProject non-git: %v", err)
	}
	if gotRoot != dir {
		t.Fatalf("expected %q, got %q", dir, gotRoot)
	}
}

func TestLoadSaveConfig(t *testing.T) {
	root := t.TempDir()
	if _, err := config.InitProject(root); err != nil {
		t.Fatalf("InitProject: %v", err)
	}

	cfg, err := config.LoadConfig(root)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if cfg != config.DefaultConfig() {
		t.Fatalf("expected DefaultConfig %+v, got %+v", config.DefaultConfig(), cfg)
	}

	cfg.PermissionAudits = true
	cfg.SyncMode = "strict"
	if err := config.SaveConfig(root, cfg); err != nil {
		t.Fatalf("SaveConfig valid: %v", err)
	}

	reloaded, err := config.LoadConfig(root)
	if err != nil {
		t.Fatalf("LoadConfig after save: %v", err)
	}
	if reloaded != cfg {
		t.Fatalf("expected %+v, got %+v", cfg, reloaded)
	}

	invalid := cfg
	invalid.SyncMode = "bogus"
	if err := config.SaveConfig(root, invalid); err == nil {
		t.Fatalf("expected error for invalid SyncMode, got nil")
	}
}

func TestSaveLoadConfigConcurrent(t *testing.T) {
	root := t.TempDir()
	if _, err := config.InitProject(root); err != nil {
		t.Fatalf("InitProject: %v", err)
	}

	variants := []config.Config{
		{
			PermissionAudits:       false,
			SyncMode:               "soft",
			IdleTimeoutMinutes:     15,
			DefaultClaimTTLMinutes: 30,
		},
		{
			PermissionAudits:       true,
			SyncMode:               "strict",
			IdleTimeoutMinutes:     45,
			DefaultClaimTTLMinutes: 60,
		},
	}

	const (
		numWriters = 4
		numReaders = 4
		writesEach = 50
		readsEach  = 100
	)

	errCh := make(chan error, numWriters*writesEach+numReaders*readsEach)
	var wg sync.WaitGroup

	for w := 0; w < numWriters; w++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < writesEach; i++ {
				cfg := variants[(id+i)%len(variants)]
				if err := config.SaveConfig(root, cfg); err != nil {
					errCh <- err
					return
				}
			}
		}(w)
	}

	for r := 0; r < numReaders; r++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < readsEach; i++ {
				cfg, err := config.LoadConfig(root)
				if err != nil {
					errCh <- err
					return
				}
				if cfg != variants[0] && cfg != variants[1] {
					errCh <- errors.New("loaded partial or unexpected config")
					return
				}
			}
		}()
	}

	wg.Wait()
	close(errCh)

	for err := range errCh {
		t.Fatalf("concurrent SaveConfig/LoadConfig error: %v", err)
	}

	entries, err := os.ReadDir(config.Paths(root).Dir)
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), "config-") && strings.HasSuffix(entry.Name(), ".tmp") {
			t.Fatalf("leftover temp file found: %s", entry.Name())
		}
	}
}

func TestPathsLongProjectSocket(t *testing.T) {
	short := t.TempDir()
	if got, want := config.Paths(short).Socket, filepath.Join(short, ".taskify", "taskify.sock"); got != want {
		t.Fatalf("short root socket = %q, want %q", got, want)
	}

	newLong := func(name string) string {
		root := filepath.Join(t.TempDir(), name, strings.Repeat("deep-directory-", 8))
		if err := os.MkdirAll(root, 0o755); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		return root
	}
	long := newLong("a")
	paths := config.Paths(long)
	prefix := filepath.Join("/tmp", "taskify-"+strconv.Itoa(os.Getuid())) + "/"
	if len(paths.Socket) > 103 || !strings.HasPrefix(paths.Socket, prefix) {
		t.Fatalf("unexpected fallback socket %q", paths.Socket)
	}
	if filepath.Dir(paths.DB) != paths.Dir || filepath.Dir(paths.Config) != paths.Dir || filepath.Dir(paths.PID) != paths.Dir {
		t.Fatalf("DB, config and PID must stay in .taskify: %+v", paths)
	}
	if again := config.Paths(long).Socket; again != paths.Socket {
		t.Fatalf("socket not stable: %q vs %q", again, paths.Socket)
	}

	t.Setenv("TMPDIR", t.TempDir())
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	if got := config.Paths(long).Socket; got != paths.Socket {
		t.Fatalf("socket changed with environment: %q vs %q", got, paths.Socket)
	}

	link := filepath.Join(newLong("c"), "link")
	if err := os.Symlink(long, link); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	if got := config.Paths(link).Socket; got != paths.Socket {
		t.Fatalf("symlinked root socket %q, want %q", got, paths.Socket)
	}

	if other := config.Paths(newLong("b")).Socket; other == paths.Socket {
		t.Fatalf("different roots share socket %q", other)
	}
}

func TestEnsureSocketDirRejectsUnsafe(t *testing.T) {
	// The unsafe-directory cases live in socket_internal_test.go.
	normal := filepath.Join(t.TempDir(), ".taskify", "taskify.sock")
	if err := config.EnsureSocketDir(normal); err != nil {
		t.Fatalf("EnsureSocketDir normal: %v", err)
	}
	if info, err := os.Stat(filepath.Dir(normal)); err != nil || !info.IsDir() {
		t.Fatalf("parent not created: %v", err)
	}
}
