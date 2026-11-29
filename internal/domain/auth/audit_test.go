package auth

import (
	"crypto/sha256"
	"encoding/hex"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/crueber/weave/internal/ops"
	"github.com/crueber/weave/internal/testutil"
)

// auditRows dumps every audit row as one text line per row (all columns), newest last.
func auditRows(t *testing.T, e *ops.Env) []string {
	t.Helper()
	rows, err := e.DB.Query(`SELECT id||'|'||created_at||'|'||action||'|'||COALESCE(actor_id,'')||'|'||COALESCE(actor_name,'')||'|'||COALESCE(actor_email,'')||'|'||
		target_kind||'|'||target_id||'|'||target_name||'|'||target_email||'|'||details||'|'||source FROM admin_audit ORDER BY created_at, id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s string
		_ = rows.Scan(&s)
		out = append(out, s)
	}
	return out
}

func auditList(t *testing.T, e *ops.Env, in AuditListIn) AuditPage {
	t.Helper()
	return call[AuditPage](t, e, "audit.list", in)
}

// agent.create writes one audit row with agent name, role and granted boardIds, and never the API key or hash.
func TestAuditAgentCreate(t *testing.T) {
	w := newAgentWorld(t)
	a := call[AgentOut](t, w.owner, "agent.create", AgentCreateIn{
		Name:          "TriageBot",
		BoardIDs:      []string{"b1", "b2"},
		BoardRole:     "commenter",
		ExpiresInDays: 14,
	})
	rows := auditRows(t, w.e)
	if len(rows) != 1 {
		t.Fatalf("%d audit rows after agent.create, want 1", len(rows))
	}
	sum := sha256.Sum256([]byte(a.Key.Key))
	for _, secret := range []string{a.Key.Key, hex.EncodeToString(sum[:]), a.Key.Key[len(a.Key.Prefix):]} {
		if strings.Contains(rows[0], secret) {
			t.Fatalf("agent.create audit row holds key material %q: %s", secret, rows[0])
		}
	}
	got := auditList(t, w.admin, AuditListIn{Action: AuditAgentCreate}).Items
	if len(got) != 1 {
		t.Fatalf("audit list: %+v", got)
	}
	g := got[0]
	if g.Action != AuditAgentCreate || g.ActorID != w.ownerID || g.ActorEmail != "owner@x.io" ||
		g.TargetKind != "agent" || g.TargetID != a.ID || g.TargetName != "TriageBot" ||
		g.Details["role"] != "boardUser" || g.Details["boardRole"] != "commenter" ||
		g.Details["keyPrefix"] != a.Key.Prefix || g.Details["expiresAt"] == nil || g.Source != "api" {
		t.Fatalf("agent.create audit row: %+v", g)
	}
	rawBoards, _ := g.Details["boardIds"].([]any)
	var gotBoards []string
	for _, b := range rawBoards {
		if s, ok := b.(string); ok {
			gotBoards = append(gotBoards, s)
		}
	}
	if strings.Join(gotBoards, ",") != "b1,b2" {
		t.Fatalf("agent.create boardIds = %v, want [b1 b2]", gotBoards)
	}
	// auditView renders cleanly without leaking secrets
	v := auditView(g)
	if !strings.Contains(v.What, "TriageBot") || !strings.Contains(v.Detail, "b1, b2") {
		t.Fatalf("auditView: %+v", v)
	}
}

// agent.rotateKey writes exactly one row (actor, agent, key prefix) and never the key or its hash.
func TestAuditRotateKey(t *testing.T) {
	w := newAgentWorld(t)
	a := call[AgentOut](t, w.owner, "agent.create", AgentCreateIn{Name: "Bot", BoardIDs: []string{"b1"}})
	if n := len(auditRows(t, w.e)); n != 1 {
		t.Fatalf("agent.create wrote %d audit rows, want 1", n)
	}
	r := call[AgentOut](t, w.owner, "agent.rotateKey", AgentRotateIn{ID: a.ID, ExpiresInDays: 30})
	rows := auditRows(t, w.e)
	if len(rows) != 2 {
		t.Fatalf("%d rows, want 2 (create + rotateKey)", len(rows))
	}
	sum := sha256.Sum256([]byte(r.Key.Key))
	for _, secret := range []string{r.Key.Key, hex.EncodeToString(sum[:]), r.Key.Key[len(r.Key.Prefix):]} {
		if strings.Contains(rows[1], secret) {
			t.Fatalf("the audit row holds key material %q: %s", secret, rows[1])
		}
	}
	got := auditList(t, w.admin, AuditListIn{Action: AuditAgentRotateKey}).Items
	if len(got) != 1 {
		t.Fatalf("list %+v", got)
	}
	g := got[0]
	if g.Action != AuditAgentRotateKey || g.ActorID != w.ownerID || g.ActorEmail != "owner@x.io" || g.TargetKind != "agent" || g.TargetID != a.ID || g.TargetName != "Bot" ||
		g.Details["keyPrefix"] != r.Key.Prefix || g.Details["expiresAt"] == nil || g.Source != "api" {
		t.Fatalf("row %+v", g)
	}
	// the admin rotating it from the console: source ui
	ui := testutil.As(w.e, w.admin.User)
	ui.Req = httptest.NewRequest("POST", "/ui/agents/"+a.ID+"/key", nil)
	call[AgentOut](t, ui, "agent.rotateKey", AgentRotateIn{ID: a.ID})
	if got := auditList(t, w.admin, AuditListIn{Action: AuditAgentRotateKey}).Items; len(got) != 2 || got[0].Source != "ui" || got[0].ActorEmail != "root@x.io" || got[0].Details["expiresAt"] != nil {
		t.Fatalf("console rotation %+v", got[0])
	}
}

// Every real group add is recorded; an admin adding themself is flagged; a re-add writes nothing.
func TestAuditGroupMemberAdd(t *testing.T) {
	e := newEnv(t)
	ad := mkUser(t, e, "root@x.io", "admin")
	bob := mkUser(t, e, "bob@x.io", "boardUser")
	ae := testutil.As(e, ad)
	g := call[*Group](t, ae, "group.create", GroupCreateIn{Name: "weave-team-ops"})
	call[*Group](t, ae, "group.member.add", GroupMemberAddIn{ID: g.ID, UserID: ad.UserID})
	call[*Group](t, ae, "group.member.add", GroupMemberAddIn{ID: g.ID, UserID: bob.UserID})
	call[*Group](t, ae, "group.member.add", GroupMemberAddIn{ID: g.ID, UserID: bob.UserID}) // already a member: no change
	if n := len(auditRows(t, e)); n != 2 {
		t.Fatalf("%d rows, want 2 (the re-add changes nothing)", n)
	}
	got := auditList(t, ae, AuditListIn{Action: AuditGroupMemberAdd}).Items
	if len(got) != 2 {
		t.Fatalf("list %+v", got)
	}
	self, other := got[1], got[0] // newest first
	if self.TargetID != ad.UserID || self.Details["self"] != true || self.Details["groupName"] != "weave-team-ops" || self.ActorID != ad.UserID {
		t.Fatalf("self-add %+v", self)
	}
	if other.TargetID != bob.UserID || other.TargetEmail != "bob@x.io" || other.Details["self"] != false || other.Details["groupId"] != g.ID {
		t.Fatalf("add %+v", other)
	}
}

// user.relink and the host command each write one row; the host row has no actor and source host.
func TestAuditRelink(t *testing.T) {
	e := newEnv(t)
	ad := mkUser(t, e, "root@x.io", "admin")
	ae := testutil.As(e, ad)
	if _, err := OIDCLogin(e, "https://idp|carol", claimsFor("carol@x.io", "weave-users")); err != nil {
		t.Fatal(err)
	}
	var carol string
	_ = e.DB.QueryRow(`SELECT id FROM users WHERE email='carol@x.io'`).Scan(&carol)
	call[*User](t, ae, "user.relink", IDIn{ID: carol})
	if err := RelinkByEmail(e.Ctx, e.DB, "carol@x.io"); err != nil {
		t.Fatal(err)
	}
	if err := RelinkByEmail(e.Ctx, e.DB, "nobody@x.io"); err == nil {
		t.Fatal("unknown user must fail")
	}
	got := auditList(t, ae, AuditListIn{Action: AuditUserRelink}).Items
	if len(got) != 2 {
		t.Fatalf("list %+v", got)
	}
	host, adm := got[0], got[1]
	if adm.ActorID != ad.UserID || adm.TargetID != carol || adm.TargetEmail != "carol@x.io" || adm.Source != "api" {
		t.Fatalf("admin relink %+v", adm)
	}
	if host.Source != "host" || host.ActorID != "" || host.ActorName != "" || host.TargetID != carol {
		t.Fatalf("host relink %+v", host)
	}
	for _, r := range auditRows(t, e) {
		if strings.Contains(r, "https://idp|carol") {
			t.Fatalf("the audit row holds the SSO subject: %s", r)
		}
	}
}

// Only human admins read the log; rows outlive the people they name; paging and the action filter work.
func TestAuditListAccessAndPaging(t *testing.T) {
	e := newEnv(t)
	ad := mkUser(t, e, "root@x.io", "admin")
	ae := testutil.As(e, ad)
	g := call[*Group](t, ae, "group.create", GroupCreateIn{Name: "g"})
	var ids []string
	for i := 0; i < 5; i++ {
		u := mkUser(t, e, string(rune('a'+i))+"@x.io", "boardUser")
		ids = append(ids, u.UserID)
		call[*Group](t, ae, "group.member.add", GroupMemberAddIn{ID: g.ID, UserID: u.UserID})
	}
	for _, who := range []*ops.Principal{nil, {UserID: ids[0], Role: "boardUser"}, {UserID: "agent", Role: "admin", IsAgent: true}} {
		_, err := ops.Call(testutil.As(e, who), "audit.list", &AuditListIn{})
		if oe, ok := err.(*ops.Error); !ok || (oe.Code != "unauthorized" && oe.Code != "forbidden") {
			t.Fatalf("%+v read the audit log: %v", who, err)
		}
	}
	// paging: 2 + 2 + 1, no overlap, newest first
	seen := map[string]bool{}
	cursor, pages := "", 0
	for {
		p := auditList(t, ae, AuditListIn{Limit: 2, Before: cursor})
		pages++
		for _, it := range p.Items {
			if seen[it.ID] {
				t.Fatalf("row %s on two pages", it.ID)
			}
			seen[it.ID] = true
		}
		if p.NextCursor == "" {
			break
		}
		cursor = p.NextCursor
	}
	if len(seen) != 5 || pages != 3 {
		t.Fatalf("%d rows over %d pages", len(seen), pages)
	}
	if p := auditList(t, ae, AuditListIn{Action: AuditUserRelink}); len(p.Items) != 0 {
		t.Fatalf("filter %+v", p)
	}
	if _, err := ops.Call(ae, "audit.list", &AuditListIn{Action: "nope"}); err == nil {
		t.Fatal("an unknown action must be refused")
	}
	// hard-delete a person and the admin: the rows stay, with their snapshots
	if _, err := e.DB.Exec(`DELETE FROM users WHERE id IN (?,?)`, ids[0], ad.UserID); err != nil {
		t.Fatal(err)
	}
	other := testutil.As(e, mkUser(t, e, "root2@x.io", "admin"))
	p := auditList(t, other, AuditListIn{})
	if len(p.Items) != 5 || p.Items[4].TargetEmail != "a@x.io" || p.Items[4].ActorEmail != "root@x.io" {
		t.Fatalf("rows after deleting the people: %+v", p.Items)
	}
}

// group.create with initial members audits each add (self flagged) in the same transaction as the group.
func TestAuditGroupCreateMembers(t *testing.T) {
	e := newEnv(t)
	ad := mkUser(t, e, "root@x.io", "admin")
	bob := mkUser(t, e, "bob@x.io", "boardUser")
	ae := testutil.As(e, ad)
	g := call[*Group](t, ae, "group.create", GroupCreateIn{Name: "weave-team-x", MemberIDs: []string{ad.UserID, bob.UserID, "nobody", bob.UserID}})
	if len(g.MemberIDs) != 2 {
		t.Fatalf("members %v", g.MemberIDs)
	}
	got := auditList(t, ae, AuditListIn{}).Items
	if len(got) != 2 || got[1].TargetID != ad.UserID || got[1].Details["self"] != true || got[0].TargetID != bob.UserID || got[0].Details["groupName"] != "weave-team-x" {
		t.Fatalf("group.create audit: %+v", got)
	}
}

// The Audit log page: admins only (404 otherwise), rows rendered, and the "Older entries" link (an escaped cursor)
// leads to the next page.
func TestAuditLogPage(t *testing.T) {
	c, idp := newClient(t)
	c.signIn(idp, userClaims("boss@x.io", "weave-admins"))
	var boss string
	_ = c.e.DB.QueryRow(`SELECT id FROM users WHERE email='boss@x.io'`).Scan(&boss)
	ae := testutil.As(c.e, &ops.Principal{UserID: boss, Role: "admin", Name: "boss"})
	g := call[*Group](t, ae, "group.create", GroupCreateIn{Name: "g"})
	for i := 0; i < 51; i++ {
		u := mkUser(t, c.e, "u"+strings.Repeat("x", i)+"@x.io", "boardUser")
		call[*Group](t, ae, "group.member.add", GroupMemberAddIn{ID: g.ID, UserID: u.UserID})
	}
	w := c.do("GET", "/admin/audit", nil, nil)
	body := w.Body.String()
	if w.Code != 200 || strings.Count(body, `data-audit-action="group.member.add"`) != 50 || !strings.Contains(body, "Older entries") || !strings.Contains(body, `aria-current="page">Audit log`) {
		t.Fatalf("page 1: %d\n%s", w.Code, body)
	}
	i := strings.Index(body, `href="/admin/audit?before=`)
	if i < 0 {
		t.Fatal("no older link")
	}
	href := body[i+6:]
	href = strings.ReplaceAll(href[:strings.Index(href, `"`)], "&amp;", "&")
	w = c.do("GET", href, nil, nil)
	if w.Code != 200 || strings.Count(w.Body.String(), `data-audit-action="group.member.add"`) != 1 || strings.Contains(w.Body.String(), "Older entries") {
		t.Fatalf("page 2 (%s): %d\n%s", href, w.Code, w.Body.String())
	}
	// filter: no relinks yet
	if w := c.do("GET", "/admin/audit?action=user.relink", nil, nil); !strings.Contains(w.Body.String(), "No entries for this action.") {
		t.Fatalf("filtered page:\n%s", w.Body.String())
	}
	// a non-admin gets not found
	c2, idp2 := newClient(t)
	c2.signIn(idp2, userClaims("pleb@x.io", "weave-users"))
	if w := c2.do("GET", "/admin/audit", nil, nil); w.Code != 404 {
		t.Fatalf("non-admin audit page: %d", w.Code)
	}
}

// OIDC settings changes, user lifecycle/session revocations, and group removals/deletions all
// leave admin_audit rows without storing any secret values.
func TestAuditAdminAccessChanges(t *testing.T) {
	e := newEnv(t)
	ad := mkUser(t, e, "root@x.io", "admin")
	bob := mkUser(t, e, "bob@x.io", "boardUser")
	ae := testutil.As(e, ad)

	// 1. auth.oidc.settings.update: records non-secret old->new values, never clientSecret value
	const secretVal1 = "super-secret-oidc-client-secret-98765"
	const secretVal2 = "rotated-secret-oidc-client-secret-54321"
	issuer := "https://idp.example.com"
	cid := "weave-app"
	sec := secretVal1
	ap := false
	call[OIDCSettings](t, ae, "auth.oidc.settings.update", OIDCSettingsIn{
		Issuer:        &issuer,
		ClientID:      &cid,
		ClientSecret:  &sec,
		AutoProvision: &ap,
	})
	// Second update: change issuer, autoProvision, adminGroup, rotate clientSecret; keep clientId unchanged.
	issuer2 := "https://idp2.example.com"
	sec2 := secretVal2
	ap2 := true
	admGrp := "ops-admins"
	call[OIDCSettings](t, ae, "auth.oidc.settings.update", OIDCSettingsIn{
		Issuer:        &issuer2,
		ClientID:      &cid, // unchanged
		ClientSecret:  &sec2,
		AdminGroup:    &admGrp,
		AutoProvision: &ap2,
	})
	for _, row := range auditRows(t, e) {
		for _, leaked := range []string{secretVal1, secretVal2} {
			if strings.Contains(row, leaked) {
				t.Fatalf("OIDC clientSecret %q leaked into admin_audit: %s", leaked, row)
			}
		}
	}
	oidcAud := auditList(t, ae, AuditListIn{Action: AuditOIDCSettingsUpdate}).Items
	if len(oidcAud) != 2 || oidcAud[0].ActorID != ad.UserID || oidcAud[0].TargetKind != "settings" {
		t.Fatalf("oidc audit rows: %+v", oidcAud)
	}
	joinFields := func(d map[string]any) string {
		fs, _ := d["fields"].([]any)
		var out []string
		for _, f := range fs {
			if s, ok := f.(string); ok {
				out = append(out, s)
			}
		}
		return strings.Join(out, ",")
	}
	assertChange := func(d map[string]any, field, wantOld, wantNew string) {
		t.Helper()
		chMap, _ := d["changes"].(map[string]any)
		entry, _ := chMap[field].(map[string]any)
		if entry == nil || entry["old"] != wantOld || entry["new"] != wantNew {
			t.Fatalf("change[%s] = %#v, want old=%q new=%q", field, chMap[field], wantOld, wantNew)
		}
	}
	// First row (older = oidcAud[1])
	if got := joinFields(oidcAud[1].Details); got != "issuer,clientId,clientSecret,autoProvision" {
		t.Fatalf("first oidc audit fields = %s", got)
	}
	assertChange(oidcAud[1].Details, "issuer", "", issuer)
	assertChange(oidcAud[1].Details, "clientId", "", cid)
	assertChange(oidcAud[1].Details, "autoProvision", "", "false")
	if ch, _ := oidcAud[1].Details["changes"].(map[string]any); ch["clientSecret"] != "updated" {
		t.Fatalf("first clientSecret change = %#v, want updated", ch["clientSecret"])
	}
	// Second row (newest = oidcAud[0]): unchanged clientId omitted; old->new captured
	if got := joinFields(oidcAud[0].Details); got != "issuer,clientSecret,adminGroup,autoProvision" {
		t.Fatalf("second oidc audit fields = %s", got)
	}
	assertChange(oidcAud[0].Details, "issuer", issuer, issuer2)
	assertChange(oidcAud[0].Details, "adminGroup", "", admGrp)
	assertChange(oidcAud[0].Details, "autoProvision", "false", "true")
	if ch, _ := oidcAud[0].Details["changes"].(map[string]any); ch["clientSecret"] != "updated" {
		t.Fatalf("second clientSecret change = %#v, want updated", ch["clientSecret"])
	}
	if ch, _ := oidcAud[0].Details["changes"].(map[string]any); ch["clientId"] != nil {
		t.Fatalf("unchanged clientId should not appear in changes: %#v", ch["clientId"])
	}

	// 2. user.sessions.revokeAll
	if _, err := newSession(e, bob.UserID, false); err != nil {
		t.Fatal(err)
	}
	if _, err := newSession(e, bob.UserID, false); err != nil {
		t.Fatal(err)
	}
	call[OKOut](t, ae, "user.sessions.revokeAll", IDIn{ID: bob.UserID})
	revAud := auditList(t, ae, AuditListIn{Action: AuditUserSessionsRevokeAll}).Items
	if len(revAud) != 1 || revAud[0].TargetID != bob.UserID || revAud[0].TargetEmail != "bob@x.io" || revAud[0].Details["sessionsEnded"] != float64(2) {
		t.Fatalf("revokeAll audit: %+v", revAud)
	}

	// 3. user.deactivate and user.activate
	if _, err := newSession(e, bob.UserID, false); err != nil {
		t.Fatal(err)
	}
	call[*User](t, ae, "user.deactivate", IDIn{ID: bob.UserID})
	deactAud := auditList(t, ae, AuditListIn{Action: AuditUserDeactivate}).Items
	if len(deactAud) != 1 || deactAud[0].TargetID != bob.UserID || deactAud[0].TargetEmail != "bob@x.io" || deactAud[0].Details["sessionsEnded"] != float64(1) {
		t.Fatalf("deactivate audit: %+v", deactAud)
	}
	call[*User](t, ae, "user.activate", IDIn{ID: bob.UserID})
	actAud := auditList(t, ae, AuditListIn{Action: AuditUserActivate}).Items
	if len(actAud) != 1 || actAud[0].TargetID != bob.UserID || actAud[0].TargetEmail != "bob@x.io" {
		t.Fatalf("activate audit: %+v", actAud)
	}

	// 4. group.member.remove and group.delete
	g := call[*Group](t, ae, "group.create", GroupCreateIn{Name: "ops", MemberIDs: []string{bob.UserID}})
	call[*Group](t, ae, "group.member.remove", GroupMemberIn{ID: g.ID, UserID: bob.UserID})
	remAud := auditList(t, ae, AuditListIn{Action: AuditGroupMemberRemove}).Items
	if len(remAud) != 1 || remAud[0].TargetID != bob.UserID || remAud[0].TargetEmail != "bob@x.io" || remAud[0].Details["groupName"] != "ops" {
		t.Fatalf("group.member.remove audit: %+v", remAud)
	}
	call[OKOut](t, ae, "group.delete", GroupIDIn{ID: g.ID})
	delGrpAud := auditList(t, ae, AuditListIn{Action: AuditGroupDelete}).Items
	if len(delGrpAud) != 1 || delGrpAud[0].TargetKind != "group" || delGrpAud[0].TargetID != g.ID || delGrpAud[0].TargetName != "ops" {
		t.Fatalf("group.delete audit: %+v", delGrpAud)
	}

	// 5. user.delete (snapshot survives deletion)
	call[*User](t, ae, "user.delete", IDIn{ID: bob.UserID})
	delUserAud := auditList(t, ae, AuditListIn{Action: AuditUserDelete}).Items
	if len(delUserAud) != 1 || delUserAud[0].TargetID != bob.UserID || delUserAud[0].TargetEmail != "bob@x.io" || delUserAud[0].Details["role"] != "boardUser" {
		t.Fatalf("user.delete audit: %+v", delUserAud)
	}
}
