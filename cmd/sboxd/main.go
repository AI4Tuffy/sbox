// sboxd serves the embedded workbench and launches isolated tasks.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"runtime/debug"
	"sbox/internal/control"
	"sbox/internal/proxy"
	"sbox/internal/runtime"
	"sbox/internal/state"
	"sbox/web"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// systemd credentials can be passed by a host-only socket or inherited from
// the unit manager. A legacy environment credential is consumed before any
// task runtime, helper, or agent process is launched.
func modelKey() (string, error) {
	fallback := os.Getenv("SBOX_MODEL_KEY")
	if err := os.Unsetenv("SBOX_MODEL_KEY"); err != nil {
		return "", err
	}
	dir := os.Getenv("CREDENTIALS_DIRECTORY")
	if dir == "" {
		return fallback, nil
	}
	key, err := os.OpenFile(filepath.Join(dir, "sbox-model-key"), os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if errors.Is(err, os.ErrNotExist) {
		return fallback, nil
	}
	if err != nil {
		return "", err
	}
	defer key.Close()
	info, err := key.Stat()
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() {
		return "", errors.New("model credential must be a regular file")
	}
	const limit = 16 << 10
	raw, err := io.ReadAll(io.LimitReader(key, limit+1))
	if err != nil {
		return "", err
	}
	if len(raw) > limit {
		return "", errors.New("model credential exceeds 16 KiB")
	}
	value := strings.TrimSuffix(strings.TrimSuffix(string(raw), "\n"), "\r")
	if value == "" || strings.ContainsAny(value, "\r\n\x00") {
		return "", errors.New("model credential is empty or contains a line break or NUL")
	}
	return value, nil
}

// The caller holds daemon.lock. Publish a complete, durable first-login token
// so power loss cannot leave a short credential that blocks future restarts.
func storedAdminToken(root string) (string, error) {
	path := filepath.Join(root, "admin-token")
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err == nil {
		defer f.Close()
		info, err := f.Stat()
		if err != nil {
			return "", err
		}
		if !info.Mode().IsRegular() {
			return "", errors.New("admin token must be a regular file")
		}
		raw, err := io.ReadAll(f)
		if err != nil {
			return "", err
		}
		return strings.TrimSuffix(strings.TrimSuffix(string(raw), "\n"), "\r"), nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	token := state.ID() + state.ID()
	staged, err := os.CreateTemp(root, ".admin-token-")
	if err != nil {
		return "", err
	}
	defer os.Remove(staged.Name())
	_, writeErr := staged.WriteString(token)
	if writeErr == nil {
		writeErr = staged.Sync()
	}
	if err := errors.Join(writeErr, staged.Close()); err != nil {
		return "", err
	}
	if err := os.Rename(staged.Name(), path); err != nil {
		return "", err
	}
	dir, err := os.Open(root)
	if err != nil {
		return "", err
	}
	err = errors.Join(dir.Sync(), dir.Close())
	return token, err
}

func price(key string) int64 {
	s := os.Getenv("SBOX_" + key)
	if s == "" {
		return -1
	}
	n, e := strconv.ParseInt(s, 10, 64)
	if e != nil || n < 0 {
		log.Fatalf("invalid SBOX_%s", key)
	}
	return n
}
func run() error {
	data := flag.String("data", "./state", "private daemon state directory")
	listen := flag.String("listen", "127.0.0.1:8173", "numeric IP address and port for the workbench")
	flag.Parse()
	host, _, e := net.SplitHostPort(*listen)
	if e != nil {
		return e
	}
	ip := net.ParseIP(host)
	if ip == nil {
		return errors.New("listen address must contain a numeric IP")
	}
	root, e := filepath.Abs(*data)
	if e != nil {
		return e
	}
	if e = os.MkdirAll(root, 0700); e != nil {
		return e
	}
	info, e := os.Lstat(root)
	if e != nil {
		return e
	}
	if !info.IsDir() || info.Mode().Perm()&0077 != 0 || info.Sys().(*syscall.Stat_t).Uid != uint32(os.Geteuid()) {
		return errors.New("daemon data directory must be private and owned by daemon")
	}
	lock, e := os.OpenFile(filepath.Join(root, "daemon.lock"), os.O_CREATE|os.O_RDWR, 0600)
	if e != nil {
		return e
	}
	defer lock.Close()
	if e = syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); e != nil {
		return errors.New("another daemon owns this directory")
	}
	token := os.Getenv("SBOX_PASSWORD")
	passwordMode := token != ""
	if token == "" {
		token = os.Getenv("SBOX_ADMIN_PASSWORD")
		passwordMode = token != ""
	}
	_ = os.Unsetenv("SBOX_PASSWORD")
	_ = os.Unsetenv("SBOX_ADMIN_PASSWORD")
	if token == "" {
		token = os.Getenv("SBOX_ADMIN_TOKEN")
	}
	if token == "" {
		token, e = storedAdminToken(root)
		if e != nil {
			return e
		}
		log.Printf("workbench login password file %s", filepath.Join(root, "admin-token"))
	}
	if passwordMode {
		if len(token) < 6 {
			return errors.New("SBOX_PASSWORD must contain at least 6 characters")
		}
	} else if len(token) < 16 {
		return errors.New("admin token must contain at least 16 bytes (or set SBOX_PASSWORD with at least 6 characters)")
	}
	db, e := state.Open(filepath.Join(root, "sbox.sqlite3"))
	if e != nil {
		return e
	}
	defer db.Close()
	key, e := modelKey()
	if e != nil {
		return e
	}
	cfg := proxy.Config{Origin: os.Getenv("SBOX_MODEL_ORIGIN"), Key: key, Tariff: proxy.Tariff{Model: os.Getenv("SBOX_MODEL"), MaxInput: price("MODEL_INPUT_LIMIT"), Input: price("INPUT_NUSD"), Cached: price("CACHED_NUSD"), CacheWrite: price("CACHE_WRITE_NUSD"), Output: price("OUTPUT_NUSD")}}
	if raw := os.Getenv("SBOX_MODEL_TARIFFS"); raw != "" {
		var tariffs []json.RawMessage
		if err := json.Unmarshal([]byte(raw), &tariffs); err != nil {
			log.Fatal("SBOX_MODEL_TARIFFS must be a JSON tariff array")
		}
		cfg.Models = make(map[string]proxy.Tariff, len(tariffs))
		for _, raw := range tariffs {
			price := proxy.Tariff{Input: -1, Cached: -1, CacheWrite: -1, Output: -1}
			if err := json.Unmarshal(raw, &price); err != nil {
				return fmt.Errorf("invalid additional model tariff: %w", err)
			}
			check := cfg
			check.Tariff = price
			if err := check.Check(); err != nil {
				log.Fatal(err)
			}
			if _, ok := cfg.Models[price.Model]; ok || price.Model == cfg.Tariff.Model {
				log.Fatal("duplicate model tariff")
			}
			cfg.Models[price.Model] = price
		}
	}
	if cfg.Key != "" {
		if e = cfg.Check(); e != nil {
			return e
		}
	}
	manager := runtime.New(runtime.ConfigFromEnv())
	recoverCtx, recoverCancel := context.WithTimeout(context.Background(), 15*time.Second)
	e = manager.RecoverWithWorkspaces(recoverCtx, root, db.RestoreIsCommitted)
	recoverCancel()
	if e != nil {
		return e
	}
	defer manager.Close()
	if e = db.Recover(); e != nil {
		return e
	}
	registry, e := proxy.NewRegistry(db, root, cfg)
	if e != nil {
		return e
	}
	core := control.New(db, manager, root, token, cfg)
	core.Registry = registry
	if e = core.StartOrchestration(); e != nil {
		return e
	}
	assets, e := fs.Sub(web.Assets, "dist")
	if e != nil {
		return e
	}
	srv := http.Server{Addr: *listen, Handler: core.HTTP(assets), ReadHeaderTimeout: 5 * time.Second, IdleTimeout: 90 * time.Second, MaxHeaderBytes: 64 << 10}
	network := "tcp6"
	if ip.To4() != nil {
		network = "tcp4"
	}
	ln, e := net.Listen(network, *listen)
	if e != nil {
		return e
	}
	ctx, end := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer end()
	done := make(chan error, 1)
	go func() { done <- srv.Serve(ln) }()
	log.Printf("workbench http://%s", ln.Addr())
	select {
	case <-ctx.Done():
	case e = <-done:
		if !errors.Is(e, http.ErrServerClosed) {
			return e
		}
	}
	deadline, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	core.Quiesce()
	err := srv.Shutdown(deadline)
	return errors.Join(err, core.Close())
}
func main() {
	if os.Getenv("GOMEMLIMIT") == "" {
		debug.SetMemoryLimit(64 << 20)
	}
	if e := run(); e != nil {
		fmt.Fprintln(os.Stderr, e)
		os.Exit(1)
	}
}
