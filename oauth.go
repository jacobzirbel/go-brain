package main

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// The OAuth surface is the minimum MCP clients (Claude.ai, Claude Desktop,
// Claude Code) need: dynamic client registration that accepts anyone, an
// authorize page that asks for SECRET_KEY, and an authorization-code grant
// with mandatory PKCE (S256). There is one user, so a client ID identifies
// nothing and is not checked.

const authCodeTTL = 10 * time.Minute

type oauthMetadata struct {
	Issuer                        string   `json:"issuer"`
	RegistrationEndpoint          string   `json:"registration_endpoint"`
	AuthorizationEndpoint         string   `json:"authorization_endpoint"`
	TokenEndpoint                 string   `json:"token_endpoint"`
	ResponseTypesSupported        []string `json:"response_types_supported"`
	GrantTypesSupported           []string `json:"grant_types_supported"`
	CodeChallengeMethodsSupported []string `json:"code_challenge_methods_supported"`
	TokenEndpointAuthMethods      []string `json:"token_endpoint_auth_methods_supported"`
}

func (s *server) handleMeta(w http.ResponseWriter, r *http.Request) {
	base := s.publicURL(r)
	writeJSON(w, http.StatusOK, oauthMetadata{
		Issuer:                        base,
		RegistrationEndpoint:          base + "/register",
		AuthorizationEndpoint:         base + "/oauth/authorize",
		TokenEndpoint:                 base + "/oauth/token",
		ResponseTypesSupported:        []string{"code"},
		GrantTypesSupported:           []string{"authorization_code"},
		CodeChallengeMethodsSupported: []string{"S256"},
		TokenEndpointAuthMethods:      []string{"none"},
	})
}

type registrationResponse struct {
	ClientID      string   `json:"client_id"`
	ClientSecret  string   `json:"client_secret"`
	RedirectURIs  []string `json:"redirect_uris"`
	ClientName    string   `json:"client_name"`
	GrantTypes    []string `json:"grant_types"`
	ResponseTypes []string `json:"response_types"`
}

func (s *server) handleRegister(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
	var body struct {
		RedirectURIs []string `json:"redirect_uris"`
		ClientName   string   `json:"client_name"`
	}
	// An empty body is a valid registration; anything else malformed is not.
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil && !errors.Is(err, io.EOF) {
		writeJSON(w, http.StatusBadRequest, errResult{Error: "invalid request body"})
		return
	}
	for _, u := range body.RedirectURIs {
		if err := checkRedirectURI(u); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_redirect_uri", "error_description": err.Error()})
			return
		}
	}
	if body.ClientName == "" {
		body.ClientName = "mcp-client"
	}
	writeJSON(w, http.StatusCreated, registrationResponse{
		ClientID:      randHex(16),
		ClientSecret:  "not-used",
		RedirectURIs:  body.RedirectURIs,
		ClientName:    body.ClientName,
		GrantTypes:    []string{"authorization_code"},
		ResponseTypes: []string{"code"},
	})
}

// checkRedirectURI accepts https anywhere, plain http only to loopback (CLI
// clients listen on localhost), and app schemes such as cursor://. Schemes
// that run code or read local data in a browser are refused.
func checkRedirectURI(raw string) error {
	if raw == "" {
		return errors.New("redirect_uri is required")
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" {
		return errors.New("redirect_uri must be an absolute URL")
	}
	if u.Fragment != "" {
		return errors.New("redirect_uri must not contain a fragment")
	}
	switch strings.ToLower(u.Scheme) {
	case "https":
		if u.Host == "" {
			return errors.New("redirect_uri has no host")
		}
		return nil
	case "http":
		host := u.Hostname()
		if host == "localhost" {
			return nil
		}
		if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() {
			return nil
		}
		return errors.New("http redirect_uri is only allowed to localhost; use https")
	case "javascript", "data", "vbscript", "file", "blob", "about":
		return errors.New("redirect_uri scheme not allowed")
	}
	return nil
}

type authorizeParams struct {
	RedirectURI         string
	State               string
	CodeChallenge       string
	CodeChallengeMethod string
}

func authorizeParamsFrom(v url.Values) authorizeParams {
	return authorizeParams{
		RedirectURI:         v.Get("redirect_uri"),
		State:               v.Get("state"),
		CodeChallenge:       v.Get("code_challenge"),
		CodeChallengeMethod: v.Get("code_challenge_method"),
	}
}

func (p authorizeParams) query() string {
	return url.Values{
		"redirect_uri":          {p.RedirectURI},
		"state":                 {p.State},
		"code_challenge":        {p.CodeChallenge},
		"code_challenge_method": {p.CodeChallengeMethod},
	}.Encode()
}

// check rejects a request before any secret is typed, so a malformed client
// sees why instead of a password prompt that can never work.
func (p authorizeParams) check() error {
	if err := checkRedirectURI(p.RedirectURI); err != nil {
		return err
	}
	if p.CodeChallenge == "" {
		return errors.New("code_challenge is required (PKCE)")
	}
	if p.CodeChallengeMethod != "S256" {
		return errors.New("code_challenge_method must be S256")
	}
	return nil
}

type authorizePage struct {
	Host  string
	P     authorizeParams
	Error string
}

func (s *server) renderAuthorize(w http.ResponseWriter, r *http.Request, status int, p authorizeParams, msg string) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	host := r.Host
	if u, err := url.Parse(s.publicURL(r)); err == nil && u.Host != "" {
		host = u.Host
	}
	renderUITo(w, "authorize", authorizePage{Host: host, P: p, Error: msg})
}

func (s *server) handleAuthorizeGet(w http.ResponseWriter, r *http.Request) {
	p := authorizeParamsFrom(r.URL.Query())
	if err := p.check(); err != nil {
		http.Error(w, "invalid authorization request: "+err.Error(), http.StatusBadRequest)
		return
	}
	s.renderAuthorize(w, r, http.StatusOK, p, "")
}

func (s *server) handleAuthorizePost(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
	if err := r.ParseForm(); err != nil {
		http.Error(w, "invalid form", http.StatusBadRequest)
		return
	}
	p := authorizeParamsFrom(r.PostForm)
	if err := p.check(); err != nil {
		http.Error(w, "invalid authorization request: "+err.Error(), http.StatusBadRequest)
		return
	}
	ip := s.clientIP(r)
	if s.limiter.blocked(ip) {
		s.renderAuthorize(w, r, http.StatusTooManyRequests, p, "Too many wrong attempts. Wait 15 minutes and try again.")
		return
	}
	if !secretsEqual(r.PostFormValue("secret"), s.cfg.secretKey) {
		s.limiter.fail(ip)
		s.renderAuthorize(w, r, http.StatusUnauthorized, p, "Wrong secret key.")
		return
	}

	code := randHex(32)
	s.codes.put(code, authCode{redirectURI: p.RedirectURI, challenge: p.CodeChallenge})

	redirectURL, _ := url.Parse(p.RedirectURI) // check() parsed it already
	q := redirectURL.Query()
	q.Set("code", code)
	if p.State != "" {
		q.Set("state", p.State)
	}
	redirectURL.RawQuery = q.Encode()
	http.Redirect(w, r, redirectURL.String(), http.StatusFound)
}

type tokenResponse struct {
	AccessToken string `json:"access_token"`
	TokenType   string `json:"token_type"`
	ExpiresIn   int    `json:"expires_in"`
}

type oauthError struct {
	Error       string `json:"error"`
	Description string `json:"error_description,omitempty"`
}

func (s *server) handleToken(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
	// ParseForm only consumes the body for form content-types, so the JSON
	// fallback below still sees an unread body.
	if err := r.ParseForm(); err != nil {
		writeJSON(w, http.StatusBadRequest, oauthError{Error: "invalid_request"})
		return
	}
	req := struct {
		GrantType    string `json:"grant_type"`
		Code         string `json:"code"`
		CodeVerifier string `json:"code_verifier"`
		RedirectURI  string `json:"redirect_uri"`
	}{
		GrantType:    r.PostFormValue("grant_type"),
		Code:         r.PostFormValue("code"),
		CodeVerifier: r.PostFormValue("code_verifier"),
		RedirectURI:  r.PostFormValue("redirect_uri"),
	}
	if req.GrantType == "" {
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil && !errors.Is(err, io.EOF) {
			writeJSON(w, http.StatusBadRequest, oauthError{Error: "invalid_request"})
			return
		}
	}

	if req.GrantType != "authorization_code" {
		writeJSON(w, http.StatusBadRequest, oauthError{Error: "unsupported_grant_type"})
		return
	}
	c, ok := s.codes.take(req.Code)
	if !ok {
		writeJSON(w, http.StatusBadRequest, oauthError{Error: "invalid_grant", Description: "unknown or expired code"})
		return
	}
	if req.RedirectURI != "" && req.RedirectURI != c.redirectURI {
		writeJSON(w, http.StatusBadRequest, oauthError{Error: "invalid_grant", Description: "redirect_uri does not match"})
		return
	}
	if !pkceMatches(req.CodeVerifier, c.challenge) {
		writeJSON(w, http.StatusBadRequest, oauthError{Error: "invalid_grant", Description: "code_verifier does not match"})
		return
	}

	accessToken := randHex(32)
	s.tokens.add(accessToken)
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, tokenResponse{
		AccessToken: accessToken,
		TokenType:   "Bearer",
		ExpiresIn:   86400 * 365,
	})
}

// pkceMatches checks an S256 verifier (RFC 7636 §4.6).
func pkceMatches(verifier, challenge string) bool {
	if verifier == "" || challenge == "" {
		return false
	}
	sum := sha256.Sum256([]byte(verifier))
	return secretsEqual(base64.RawURLEncoding.EncodeToString(sum[:]), challenge)
}

// ── Authorization codes ─────────────────────────────────────────────────────────────────

// Codes live only in memory: they last minutes, so losing them on restart
// costs at most one retried sign-in.
type authCode struct {
	redirectURI string
	challenge   string
	expires     time.Time
}

type codeStore struct {
	mu    sync.Mutex
	codes map[string]authCode
	now   func() time.Time
}

func newCodeStore() *codeStore {
	return &codeStore{codes: map[string]authCode{}, now: time.Now}
}

func (c *codeStore) put(code string, ac authCode) {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.now()
	for k, v := range c.codes { // sweep: the map holds a handful at most
		if now.After(v.expires) {
			delete(c.codes, k)
		}
	}
	ac.expires = now.Add(authCodeTTL)
	c.codes[code] = ac
}

// take returns the code's grant and forgets it: a code is good once.
func (c *codeStore) take(code string) (authCode, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	ac, ok := c.codes[code]
	if !ok {
		return authCode{}, false
	}
	delete(c.codes, code)
	if c.now().After(ac.expires) {
		return authCode{}, false
	}
	return ac, true
}
