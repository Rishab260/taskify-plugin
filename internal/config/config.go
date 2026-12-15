package config

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

const (
	dirName    = ".taskify"
	dbFile     = "tasks.duckdb"
	configFile = "config.json"
	sockFile   = "taskify.sock"
	pidFile    = "taskify.pid"
)

// Config represents per-project settings stored in .taskify/config.json.
type Config struct {
	PermissionAudits       bool   `json:"permission_audits"`
	SyncMode               string `json:"sync_mode"`
	IdleTimeoutMinutes     int    `json:"idle_timeout_minutes"`
	DefaultClaimTTLMinutes int    `json:"default_claim_ttl_minutes"`
}

// ProjectPaths holds the resolved paths under <projectRoot>/.taskify/.
type ProjectPaths struct {
	Dir    string
	DB     string
	Config string
	Socket string
	PID    string
}

// DefaultConfig returns the default taskify configuration.
func DefaultConfig() Config {
	return Config{
		PermissionAudits:       false,
		SyncMode:               "soft",
		IdleTimeoutMinutes:     15,
		DefaultClaimTTLMinutes: 30,
	}
}

// maxSocketPathLen is the longest Unix socket path that works on both Linux
// (107 bytes) and macOS (103 bytes).
const maxSocketPathLen = 103

// Paths returns the standard .taskify paths for projectRoot. The socket moves
// to /tmp/taskify-<uid>/ when the default path would be too long to bind.
func Paths(projectRoot string) ProjectPaths {
	dir := filepath.Join(projectRoot, dirName)
	sock := filepath.Join(dir, sockFile)
	if len(sock) > maxSocketPathLen {
		sock = filepath.Join(fallbackSocketDir(), socketHash(projectRoot)+".sock")
	}
	return ProjectPaths{
		Dir:    dir,
		DB:     filepath.Join(dir, dbFile),
		Config: filepath.Join(dir, configFile),
		Socket: sock,
		PID:    filepath.Join(dir, pidFile),
	}
}

// fallbackSocketDir uses a literal /tmp so every process agrees on the path
// regardless of TMPDIR or XDG_RUNTIME_DIR.
func fallbackSocketDir() string {
	return filepath.Join("/tmp", fmt.Sprintf("taskify-%d", os.Getuid()))
}

func socketHash(projectRoot string) string {
	abs, err := filepath.Abs(projectRoot)
	if err != nil {
		abs = projectRoot
	}
	if resolved, err := filepath.EvalSymlinks(abs); err == nil {
		abs = resolved
	}
	sum := sha256.Sum256([]byte(abs))
	return hex.EncodeToString(sum[:])[:16]
}

// EnsureSocketDir creates the directory that will hold socketPath. A fallback
// socket directory under /tmp must be a private directory owned by the current
// user, because other users can create entries in /tmp.
func EnsureSocketDir(socketPath string) error {
	dir := filepath.Dir(socketPath)
	if dir == "" || dir == "." {
		return nil
	}
	if dir != fallbackSocketDir() {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return fmt.Errorf("create socket directory: %w", err)
		}
		return nil
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create socket directory %s: %w", dir, err)
	}
	return checkPrivateDir(dir)
}

func checkPrivateDir(dir string) error {
	info, err := os.Lstat(dir)
	if err != nil {
		return fmt.Errorf("socket directory %s: %w", dir, err)
	}
	if !info.IsDir() {
		return fmt.Errorf("socket directory %s is not a real directory", dir)
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || int(st.Uid) != os.Getuid() {
		return fmt.Errorf("socket directory %s is not owned by the current user", dir)
	}
	if info.Mode().Perm()&0o077 != 0 {
		return fmt.Errorf("socket directory %s must not be accessible by group or others (mode %o)", dir, info.Mode().Perm())
	}
	return nil
}

// FindProjectRoot walks ancestors from cwd looking for .taskify/tasks.duckdb.
func FindProjectRoot(cwd string) (string, bool) {
	dir, err := resolveDir(cwd)
	if err != nil {
		return "", false
	}
	for {
		dbPath := Paths(dir).DB
		if info, err := os.Stat(dbPath); err == nil && !info.IsDir() {
			return dir, true
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", false
		}
		dir = parent
	}
}

// InitProject resolves the git root (or dir if not in a git repo), creates
// .taskify/, writes default config.json if absent, and idempotently adds
// .taskify/ to .gitignore.
func InitProject(dir string) (string, error) {
	absDir, err := resolveDir(dir)
	if err != nil {
		return "", fmt.Errorf("resolve directory: %w", err)
	}

	root := findGitRoot(absDir)
	if root == "" {
		root = absDir
	}

	paths := Paths(root)
	if err := os.MkdirAll(paths.Dir, 0o755); err != nil {
		return "", fmt.Errorf("create %s: %w", paths.Dir, err)
	}

	if _, err := os.Stat(paths.Config); errors.Is(err, os.ErrNotExist) {
		if err := SaveConfig(root, DefaultConfig()); err != nil {
			return "", fmt.Errorf("write default config: %w", err)
		}
	} else if err != nil {
		return "", fmt.Errorf("stat config: %w", err)
	}

	if err := ensureGitignore(root); err != nil {
		return "", fmt.Errorf("update .gitignore: %w", err)
	}

	return root, nil
}

// LoadConfig reads and validates .taskify/config.json under projectRoot.
func LoadConfig(projectRoot string) (Config, error) {
	paths := Paths(projectRoot)
	data, err := os.ReadFile(paths.Config)
	if err != nil {
		return Config{}, fmt.Errorf("read config: %w", err)
	}

	cfg := DefaultConfig()
	if err := json.Unmarshal(data, &cfg); err != nil {
		return Config{}, fmt.Errorf("parse config: %w", err)
	}
	if err := validateConfig(cfg); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

// SaveConfig validates and writes cfg to .taskify/config.json under projectRoot.
func SaveConfig(projectRoot string, cfg Config) error {
	if err := validateConfig(cfg); err != nil {
		return err
	}
	paths := Paths(projectRoot)
	if err := os.MkdirAll(paths.Dir, 0o755); err != nil {
		return fmt.Errorf("create %s: %w", paths.Dir, err)
	}

	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal config: %w", err)
	}
	data = append(data, '\n')

	tmp, err := os.CreateTemp(paths.Dir, "config-*.tmp")
	if err != nil {
		return fmt.Errorf("create temp config: %w", err)
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write temp config: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("sync temp config: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close temp config: %w", err)
	}
	if err := os.Chmod(tmpPath, 0o644); err != nil {
		return fmt.Errorf("chmod temp config: %w", err)
	}
	if err := os.Rename(tmpPath, paths.Config); err != nil {
		return fmt.Errorf("rename temp config: %w", err)
	}
	cleanup = false
	return nil
}

func validateConfig(cfg Config) error {
	switch cfg.SyncMode {
	case "soft", "strict":
	default:
		return fmt.Errorf("invalid sync_mode %q: must be \"soft\" or \"strict\"", cfg.SyncMode)
	}
	if cfg.IdleTimeoutMinutes <= 0 {
		return fmt.Errorf("invalid idle_timeout_minutes %d: must be > 0", cfg.IdleTimeoutMinutes)
	}
	if cfg.DefaultClaimTTLMinutes <= 0 {
		return fmt.Errorf("invalid default_claim_ttl_minutes %d: must be > 0", cfg.DefaultClaimTTLMinutes)
	}
	return nil
}

func resolveDir(dir string) (string, error) {
	if dir == "" {
		return os.Getwd()
	}
	return filepath.Abs(dir)
}

func findGitRoot(startDir string) string {
	dir := startDir
	for {
		if _, err := os.Stat(filepath.Join(dir, ".git")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return ""
		}
		dir = parent
	}
}

func ensureGitignore(root string) error {
	gitignorePath := filepath.Join(root, ".gitignore")
	existing, err := os.ReadFile(gitignorePath)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}

	content := string(existing)
	for _, line := range strings.Split(content, "\n") {
		trimmed := strings.TrimSpace(strings.TrimSuffix(line, "\r"))
		if trimmed == ".taskify/" || trimmed == ".taskify" {
			return nil
		}
	}

	var b strings.Builder
	b.WriteString(content)
	if len(content) > 0 && !strings.HasSuffix(content, "\n") {
		b.WriteByte('\n')
	}
	b.WriteString(".taskify/\n")

	return os.WriteFile(gitignorePath, []byte(b.String()), 0o644)
}
