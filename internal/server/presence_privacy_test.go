package server_test

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"
)

// presence.updated must respect directory visibility: guests, workers and agents who do not
// share a board with the subject receive NO presence.updated SSE event (even when requesting
// rooms=global), while shared-board co-members and unrestricted human members DO receive it.
func TestPresencePrivacy(t *testing.T) {
	e := newEnv(t)
	b1 := e.newBoard("Shared")
	b2 := e.newBoard("Other")

	aliceKey := e.newUser("alice@x.io", "boardUser")
	aliceID := e.userID(aliceKey)
	humanKey := e.newUser("human@x.io", "boardUser")
	mateGuestKey := e.newUser("mateguest@x.io", "guest")
	mateGuestID := e.userID(mateGuestKey)
	mateWorkerKey := e.newUser("mateworker@x.io", "worker")
	mateWorkerID := e.userID(mateWorkerKey)
	outGuestKey := e.newUser("outguest@x.io", "guest")
	outGuestID := e.userID(outGuestKey)
	outWorkerKey := e.newUser("outworker@x.io", "worker")
	outWorkerID := e.userID(outWorkerKey)

	// Shared-board members on b1
	for _, uid := range []string{aliceID, mateGuestID, mateWorkerID} {
		e.must(e.admin, "POST", "/boards/"+b1.id+"/members", map[string]any{"userId": uid})
	}
	// Outsiders only on b2 (no shared board with alice)
	for _, uid := range []string{outGuestID, outWorkerID} {
		e.must(e.admin, "POST", "/boards/"+b2.id+"/members", map[string]any{"userId": uid})
	}

	// Agents: one on b1 (shared), one on b2 (outsider). Board-owner/default agents have role boardUser + is_agent=1.
	mateAgent := e.must(e.admin, "POST", "/agents", map[string]any{"name": "MateBot", "boardIds": []string{b1.id}})
	mateAgentKey := str(mateAgent["key"].(map[string]any), "key")
	outAgent := e.must(e.admin, "POST", "/agents", map[string]any{"name": "OutBot", "boardIds": []string{b2.id}})
	outAgentKey := str(outAgent["key"].(map[string]any), "key")

	// Open SSE streams (outsiders explicitly try rooms=global to verify no global broadcast leak).
	sMateGuest := e.open(mateGuestKey, "rooms=global", nil)
	sMateWorker := e.open(mateWorkerKey, "", nil)
	sMateAgent := e.open(mateAgentKey, "", nil)
	sHuman := e.open(humanKey, "", nil)
	sOutGuestGlobal := e.open(outGuestKey, "rooms=global", nil)
	sOutGuestDefault := e.open(outGuestKey, "", nil)
	sOutWorker := e.open(outWorkerKey, "rooms=global", nil)
	sOutAgent := e.open(outAgentKey, "rooms=global", nil)

	for _, s := range []*stream{sMateGuest, sMateWorker, sMateAgent, sHuman, sOutGuestGlobal, sOutGuestDefault, sOutWorker, sOutAgent} {
		if s.status != 200 {
			t.Fatalf("stream status %d", s.status)
		}
		if f, ok := s.next(3 * time.Second); !ok || f.Event != "comment" {
			t.Fatalf("stream not ready: %+v", f)
		}
	}

	// Alice transitions from offline -> online.
	e.must(aliceKey, "POST", "/presence", map[string]any{"state": "online"})

	expectPresence := func(name string, s *stream) {
		t.Helper()
		f, ok := s.nextNamed("presence.updated", 5*time.Second)
		if !ok {
			t.Fatalf("%s did not receive presence.updated for alice", name)
		}
		var ev struct {
			Name string `json:"name"`
			Room string `json:"room"`
			Data struct {
				UserID string `json:"userId"`
				State  string `json:"state"`
			} `json:"data"`
		}
		if err := json.Unmarshal([]byte(f.Data), &ev); err != nil {
			t.Fatalf("%s invalid json: %v", name, err)
		}
		if ev.Room == "global" {
			t.Fatalf("%s received presence.updated on global room: %+v", name, ev)
		}
		if ev.Data.UserID != aliceID || ev.Data.State != "online" {
			t.Fatalf("%s unexpected presence payload: %+v", name, ev)
		}
	}

	expectPresence("mateGuest", sMateGuest)
	expectPresence("mateWorker", sMateWorker)
	expectPresence("mateAgent", sMateAgent)
	expectPresence("human", sHuman)

	// Outsiders must receive NO presence.updated event.
	sOutGuestGlobal.quietOf("presence.updated", 500*time.Millisecond)
	sOutGuestDefault.quietOf("presence.updated", 200*time.Millisecond)
	sOutWorker.quietOf("presence.updated", 200*time.Millisecond)
	sOutAgent.quietOf("presence.updated", 200*time.Millisecond)

	// presence.list must agree with SSE visibility.
	hasAlice := func(key string) bool {
		_, out := e.api(key, "GET", "/presence", nil)
		for _, it := range out["item"].(map[string]any)["items"].([]any) {
			if str(it.(map[string]any), "userId") == aliceID {
				return true
			}
		}
		return false
	}
	if !hasAlice(mateGuestKey) || !hasAlice(mateAgentKey) || !hasAlice(humanKey) {
		t.Fatal("allowed viewers missing alice in presence.list")
	}
	if hasAlice(outGuestKey) || hasAlice(outWorkerKey) || hasAlice(outAgentKey) {
		t.Fatal("outsider saw alice in presence.list")
	}
}

// Both /auth/oidc/callback and /api/v1/auth/oidc/callback share the strict per-IP login rate limit.
func TestOIDCCallbackRateLimited(t *testing.T) {
	t.Setenv("WEAVE_RATE_LIMIT", "0")
	t.Setenv("WEAVE_RATE_LIMIT_LOGIN", "0.000001") // deterministic burst of 20
	for _, path := range []string{"/auth/oidc/callback?code=x&state=y", "/api/v1/auth/oidc/callback?code=x&state=y"} {
		t.Run(path, func(t *testing.T) {
			e := newEnv(t)
			for i := 1; i <= 21; i++ {
				code, _, _ := e.rawReqH(http.MethodGet, path, nil, nil)
				if i <= 20 && code == http.StatusTooManyRequests {
					t.Fatalf("request %d hit login burst early", i)
				}
				if i == 21 && code != http.StatusTooManyRequests {
					t.Fatalf("request %d: got %d, want 429", i, code)
				}
			}
		})
	}
}
