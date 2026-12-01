package mcp

import (
	"net/http/httptest"
	"testing"

	"github.com/crueber/weave/internal/ops"
)

// An OAuth token is checked against <base>/mcp, its scopes are a per-request copy, and the credential
// revalidates through the same verifier.
func TestOAuthAudienceAndScopeCopy(t *testing.T) {
	old := ops.OAuthVerify
	t.Cleanup(func() { ops.OAuthVerify = old })
	shared := []string{ScopeRead, ScopeWrite}
	var asked []string
	live := true
	ops.OAuthVerify = func(e *ops.Env, tok, res string) (*ops.OAuthToken, string) {
		asked = append(asked, res)
		if res != "http://x.test/mcp" || !live {
			return nil, "invalid"
		}
		return &ops.OAuthToken{Principal: ops.Principal{UserID: "u1", Role: "boardUser"}, Scopes: shared, GrantID: "g1"}, ""
	}
	s := New(Deps{BaseURL: "http://x.test/"})
	r := httptest.NewRequest("POST", "/mcp", nil)
	a, why := s.authenticateOAuth(r, "wat_x")
	if a == nil {
		t.Fatal(why)
	}
	if a.Aud != "http://x.test/mcp" || asked[0] != "http://x.test/mcp" {
		t.Fatalf("audience: %q %v", a.Aud, asked)
	}
	a.Scopes[0] = "tampered"
	if shared[0] != ScopeRead {
		t.Fatal("scopes must be copied per request")
	}
	if !a.revalidate(r.Context()) {
		t.Fatal("a live OAuth credential must revalidate")
	}
	live = false
	if a.revalidate(r.Context()) {
		t.Fatal("a revoked OAuth credential must fail revalidation")
	}
	x, y := allScopes(), allScopes()
	x[0] = "z"
	if y[0] == "z" {
		t.Fatal("API key scopes must not be shared")
	}
}
