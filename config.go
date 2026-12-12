package main

import (
	"errors"
	"fmt"
	"log"
	"net/url"
	"os"
	"strings"
)

// version is stamped at build time with -ldflags "-X main.version=...".
var version = "dev"

// config is everything the server reads from its environment. Every field has
// a working default except secretKey, so a fresh install needs one variable.
type config struct {
	// secretKey is what a person types on the OAuth authorize page, and is also
	// accepted directly as a bearer token by clients that take a static header.
	secretKey string
	// baseURL is the public origin (https://brain.example.com). Empty means
	// derive it per request from Host and, behind a trusted proxy, the
	// X-Forwarded-* headers.
	baseURL string
	port    string
	// frontendPassword gates the web UI. Empty disables UI login.
	frontendPassword string
	// dbPath is the SQLite file. Relative paths resolve against the working
	// directory.
	dbPath string
	// trustProxy honours X-Forwarded-For/-Proto/-Host. Set it only when a
	// reverse proxy you control sits in front, or clients can spoof their IP.
	trustProxy bool
}

const minSecretLen = 16

func loadConfig() (config, error) {
	cfg := config{
		secretKey:        os.Getenv("SECRET_KEY"),
		baseURL:          strings.TrimRight(strings.TrimSpace(os.Getenv("BASE_URL")), "/"),
		frontendPassword: os.Getenv("FRONTEND_PASSWORD"),
		port:             envOr("PORT", "3049"),
		dbPath:           envOr("DB_PATH", "brain.db"),
		trustProxy:       envBool("TRUST_PROXY"),
	}
	return cfg, cfg.validate()
}

func (c config) validate() error {
	var errs []error
	if c.secretKey == "" {
		errs = append(errs, errors.New("SECRET_KEY is required (generate one with: openssl rand -hex 32)"))
	}
	if c.baseURL != "" {
		u, err := url.Parse(c.baseURL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			errs = append(errs, fmt.Errorf("BASE_URL %q must be an absolute http(s) URL such as https://brain.example.com", c.baseURL))
		}
	}
	return errors.Join(errs...)
}

// warnings are settings that work but are probably not what the operator meant.
func (c config) warnings() []string {
	var w []string
	if c.secretKey != "" && len(c.secretKey) < minSecretLen {
		w = append(w, fmt.Sprintf("SECRET_KEY is shorter than %d characters; anyone who guesses it gets full access", minSecretLen))
	}
	if c.frontendPassword == "" {
		w = append(w, "FRONTEND_PASSWORD is empty; the web UI at /ui/ cannot be logged into")
	}
	if c.baseURL == "" {
		w = append(w, "BASE_URL is empty; public URLs are derived from each request's Host header")
	}
	return w
}

func envOr(key, def string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return def
}

func envBool(key string) bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(key))) {
	case "1", "true", "yes", "on":
		return true
	}
	return false
}

func logConfig(c config) {
	log.Printf("go-brain %s", version)
	log.Printf("database: %s", c.dbPath)
	if c.baseURL != "" {
		log.Printf("public URL: %s", c.baseURL)
	}
	for _, w := range c.warnings() {
		log.Printf("warning: %s", w)
	}
}
