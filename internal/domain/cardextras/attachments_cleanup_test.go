package cardextras_test

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/crueber/weave/internal/db"
	"github.com/crueber/weave/internal/domain/boards"
	"github.com/crueber/weave/internal/domain/cardextras"
	"github.com/crueber/weave/internal/domain/cards"
	"github.com/crueber/weave/internal/domain/projects"
	"github.com/crueber/weave/internal/ops"
	"github.com/crueber/weave/internal/testutil"
)

func storageUsed(t *testing.T, e *ops.Env) int64 {
	t.Helper()
	var n int64
	_ = e.DB.QueryRow(`SELECT COALESCE(bytes,0) FROM storage_usage WHERE id=1`).Scan(&n)
	return n
}

func attachDir(e *ops.Env, attID string) string {
	return filepath.Join(e.Svc["dataDir"].(string), "files", "attachments", attID)
}

func TestAttachmentStreamingAndCleanupOnDeletes(t *testing.T) {
	e := fixture(t)
	adm := testutil.As(e, admin)
	now := db.Now()
	if _, err := e.DB.Exec(`INSERT INTO lists(id,board_id,type,position,name,created_at) VALUES('t1','b1','trash',NULL,'Trash',?)`, now); err != nil {
		t.Fatal(err)
	}
	payload := bytes.Repeat([]byte("hello-blob-"), 200)

	upload := func(cardID, name string) cardextras.AttachmentItem {
		t.Helper()
		v, err := ops.Call(e, "attachment.create", &cardextras.AttachmentCreateIn{
			CardID: cardID,
			File:   &ops.File{Name: name, ContentType: "text/plain", Data: payload},
		})
		if err != nil {
			t.Fatalf("upload %s: %v", name, err)
		}
		return v.(cardextras.AttachmentItem)
	}

	// 1. Streaming download returns Reader + ETag and exact content.
	a1 := upload("c1", "a1.txt")
	stV, err := ops.Call(e, "attachment.download", &cardextras.AttachmentDownloadIn{ID: a1.ID, Name: "a1.txt"})
	if err != nil {
		t.Fatal(err)
	}
	st := stV.(*ops.Stream)
	if st.Reader == nil || st.ETag == "" {
		t.Fatalf("expected streaming Reader and ETag, got %+v", st)
	}
	got, err := io.ReadAll(st.Reader)
	st.Reader.Close()
	if err != nil || !bytes.Equal(got, payload) {
		t.Fatalf("stream mismatch")
	}

	// 2. card.delete removes attachment files and decrements storage_usage.
	if _, err := ops.Call(e, "card.move", &cards.MoveIn{ID: "c1", ListID: "t1"}); err != nil {
		t.Fatal(err)
	}
	if _, err := ops.Call(e, "card.delete", &cards.IDIn{ID: "c1"}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(attachDir(e, a1.ID)); !os.IsNotExist(err) {
		t.Fatalf("card.delete left attachment dir on disk")
	}
	if used := storageUsed(t, e); used != 0 {
		t.Fatalf("card.delete storage_usage = %d, want 0", used)
	}

	// 3. card.delete.bulk removes attachment files and decrements storage_usage.
	a2 := upload("c2", "a2.txt")
	if _, err := ops.Call(e, "card.move", &cards.MoveIn{ID: "c2", ListID: "t1"}); err != nil {
		t.Fatal(err)
	}
	if _, err := ops.Call(e, "card.delete.bulk", &cards.DeleteBulkIn{BoardID: "b1", CardIDs: []string{"c2"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(attachDir(e, a2.ID)); !os.IsNotExist(err) {
		t.Fatalf("card.delete.bulk left attachment dir on disk")
	}
	if used := storageUsed(t, e); used != 0 {
		t.Fatalf("card.delete.bulk storage_usage = %d, want 0", used)
	}

	// 4. list.clear removes attachment files for single-board cards.
	cv, err := ops.Call(e, "card.create", &cards.CreateIn{ListID: "l1", Name: "c3"})
	if err != nil {
		t.Fatal(err)
	}
	c3 := cv.(cards.Card).ID
	a3 := upload(c3, "a3.txt")
	if _, err := ops.Call(e, "card.move", &cards.MoveIn{ID: c3, ListID: "t1"}); err != nil {
		t.Fatal(err)
	}
	if _, err := ops.Call(e, "list.clear", &boards.ListRefIn{ID: "t1"}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(attachDir(e, a3.ID)); !os.IsNotExist(err) {
		t.Fatalf("list.clear left attachment dir on disk")
	}
	if used := storageUsed(t, e); used != 0 {
		t.Fatalf("list.clear storage_usage = %d, want 0", used)
	}

	// 5. board.delete removes doomed card attachments while preserving multi-board surviving card attachments.
	bv2, err := ops.Call(adm, "board.create", &boards.BoardCreateIn{ProjectID: "p1", Name: "B2"})
	if err != nil {
		t.Fatal(err)
	}
	b2 := bv2.(boards.Board).ID
	l2v, err := ops.Call(adm, "list.create", &boards.ListCreateIn{BoardID: b2, Name: "L2"})
	if err != nil {
		t.Fatal(err)
	}
	l2 := l2v.(boards.List).ID

	cSoloV, _ := ops.Call(adm, "card.create", &cards.CreateIn{ListID: "l1", Name: "solo"})
	cSolo := cSoloV.(cards.Card).ID
	aSolo := upload(cSolo, "solo.txt")

	cSharedV, _ := ops.Call(adm, "card.create", &cards.CreateIn{ListID: "l1", Name: "shared"})
	cShared := cSharedV.(cards.Card).ID
	aShared := upload(cShared, "shared.txt")
	if _, err := ops.Call(adm, "card.place", &cards.PlaceIn{ID: cShared, ListID: l2}); err != nil {
		t.Fatal(err)
	}

	if _, err := ops.Call(adm, "board.delete", &boards.BoardGetIn{ID: "b1"}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(attachDir(e, aSolo.ID)); !os.IsNotExist(err) {
		t.Fatalf("board.delete left solo card attachment dir on disk")
	}
	if _, err := os.Stat(attachDir(e, aShared.ID)); err != nil {
		t.Fatalf("board.delete removed surviving multi-board card attachment: %v", err)
	}
	if used := storageUsed(t, e); used != int64(len(payload)) {
		t.Fatalf("after board.delete storage_usage = %d, want %d", used, len(payload))
	}

	// 6. project.delete removes remaining board/card attachments and zeroes storage_usage.
	if _, err := ops.Call(adm, "project.delete", &projects.DeleteIn{ID: "p1"}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(attachDir(e, aShared.ID)); !os.IsNotExist(err) {
		t.Fatalf("project.delete left attachment dir on disk")
	}
	if used := storageUsed(t, e); used != 0 {
		t.Fatalf("project.delete storage_usage = %d, want 0", used)
	}
}
