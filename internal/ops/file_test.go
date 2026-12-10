package ops_test

import (
	"bytes"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"testing"

	"github.com/crueber/weave/internal/ops"
)

type testUploadIn struct {
	File *ops.File `json:"file"`
}

func newMultipartUploadRequest(t *testing.T, field, filename string, payload []byte) *http.Request {
	t.Helper()
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	fw, err := mw.CreateFormFile(field, filename)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fw.Write(payload); err != nil {
		t.Fatal(err)
	}
	if err := mw.Close(); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/upload", &body)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	return req
}

func TestOpBindFileSpooling(t *testing.T) {
	o := &ops.Op{
		Name:    "test.upload",
		Method:  "POST",
		Path:    "/upload",
		MaxBody: 3 << 20,
		In:      reflect.TypeOf(testUploadIn{}),
	}

	// 1. Small upload (<= 1 MiB) stays in memory Data.
	small := bytes.Repeat([]byte("a"), 512<<10)
	v, err := o.Bind(newMultipartUploadRequest(t, "file", "small.bin", small))
	if err != nil {
		t.Fatalf("small bind: %v", err)
	}
	in := v.(*testUploadIn)
	if in.File == nil || in.File.Path != "" || in.File.Len() != int64(len(small)) || !bytes.Equal(in.File.Data, small) {
		t.Fatalf("unexpected small file state: path=%q len=%d dataLen=%d", in.File.Path, in.File.Len(), len(in.File.Data))
	}
	rc, err := in.File.Open()
	if err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(rc)
	rc.Close()
	if err != nil || !bytes.Equal(got, small) {
		t.Fatalf("small Open mismatch")
	}

	// 2. Large upload (> 1 MiB) spools to temp file and cleans up on Cleanup().
	large := bytes.Repeat([]byte("b"), (1<<20)+4096)
	v2, err := o.Bind(newMultipartUploadRequest(t, "file", "large.bin", large))
	if err != nil {
		t.Fatalf("large bind: %v", err)
	}
	in2 := v2.(*testUploadIn)
	if in2.File == nil || in2.File.Path == "" || in2.File.Data != nil || in2.File.Len() != int64(len(large)) {
		t.Fatalf("unexpected large file state: path=%q len=%d dataNil=%v", in2.File.Path, in2.File.Len(), in2.File.Data == nil)
	}
	spooledPath := in2.File.Path
	if _, err := os.Stat(spooledPath); err != nil {
		t.Fatalf("spooled temp file missing: %v", err)
	}
	got2, err := in2.File.Bytes()
	if err != nil || !bytes.Equal(got2, large) {
		t.Fatalf("large Bytes mismatch: err=%v len=%d", err, len(got2))
	}
	ops.Cleanup(in2)
	if _, err := os.Stat(spooledPath); !os.IsNotExist(err) {
		t.Fatalf("expected temp file %s removed after Cleanup, stat err=%v", spooledPath, err)
	}

	// 3. Oversized upload (> MaxBody) rejects with 413 without leaving temp files.
	tooBig := bytes.Repeat([]byte("c"), (3<<20)+4096)
	if _, err := o.Bind(newMultipartUploadRequest(t, "file", "huge.bin", tooBig)); err == nil {
		t.Fatal("expected TooLarge error for oversized upload")
	}
}
