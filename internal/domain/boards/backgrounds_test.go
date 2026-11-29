package boards_test

import (
	"bytes"
	"image"
	"image/color"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/crueber/weave/internal/config"
	"github.com/crueber/weave/internal/domain/boards"
	"github.com/crueber/weave/internal/ops"
	"github.com/crueber/weave/internal/testutil"
)

func bgPNG(w, h int) []byte {
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.Set(x, y, color.RGBA{0x3e, 0x63, 0xdd, 0xff})
		}
	}
	var buf bytes.Buffer
	_ = png.Encode(&buf, img)
	return buf.Bytes()
}

func TestBoardBackgroundPatternsCatalogAndNoGradients(t *testing.T) {
	if len(boards.BackgroundPatterns) < 10 {
		t.Fatalf("want at least 10 patterns, got %d", len(boards.BackgroundPatterns))
	}
	seen := map[string]bool{}
	for _, p := range boards.BackgroundPatterns {
		if !boards.ValidPattern(p.Slug) {
			t.Fatalf("pattern %q not valid", p.Slug)
		}
		if seen[p.Slug] {
			t.Fatalf("duplicate pattern %q", p.Slug)
		}
		seen[p.Slug] = true
		data, err := os.ReadFile(filepath.Join("..", "..", "web", "static", "patterns", p.Slug+".svg"))
		if err != nil {
			t.Fatalf("pattern %s svg missing: %v", p.Slug, err)
		}
		s := strings.ToLower(string(data))
		if !strings.Contains(s, "<svg") {
			t.Fatalf("pattern %s invalid svg", p.Slug)
		}
		if strings.Contains(s, "gradient") {
			t.Fatalf("pattern %s must not contain gradients", p.Slug)
		}
	}
	if _, err := boards.NormalizePattern("nonexistent"); err == nil {
		t.Fatal("unknown pattern must fail")
	}
	if got, err := boards.NormalizePattern("  Dots "); err != nil || got != "dots" {
		t.Fatalf("NormalizePattern: %q %v", got, err)
	}
	if got, err := boards.NormalizePattern(""); err != nil || got != "" {
		t.Fatalf("empty pattern: %q %v", got, err)
	}
}

func TestBoardBackgroundOpsUIAndCleanup(t *testing.T) {
	e := fixture(t)
	dataDir := t.TempDir()
	e.Svc["config"] = config.Config{DataDir: dataDir}
	vw := testutil.As(e, viewer)
	stranger := testutil.As(e, nobody)
	b := newBoard(t, e, "BG Board")
	call[boards.Member](t, e, "board.member.add", boards.MemberAddIn{BoardID: b.ID, UserID: viewer.UserID, Role: "viewer"})

	// Set colour + pattern
	col, pat := "#3e63dd", "topography"
	b = call[boards.Board](t, e, "board.update", boards.BoardUpdateIn{ID: b.ID, Color: &col, BackgroundPattern: &pat})
	if b.Color == nil || *b.Color != "#3e63dd" || b.BackgroundPattern == nil || *b.BackgroundPattern != "topography" {
		t.Fatalf("expected colour+pattern, got %+v", b)
	}
	// Invalid pattern rejected
	bad := "lava-lamp"
	if _, err := ops.Call(e, "board.update", &boards.BoardUpdateIn{ID: b.ID, BackgroundPattern: &bad}); err == nil {
		t.Fatal("invalid pattern must fail")
	}

	// Viewer cannot upload; stranger gets not_found
	if _, err := ops.Call(vw, "board.background.upload", &boards.BoardBackgroundUploadIn{ID: b.ID, File: &ops.File{Name: "a.png", Data: bgPNG(64, 48)}, Apply: true}); err == nil || err.(*ops.Error).Status != 403 {
		t.Fatalf("viewer upload: %v", err)
	}
	if _, err := ops.Call(stranger, "board.background.upload", &boards.BoardBackgroundUploadIn{ID: b.ID, File: &ops.File{Name: "a.png", Data: bgPNG(64, 48)}, Apply: true}); err == nil || err.(*ops.Error).Status != 404 {
		t.Fatalf("stranger upload: %v", err)
	}

	// Editor uploads and applies image -> clears pattern, sets image
	img := call[boards.BackgroundImage](t, e, "board.background.upload", boards.BoardBackgroundUploadIn{
		ID: b.ID, File: &ops.File{Name: "art.png", Data: bgPNG(80, 60)}, Apply: true,
	})
	if img.Width != 80 || img.Height != 60 || img.BoardID != b.ID {
		t.Fatalf("uploaded img: %+v", img)
	}
	detail := call[boards.BoardDetail](t, e, "board.get", boards.BoardGetIn{ID: b.ID})
	if detail.Board.BackgroundImageID == nil || *detail.Board.BackgroundImageID != img.ID || detail.Board.BackgroundPattern != nil {
		t.Fatalf("apply image should clear pattern: %+v", detail.Board)
	}

	// List & file download (original + thumbnail)
	list := call[[]boards.BackgroundImage](t, vw, "board.background.list", boards.BoardGetIn{ID: b.ID})
	if len(list) != 1 || list[0].ID != img.ID {
		t.Fatalf("list: %+v", list)
	}
	st := call[*ops.Stream](t, vw, "board.background.file", boards.BoardBackgroundFileIn{ID: b.ID, ImageID: img.ID, Variant: "original"})
	if st.ContentType != "image/png" || st.Reader == nil || len(st.Data) != 0 {
		t.Fatalf("expected streaming Reader (no buffered Data): %+v", st)
	}
	origBytes, err := io.ReadAll(st.Reader)
	_ = st.Reader.Close()
	if err != nil || len(origBytes) == 0 {
		t.Fatalf("stream read: %d %v", len(origBytes), err)
	}
	if st.ETag == "" || st.CacheControl != "private, max-age=86400, immutable" {
		t.Fatalf("unexpected cache hints: etag=%q cc=%q", st.ETag, st.CacheControl)
	}
	thumb := call[*ops.Stream](t, vw, "board.background.file", boards.BoardBackgroundFileIn{ID: b.ID, ImageID: img.ID, Variant: "thumbnail"})
	if thumb.ContentType != "image/jpeg" || thumb.Reader == nil || len(thumb.Data) != 0 {
		t.Fatalf("expected streaming thumbnail Reader: %+v", thumb)
	}
	thumbBytes, err := io.ReadAll(thumb.Reader)
	_ = thumb.Reader.Close()
	if err != nil || len(thumbBytes) == 0 {
		t.Fatalf("thumb read: %d %v", len(thumbBytes), err)
	}

	// Board page renders bottom-left background image; public board serves its active image
	pub := call[boards.Board](t, e, "board.setPublic", boards.BoardPublicIn{ID: b.ID, IsPublic: true})
	m := mux(e)
	code, body := get(t, m, "/boards/"+b.ID, false)
	if code != 200 || !strings.Contains(body, `data-board-bg="image"`) || !strings.Contains(body, "/boards/"+b.ID+"/background-images/"+img.ID+"/original") {
		t.Fatalf("board page missing bg image (%d)", code)
	}
	code, body = get(t, m, "/boards/"+b.ID+"/settings", false)
	if code != 200 || !strings.Contains(body, "Background pattern") || !strings.Contains(body, `data-cap="board-background-upload"`) {
		t.Fatalf("settings page missing bg controls (%d)", code)
	}
	anonEnv := testutil.As(e, nil)
	am := mux(anonEnv)
	code, body = get(t, am, "/public/"+pub.PublicToken, false)
	if code != 200 || !strings.Contains(body, "/public/"+pub.PublicToken+"/background-image?v="+img.ID) {
		t.Fatalf("public page missing bg image (%d)", code)
	}
	code, _ = get(t, am, "/public/"+pub.PublicToken+"/background-image", false)
	if code != 200 {
		t.Fatalf("public bg image fetch: %d", code)
	}

	// Selecting a pattern clears the image; export/import preserves backgroundPattern
	pat2 := "hexagons"
	b = call[boards.Board](t, e, "board.update", boards.BoardUpdateIn{ID: b.ID, BackgroundPattern: &pat2})
	if b.BackgroundPattern == nil || *b.BackgroundPattern != "hexagons" || b.BackgroundImageID != nil {
		t.Fatalf("switching to pattern: %+v", b)
	}
	exp := call[*ops.Stream](t, e, "board.export", boards.ExportIn{ID: b.ID, Format: "json"})
	if !strings.Contains(string(exp.Data), `"backgroundPattern": "hexagons"`) {
		t.Fatalf("export missing backgroundPattern: %s", exp.Data)
	}
	imp := call[boards.Board](t, e, "board.import", boards.ImportIn{ProjectID: "p1", Format: "planka", Data: string(exp.Data), Name: "Imported BG"})
	if imp.BackgroundPattern == nil || *imp.BackgroundPattern != "hexagons" {
		t.Fatalf("import lost backgroundPattern: %+v", imp)
	}

	// Deleting the board removes uploaded background image files from disk
	bgDir := filepath.Join(dataDir, "files", "board-backgrounds", b.ID)
	entries, err := os.ReadDir(bgDir)
	if err != nil || len(entries) == 0 {
		t.Fatalf("expected files in %s before delete, got %v %v", bgDir, entries, err)
	}
	call[boards.Deleted](t, e, "board.delete", boards.BoardGetIn{ID: b.ID})
	if _, err := os.Stat(bgDir); !os.IsNotExist(err) {
		t.Fatalf("expected %s cleaned up after board delete, stat err=%v", bgDir, err)
	}
}

func TestBoardBackgroundCachingStreamingAndDimCache(t *testing.T) {
	e := fixture(t)
	dataDir := t.TempDir()
	e.Svc["config"] = config.Config{DataDir: dataDir}
	b := newBoard(t, e, "Cache BG")
	rawPNG := bgPNG(96, 72)

	img := call[boards.BackgroundImage](t, e, "board.background.upload", boards.BoardBackgroundUploadIn{
		ID: b.ID, File: &ops.File{Name: "art.png", Data: rawPNG}, Apply: true,
	})
	pub := call[boards.Board](t, e, "board.setPublic", boards.BoardPublicIn{ID: b.ID, IsPublic: true})

	// 1. Authenticated web route: streams full image + ETag + immutable Cache-Control + 304 on If-None-Match.
	m := mux(e)
	url := "/boards/" + b.ID + "/background-images/" + img.ID + "/original"
	rec := httptest.NewRecorder()
	m.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, url, nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET %s: status %d", url, rec.Code)
	}
	if !bytes.Equal(rec.Body.Bytes(), rawPNG) {
		t.Fatalf("streamed bytes mismatch: got %d bytes, want %d", rec.Body.Len(), len(rawPNG))
	}
	etag := rec.Header().Get("ETag")
	if etag == "" {
		t.Fatal("missing ETag header on authenticated background route")
	}
	if got := rec.Header().Get("Cache-Control"); got != "private, max-age=86400, immutable" {
		t.Fatalf("Cache-Control = %q, want private, max-age=86400, immutable", got)
	}

	// Exact and weak If-None-Match both yield 304 Not Modified with empty body.
	for _, inm := range []string{etag, "W/" + etag, `"other", ` + etag} {
		req := httptest.NewRequest(http.MethodGet, url, nil)
		req.Header.Set("If-None-Match", inm)
		rec304 := httptest.NewRecorder()
		m.ServeHTTP(rec304, req)
		if rec304.Code != http.StatusNotModified {
			t.Fatalf("If-None-Match %q: status %d, want 304", inm, rec304.Code)
		}
		if rec304.Body.Len() != 0 {
			t.Fatalf("304 response must have empty body, got %d bytes", rec304.Body.Len())
		}
		if rec304.Header().Get("ETag") != etag {
			t.Fatalf("304 ETag = %q, want %q", rec304.Header().Get("ETag"), etag)
		}
	}

	// 2. Public standalone board background route also streams and supports ETag / 304.
	am := mux(testutil.As(e, nil))
	pubURL := "/public/" + pub.PublicToken + "/background-image"
	recPub := httptest.NewRecorder()
	am.ServeHTTP(recPub, httptest.NewRequest(http.MethodGet, pubURL, nil))
	if recPub.Code != http.StatusOK || !bytes.Equal(recPub.Body.Bytes(), rawPNG) {
		t.Fatalf("public bg fetch: code=%d len=%d", recPub.Code, recPub.Body.Len())
	}
	pubETag := recPub.Header().Get("ETag")
	if pubETag == "" || recPub.Header().Get("Cache-Control") != "public, max-age=3600" {
		t.Fatalf("public bg headers: etag=%q cc=%q", pubETag, recPub.Header().Get("Cache-Control"))
	}
	reqPub304 := httptest.NewRequest(http.MethodGet, pubURL, nil)
	reqPub304.Header.Set("If-None-Match", pubETag)
	recPub304 := httptest.NewRecorder()
	am.ServeHTTP(recPub304, reqPub304)
	if recPub304.Code != http.StatusNotModified {
		t.Fatalf("public bg 304: got %d", recPub304.Code)
	}

	// 3. Dimension cache hit: seed a second image directly on disk + DB (not pre-populated by upload),
	// call ListBoardBackgrounds once to decode & cache, then delete the file from disk and verify
	// a second ListBoardBackgrounds call still returns the cached (width, height) without disk decode.
	diskRel := filepath.Join("board-backgrounds", b.ID, "bg-disk-cached.png")
	diskFull := filepath.Join(dataDir, "files", diskRel)
	if err := os.MkdirAll(filepath.Dir(diskFull), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(diskFull, bgPNG(120, 45), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := e.DB.Exec(`INSERT INTO board_background_images(id,board_id,file,size,created_at) VALUES('bg-disk-cached',?,?,100,'2026-01-01T00:00:00Z')`, b.ID, diskRel); err != nil {
		t.Fatal(err)
	}
	list1 := call[[]boards.BackgroundImage](t, e, "board.background.list", boards.BoardGetIn{ID: b.ID})
	found := false
	for _, it := range list1 {
		if it.ID == "bg-disk-cached" {
			found = true
			if it.Width != 120 || it.Height != 45 {
				t.Fatalf("first list dims = (%d,%d), want (120,45)", it.Width, it.Height)
			}
		}
	}
	if !found {
		t.Fatalf("seeded background not listed: %+v", list1)
	}
	// Remove file from disk: second call MUST hit in-memory dimension cache rather than re-opening/decoding.
	if err := os.Remove(diskFull); err != nil {
		t.Fatal(err)
	}
	list2 := call[[]boards.BackgroundImage](t, e, "board.background.list", boards.BoardGetIn{ID: b.ID})
	for _, it := range list2 {
		if it.ID == "bg-disk-cached" {
			if it.Width != 120 || it.Height != 45 {
				t.Fatalf("cached list dims = (%d,%d), want (120,45) from sync.Map cache", it.Width, it.Height)
			}
		}
	}
	// Deleting the background evicts its cache entry cleanly.
	call[boards.Deleted](t, e, "board.background.delete", boards.BoardBackgroundIn{ID: b.ID, ImageID: "bg-disk-cached"})
}
