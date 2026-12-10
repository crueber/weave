package notify_test

import (
	"testing"

	"github.com/crueber/weave/internal/domain/notify"
	"github.com/crueber/weave/internal/ops"
)

func countRows(t *testing.T, e *ops.Env, table string) int {
	t.Helper()
	var n int
	if err := e.DB.QueryRow(`SELECT COUNT(*) FROM ` + table).Scan(&n); err != nil {
		t.Fatalf("count %s: %v", table, err)
	}
	return n
}

// Create ops reject a masked URL containing "***" for every scope, write no row and emit no event; a real URL
// still succeeds. Mirrors the update-op rule (see TestWebhookUpdateRejectsModifiedMaskedURL).
func TestCreateRejectsMaskedURL(t *testing.T) {
	w := seed(t)
	t.Cleanup(notify.Wait)
	services, hooks, actions := countRows(t, w.admin, "notification_services"), countRows(t, w.admin, "webhooks"), countRows(t, w.admin, "actions")

	for _, sc := range []struct{ name, board string }{{"personal", ""}, {"board", "b1"}} {
		_, err := ops.Call(w.admin, "notification_service.create", &notify.ServiceCreateIn{
			URL: "discord://***@123456789", BoardID: sc.board,
		})
		if status(err) != 422 {
			t.Fatalf("notification_service.create(%s) with a masked URL: err=%v, want 422", sc.name, err)
		}
		if got := countRows(t, w.admin, "notification_services"); got != services {
			t.Fatalf("notification_service.create(%s) with a masked URL wrote a row (%d, want %d)", sc.name, got, services)
		}
	}
	for _, sc := range []struct{ name, board string }{{"global", ""}, {"board", "b1"}} {
		_, err := ops.Call(w.admin, "webhook.create", &notify.WebhookCreateIn{
			Name: "h", URL: "https://hooks.example.com/***", BoardID: sc.board,
		})
		if status(err) != 422 {
			t.Fatalf("webhook.create(%s) with a masked URL: err=%v, want 422", sc.name, err)
		}
		if got := countRows(t, w.admin, "webhooks"); got != hooks {
			t.Fatalf("webhook.create(%s) with a masked URL wrote a row (%d, want %d)", sc.name, got, hooks)
		}
	}
	if got := countRows(t, w.admin, "actions"); got != actions {
		t.Fatalf("rejected creates emitted %d events, want none", got-actions)
	}

	// positive controls: the same ops with a real credential succeed in both scopes
	for _, board := range []string{"", "b1"} {
		if _, err := ops.Typed[notify.ServiceOut](w.admin, "notification_service.create", notify.ServiceCreateIn{
			URL: "discord://secret@123456789", BoardID: board,
		}); err != nil {
			t.Fatalf("notification_service.create(board=%q) with a real URL: %v", board, err)
		}
		if _, err := ops.Typed[notify.WebhookOut](w.admin, "webhook.create", notify.WebhookCreateIn{
			Name: "hook", URL: "https://hooks.example.com/hook", BoardID: board,
		}); err != nil {
			t.Fatalf("webhook.create(board=%q) with a real URL: %v", board, err)
		}
	}
}

// A PATCH that changes nothing must not write the row: no updated_at bump, no strict_dest flip and no event. A
// real change still stamps both.
func TestWebhookUpdateNoOpWritesNothing(t *testing.T) {
	w := seed(t)
	fakeNet(t, nil)
	x(t, w.admin, `UPDATE board_memberships SET role='owner' WHERE board_id='b1' AND user_id='alice'`)

	wh, err := ops.Typed[notify.WebhookOut](w.admin, "webhook.create", notify.WebhookCreateIn{
		Name: "hook", URL: "https://good.test/hook", BoardID: "b1", Events: &notify.StringList{"cardCreate"},
	})
	if err != nil {
		t.Fatal(err)
	}
	stored := func() (updated string, strict int, creator string) {
		t.Helper()
		if err := w.admin.DB.QueryRow(`SELECT COALESCE(updated_at,''), strict_dest, COALESCE(created_by,'') FROM webhooks WHERE id=?`, wh.ID).
			Scan(&updated, &strict, &creator); err != nil {
			t.Fatal(err)
		}
		return
	}
	updated0, strict0, _ := stored()
	if updated0 != "" || strict0 != 0 {
		t.Fatalf("admin-created board webhook should start with no updated_at and the admin policy, got %q/%d", updated0, strict0)
	}
	actions0 := countRows(t, w.admin, "actions")

	// The UI submits the whole form: same name, empty URL (keep the stored one), nothing else changed.
	if _, err := ops.Typed[notify.WebhookOut](w.alice, "webhook.update", notify.WebhookUpdateIn{
		ID: wh.ID, Name: sp("hook"), URL: sp(""),
	}); err != nil {
		t.Fatalf("no-op webhook.update: %v", err)
	}
	updated1, strict1, creator1 := stored()
	if updated1 != updated0 || strict1 != strict0 {
		t.Fatalf("no-op save wrote the row: updated_at %q->%q, strict_dest %d->%d", updated0, updated1, strict0, strict1)
	}
	if creator1 != "admin" {
		t.Fatalf("no-op save transferred created_by to %q", creator1)
	}
	if got := countRows(t, w.admin, "actions"); got != actions0 {
		t.Fatalf("no-op save emitted %d events, want none", got-actions0)
	}

	// A real change by a non-admin still writes: updated_at moves and strict_dest flips on.
	out, err := ops.Typed[notify.WebhookOut](w.alice, "webhook.update", notify.WebhookUpdateIn{ID: wh.ID, Name: sp("renamed")})
	if err != nil {
		t.Fatalf("real webhook.update: %v", err)
	}
	if !out.UserCreated {
		t.Fatalf("non-admin change should set userCreated: %+v", out)
	}
	updated2, strict2, _ := stored()
	if updated2 == "" || updated2 == updated0 || strict2 != 1 {
		t.Fatalf("real change did not write: updated_at %q, strict_dest %d (want updated_at set, strict_dest 1)", updated2, strict2)
	}
}
