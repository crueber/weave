package mcp_test

import (
	"strings"
	"testing"

	"github.com/crueber/weave/internal/mcp"
	"github.com/crueber/weave/internal/ops"
)

// The admin scope alone does not allow admin write ops; admin writes need mcp:admin AND mcp:write.
func TestMCPAdminNeedsWriteForNonGet(t *testing.T) {
	s := mcp.New(mcp.Deps{})
	has := func(scopes []string, method string) bool {
		picks, err := s.Select("admin", false, scopes, "admin")
		if err != nil {
			t.Fatal(err)
		}
		for _, p := range picks {
			if (method == "GET") == (p.Method == "GET") {
				return true
			}
		}
		return false
	}
	if !has([]string{"mcp:admin"}, "GET") || !has([]string{"mcp:read", "mcp:admin"}, "GET") {
		t.Error("admin reads must be listed with mcp:admin")
	}
	if has([]string{"mcp:read", "mcp:admin"}, "POST") {
		t.Error("admin writes must not be listed with mcp:admin and no mcp:write")
	}
	if !has([]string{"mcp:read", "mcp:write", "mcp:admin"}, "POST") {
		t.Error("admin writes need to be available with mcp:admin and mcp:write")
	}
}

// The browser login flow is not an agent capability and none of it is in the catalog; public board reads stay.
func TestCatalogExcludesLoginFlow(t *testing.T) {
	s := mcp.New(mcp.Deps{})
	names := map[string]bool{}
	for _, n := range s.AllNames() {
		names[n] = true
	}
	for _, bad := range []string{"weave_auth_oidc_info", "weave_auth_oidc_authorize", "weave_auth_oidc_callback", "weave_auth_oidc_settings_get", "weave_auth_logout", "weave_auth_terms_accept"} {
		if names[bad] {
			t.Errorf("%s must not be in the MCP catalog", bad)
		}
	}
	pub := 0
	for _, o := range ops.All() {
		if o.Auth == ops.AuthPublic && !strings.HasPrefix(o.Name, "auth.oidc.") && o.Name != "auth.logout" && o.Name != "auth.terms.accept" {
			pub++
			if !names["weave_"+strings.NewReplacer(".", "_").Replace(o.Name)] {
				t.Errorf("public read op %s vanished from the catalog", o.Name)
			}
		}
	}
	if pub == 0 {
		t.Error("expected public ops to remain")
	}
}
