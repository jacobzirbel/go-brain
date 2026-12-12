// Command go-brain is a self-hosted memory server for Claude and other MCP
// clients: markdown files in namespaces, stored in SQLite, every agent change
// held for human review in a small web UI.
package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"sync"
	"syscall"
	"time"
)

// ── Server ─────────────────────────────────────────────────────────────────────────────

type server struct {
	cfg     config
	store   *SQLiteStore
	tokens  tokenStore
	codes   *codeStore
	limiter *loginLimiter
}

func newServer(cfg config, store *SQLiteStore) *server {
	s := &server{
		cfg:     cfg,
		store:   store,
		tokens:  tokenStore{tokens: map[string]struct{}{}},
		codes:   newCodeStore(),
		limiter: newLoginLimiter(10, 15*time.Minute),
	}
	if cfg.secretKey != "" {
		s.tokens.add(cfg.secretKey) // before persist is set: config-only, never stored
	}
	if store != nil {
		if err := store.EnsureTokenTable(); err != nil {
			log.Printf("token table: %v (tokens will not survive restarts)", err)
		} else {
			s.tokens.persist = store
		}
	}
	return s
}

func (s *server) routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /.well-known/oauth-authorization-server", s.handleMeta)
	mux.HandleFunc("POST /register", s.handleRegister)
	mux.HandleFunc("GET /oauth/authorize", s.handleAuthorizeGet)
	mux.HandleFunc("POST /oauth/authorize", s.handleAuthorizePost)
	mux.HandleFunc("POST /oauth/token", s.handleToken)
	mux.HandleFunc("POST /mcp", s.auth(s.handleMCP))
	mux.HandleFunc("POST /", s.auth(s.handleMCP))
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok", "server": "go-brain", "version": version})
	})
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/ui/", http.StatusFound)
	})
	s.registerUIRoutes(mux)
	return securityHeaders(logMiddleware(mux))
}

// ── Token store ──────────────────────────────────────────────────────────────────────────

type tokenStore struct {
	mu      sync.RWMutex
	tokens  map[string]struct{}
	persist tokenPersister // nil: memory only (tests)
}

func (t *tokenStore) add(tok string) {
	t.mu.Lock()
	t.tokens[tok] = struct{}{}
	t.mu.Unlock()
	if t.persist != nil {
		if err := t.persist.SaveToken(tok); err != nil {
			log.Printf("persist token: %v", err)
		}
	}
}

func (t *tokenStore) has(tok string) bool {
	t.mu.RLock()
	_, ok := t.tokens[tok]
	t.mu.RUnlock()
	if ok || t.persist == nil {
		return ok
	}
	found, err := t.persist.HasToken(tok)
	if err != nil {
		log.Printf("lookup token: %v", err)
		return false
	}
	if found {
		t.mu.Lock()
		t.tokens[tok] = struct{}{}
		t.mu.Unlock()
	}
	return found
}

func (t *tokenStore) delete(tok string) {
	t.mu.Lock()
	delete(t.tokens, tok)
	t.mu.Unlock()
	if t.persist != nil {
		if err := t.persist.DeleteToken(tok); err != nil {
			log.Printf("delete token: %v", err)
		}
	}
}

func randHex(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(err) // crypto/rand failure means the process can't mint tokens at all
	}
	return hex.EncodeToString(b)
}

// ── Main ────────────────────────────────────────────────────────────────────────────

func main() {
	showVersion := flag.Bool("version", false, "print the version and exit")
	healthcheck := flag.Bool("healthcheck", false, "exit 0 if the server on $PORT answers /health (for container health checks)")
	flag.Parse()
	if *showVersion {
		fmt.Println(version)
		return
	}
	if *healthcheck {
		os.Exit(checkHealth(envOr("PORT", "3049")))
	}
	if err := run(); err != nil {
		log.Fatal(err)
	}
}

func checkHealth(port string) int {
	client := http.Client{Timeout: 3 * time.Second}
	resp, err := client.Get("http://127.0.0.1:" + port + "/health")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		fmt.Fprintln(os.Stderr, "health:", resp.Status)
		return 1
	}
	return 0
}

func run() error {
	cfg, err := loadConfig()
	if err != nil {
		return fmt.Errorf("configuration:\n%w", err)
	}
	logConfig(cfg)

	if dir := filepath.Dir(cfg.dbPath); dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return fmt.Errorf("create database directory: %w", err)
		}
	}
	store, err := NewSQLiteStore(cfg.dbPath)
	if err != nil {
		return fmt.Errorf("open database %s: %w", cfg.dbPath, err)
	}
	defer store.Close()

	httpServer := &http.Server{
		Addr:              ":" + cfg.port,
		Handler:           newServer(cfg, store).routes(),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       2 * time.Minute,
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	errc := make(chan error, 1)
	go func() {
		log.Printf("listening on %s", httpServer.Addr)
		errc <- httpServer.ListenAndServe()
	}()

	select {
	case err := <-errc:
		if !errors.Is(err, http.ErrServerClosed) {
			return err
		}
	case <-ctx.Done():
		log.Printf("shutting down")
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		if err := httpServer.Shutdown(shutdownCtx); err != nil {
			return fmt.Errorf("shutdown: %w", err)
		}
	}
	return nil
}
