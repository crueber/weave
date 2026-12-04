// Package localidp implements an in-process passthrough OpenID Connect
// identity provider for Weave's standalone desktop runtime.
//
// It binds only on loopback, signs RS256 ID tokens with an ephemeral RSA key
// using the Go standard library (zero external dependencies), requires PKCE S256,
// and immediately issues authorization codes for the local OS user.
package localidp

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math/big"
	"net"
	"net/http"
	"net/url"
	"os/user"
	"slices"
	"strings"
	"sync"
	"time"
)

// LogicalIssuer is the stable logical issuer identifier used across ephemeral
// desktop IdP ports so user accounts stay bound to the same oidc_sub across restarts.
const LogicalIssuer = "http://weave-local.invalid"

const (
	defaultKeyID = "local-1"
	codeTTL      = 5 * time.Minute
	tokenTTL     = 10 * time.Minute
)

// Config configures the embedded passthrough OIDC issuer.
type Config struct {
	BaseURL      string // actual http://127.0.0.1:<idpPort> URL
	ClientID     string
	ClientSecret string
	RedirectURI  string
	User         User // defaults from CurrentOSUser() if empty Email/Name
}

// User describes the local OS identity asserted by the embedded issuer.
type User struct {
	Sub    string   // defaults to "local-owner"
	Email  string   // e.g. "alice@local.weave"
	Name   string   // OS account display name
	Groups []string // defaults to ["weave-admins", "weave-users"]
}

type codeRecord struct {
	User      User
	Nonce     string
	Challenge string
	Expires   time.Time
}

type tokenRecord struct {
	User    User
	Expires time.Time
}

// Server serves OIDC discovery, JWKS, authorize, token, and userinfo endpoints.
type Server struct {
	cfg    Config
	key    *rsa.PrivateKey
	kid    string
	mu     sync.Mutex
	code   map[string]codeRecord
	tokens map[string]tokenRecord
}

// CurrentOSUser derives a local User from the current OS account.
func CurrentOSUser() User {
	u, err := user.Current()
	if err != nil {
		return userFromOS("", "")
	}
	return userFromOS(u.Name, u.Username)
}

func userFromOS(gecosName, username string) User {
	name := strings.TrimSpace(strings.SplitN(gecosName, ",", 2)[0])
	un := username
	if _, rest, ok := strings.Cut(un, `\`); ok {
		un = rest
	}
	if name == "" {
		name = strings.TrimSpace(un)
	}
	if name == "" {
		name = "Local User"
	}

	var slug strings.Builder
	for _, r := range strings.ToLower(un) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '.' || r == '_' || r == '-' {
			slug.WriteRune(r)
		}
	}
	local := slug.String()
	if local == "" {
		local = "local"
	}
	return User{
		Sub:    "local-owner",
		Email:  local + "@local.weave",
		Name:   name,
		Groups: []string{"weave-admins", "weave-users"},
	}
}

// New creates an embedded OIDC issuer with a fresh 2048-bit RSA signing key.
func New(cfg Config) (*Server, error) {
	if strings.TrimSpace(cfg.BaseURL) == "" || strings.TrimSpace(cfg.ClientID) == "" ||
		cfg.ClientSecret == "" || strings.TrimSpace(cfg.RedirectURI) == "" {
		return nil, fmt.Errorf("localidp: BaseURL, ClientID, ClientSecret, and RedirectURI are required")
	}
	cfg.BaseURL = strings.TrimRight(cfg.BaseURL, "/")
	if cfg.User.Email == "" || cfg.User.Name == "" {
		cur := CurrentOSUser()
		if cfg.User.Email == "" {
			cfg.User.Email = cur.Email
		}
		if cfg.User.Name == "" {
			cfg.User.Name = cur.Name
		}
	}
	if cfg.User.Sub == "" {
		cfg.User.Sub = "local-owner"
	}
	if cfg.User.Groups == nil {
		cfg.User.Groups = []string{"weave-admins", "weave-users"}
	} else {
		cfg.User.Groups = slices.Clone(cfg.User.Groups)
	}

	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		return nil, fmt.Errorf("localidp: generate key: %w", err)
	}
	return &Server{
		cfg:    cfg,
		key:    key,
		kid:    defaultKeyID,
		code:   make(map[string]codeRecord),
		tokens: make(map[string]tokenRecord),
	}, nil
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Path {
	case "/.well-known/openid-configuration":
		s.discovery(w, r)
	case "/jwks", "/.well-known/jwks.json":
		s.jwks(w, r)
	case "/authorize":
		s.authorize(w, r)
	case "/token":
		s.token(w, r)
	case "/userinfo":
		s.userinfo(w, r)
	default:
		http.NotFound(w, r)
	}
}

func (s *Server) discovery(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	base := strings.TrimRight(s.cfg.BaseURL, "/")
	writeJSON(w, http.StatusOK, map[string]any{
		"issuer":                                LogicalIssuer,
		"authorization_endpoint":                base + "/authorize",
		"token_endpoint":                        base + "/token",
		"userinfo_endpoint":                     base + "/userinfo",
		"jwks_uri":                              base + "/jwks",
		"response_types_supported":              []string{"code"},
		"subject_types_supported":               []string{"public"},
		"id_token_signing_alg_values_supported": []string{"RS256"},
		"scopes_supported":                      []string{"openid", "profile", "email", "groups"},
		"token_endpoint_auth_methods_supported": []string{"client_secret_post", "client_secret_basic"},
		"code_challenge_methods_supported":      []string{"S256"},
	})
}

func (s *Server) jwks(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	pub := s.key.PublicKey
	writeJSON(w, http.StatusOK, map[string]any{
		"keys": []map[string]any{{
			"kty": "RSA",
			"use": "sig",
			"alg": "RS256",
			"kid": s.kid,
			"n":   base64.RawURLEncoding.EncodeToString(pub.N.Bytes()),
			"e":   base64.RawURLEncoding.EncodeToString(big.NewInt(int64(pub.E)).Bytes()),
		}},
	})
}

func (s *Server) authorize(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	q := r.URL.Query()
	if q.Get("client_id") != s.cfg.ClientID {
		http.Error(w, "unknown client_id", http.StatusBadRequest)
		return
	}
	if q.Get("redirect_uri") != s.cfg.RedirectURI {
		http.Error(w, "invalid redirect_uri", http.StatusBadRequest)
		return
	}
	if q.Get("response_type") != "code" {
		http.Error(w, "unsupported response_type", http.StatusBadRequest)
		return
	}
	if q.Get("code_challenge_method") != "S256" || q.Get("code_challenge") == "" {
		http.Error(w, "PKCE S256 code_challenge is required", http.StatusBadRequest)
		return
	}
	state := q.Get("state")
	if state == "" {
		http.Error(w, "state is required", http.StatusBadRequest)
		return
	}

	code, err := randomB64(24)
	if err != nil {
		http.Error(w, "could not generate code", http.StatusInternalServerError)
		return
	}
	now := time.Now()
	s.mu.Lock()
	for k, rec := range s.code {
		if now.After(rec.Expires) {
			delete(s.code, k)
		}
	}
	s.code[code] = codeRecord{
		User:      s.cfg.User,
		Nonce:     q.Get("nonce"),
		Challenge: q.Get("code_challenge"),
		Expires:   now.Add(codeTTL),
	}
	s.mu.Unlock()

	u, err := url.Parse(s.cfg.RedirectURI)
	if err != nil {
		http.Error(w, "invalid redirect_uri", http.StatusInternalServerError)
		return
	}
	rq := u.Query()
	rq.Set("code", code)
	rq.Set("state", state)
	u.RawQuery = rq.Encode()
	http.Redirect(w, r, u.String(), http.StatusFound)
}

func (s *Server) token(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	if err := r.ParseForm(); err != nil {
		writeOAuthError(w, http.StatusBadRequest, "invalid_request", "invalid form body")
		return
	}

	clientID, clientSecret, ok := r.BasicAuth()
	if ok {
		if dec, err := url.QueryUnescape(clientID); err == nil {
			clientID = dec
		}
		if dec, err := url.QueryUnescape(clientSecret); err == nil {
			clientSecret = dec
		}
	} else {
		clientID = r.Form.Get("client_id")
		clientSecret = r.Form.Get("client_secret")
	}
	if subtle.ConstantTimeCompare([]byte(clientID), []byte(s.cfg.ClientID)) != 1 ||
		subtle.ConstantTimeCompare([]byte(clientSecret), []byte(s.cfg.ClientSecret)) != 1 {
		writeOAuthError(w, http.StatusUnauthorized, "invalid_client", "invalid client credentials")
		return
	}
	if r.Form.Get("grant_type") != "authorization_code" {
		writeOAuthError(w, http.StatusBadRequest, "unsupported_grant_type", "only authorization_code is supported")
		return
	}
	if r.Form.Get("redirect_uri") != s.cfg.RedirectURI {
		writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "redirect_uri mismatch")
		return
	}

	code := r.Form.Get("code")
	s.mu.Lock()
	rec, found := s.code[code]
	delete(s.code, code)
	s.mu.Unlock()
	now := time.Now()
	if !found || now.After(rec.Expires) {
		writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "invalid or expired code")
		return
	}

	verifier := r.Form.Get("code_verifier")
	sum := sha256.Sum256([]byte(verifier))
	gotChallenge := base64.RawURLEncoding.EncodeToString(sum[:])
	if verifier == "" || subtle.ConstantTimeCompare([]byte(gotChallenge), []byte(rec.Challenge)) != 1 {
		writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "PKCE verification failed")
		return
	}

	idToken, err := s.signIDToken(rec.User, rec.Nonce, now)
	if err != nil {
		writeOAuthError(w, http.StatusInternalServerError, "server_error", "could not sign id_token")
		return
	}
	accessToken, err := randomB64(32)
	if err != nil {
		writeOAuthError(w, http.StatusInternalServerError, "server_error", "could not generate access_token")
		return
	}

	s.mu.Lock()
	for k, tok := range s.tokens {
		if now.After(tok.Expires) {
			delete(s.tokens, k)
		}
	}
	s.tokens[accessToken] = tokenRecord{User: rec.User, Expires: now.Add(tokenTTL)}
	s.mu.Unlock()

	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Pragma", "no-cache")
	writeJSON(w, http.StatusOK, map[string]any{
		"access_token": accessToken,
		"token_type":   "Bearer",
		"expires_in":   int(tokenTTL.Seconds()),
		"id_token":     idToken,
	})
}

func (s *Server) userinfo(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	auth := r.Header.Get("Authorization")
	if len(auth) <= 7 || !strings.EqualFold(auth[:7], "bearer ") {
		http.Error(w, "missing bearer token", http.StatusUnauthorized)
		return
	}
	tok := strings.TrimSpace(auth[7:])
	s.mu.Lock()
	rec, ok := s.tokens[tok]
	s.mu.Unlock()
	if !ok || time.Now().After(rec.Expires) {
		http.Error(w, "invalid token", http.StatusUnauthorized)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"sub":            rec.User.Sub,
		"email":          rec.User.Email,
		"email_verified": true,
		"name":           rec.User.Name,
		"groups":         rec.User.Groups,
	})
}

func (s *Server) signIDToken(u User, nonce string, now time.Time) (string, error) {
	hdrJSON, err := json.Marshal(map[string]string{
		"alg": "RS256",
		"typ": "JWT",
		"kid": s.kid,
	})
	if err != nil {
		return "", err
	}
	claims := map[string]any{
		"iss":            LogicalIssuer,
		"sub":            u.Sub,
		"aud":            s.cfg.ClientID,
		"iat":            now.Unix(),
		"exp":            now.Add(tokenTTL).Unix(),
		"email":          u.Email,
		"email_verified": true,
		"name":           u.Name,
		"groups":         u.Groups,
	}
	if nonce != "" {
		claims["nonce"] = nonce
	}
	claimsJSON, err := json.Marshal(claims)
	if err != nil {
		return "", err
	}
	signingInput := base64.RawURLEncoding.EncodeToString(hdrJSON) + "." + base64.RawURLEncoding.EncodeToString(claimsJSON)
	h := sha256.Sum256([]byte(signingInput))
	sig, err := rsa.SignPKCS1v15(rand.Reader, s.key, crypto.SHA256, h[:])
	if err != nil {
		return "", err
	}
	return signingInput + "." + base64.RawURLEncoding.EncodeToString(sig), nil
}

type localTransport struct {
	idpAddr string
	base    http.RoundTripper
}

func (t *localTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.Hostname() == "weave-local.invalid" {
		clone := req.Clone(req.Context())
		u := *req.URL
		u.Scheme = "http"
		u.Host = t.idpAddr
		clone.URL = &u
		clone.Host = t.idpAddr
		return t.base.RoundTrip(clone)
	}
	host := req.URL.Hostname()
	if host != "localhost" {
		ip := net.ParseIP(host)
		if ip == nil || !ip.IsLoopback() {
			return nil, fmt.Errorf("localidp: refusing non-loopback request to %q", req.URL.Host)
		}
	}
	return t.base.RoundTrip(req)
}

// HTTPClient returns an *http.Client that routes LogicalIssuer requests to idpAddr
// and refuses non-loopback requests.
func HTTPClient(idpAddr string) *http.Client {
	var base http.RoundTripper
	if dt, ok := http.DefaultTransport.(*http.Transport); ok {
		base = dt.Clone()
	} else {
		base = &http.Transport{}
	}
	return &http.Client{
		Timeout:   15 * time.Second,
		Transport: &localTransport{idpAddr: idpAddr, base: base},
	}
}

func randomB64(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

func writeOAuthError(w http.ResponseWriter, status int, code, desc string) {
	writeJSON(w, status, map[string]string{
		"error":             code,
		"error_description": desc,
	})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
