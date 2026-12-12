package main

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

const testSecret = "correct-horse-battery-staple"

func pkcePair() (verifier, challenge string) {
	verifier = randHex(32)
	sum := sha256.Sum256([]byte(verifier))
	return verifier, base64.RawURLEncoding.EncodeToString(sum[:])
}

func authorizeForm(redirect, challenge, secret string) url.Values {
	return url.Values{
		"redirect_uri":          {redirect},
		"state":                 {"st"},
		"code_challenge":        {challenge},
		"code_challenge_method": {"S256"},
		"secret":                {secret},
	}
}

func postForm(h http.Handler, path string, form url.Values) *httptest.ResponseRecorder {
	req := httptest.NewRequest("POST", path, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.RemoteAddr = "203.0.113.7:1234"
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	return rr
}

// authorize runs the authorize step and returns the code from the redirect.
func authorize(t *testing.T, h http.Handler, redirect, challenge string) string {
	t.Helper()
	rr := postForm(h, "/oauth/authorize", authorizeForm(redirect, challenge, testSecret))
	if rr.Code != http.StatusFound {
		t.Fatalf("authorize: status %d, body %s", rr.Code, rr.Body.String())
	}
	loc, err := url.Parse(rr.Header().Get("Location"))
	if err != nil {
		t.Fatal(err)
	}
	if loc.Query().Get("state") != "st" {
		t.Fatalf("state not echoed: %s", loc)
	}
	code := loc.Query().Get("code")
	if code == "" {
		t.Fatalf("no code in redirect %s", loc)
	}
	return code
}

func TestOAuthFlowIssuesWorkingToken(t *testing.T) {
	h := newServer(config{secretKey: testSecret}, nil).routes()
	verifier, challenge := pkcePair()
	redirect := "https://claude.ai/api/mcp/auth_callback"
	code := authorize(t, h, redirect, challenge)

	rr := postForm(h, "/oauth/token", url.Values{
		"grant_type": {"authorization_code"}, "code": {code},
		"code_verifier": {verifier}, "redirect_uri": {redirect},
	})
	if rr.Code != http.StatusOK {
		t.Fatalf("token: status %d, body %s", rr.Code, rr.Body.String())
	}
	var tok tokenResponse
	if err := json.Unmarshal(rr.Body.Bytes(), &tok); err != nil || tok.AccessToken == "" {
		t.Fatalf("bad token response %s", rr.Body.String())
	}

	req := httptest.NewRequest("POST", "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"ping"}`))
	req.Header.Set("Authorization", "Bearer "+tok.AccessToken)
	mcp := httptest.NewRecorder()
	h.ServeHTTP(mcp, req)
	if mcp.Code != http.StatusOK {
		t.Fatalf("mcp with issued token: status %d", mcp.Code)
	}

	// A code is good once.
	again := postForm(h, "/oauth/token", url.Values{
		"grant_type": {"authorization_code"}, "code": {code}, "code_verifier": {verifier},
	})
	if again.Code != http.StatusBadRequest {
		t.Fatalf("reused code: status %d, want 400", again.Code)
	}
}

func TestTokenRejectsWrongVerifierAndRedirect(t *testing.T) {
	h := newServer(config{secretKey: testSecret}, nil).routes()
	redirect := "http://localhost:5555/callback"

	_, challenge := pkcePair()
	code := authorize(t, h, redirect, challenge)
	rr := postForm(h, "/oauth/token", url.Values{
		"grant_type": {"authorization_code"}, "code": {code}, "code_verifier": {"not-the-verifier"},
	})
	if rr.Code != http.StatusBadRequest || !strings.Contains(rr.Body.String(), "code_verifier") {
		t.Fatalf("wrong verifier: status %d body %s", rr.Code, rr.Body.String())
	}

	verifier, challenge := pkcePair()
	code = authorize(t, h, redirect, challenge)
	rr = postForm(h, "/oauth/token", url.Values{
		"grant_type": {"authorization_code"}, "code": {code}, "code_verifier": {verifier},
		"redirect_uri": {"http://localhost:6666/elsewhere"},
	})
	if rr.Code != http.StatusBadRequest || !strings.Contains(rr.Body.String(), "redirect_uri") {
		t.Fatalf("mismatched redirect: status %d body %s", rr.Code, rr.Body.String())
	}
}

// An authorization code must not double as a bearer token.
func TestAuthCodeIsNotABearerToken(t *testing.T) {
	h := newServer(config{secretKey: testSecret}, nil).routes()
	_, challenge := pkcePair()
	code := authorize(t, h, "https://example.com/cb", challenge)
	for _, bearer := range []string{code, "code:" + code} {
		req := httptest.NewRequest("POST", "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"ping"}`))
		req.Header.Set("Authorization", "Bearer "+bearer)
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, req)
		if rr.Code != http.StatusUnauthorized {
			t.Fatalf("bearer %q: status %d, want 401", bearer, rr.Code)
		}
	}
}

func TestAuthorizeRejectsBadRequests(t *testing.T) {
	h := newServer(config{secretKey: testSecret}, nil).routes()
	_, challenge := pkcePair()
	cases := map[string]url.Values{
		"javascript redirect": authorizeForm("javascript:alert(1)", challenge, testSecret),
		"remote http":         authorizeForm("http://evil.example/cb", challenge, testSecret),
		"no redirect":         authorizeForm("", challenge, testSecret),
		"no pkce":             authorizeForm("https://example.com/cb", "", testSecret),
	}
	plain := authorizeForm("https://example.com/cb", challenge, testSecret)
	plain.Set("code_challenge_method", "plain")
	cases["plain pkce"] = plain
	for name, form := range cases {
		if rr := postForm(h, "/oauth/authorize", form); rr.Code != http.StatusBadRequest {
			t.Errorf("%s: status %d, want 400", name, rr.Code)
		}
	}
}

// Request values are echoed into the page; they must come back escaped.
func TestAuthorizePageEscapesParams(t *testing.T) {
	h := newServer(config{secretKey: testSecret}, nil).routes()
	_, challenge := pkcePair()
	q := url.Values{
		"redirect_uri":          {"https://example.com/cb"},
		"state":                 {`x" onfocus="alert(1)`},
		"code_challenge":        {challenge},
		"code_challenge_method": {"S256"},
	}
	req := httptest.NewRequest("GET", "/oauth/authorize?"+q.Encode(), nil)
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rr.Code, rr.Body.String())
	}
	if strings.Contains(rr.Body.String(), `onfocus="alert(1)`) {
		t.Fatal("state was echoed unescaped")
	}
}

func TestWrongSecretIsRateLimited(t *testing.T) {
	srv := newServer(config{secretKey: testSecret}, nil)
	h := srv.routes()
	_, challenge := pkcePair()
	for i := 0; i < 10; i++ {
		if rr := postForm(h, "/oauth/authorize", authorizeForm("https://example.com/cb", challenge, "wrong")); rr.Code != http.StatusUnauthorized {
			t.Fatalf("attempt %d: status %d, want 401", i, rr.Code)
		}
	}
	// Even the right secret is refused while the address is locked out.
	if rr := postForm(h, "/oauth/authorize", authorizeForm("https://example.com/cb", challenge, testSecret)); rr.Code != http.StatusTooManyRequests {
		t.Fatalf("after 10 failures: status %d, want 429", rr.Code)
	}
	// The window slides.
	now := time.Now().Add(16 * time.Minute)
	srv.limiter.now = func() time.Time { return now }
	if rr := postForm(h, "/oauth/authorize", authorizeForm("https://example.com/cb", challenge, testSecret)); rr.Code != http.StatusFound {
		t.Fatalf("after window: status %d, want 302", rr.Code)
	}
}

func TestExpiredCodeIsRejected(t *testing.T) {
	srv := newServer(config{secretKey: testSecret}, nil)
	h := srv.routes()
	verifier, challenge := pkcePair()
	code := authorize(t, h, "https://example.com/cb", challenge)
	later := time.Now().Add(authCodeTTL + time.Minute)
	srv.codes.now = func() time.Time { return later }
	rr := postForm(h, "/oauth/token", url.Values{
		"grant_type": {"authorization_code"}, "code": {code}, "code_verifier": {verifier},
	})
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("expired code: status %d, want 400", rr.Code)
	}
}

func TestMetadataDerivesBaseURLFromRequest(t *testing.T) {
	cases := []struct {
		name   string
		cfg    config
		header map[string]string
		want   string
	}{
		{"configured", config{baseURL: "https://brain.example.com"}, nil, "https://brain.example.com"},
		{"host header", config{}, nil, "http://example.com"},
		{"untrusted proxy headers ignored", config{}, map[string]string{"X-Forwarded-Proto": "https", "X-Forwarded-Host": "evil.example"}, "http://example.com"},
		{"trusted proxy", config{trustProxy: true}, map[string]string{"X-Forwarded-Proto": "https", "X-Forwarded-Host": "brain.example.org"}, "https://brain.example.org"},
	}
	for _, c := range cases {
		h := newServer(c.cfg, nil).routes()
		req := httptest.NewRequest("GET", "/.well-known/oauth-authorization-server", nil)
		for k, v := range c.header {
			req.Header.Set(k, v)
		}
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, req)
		var meta oauthMetadata
		if err := json.Unmarshal(rr.Body.Bytes(), &meta); err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if meta.Issuer != c.want || meta.TokenEndpoint != c.want+"/oauth/token" {
			t.Errorf("%s: issuer %q token %q, want %q", c.name, meta.Issuer, meta.TokenEndpoint, c.want)
		}
	}
}

func TestNotificationsGetAccepted(t *testing.T) {
	srv := newServer(config{}, nil)
	req := httptest.NewRequest("POST", "/mcp", strings.NewReader(`{"jsonrpc":"2.0","method":"notifications/initialized"}`))
	rr := httptest.NewRecorder()
	srv.handleMCP(rr, req)
	if rr.Code != http.StatusAccepted || rr.Body.Len() != 0 {
		t.Fatalf("status %d body %q, want 202 and empty", rr.Code, rr.Body.String())
	}
}

func TestConfigValidation(t *testing.T) {
	if err := (config{}).validate(); err == nil || !strings.Contains(err.Error(), "SECRET_KEY") {
		t.Errorf("missing secret: got %v", err)
	}
	if err := (config{secretKey: testSecret, baseURL: "brain.example.com"}).validate(); err == nil {
		t.Error("schemeless BASE_URL accepted")
	}
	if err := (config{secretKey: testSecret, baseURL: "https://brain.example.com"}).validate(); err != nil {
		t.Errorf("valid config rejected: %v", err)
	}
}
