package auth_test

import (
	"fmt"
	"testing"

	"github.com/crueber/weave/internal/db"
	"github.com/crueber/weave/internal/domain/auth"
	"github.com/crueber/weave/internal/ops"
	"github.com/crueber/weave/internal/testutil"
)

func TestUserListCursorPagination(t *testing.T) {
	admin := testutil.Env(t, &ops.Principal{UserID: "u-admin", Role: "admin", Name: "Admin"})
	now := db.Now()
	if _, err := admin.DB.Exec(`INSERT INTO users(id,email,name,role,created_at) VALUES('u-admin','admin@x.io','Admin','admin',?)`, now); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 7; i++ {
		id := fmt.Sprintf("u-%02d", i)
		// Share duplicate lowercase names across two rows to exercise (LOWER(name), id) tiebreaking.
		name := fmt.Sprintf("Person %02d", i/2)
		if _, err := admin.DB.Exec(`INSERT INTO users(id,email,name,role,created_at) VALUES(?,?,?,?,?)`, id, id+"@x.io", name, "boardUser", now); err != nil {
			t.Fatal(err)
		}
	}

	seen := map[string]bool{}
	cursor := ""
	pages := 0
	for {
		out, err := ops.Typed[auth.UserList](admin, "user.list", &auth.ListIn{Limit: 3, Cursor: cursor})
		if err != nil {
			t.Fatalf("page %d: %v", pages, err)
		}
		pages++
		for _, u := range out.Items {
			if seen[u.ID] {
				t.Fatalf("duplicate user id %s on page %d", u.ID, pages)
			}
			seen[u.ID] = true
		}
		if out.NextCursor == "" {
			break
		}
		cursor = out.NextCursor
		if pages > 10 {
			t.Fatal("pagination did not terminate")
		}
	}
	if len(seen) != 8 {
		t.Fatalf("paginated total = %d, want 8", len(seen))
	}
	if pages != 3 {
		t.Fatalf("pages = %d, want 3 (3+3+2)", pages)
	}

	// Verify invalid cursor returns ops.Invalid.
	if _, err := ops.Typed[auth.UserList](admin, "user.list", &auth.ListIn{Cursor: "not-base64!!!"}); err == nil {
		t.Fatal("expected error on invalid cursor")
	}

	// Non-admin directory path skips api_keys subqueries for others while still returning full self info.
	nonAdmin := testutil.As(admin, &ops.Principal{UserID: "u-00", Role: "boardUser", Name: "Person 00"})
	dir, err := ops.Typed[auth.UserList](nonAdmin, "user.list", &auth.ListIn{Limit: 50})
	if err != nil {
		t.Fatalf("non-admin list: %v", err)
	}
	if len(dir.Items) != 8 {
		t.Fatalf("non-admin items = %d, want 8", len(dir.Items))
	}
	for _, u := range dir.Items {
		if u.ID == "u-00" && u.Email != "u-00@x.io" {
			t.Fatalf("expected own email preserved, got %q", u.Email)
		}
		if u.ID == "u-01" && u.Email != "" {
			t.Fatalf("expected peer email redacted, got %q", u.Email)
		}
	}
}
