package server_test

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestSecretsNeverInEventsOrOutputs(t *testing.T) {
	e := newEnv(t)
	bd := e.newBoard("Leaky")
	ch, cancel := e.srv.Hub.Subscribe(func(string) bool { return true })
	defer cancel()
	wh := e.must(e.admin, "POST", "/webhooks", map[string]any{"name": "w", "url": "http://127.0.0.1:1/hook?k=URLTOKEN", "secret": "SEKRET123", "accessToken": "ACCTOK456"})
	if wh["hasSecret"] != true || wh["hasAccessToken"] != true || wh["secret"] != nil || wh["accessToken"] != nil {
		t.Fatalf("webhook.create output must be write-only: %v", wh)
	}
	e.must(e.admin, "PATCH", "/webhooks/"+id(wh), map[string]any{"name": "w2"})
	_, list := e.api(e.admin, "GET", "/webhooks", nil)
	lb, _ := json.Marshal(list)
	if strings.Contains(string(lb), "SEKRET123") || strings.Contains(string(lb), "ACCTOK456") || !strings.Contains(string(lb), `"hasSecret":true`) {
		t.Fatalf("webhook.list leaks or lacks flag: %s", lb)
	}
	svc := e.must(e.admin, "POST", "/notification-services", map[string]any{"boardId": bd.id, "url": "generic://example.com/hook?token=SVCTOKEN789", "format": "text"})
	e.must(e.admin, "DELETE", "/webhooks/"+id(wh), nil)
	var all strings.Builder
	for done := false; !done; {
		select {
		case ev := <-ch:
			b, _ := json.Marshal(ev)
			all.Write(b)
		default:
			done = true
		}
	}
	for _, bad := range []string{"SEKRET123", "ACCTOK456", "URLTOKEN", "SVCTOKEN789"} {
		if strings.Contains(all.String(), bad) {
			t.Fatalf("realtime events leak %q: %s", bad, all.String())
		}
	}
	if !strings.Contains(all.String(), "webhook.created") {
		t.Fatalf("expected webhook events to be published: %s", all.String())
	}
	// The creator of a board notification service sees their own URL unmasked with hasCredentials=true.
	_, creatorList := e.api(e.admin, "GET", "/notification-services?boardId="+bd.id, nil)
	cb, _ := json.Marshal(creatorList)
	if !strings.Contains(string(cb), "generic://example.com/hook?token=SVCTOKEN789") || !strings.Contains(string(cb), `"hasCredentials":true`) || strings.Contains(string(cb), `"urlMasked":true`) {
		t.Fatalf("creator must see own board service URL unmasked: %s", cb)
	}
	// A second board manager (non-creator) sees credentials masked with urlMasked=true.
	mgr := e.newUser("mgr@x.io", "boardUser")
	_, me := e.api(mgr, "GET", "/auth/me", nil)
	mgrID := id(me["item"].(map[string]any))
	e.must(e.admin, "POST", "/boards/"+bd.id+"/members", map[string]any{"userId": mgrID, "role": "owner"})
	_, sl := e.api(mgr, "GET", "/notification-services?boardId="+bd.id, nil)
	sb, _ := json.Marshal(sl)
	if strings.Contains(string(sb), "SVCTOKEN789") || !strings.Contains(string(sb), "generic://example.com/hook?token=***") || !strings.Contains(string(sb), `"hasCredentials":true`) || !strings.Contains(string(sb), `"urlMasked":true`) {
		t.Fatalf("second board manager must see masked board service URL: %s", sb)
	}
	// Editing a masked URL containing '***' must be rejected and leave the stored credential intact.
	if st, _ := e.api(mgr, "PATCH", "/notification-services/"+id(svc), map[string]any{"url": "generic://example.com/other?token=***"}); st != 422 {
		t.Fatalf("patching with masked URL status = %d, want 422", st)
	}
	_, afterList := e.api(e.admin, "GET", "/notification-services?boardId="+bd.id, nil)
	ab, _ := json.Marshal(afterList)
	if !strings.Contains(string(ab), "generic://example.com/hook?token=SVCTOKEN789") {
		t.Fatalf("rejected masked URL edit corrupted stored service URL: %s", ab)
	}
}
