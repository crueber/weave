package auth

import (
	"net/url"
	"testing"
)

func TestSafeNext(t *testing.T) {
	ok := []string{"/", "/boards/abc", "/boards/abc?card=1&x=y", "/p/1#frag", "/a%20b",
		// a realistic OAuth authorize URL must survive the login round trip (and the weave_oidc_next cookie, which stores it query-escaped)
		"/oauth/authorize?response_type=code&client_id=wc_0123456789abcdef&redirect_uri=http%3A%2F%2F127.0.0.1%3A53682%2Fcallback&state=a%20b%2Bc&code_challenge=E9Melhoa2OwvFrEMTJguCHaoeK1t8URWbuGJSstw-cM&code_challenge_method=S256&scope=mcp%3Aread+mcp%3Awrite&resource=https%3A%2F%2Fweave.example.com%2Fmcp"}
	for _, n := range ok {
		if got := safeNext(n); got != n {
			t.Errorf("safeNext(%q) = %q, want unchanged", n, got)
		}
	}
	bad := []string{"", "x", "//evil.com", "/\\evil.com", "/\\/evil.com", "/a\\b", "http://evil.com", "https://evil.com/",
		"/\tevil.com", "/\n/evil.com", "/\r\n/evil.com", "/ /evil.com", "/a b", "/\x00x", "/\x7f", "/\u0085x", "/ x", "/login", "/login?next=/",
		"/ui/presence", "/ui/notifications/badge", "/ui", "/api/v1/auth/me", "/api", "/auth/oidc/login", "/auth/oidc/callback", "/auth", "/logout", "/logout?x=1",
		"javascript:alert(1)", "/%0a", "/a b"}
	for _, n := range bad {
		want := "/"
		if n == "/%0a" {
			want = "/%0a" // percent-encoded forms are inert in a Location header
		}
		if got := safeNext(n); got != want {
			t.Errorf("safeNext(%q) = %q, want %q", n, got, want)
		}
	}
}

func TestSafeNextCookieRoundTripOfAuthorizeURL(t *testing.T) {
	n := "/oauth/authorize?response_type=code&client_id=wc_x&redirect_uri=http%3A%2F%2F127.0.0.1%3A53682%2Fcallback&state=a%20b&scope=mcp%3Aread+mcp%3Awrite"
	got, err := url.QueryUnescape(url.QueryEscape(n))
	if err != nil || safeNext(got) != n {
		t.Fatalf("cookie round trip changed %q -> %q (%v)", n, safeNext(got), err)
	}
}
