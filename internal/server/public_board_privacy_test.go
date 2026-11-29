package server_test

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestStandalonePublicBoardPrivacy(t *testing.T) {
	e := newEnv(t)

	ownerKey := e.newUser("alice@example.com", "boardUser")
	aliasKey := e.newUser("bob@example.com", "boardUser")
	anonKey := e.newUser("carol@example.com", "boardUser")

	var ownerID, aliasID, anonID string
	_ = e.d.QueryRow(`SELECT id FROM users WHERE email='alice@example.com'`).Scan(&ownerID)
	_ = e.d.QueryRow(`SELECT id FROM users WHERE email='bob@example.com'`).Scan(&aliasID)
	_ = e.d.QueryRow(`SELECT id FROM users WHERE email='carol@example.com'`).Scan(&anonID)
	_, _ = e.d.Exec(`UPDATE users SET name='Alice Smith' WHERE id=?`, ownerID)
	_, _ = e.d.Exec(`UPDATE users SET name='Bob SecretRealName' WHERE id=?`, aliasID)
	_, _ = e.d.Exec(`UPDATE users SET name='Carol HiddenRealName' WHERE id=?`, anonID)

	// Set per-user public privacy preferences via user.update.
	e.must(aliasKey, "PATCH", "/users/me", map[string]any{"publicNameMode": "alias", "publicDisplayName": "Builder Bob"})
	e.must(anonKey, "PATCH", "/users/me", map[string]any{"publicNameMode": "anonymous"})

	// Create project with one standalone public board and one private board.
	proj := e.must(ownerKey, "POST", "/projects", map[string]any{"name": "Standalone Privacy Project"})
	pid := id(proj)

	pubBoard := id(e.must(ownerKey, "POST", "/projects/"+pid+"/boards", map[string]any{"name": "Standalone Public Board"}))
	privBoard := id(e.must(ownerKey, "POST", "/projects/"+pid+"/boards", map[string]any{"name": "Private Board"}))

	e.must(ownerKey, "POST", "/boards/"+pubBoard+"/members", map[string]any{"userId": aliasID, "role": "editor"})
	e.must(ownerKey, "POST", "/boards/"+pubBoard+"/members", map[string]any{"userId": anonID, "role": "editor"})

	// Create an agent account on pubBoard to verify agents keep their identity.
	ag := e.must(ownerKey, "POST", "/agents", map[string]any{"name": "Bot Worker", "boardIds": []string{pubBoard}})
	agentID := id(ag)
	agentKey := str(ag["key"].(map[string]any), "key")
	e.must(ownerKey, "POST", "/agents/"+agentID+"/access", map[string]any{"boardId": pubBoard, "role": "editor"})

	// Enable standalone public board sharing (boards.is_public = 1).
	pubRes := e.must(ownerKey, "POST", "/boards/"+pubBoard+"/public", map[string]any{"isPublic": true})
	pubToken, _ := pubRes["publicToken"].(string)
	if pubToken == "" {
		t.Fatalf("expected board publicToken, got %v", pubRes)
	}

	lPub := id(e.must(ownerKey, "POST", "/boards/"+pubBoard+"/lists", map[string]any{"name": "Todo"}))
	lPrivClosed := id(e.must(ownerKey, "POST", "/boards/"+privBoard+"/lists", map[string]any{"name": "Done", "type": "closed"}))

	// Private card (not on any public board) to test linked-card redaction for anonymous viewers.
	privCard := id(e.must(ownerKey, "POST", "/lists/"+lPrivClosed+"/cards", map[string]any{"name": "TOP_SECRET_PRIVATE_CARD_TITLE"}))

	// Public card created by the anonymous user (so cardCreate action + creatorUserId belong to anon).
	pubCard := id(e.must(anonKey, "POST", "/lists/"+lPub+"/cards", map[string]any{"name": "Public Feature Card"}))
	pubCard2 := id(e.must(ownerKey, "POST", "/lists/"+lPub+"/cards", map[string]any{"name": "PUBLIC_LINKED_CARD_TITLE"}))

	// Card members (anonymous, alias, agent).
	e.must(ownerKey, "POST", "/cards/"+pubCard+"/members", map[string]any{"userId": anonID})
	e.must(ownerKey, "POST", "/cards/"+pubCard+"/members", map[string]any{"userId": aliasID})
	e.must(ownerKey, "POST", "/cards/"+pubCard+"/members", map[string]any{"userId": agentID})

	// Claim and release as anonymous user so claim/release actions carry user refs in actions.data.
	e.must(anonKey, "POST", "/cards/"+pubCard+"/claim", map[string]any{"ttlSeconds": 300})

	// Task list with tasks assigned to anonymous, alias, agent, plus linked private & public cards.
	tlID := id(e.must(ownerKey, "POST", "/cards/"+pubCard+"/task-lists", map[string]any{"name": "Privacy Checklist"}))
	e.must(ownerKey, "POST", "/task-lists/"+tlID+"/tasks", map[string]any{"name": "Task for anon", "assigneeUserId": anonID})
	e.must(ownerKey, "POST", "/task-lists/"+tlID+"/tasks", map[string]any{"name": "Task for alias", "assigneeUserId": aliasID})
	e.must(ownerKey, "POST", "/task-lists/"+tlID+"/tasks", map[string]any{"name": "Task for agent", "assigneeUserId": agentID})
	privLinkTask := id(e.must(ownerKey, "POST", "/task-lists/"+tlID+"/tasks", map[string]any{"linkedCardId": privCard}))
	// Simulate a card that was linked while on a shared board and later moved to a private board.
	_, _ = e.d.Exec(`UPDATE tasks SET name='TOP_SECRET_PRIVATE_CARD_TITLE' WHERE id=?`, privLinkTask)
	e.must(ownerKey, "POST", "/task-lists/"+tlID+"/tasks", map[string]any{"linkedCardId": pubCard2})

	// Comments authored by anonymous, alias, and agent users.
	e.must(anonKey, "POST", "/cards/"+pubCard+"/comments", map[string]any{"text": "Comment from anonymous user"})
	e.must(aliasKey, "POST", "/cards/"+pubCard+"/comments", map[string]any{"text": "Comment from alias user"})
	e.must(agentKey, "POST", "/cards/"+pubCard+"/comments", map[string]any{"text": "Comment from agent"})

	// Attachments uploaded/created by anonymous and alias users.
	uploadCardAttachment(t, e.ts.URL, anonKey, pubCard, "anon-upload.txt", []byte("hello"))
	e.must(aliasKey, "POST", "/cards/"+pubCard+"/attachments", map[string]any{"url": "https://example.com/spec", "name": "Alias Link"})

	// Time entries logged by anonymous & alias users, plus stopwatch started by anonymous user.
	e.must(anonKey, "POST", "/cards/"+pubCard+"/time-entries", map[string]any{"minutes": 15, "note": "anon time"})
	e.must(aliasKey, "POST", "/cards/"+pubCard+"/time-entries", map[string]any{"minutes": 25, "note": "alias time"})
	e.must(anonKey, "POST", "/cards/"+pubCard+"/time/start", map[string]any{})

	secrets := []string{"Carol HiddenRealName", "Bob SecretRealName", anonID, "TOP_SECRET_PRIVATE_CARD_TITLE"}
	assertNoSecrets := func(label, body string) {
		t.Helper()
		for _, s := range secrets {
			if strings.Contains(body, s) {
				t.Fatalf("%s leaked %q in:\n%s", label, s, body)
			}
		}
	}

	// 1. Standalone public board page (/public/{token}).
	code, _, boardHTML := getAnon(t, e.ts.URL+"/public/"+pubToken, false)
	if code != 200 {
		t.Fatalf("GET /public/{token} -> %d", code)
	}
	assertNoSecrets("GET /public/{token}", boardHTML)
	if !strings.Contains(boardHTML, "Builder Bob") || !strings.Contains(boardHTML, "Bot Worker") {
		t.Fatalf("GET /public/{token} missing alias or agent name")
	}

	// 2. Comments REST (/api/v1/cards/{id}/comments) & UI (/ui/cards/{id}/comments).
	code, _, commentsJSON := getAnon(t, e.ts.URL+"/api/v1/cards/"+pubCard+"/comments", false)
	if code != 200 {
		t.Fatalf("GET /api/v1/cards/{id}/comments -> %d: %s", code, commentsJSON)
	}
	assertNoSecrets("GET /api/v1/cards/{id}/comments", commentsJSON)
	var commentsEnv struct {
		Item struct {
			Items []struct {
				UserID   *string `json:"userId"`
				UserName *string `json:"userName"`
				Text     string  `json:"text"`
			} `json:"items"`
		} `json:"item"`
	}
	if err := json.Unmarshal([]byte(commentsJSON), &commentsEnv); err != nil {
		t.Fatalf("decode comments JSON: %v", err)
	}
	seenAnon, seenAlias, seenAgent := false, false, false
	for _, cm := range commentsEnv.Item.Items {
		switch cm.Text {
		case "Comment from anonymous user":
			seenAnon = true
			if cm.UserName == nil || *cm.UserName != "Anonymous" {
				t.Fatalf("anon comment userName = %v, want Anonymous", cm.UserName)
			}
			if cm.UserID != nil && *cm.UserID != "" {
				t.Fatalf("anon comment userId = %q, want empty/nil", *cm.UserID)
			}
		case "Comment from alias user":
			seenAlias = true
			if cm.UserName == nil || *cm.UserName != "Builder Bob" {
				t.Fatalf("alias comment userName = %v, want Builder Bob", cm.UserName)
			}
		case "Comment from agent":
			seenAgent = true
			if cm.UserName == nil || *cm.UserName != "Bot Worker" || cm.UserID == nil || *cm.UserID != agentID {
				t.Fatalf("agent comment mismatch: id=%v name=%v", cm.UserID, cm.UserName)
			}
		}
	}
	if !seenAnon || !seenAlias || !seenAgent {
		t.Fatalf("missing comments in response: anon=%v alias=%v agent=%v", seenAnon, seenAlias, seenAgent)
	}

	code, _, commentsHTML := getAnon(t, e.ts.URL+"/ui/cards/"+pubCard+"/comments", true)
	if code != 200 {
		t.Fatalf("GET /ui/cards/{id}/comments -> %d", code)
	}
	assertNoSecrets("GET /ui/cards/{id}/comments", commentsHTML)
	if strings.Contains(commentsHTML, "/avatars/") {
		t.Fatalf("GET /ui/cards/{id}/comments must not emit /avatars/ links:\n%s", commentsHTML)
	}
	for _, want := range []string{`<span class="x-avatar" aria-hidden="true">?</span>`, "<strong>Anonymous</strong>", "<strong>Builder Bob</strong>", "<strong>Bot Worker</strong>"} {
		if !strings.Contains(commentsHTML, want) {
			t.Fatalf("GET /ui/cards/{id}/comments missing %q in:\n%s", want, commentsHTML)
		}
	}

	// 3. Task lists REST (/api/v1/cards/{id}/task-lists) & UI (/ui/cards/{id}/tasks).
	code, _, tasksJSON := getAnon(t, e.ts.URL+"/api/v1/cards/"+pubCard+"/task-lists", false)
	if code != 200 {
		t.Fatalf("GET /api/v1/cards/{id}/task-lists -> %d: %s", code, tasksJSON)
	}
	assertNoSecrets("GET /api/v1/cards/{id}/task-lists", tasksJSON)
	var taskListsEnv struct {
		Items []struct {
			Tasks []struct {
				Name             string  `json:"name"`
				AssigneeUserID   *string `json:"assigneeUserId"`
				AssigneeName     *string `json:"assigneeName"`
				LinkedCardID     *string `json:"linkedCardId"`
				LinkedCardName   *string `json:"linkedCardName"`
				LinkedCardClosed bool    `json:"linkedCardIsClosed"`
			} `json:"tasks"`
		} `json:"items"`
	}
	if err := json.Unmarshal([]byte(tasksJSON), &taskListsEnv); err != nil {
		t.Fatalf("decode task-lists JSON: %v", err)
	}
	if len(taskListsEnv.Items) != 1 || len(taskListsEnv.Items[0].Tasks) != 5 {
		t.Fatalf("unexpected task list shape: %s", tasksJSON)
	}
	for _, tk := range taskListsEnv.Items[0].Tasks {
		switch {
		case tk.Name == "Task for anon":
			if tk.AssigneeName == nil || *tk.AssigneeName != "Anonymous" {
				t.Fatalf("anon task assigneeName = %v, want Anonymous", tk.AssigneeName)
			}
			if tk.AssigneeUserID != nil && *tk.AssigneeUserID != "" {
				t.Fatalf("anon task assigneeUserId = %q, want empty/nil", *tk.AssigneeUserID)
			}
		case tk.Name == "Task for alias":
			if tk.AssigneeName == nil || *tk.AssigneeName != "Builder Bob" {
				t.Fatalf("alias task assigneeName = %v, want Builder Bob", tk.AssigneeName)
			}
		case tk.Name == "Task for agent":
			if tk.AssigneeName == nil || *tk.AssigneeName != "Bot Worker" || tk.AssigneeUserID == nil || *tk.AssigneeUserID != agentID {
				t.Fatalf("agent task mismatch: id=%v name=%v", tk.AssigneeUserID, tk.AssigneeName)
			}
		case tk.LinkedCardID != nil && *tk.LinkedCardID == privCard:
			if tk.Name != "Linked card" || tk.LinkedCardName == nil || *tk.LinkedCardName != "Linked card" || tk.LinkedCardClosed {
				t.Fatalf("private linked card not redacted: %+v", tk)
			}
		case tk.LinkedCardID != nil && *tk.LinkedCardID == pubCard2:
			if tk.LinkedCardName == nil || *tk.LinkedCardName != "PUBLIC_LINKED_CARD_TITLE" {
				t.Fatalf("public linked card should stay visible: %+v", tk)
			}
		}
	}

	code, _, tasksHTML := getAnon(t, e.ts.URL+"/ui/cards/"+pubCard+"/tasks", true)
	if code != 200 {
		t.Fatalf("GET /ui/cards/{id}/tasks -> %d", code)
	}
	assertNoSecrets("GET /ui/cards/{id}/tasks", tasksHTML)
	if strings.Contains(tasksHTML, "/avatars/") {
		t.Fatalf("GET /ui/cards/{id}/tasks must not emit /avatars/ links:\n%s", tasksHTML)
	}
	for _, want := range []string{"Anonymous", "Builder Bob", "Bot Worker", "Linked card", "PUBLIC_LINKED_CARD_TITLE"} {
		if !strings.Contains(tasksHTML, want) {
			t.Fatalf("GET /ui/cards/{id}/tasks missing %q in:\n%s", want, tasksHTML)
		}
	}

	// 4. Attachments REST (/api/v1/cards/{id}/attachments), UI (/ui/cards/{id}/attachments), and Board Media.
	code, _, attJSON := getAnon(t, e.ts.URL+"/api/v1/cards/"+pubCard+"/attachments", false)
	if code != 200 {
		t.Fatalf("GET /api/v1/cards/{id}/attachments -> %d: %s", code, attJSON)
	}
	assertNoSecrets("GET /api/v1/cards/{id}/attachments", attJSON)
	if !strings.Contains(attJSON, `"creatorName":"Anonymous"`) || !strings.Contains(attJSON, `"creatorName":"Builder Bob"`) {
		t.Fatalf("attachments JSON missing expected public creator names: %s", attJSON)
	}

	code, _, attHTML := getAnon(t, e.ts.URL+"/ui/cards/"+pubCard+"/attachments", true)
	if code != 200 {
		t.Fatalf("GET /ui/cards/{id}/attachments -> %d", code)
	}
	assertNoSecrets("GET /ui/cards/{id}/attachments", attHTML)
	if !strings.Contains(attHTML, "Anonymous") || !strings.Contains(attHTML, "Builder Bob") {
		t.Fatalf("GET /ui/cards/{id}/attachments missing expected creator names:\n%s", attHTML)
	}

	code, _, mediaJSON := getAnon(t, e.ts.URL+"/api/v1/boards/"+pubBoard+"/media", false)
	if code != 200 {
		t.Fatalf("GET /api/v1/boards/{id}/media -> %d: %s", code, mediaJSON)
	}
	assertNoSecrets("GET /api/v1/boards/{id}/media", mediaJSON)
	if !strings.Contains(mediaJSON, `"creatorName":"Anonymous"`) || !strings.Contains(mediaJSON, `"creatorName":"Builder Bob"`) {
		t.Fatalf("media JSON missing expected public creator names: %s", mediaJSON)
	}

	// 5. Time tracking REST (/api/v1/cards/{id}/time) & UI (/ui/cards/{id}/time).
	code, _, timeJSON := getAnon(t, e.ts.URL+"/api/v1/cards/"+pubCard+"/time", false)
	if code != 200 {
		t.Fatalf("GET /api/v1/cards/{id}/time -> %d: %s", code, timeJSON)
	}
	assertNoSecrets("GET /api/v1/cards/{id}/time", timeJSON)
	if !strings.Contains(timeJSON, `"runningUserName":"Anonymous"`) || !strings.Contains(timeJSON, `"userName":"Anonymous"`) || !strings.Contains(timeJSON, `"userName":"Builder Bob"`) {
		t.Fatalf("time JSON missing expected public user names: %s", timeJSON)
	}

	code, _, timeHTML := getAnon(t, e.ts.URL+"/ui/cards/"+pubCard+"/time", true)
	if code != 200 {
		t.Fatalf("GET /ui/cards/{id}/time -> %d", code)
	}
	assertNoSecrets("GET /ui/cards/{id}/time", timeHTML)
	for _, want := range []string{"running (Anonymous)", "Anonymous", "Builder Bob"} {
		if !strings.Contains(timeHTML, want) {
			t.Fatalf("GET /ui/cards/{id}/time missing %q in:\n%s", want, timeHTML)
		}
	}

	// 6. Card & Board Activity REST (/api/v1/cards/{id}/actions, /api/v1/boards/{id}/actions) & UI fragments.
	code, _, cardActJSON := getAnon(t, e.ts.URL+"/api/v1/cards/"+pubCard+"/actions", false)
	if code != 200 {
		t.Fatalf("GET /api/v1/cards/{id}/actions -> %d: %s", code, cardActJSON)
	}
	assertNoSecrets("GET /api/v1/cards/{id}/actions", cardActJSON)
	if !strings.Contains(cardActJSON, `"userName":"Anonymous"`) || !strings.Contains(cardActJSON, `"userName":"Builder Bob"`) || !strings.Contains(cardActJSON, `"userName":"Bot Worker"`) {
		t.Fatalf("card actions JSON missing expected public actor names: %s", cardActJSON)
	}

	code, _, cardActHTML := getAnon(t, e.ts.URL+"/ui/cards/"+pubCard+"/activity", true)
	if code != 200 {
		t.Fatalf("GET /ui/cards/{id}/activity -> %d", code)
	}
	assertNoSecrets("GET /ui/cards/{id}/activity", cardActHTML)
	if strings.Contains(cardActHTML, "/avatars/") {
		t.Fatalf("GET /ui/cards/{id}/activity must not emit /avatars/ links:\n%s", cardActHTML)
	}
	for _, want := range []string{`<span class="x-avatar x-avatar-sm" aria-hidden="true">?</span>`, "<strong>Anonymous</strong>", "<strong>Builder Bob</strong>", "<strong>Bot Worker</strong>"} {
		if !strings.Contains(cardActHTML, want) {
			t.Fatalf("GET /ui/cards/{id}/activity missing %q in:\n%s", want, cardActHTML)
		}
	}

	code, _, boardActJSON := getAnon(t, e.ts.URL+"/api/v1/boards/"+pubBoard+"/actions", false)
	if code != 200 {
		t.Fatalf("GET /api/v1/boards/{id}/actions -> %d: %s", code, boardActJSON)
	}
	assertNoSecrets("GET /api/v1/boards/{id}/actions", boardActJSON)
	if !strings.Contains(boardActJSON, `"userName":"Anonymous"`) || !strings.Contains(boardActJSON, `"userName":"Builder Bob"`) {
		t.Fatalf("board actions JSON missing expected public actor names: %s", boardActJSON)
	}

	code, _, boardActHTML := getAnon(t, e.ts.URL+"/ui/boards/"+pubBoard+"/activity", true)
	if code != 200 {
		t.Fatalf("GET /ui/boards/{id}/activity -> %d", code)
	}
	assertNoSecrets("GET /ui/boards/{id}/activity", boardActHTML)
	for _, want := range []string{`<span class="x-avatar">?</span>`, "<strong>Anonymous</strong>", "<strong>Builder Bob</strong>"} {
		if !strings.Contains(boardActHTML, want) {
			t.Fatalf("GET /ui/boards/{id}/activity missing %q in:\n%s", want, boardActHTML)
		}
	}

	// 7. Signed-in board members MUST still see real names and real IDs (no regression).
	_, signedComments := e.raw(ownerKey, "GET", "/api/v1/cards/"+pubCard+"/comments", nil)
	for _, want := range []string{"Carol HiddenRealName", "Bob SecretRealName", anonID} {
		if !strings.Contains(string(signedComments), want) {
			t.Fatalf("signed-in comment.list missing %q in: %s", want, signedComments)
		}
	}
	_, signedTasks := e.raw(ownerKey, "GET", "/api/v1/cards/"+pubCard+"/task-lists", nil)
	for _, want := range []string{"Carol HiddenRealName", "Bob SecretRealName", anonID, "TOP_SECRET_PRIVATE_CARD_TITLE"} {
		if !strings.Contains(string(signedTasks), want) {
			t.Fatalf("signed-in tasklist.list missing %q in: %s", want, signedTasks)
		}
	}
	_, signedAct := e.raw(ownerKey, "GET", "/api/v1/cards/"+pubCard+"/actions", nil)
	for _, want := range []string{"Carol HiddenRealName", "Bob SecretRealName", anonID} {
		if !strings.Contains(string(signedAct), want) {
			t.Fatalf("signed-in activity.card missing %q in: %s", want, signedAct)
		}
	}
}

func TestStandalonePublicBoardPrivacySignedInNonMember(t *testing.T) {
	e := newEnv(t)

	ownerKey := e.newUser("owner@example.com", "boardUser")
	aliasKey := e.newUser("alias@example.com", "boardUser")
	anonKey := e.newUser("anon@example.com", "boardUser")
	outsiderKey := e.newUser("outsider@example.com", "boardUser")
	adminOutsiderKey := e.newUser("sysadmin@example.com", "admin")

	var ownerID, aliasID, anonID string
	_ = e.d.QueryRow(`SELECT id FROM users WHERE email='owner@example.com'`).Scan(&ownerID)
	_ = e.d.QueryRow(`SELECT id FROM users WHERE email='alias@example.com'`).Scan(&aliasID)
	_ = e.d.QueryRow(`SELECT id FROM users WHERE email='anon@example.com'`).Scan(&anonID)
	_, _ = e.d.Exec(`UPDATE users SET name='Alice Owner' WHERE id=?`, ownerID)
	_, _ = e.d.Exec(`UPDATE users SET name='Bob SecretRealName', username='bob_secret_handle' WHERE id=?`, aliasID)
	_, _ = e.d.Exec(`UPDATE users SET name='Carol HiddenRealName', username='carol_secret_handle' WHERE id=?`, anonID)

	e.must(aliasKey, "PATCH", "/users/me", map[string]any{"publicNameMode": "alias", "publicDisplayName": "Builder Bob"})
	e.must(anonKey, "PATCH", "/users/me", map[string]any{"publicNameMode": "anonymous"})

	proj := e.must(ownerKey, "POST", "/projects", map[string]any{"name": "Public NonMember Privacy"})
	pid := id(proj)

	pubBoard := id(e.must(ownerKey, "POST", "/projects/"+pid+"/boards", map[string]any{"name": "Public Board"}))
	privBoard := id(e.must(ownerKey, "POST", "/projects/"+pid+"/boards", map[string]any{"name": "Private Board"}))

	e.must(ownerKey, "POST", "/boards/"+pubBoard+"/members", map[string]any{"userId": aliasID, "role": "editor"})
	e.must(ownerKey, "POST", "/boards/"+pubBoard+"/members", map[string]any{"userId": anonID, "role": "editor"})

	ag := e.must(ownerKey, "POST", "/agents", map[string]any{"name": "Bot Worker", "boardIds": []string{pubBoard}})
	agentID := id(ag)
	agentKey := str(ag["key"].(map[string]any), "key")
	e.must(ownerKey, "POST", "/agents/"+agentID+"/access", map[string]any{"boardId": pubBoard, "role": "editor"})

	e.must(ownerKey, "POST", "/boards/"+pubBoard+"/public", map[string]any{"isPublic": true})

	lPub := id(e.must(ownerKey, "POST", "/boards/"+pubBoard+"/lists", map[string]any{"name": "Todo"}))
	lPriv := id(e.must(ownerKey, "POST", "/boards/"+privBoard+"/lists", map[string]any{"name": "Secret", "type": "closed"}))

	privCard := id(e.must(ownerKey, "POST", "/lists/"+lPriv+"/cards", map[string]any{"name": "TOP_SECRET_PRIVATE_CARD_TITLE"}))
	pubCard := id(e.must(anonKey, "POST", "/lists/"+lPub+"/cards", map[string]any{"name": "Public Feature Card"}))

	e.must(ownerKey, "POST", "/cards/"+pubCard+"/members", map[string]any{"userId": anonID})
	e.must(ownerKey, "POST", "/cards/"+pubCard+"/members", map[string]any{"userId": aliasID})
	e.must(ownerKey, "POST", "/cards/"+pubCard+"/members", map[string]any{"userId": agentID})

	// Claim by anonymous user and hold active description edit lock as anonymous user.
	e.must(anonKey, "POST", "/cards/"+pubCard+"/claim", map[string]any{"ttlSeconds": 300})
	e.must(anonKey, "POST", "/cards/"+pubCard+"/editing", map[string]any{"field": "description"})

	// Tasks, comments, attachments, time entries.
	tlID := id(e.must(ownerKey, "POST", "/cards/"+pubCard+"/task-lists", map[string]any{"name": "Checklist"}))
	e.must(ownerKey, "POST", "/task-lists/"+tlID+"/tasks", map[string]any{"name": "Anon task", "assigneeUserId": anonID})
	e.must(ownerKey, "POST", "/task-lists/"+tlID+"/tasks", map[string]any{"name": "Alias task", "assigneeUserId": aliasID})
	e.must(ownerKey, "POST", "/task-lists/"+tlID+"/tasks", map[string]any{"name": "Agent task", "assigneeUserId": agentID})
	privLinkTask := id(e.must(ownerKey, "POST", "/task-lists/"+tlID+"/tasks", map[string]any{"linkedCardId": privCard}))
	_, _ = e.d.Exec(`UPDATE tasks SET name='TOP_SECRET_PRIVATE_CARD_TITLE' WHERE id=?`, privLinkTask)

	e.must(anonKey, "POST", "/cards/"+pubCard+"/comments", map[string]any{"text": "Anon comment"})
	e.must(aliasKey, "POST", "/cards/"+pubCard+"/comments", map[string]any{"text": "Alias comment"})
	e.must(agentKey, "POST", "/cards/"+pubCard+"/comments", map[string]any{"text": "Agent comment"})

	uploadCardAttachment(t, e.ts.URL, anonKey, pubCard, "anon.txt", []byte("hi"))
	e.must(aliasKey, "POST", "/cards/"+pubCard+"/attachments", map[string]any{"url": "https://example.com/doc", "name": "Alias Doc"})

	e.must(anonKey, "POST", "/cards/"+pubCard+"/time-entries", map[string]any{"minutes": 10, "note": "anon work"})
	e.must(aliasKey, "POST", "/cards/"+pubCard+"/time-entries", map[string]any{"minutes": 20, "note": "alias work"})
	e.must(anonKey, "POST", "/cards/"+pubCard+"/time/start", map[string]any{})

	// Board inbox drafts created by anonymous user (one live, one deleted): public non-members must never see either.
	e.must(ownerKey, "PUT", "/boards/"+pubBoard+"/inbox", map[string]any{"enabled": true})
	liveDraftID := id(e.must(anonKey, "POST", "/boards/"+pubBoard+"/drafts", map[string]any{"name": "SECRET_DRAFT_TITLE"}))
	e.must(anonKey, "POST", "/cards/"+liveDraftID+"/comments", map[string]any{"text": "SECRET_DRAFT_COMMENT"})
	delDraftID := id(e.must(anonKey, "POST", "/boards/"+pubBoard+"/drafts", map[string]any{"name": "LIVE_DRAFT_DELETED"}))
	e.must(anonKey, "DELETE", "/cards/"+delDraftID, nil)

	// A deleted draft that still had a comment and a task: the read side cannot consult its cards row after the hard
	// delete, so the writers must tag these events (cardextras emit) for every non-member surface.
	delChildDraft := id(e.must(anonKey, "POST", "/boards/"+pubBoard+"/drafts", map[string]any{
		"name":        "DELETED_DRAFT_WITH_CHILDREN",
		"description": "DELETED_DRAFT_DESCRIPTION",
	}))
	delChildTL := id(e.must(anonKey, "POST", "/cards/"+delChildDraft+"/task-lists", map[string]any{"name": "DELETED_DRAFT_TASKLIST"}))
	e.must(anonKey, "POST", "/task-lists/"+delChildTL+"/tasks", map[string]any{"name": "DELETED_DRAFT_TASK"})
	e.must(anonKey, "POST", "/cards/"+delChildDraft+"/comments", map[string]any{"text": "DELETED_DRAFT_COMMENT"})
	e.must(anonKey, "DELETE", "/cards/"+delChildDraft, nil)

	// Archived card with anonymous & alias members so archive list / UI / memberId oracle are covered.
	archCard := id(e.must(ownerKey, "POST", "/lists/"+lPub+"/cards", map[string]any{"name": "Archived Public Card"}))
	e.must(ownerKey, "POST", "/cards/"+archCard+"/members", map[string]any{"userId": anonID})
	e.must(ownerKey, "POST", "/cards/"+archCard+"/members", map[string]any{"userId": aliasID})
	e.must(ownerKey, "POST", "/cards/"+archCard+"/archive", map[string]any{})

	// Open live /events?lists=<lPub> streams so board.listeners and list.listeners have active entries.
	_, _, cancelAnonListen := openSSE(t, e.ts.URL+"/events?lists="+lPub, anonKey)
	defer cancelAnonListen()
	_, _, cancelAliasListen := openSSE(t, e.ts.URL+"/events?lists="+lPub, aliasKey)
	defer cancelAliasListen()
	_, _, cancelAgentListen := openSSE(t, e.ts.URL+"/events?lists="+lPub, agentKey)
	defer cancelAgentListen()

	secrets := []string{"Carol HiddenRealName", "carol_secret_handle", "anon@example.com", "Bob SecretRealName", "bob_secret_handle", "alias@example.com", anonID, "TOP_SECRET_PRIVATE_CARD_TITLE", "SECRET_DRAFT_TITLE", "SECRET_DRAFT_COMMENT", "LIVE_DRAFT_DELETED",
		"DELETED_DRAFT_WITH_CHILDREN", "DELETED_DRAFT_DESCRIPTION", "DELETED_DRAFT_TASKLIST", "DELETED_DRAFT_TASK", "DELETED_DRAFT_COMMENT"}
	assertNoSecrets := func(label, body string) {
		t.Helper()
		for _, s := range secrets {
			if strings.Contains(body, s) {
				t.Fatalf("%s leaked %q in:\n%s", label, s, body)
			}
		}
	}

	// Verify both a regular signed-in non-member (boardUser) and a non-member system admin.
	for _, viewer := range []struct {
		name string
		key  string
	}{
		{"outsider boardUser", outsiderKey},
		{"non-member admin", adminOutsiderKey},
	} {
		t.Run(viewer.name, func(t *testing.T) {
			get := func(path string) string {
				t.Helper()
				code, body := e.raw(viewer.key, "GET", path, nil)
				if code != 200 {
					t.Fatalf("GET %s -> %d: %s", path, code, body)
				}
				return string(body)
			}

			// 1. cardextras ops
			comments := get("/api/v1/cards/" + pubCard + "/comments")
			assertNoSecrets("comment.list", comments)
			for _, want := range []string{`"userName":"Anonymous"`, `"userName":"Builder Bob"`, `"userName":"Bot Worker"`} {
				if !strings.Contains(comments, want) {
					t.Fatalf("comment.list missing %s in: %s", want, comments)
				}
			}

			tasks := get("/api/v1/cards/" + pubCard + "/task-lists")
			assertNoSecrets("tasklist.list", tasks)
			for _, want := range []string{`"assigneeName":"Anonymous"`, `"assigneeName":"Builder Bob"`, `"assigneeName":"Bot Worker"`} {
				if !strings.Contains(tasks, want) {
					t.Fatalf("tasklist.list missing %s in: %s", want, tasks)
				}
			}

			atts := get("/api/v1/cards/" + pubCard + "/attachments")
			assertNoSecrets("attachment.list", atts)
			for _, want := range []string{`"creatorName":"Anonymous"`, `"creatorName":"Builder Bob"`} {
				if !strings.Contains(atts, want) {
					t.Fatalf("attachment.list missing %s in: %s", want, atts)
				}
			}

			media := get("/api/v1/boards/" + pubBoard + "/media")
			assertNoSecrets("attachment.media", media)
			for _, want := range []string{`"creatorName":"Anonymous"`, `"creatorName":"Builder Bob"`} {
				if !strings.Contains(media, want) {
					t.Fatalf("attachment.media missing %s in: %s", want, media)
				}
			}

			tm := get("/api/v1/cards/" + pubCard + "/time")
			assertNoSecrets("time.list", tm)
			for _, want := range []string{`"runningUserName":"Anonymous"`, `"userName":"Anonymous"`, `"userName":"Builder Bob"`} {
				if !strings.Contains(tm, want) {
					t.Fatalf("time.list missing %s in: %s", want, tm)
				}
			}

			cardAct := get("/api/v1/cards/" + pubCard + "/actions")
			assertNoSecrets("activity.card", cardAct)
			for _, want := range []string{`"userName":"Anonymous"`, `"userName":"Builder Bob"`, `"userName":"Bot Worker"`} {
				if !strings.Contains(cardAct, want) {
					t.Fatalf("activity.card missing %s in: %s", want, cardAct)
				}
			}

			boardAct := get("/api/v1/boards/" + pubBoard + "/actions")
			assertNoSecrets("activity.board", boardAct)
			for _, want := range []string{`"userName":"Anonymous"`, `"userName":"Builder Bob"`} {
				if !strings.Contains(boardAct, want) {
					t.Fatalf("activity.board missing %s in: %s", want, boardAct)
				}
			}

			// 2. boards ops & pages
			boardGet := get("/api/v1/boards/" + pubBoard)
			assertNoSecrets("board.get", boardGet)

			boardMembers := get("/api/v1/boards/" + pubBoard + "/members")
			assertNoSecrets("board.member.list", boardMembers)

			boardPage := get("/boards/" + pubBoard)
			assertNoSecrets("GET /boards/{id}", boardPage)
			for _, want := range []string{`title="Anonymous"`, `title="Builder Bob"`, `title="Bot Worker (agent)"`} {
				if !strings.Contains(boardPage, want) {
					t.Fatalf("GET /boards/{id} missing %s", want)
				}
			}

			boardBody := get("/ui/boards/" + pubBoard + "/body")
			assertNoSecrets("GET /ui/boards/{id}/body", boardBody)
			if !strings.Contains(boardBody, `title="Anonymous"`) || !strings.Contains(boardBody, `title="Builder Bob"`) {
				t.Fatalf("GET /ui/boards/{id}/body missing expected public display names")
			}

			// 3. cards ops & sheet HTML
			cardGet := get("/api/v1/cards/" + pubCard)
			assertNoSecrets("card.get", cardGet)
			if !strings.Contains(cardGet, `"claimedByName":"Anonymous"`) {
				t.Fatalf("card.get missing Anonymous claimer in: %s", cardGet)
			}

			cardList := get("/api/v1/boards/" + pubBoard + "/cards")
			assertNoSecrets("card.list", cardList)
			if !strings.Contains(cardList, `"claimedByName":"Anonymous"`) {
				t.Fatalf("card.list missing Anonymous claimer in: %s", cardList)
			}
			// Filtering card.list by anonymous user's ID must not act as a membership oracle.
			cardListOracle := get("/api/v1/boards/" + pubBoard + "/cards?memberId=" + anonID)
			assertNoSecrets("card.list?memberId=anon", cardListOracle)
			if strings.Contains(cardListOracle, pubCard) {
				t.Fatalf("card.list?memberId=anon acted as oracle and returned %s: %s", pubCard, cardListOracle)
			}

			cardOpts := get("/api/v1/cards/" + pubCard + "/options")
			assertNoSecrets("card.options", cardOpts)
			for _, want := range []string{`"name":"Anonymous"`, `"name":"Builder Bob"`, `"name":"Bot Worker"`} {
				if !strings.Contains(cardOpts, want) {
					t.Fatalf("card.options missing %s in: %s", want, cardOpts)
				}
			}

			cardEdit := get("/api/v1/cards/" + pubCard + "/editing")
			assertNoSecrets("card.edit.list", cardEdit)
			if !strings.Contains(cardEdit, `"name":"Anonymous"`) {
				t.Fatalf("card.edit.list missing Anonymous editor in: %s", cardEdit)
			}

			cardSheet := get("/ui/cards/" + pubCard)
			assertNoSecrets("GET /ui/cards/{id}", cardSheet)
			for _, want := range []string{`title="Anonymous"`, `title="Builder Bob"`, `title="Bot Worker"`, "Anonymous is editing the description"} {
				if !strings.Contains(cardSheet, want) {
					t.Fatalf("GET /ui/cards/{id} missing %q in:\n%s", want, cardSheet)
				}
			}

			// 4. Raw SSE stream (/events?boards=<id>&since=0000000000000000)
			res, ch, cancel := openSSE(t, e.ts.URL+"/events?boards="+pubBoard+"&since=0000000000000000", viewer.key)
			defer cancel()
			if res.StatusCode != 200 {
				t.Fatalf("GET /events -> %d", res.StatusCode)
			}
			var sseAll strings.Builder
			gotEvents := 0
			deadline := time.After(2 * time.Second)
		loop:
			for {
				select {
				case fr, ok := <-ch:
					if !ok {
						break loop
					}
					if fr.Event == "ready" {
						continue
					}
					gotEvents++
					sseAll.WriteString(fr.Event)
					sseAll.WriteString(":")
					sseAll.WriteString(fr.Data)
					sseAll.WriteString("\n")
				case <-time.After(150 * time.Millisecond):
					if gotEvents > 0 {
						break loop
					}
				case <-deadline:
					break loop
				}
			}
			cancel()
			if gotEvents == 0 {
				t.Fatalf("expected replayed SSE events for public board")
			}
			ssePayload := sseAll.String()
			assertNoSecrets("GET /events?boards=<pubBoard>", ssePayload)
			for _, want := range []string{`"Anonymous"`, `"Builder Bob"`, `"Bot Worker"`} {
				if !strings.Contains(ssePayload, want) {
					t.Fatalf("GET /events missing %s in:\n%s", want, ssePayload)
				}
			}

			// 4b. Live SSE: a draft with a comment and a task, created and deleted while the stream is open.
			liveRes, liveCh, liveCancel := openSSE(t, e.ts.URL+"/events?boards="+pubBoard, viewer.key)
			if liveRes.StatusCode != 200 {
				t.Fatalf("live GET /events -> %d", liveRes.StatusCode)
			}
			openDraft := id(e.must(ownerKey, "POST", "/boards/"+pubBoard+"/drafts", map[string]any{"name": "LIVE_DELETED_DRAFT_WITH_CHILDREN"}))
			openTL := id(e.must(ownerKey, "POST", "/cards/"+openDraft+"/task-lists", map[string]any{"name": "LIVE_DRAFT_TASKLIST"}))
			e.must(ownerKey, "POST", "/task-lists/"+openTL+"/tasks", map[string]any{"name": "LIVE_DRAFT_TASK"})
			e.must(ownerKey, "POST", "/cards/"+openDraft+"/comments", map[string]any{"text": "LIVE_DRAFT_COMMENT"})
			e.must(ownerKey, "DELETE", "/cards/"+openDraft, nil)
			var liveSSE strings.Builder
			liveDeadline := time.After(2 * time.Second)
		liveLoop:
			for {
				select {
				case fr, ok := <-liveCh:
					if !ok {
						break liveLoop
					}
					if fr.Event == "ready" {
						continue
					}
					liveSSE.WriteString(fr.Event)
					liveSSE.WriteString(":")
					liveSSE.WriteString(fr.Data)
					liveSSE.WriteString("\n")
				case <-liveDeadline:
					break liveLoop
				}
			}
			liveCancel()
			livePayload := liveSSE.String()
			for _, s := range []string{"LIVE_DELETED_DRAFT_WITH_CHILDREN", "LIVE_DRAFT_TASKLIST", "LIVE_DRAFT_TASK", "LIVE_DRAFT_COMMENT"} {
				if strings.Contains(livePayload, s) {
					t.Fatalf("live GET /events leaked deleted draft %q in:\n%s", s, livePayload)
				}
			}

			// A deleted draft is not readable through activity.card either (its rows stay in the board feed only).
			acCode, acBody := e.raw(viewer.key, "GET", "/api/v1/cards/"+delChildDraft+"/actions", nil)
			if acCode != 404 {
				t.Fatalf("non-member GET activity.card of a deleted draft -> %d (want 404): %s", acCode, acBody)
			}
			assertNoSecrets("activity.card (deleted draft)", string(acBody))
			// A live draft's history is hidden too (card.get's rule), never just its title.
			acLiveCode, acLiveBody := e.raw(viewer.key, "GET", "/api/v1/cards/"+liveDraftID+"/actions", nil)
			if acLiveCode != 404 {
				t.Fatalf("non-member GET activity.card of a live draft -> %d (want 404): %s", acLiveCode, acLiveBody)
			}
			assertNoSecrets("activity.card (live draft)", string(acLiveBody))
			// The extras read ops hide a live draft the same way card.get does (not just its identities).
			for _, p := range []string{"comments", "task-lists", "attachments", "time"} {
				xCode, xBody := e.raw(viewer.key, "GET", "/api/v1/cards/"+liveDraftID+"/"+p, nil)
				if xCode != 404 {
					t.Fatalf("non-member GET %s of a live draft -> %d (want 404): %s", p, xCode, xBody)
				}
				assertNoSecrets(p+" (live draft)", string(xBody))
				if mCode, mBody := e.raw(ownerKey, "GET", "/api/v1/cards/"+liveDraftID+"/"+p, nil); mCode != 200 {
					t.Fatalf("member GET %s of a live draft -> %d (want 200): %s", p, mCode, mBody)
				}
			}

			// 5. board.tree, board.listeners, list.listeners, board.export (JSON/CSV), export.board/card (HTML), card.inbox.list.
			treeBody := get("/api/v1/boards/" + pubBoard + "/tree")
			assertNoSecrets("board.tree", treeBody)
			for _, want := range []string{`"Anonymous"`, `"Builder Bob"`, `"Bot Worker"`} {
				if !strings.Contains(treeBody, want) {
					t.Fatalf("board.tree missing %s in:\n%s", want, treeBody)
				}
			}
			for _, lPath := range []string{"/api/v1/boards/" + pubBoard + "/listeners", "/api/v1/lists/" + lPub + "/listeners"} {
				lBody := get(lPath)
				assertNoSecrets(lPath, lBody)
				for _, want := range []string{`"Anonymous"`, `"Builder Bob"`, `"Bot Worker"`} {
					if !strings.Contains(lBody, want) {
						t.Fatalf("%s missing %s in:\n%s", lPath, want, lBody)
					}
				}
			}
			assertNoSecrets("board.export json", get("/api/v1/boards/"+pubBoard+"/export?format=json"))
			assertNoSecrets("board.export csv", get("/api/v1/boards/"+pubBoard+"/export?format=csv"))
			for _, exPath := range []string{"/export/boards/" + pubBoard, "/export/cards/" + pubCard} {
				exBody := get(exPath)
				assertNoSecrets(exPath, exBody)
				for _, want := range []string{"Anonymous", "Builder Bob", "Bot Worker"} {
					if !strings.Contains(exBody, want) {
						t.Fatalf("%s missing %s in:\n%s", exPath, want, exBody)
					}
				}
			}
			inCode, inBody := e.raw(viewer.key, "GET", "/api/v1/boards/"+pubBoard+"/inbox", nil)
			if inCode != 404 {
				t.Fatalf("non-member GET /api/v1/boards/%s/inbox -> %d (want 404): %s", pubBoard, inCode, inBody)
			}
			assertNoSecrets("GET /api/v1/boards/<pubBoard>/inbox", string(inBody))

			// 6. card.archive.list (+ memberId oracle) & /ui/boards/{id}/archive, list.activity & /ui/lists/{id}/activity
			archJSON := get("/api/v1/boards/" + pubBoard + "/archive")
			assertNoSecrets("card.archive.list", archJSON)
			for _, want := range []string{`"Anonymous"`, `"Builder Bob"`} {
				if !strings.Contains(archJSON, want) {
					t.Fatalf("card.archive.list missing %s in:\n%s", want, archJSON)
				}
			}
			archOracle := get("/api/v1/boards/" + pubBoard + "/archive?memberId=" + anonID)
			assertNoSecrets("card.archive.list?memberId=anon", archOracle)
			if strings.Contains(archOracle, "Archived Public Card") {
				t.Fatalf("card.archive.list?memberId=anon acted as membership oracle: %s", archOracle)
			}
			archHTML := get("/ui/boards/" + pubBoard + "/archive")
			assertNoSecrets("/ui/boards/<pubBoard>/archive", archHTML)
			for _, want := range []string{"Anonymous", "Builder Bob"} {
				if !strings.Contains(archHTML, want) {
					t.Fatalf("/ui/boards/<pubBoard>/archive missing %s in:\n%s", want, archHTML)
				}
			}

			for _, laPath := range []string{"/api/v1/lists/" + lPub + "/activity", "/ui/lists/" + lPub + "/activity", "/ui/boards/" + pubBoard + "/activity"} {
				laBody := get(laPath)
				assertNoSecrets(laPath, laBody)
				if !strings.Contains(laBody, "Anonymous") {
					t.Fatalf("%s missing Anonymous in:\n%s", laPath, laBody)
				}
			}

			// 7. Legacy board-room SSE stream (/events?rooms=board:<pubBoard>) must redact live listener.joined frames.
			rRes, rCh, rCancel := openSSE(t, e.ts.URL+"/events?rooms=board:"+pubBoard, viewer.key)
			defer rCancel()
			if rRes.StatusCode != 200 {
				t.Fatalf("GET /events?rooms=board:<pubBoard> -> %d", rRes.StatusCode)
			}
			_, _, cLiveAnon := openSSE(t, e.ts.URL+"/events?lists="+lPub, anonKey)
			defer cLiveAnon()
			var roomSSE strings.Builder
			gotJoined := false
			rDeadline := time.After(2 * time.Second)
		roomLoop:
			for {
				select {
				case fr, ok := <-rCh:
					if !ok {
						break roomLoop
					}
					roomSSE.WriteString(fr.Data)
					roomSSE.WriteString("\n")
					if fr.Event == "listener.joined" {
						gotJoined = true
						break roomLoop
					}
				case <-rDeadline:
					break roomLoop
				}
			}
			cLiveAnon()
			rCancel()
			if !gotJoined {
				t.Fatalf("expected live listener.joined on /events?rooms=board:%s", pubBoard)
			}
			roomPayload := roomSSE.String()
			assertNoSecrets("GET /events?rooms=board:<pubBoard>", roomPayload)
			if !strings.Contains(roomPayload, `"Anonymous"`) {
				t.Fatalf("live listener.joined missing Anonymous in:\n%s", roomPayload)
			}

			// The legacy board room must also drop a deleted draft's child events and its delete snapshot.
			roomRes, roomCh, roomCancel := openSSE(t, e.ts.URL+"/events?rooms=board:"+pubBoard, viewer.key)
			if roomRes.StatusCode != 200 {
				t.Fatalf("GET /events?rooms=board:<pubBoard> -> %d", roomRes.StatusCode)
			}
			roomDraft := id(e.must(ownerKey, "POST", "/boards/"+pubBoard+"/drafts", map[string]any{"name": "ROOMS_DELETED_DRAFT"}))
			roomTL := id(e.must(ownerKey, "POST", "/cards/"+roomDraft+"/task-lists", map[string]any{"name": "ROOMS_DRAFT_TASKLIST"}))
			e.must(ownerKey, "POST", "/task-lists/"+roomTL+"/tasks", map[string]any{"name": "ROOMS_DRAFT_TASK"})
			e.must(ownerKey, "POST", "/cards/"+roomDraft+"/comments", map[string]any{"text": "ROOMS_DRAFT_COMMENT"})
			e.must(ownerKey, "DELETE", "/cards/"+roomDraft, nil)
			var roomDraftSSE strings.Builder
			roomDraftDeadline := time.After(2 * time.Second)
		roomDraftLoop:
			for {
				select {
				case fr, ok := <-roomCh:
					if !ok {
						break roomDraftLoop
					}
					roomDraftSSE.WriteString(fr.Event)
					roomDraftSSE.WriteString(":")
					roomDraftSSE.WriteString(fr.Data)
					roomDraftSSE.WriteString("\n")
				case <-roomDraftDeadline:
					break roomDraftLoop
				}
			}
			roomCancel()
			roomDraftPayload := roomDraftSSE.String()
			for _, s := range []string{"ROOMS_DELETED_DRAFT", "ROOMS_DRAFT_TASKLIST", "ROOMS_DRAFT_TASK", "ROOMS_DRAFT_COMMENT"} {
				if strings.Contains(roomDraftPayload, s) {
					t.Fatalf("legacy /events?rooms=board leaked deleted draft %q in:\n%s", s, roomDraftPayload)
				}
			}
		})
	}

	// 5. Actual board member MUST still see real names & IDs across REST, HTML, and SSE.
	checkMember := func(path string, wants ...string) {
		t.Helper()
		code, body := e.raw(ownerKey, "GET", path, nil)
		if code != 200 {
			t.Fatalf("member GET %s -> %d: %s", path, code, body)
		}
		s := string(body)
		for _, w := range wants {
			if !strings.Contains(s, w) {
				t.Fatalf("member GET %s missing %q in:\n%s", path, w, s)
			}
		}
	}
	checkMember("/api/v1/cards/"+pubCard+"/comments", "Carol HiddenRealName", "Bob SecretRealName", anonID)
	checkMember("/api/v1/cards/"+pubCard+"/task-lists", "Carol HiddenRealName", "Bob SecretRealName", anonID, "TOP_SECRET_PRIVATE_CARD_TITLE")
	checkMember("/api/v1/cards/"+pubCard+"/attachments", "Carol HiddenRealName", "Bob SecretRealName", anonID)
	checkMember("/api/v1/boards/"+pubBoard+"/media", "Carol HiddenRealName", "Bob SecretRealName", anonID)
	checkMember("/api/v1/cards/"+pubCard+"/time", "Carol HiddenRealName", "Bob SecretRealName", anonID)
	checkMember("/api/v1/cards/"+pubCard+"/actions", "Carol HiddenRealName", "Bob SecretRealName", anonID)
	checkMember("/api/v1/boards/"+pubBoard+"/actions", "Carol HiddenRealName", "Bob SecretRealName", anonID)
	checkMember("/api/v1/boards/"+pubBoard, "Carol HiddenRealName", "Bob SecretRealName", anonID)
	checkMember("/api/v1/boards/"+pubBoard+"/members", "Carol HiddenRealName", "Bob SecretRealName", anonID)
	checkMember("/boards/"+pubBoard, "Carol HiddenRealName", "Bob SecretRealName")
	checkMember("/api/v1/cards/"+pubCard, "Carol HiddenRealName", anonID)
	checkMember("/api/v1/cards/"+pubCard+"/options", "Carol HiddenRealName", "Bob SecretRealName", anonID)
	checkMember("/api/v1/cards/"+pubCard+"/editing", "Carol HiddenRealName", anonID)
	checkMember("/ui/cards/"+pubCard, "Carol HiddenRealName", "Bob SecretRealName")
	checkMember("/api/v1/boards/"+pubBoard+"/tree", "Carol HiddenRealName", "Bob SecretRealName", anonID)
	checkMember("/api/v1/boards/"+pubBoard+"/listeners", "Carol HiddenRealName", "Bob SecretRealName", anonID)
	checkMember("/api/v1/lists/"+lPub+"/listeners", "Carol HiddenRealName", "Bob SecretRealName", anonID)
	checkMember("/api/v1/boards/"+pubBoard+"/export?format=json", "anon@example.com", "alias@example.com")
	checkMember("/api/v1/boards/"+pubBoard+"/export?format=csv", "anon@example.com", "alias@example.com")
	checkMember("/export/boards/"+pubBoard, "Carol HiddenRealName", "Bob SecretRealName")
	checkMember("/export/cards/"+pubCard, "Carol HiddenRealName", "Bob SecretRealName")
	checkMember("/api/v1/boards/"+pubBoard+"/inbox", "SECRET_DRAFT_TITLE", anonID)
	checkMember("/api/v1/boards/"+pubBoard+"/archive", "Carol HiddenRealName", "Bob SecretRealName", anonID)
	checkMember("/api/v1/lists/"+lPub+"/activity", "Carol HiddenRealName")
	// Members keep the history of a deleted draft (board feed and column feed); non-members never see it.
	for _, p := range []string{
		"/api/v1/boards/" + pubBoard + "/actions?limit=100",
		"/api/v1/lists/" + lPub + "/activity?limit=100",
	} {
		checkMember(p, "DELETED_DRAFT_WITH_CHILDREN")
	}
	checkMember("/api/v1/boards/"+pubBoard+"/actions?limit=100", "DELETED_DRAFT_COMMENT", "DELETED_DRAFT_TASK", "DELETED_DRAFT_DESCRIPTION")
	checkMember("/api/v1/cards/"+liveDraftID+"/actions", "SECRET_DRAFT_COMMENT")

	// Member raw SSE stream still receives real names and IDs.
	res, ch, cancel := openSSE(t, e.ts.URL+"/events?boards="+pubBoard+"&since=0000000000000000", ownerKey)
	defer cancel()
	if res.StatusCode != 200 {
		t.Fatalf("member GET /events -> %d", res.StatusCode)
	}
	var memberSSE strings.Builder
	memberEvents := 0
	deadline := time.After(2 * time.Second)
memberLoop:
	for {
		select {
		case fr, ok := <-ch:
			if !ok {
				break memberLoop
			}
			if fr.Event == "ready" {
				continue
			}
			memberEvents++
			memberSSE.WriteString(fr.Data)
			memberSSE.WriteString("\n")
		case <-time.After(150 * time.Millisecond):
			if memberEvents > 0 {
				break memberLoop
			}
		case <-deadline:
			break memberLoop
		}
	}
	cancel()
	for _, want := range []string{"Carol HiddenRealName", "Bob SecretRealName", anonID, "DELETED_DRAFT_WITH_CHILDREN", "DELETED_DRAFT_COMMENT", "DELETED_DRAFT_TASK"} {
		if !strings.Contains(memberSSE.String(), want) {
			t.Fatalf("member GET /events missing %q in:\n%s", want, memberSSE.String())
		}
	}
}

// A public project feed (level=full, the most detailed one) is live-only and must never project an event about a
// board inbox draft or card template, deleted or not: a deleted draft's child events are only recognisable by the tag
// the writers store with them.
func TestPublicProjectFeedDropsDraftActivity(t *testing.T) {
	e := newEnv(t)

	ownerKey := e.newUser("feed-owner@example.com", "boardUser")

	pid := id(e.must(ownerKey, "POST", "/projects", map[string]any{"name": "Public Feed Privacy"}))
	board := id(e.must(ownerKey, "POST", "/projects/"+pid+"/boards", map[string]any{"name": "Roadmap"}))
	list := id(e.must(ownerKey, "POST", "/boards/"+board+"/lists", map[string]any{"name": "Todo"}))
	pub := e.must(ownerKey, "POST", "/projects/"+pid+"/public", map[string]any{"isPublic": true, "publicLevel": "full"})
	token, _ := pub["publicToken"].(string)
	if token == "" {
		t.Fatalf("expected publicToken, got %v", pub)
	}

	res, ch, cancel := openSSE(t, e.ts.URL+"/public/projects/"+token+"/events", "")
	defer cancel()
	if res.StatusCode != 200 {
		t.Fatalf("GET /public/projects/{token}/events -> %d", res.StatusCode)
	}
	waitFrame(t, ch, "ready", 3*time.Second)
	// Let the broadcaster capture its cursor before the visible probe, so the hidden events below are drained too.
	time.Sleep(100 * time.Millisecond)

	collectUntil := func(cardName string, timeout time.Duration) string {
		t.Helper()
		var b strings.Builder
		dead := time.After(timeout)
		for {
			select {
			case fr, ok := <-ch:
				if !ok {
					return b.String()
				}
				if fr.Event != "project.activity" {
					continue
				}
				b.WriteString(fr.Data)
				b.WriteString("\n")
				if strings.Contains(fr.Data, cardName) {
					return b.String()
				}
			case <-dead:
				t.Fatalf("timed out waiting for project.activity about %q", cardName)
			}
		}
	}

	// A visible card proves the stream is live and its cursor is already behind the events created next.
	e.must(ownerKey, "POST", "/lists/"+list+"/cards", map[string]any{"name": "VISIBLE_FEED_CARD_BEFORE"})
	collectUntil("VISIBLE_FEED_CARD_BEFORE", 5*time.Second)

	// A draft with a comment and a task, then deleted: the stream must project none of it.
	e.must(ownerKey, "PUT", "/boards/"+board+"/inbox", map[string]any{"enabled": true})
	draft := id(e.must(ownerKey, "POST", "/boards/"+board+"/drafts", map[string]any{
		"name":        "PUBLIC_FEED_DRAFT_TITLE",
		"description": "PUBLIC_FEED_DRAFT_DESCRIPTION",
	}))
	tl := id(e.must(ownerKey, "POST", "/cards/"+draft+"/task-lists", map[string]any{"name": "PUBLIC_FEED_TASKLIST"}))
	e.must(ownerKey, "POST", "/task-lists/"+tl+"/tasks", map[string]any{"name": "PUBLIC_FEED_TASK"})
	e.must(ownerKey, "POST", "/cards/"+draft+"/comments", map[string]any{"text": "PUBLIC_FEED_COMMENT"})
	e.must(ownerKey, "DELETE", "/cards/"+draft, nil)

	e.must(ownerKey, "POST", "/lists/"+list+"/cards", map[string]any{"name": "VISIBLE_FEED_CARD_AFTER"})
	frames := collectUntil("VISIBLE_FEED_CARD_AFTER", 5*time.Second)
	for _, secret := range []string{"PUBLIC_FEED_DRAFT_TITLE", "PUBLIC_FEED_DRAFT_DESCRIPTION", "PUBLIC_FEED_TASKLIST", "PUBLIC_FEED_TASK", "PUBLIC_FEED_COMMENT"} {
		if strings.Contains(frames, secret) {
			t.Fatalf("public project feed leaked deleted draft %q in:\n%s", secret, frames)
		}
	}
}
