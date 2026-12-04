package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/crueber/weave/internal/relsign"
)

func TestPubkeyAndSign(t *testing.T) {
	seed, wantPub, err := relsign.GenerateKey()
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}

	tmp := t.TempDir()
	outFile := filepath.Join(tmp, "out.txt")
	fOut, err := os.Create(outFile)
	if err != nil {
		t.Fatal(err)
	}
	defer fOut.Close()

	t.Setenv("RELEASE_SIGNING_KEY", "")
	if code := run([]string{"pubkey"}, fOut, os.Stderr); code != 0 {
		t.Fatalf("pubkey fallback exit = %d", code)
	}

	t.Setenv("RELEASE_SIGNING_KEY", seed)
	outFile2 := filepath.Join(tmp, "out2.txt")
	fOut2, err := os.Create(outFile2)
	if err != nil {
		t.Fatal(err)
	}
	defer fOut2.Close()
	if code := run([]string{"pubkey"}, fOut2, os.Stderr); code != 0 {
		t.Fatalf("pubkey from seed exit = %d", code)
	}
	b, _ := os.ReadFile(outFile2)
	if got := strings.TrimSpace(string(b)); got != wantPub {
		t.Fatalf("pubkey = %q, want %q", got, wantPub)
	}

	sumsPath := filepath.Join(tmp, "SHA256SUMS.txt")
	sigPath := filepath.Join(tmp, "SHA256SUMS.txt.sig")
	payload := []byte("deadbeef  Weave.dmg\n")
	if err := os.WriteFile(sumsPath, payload, 0o644); err != nil {
		t.Fatal(err)
	}
	if code := run([]string{"sign", "-in", sumsPath, "-out", sigPath}, os.Stdout, os.Stderr); code != 0 {
		t.Fatalf("sign exit = %d", code)
	}
	sigBytes, err := os.ReadFile(sigPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := relsign.Verify(wantPub, payload, strings.TrimSpace(string(sigBytes))); err != nil {
		t.Fatalf("Verify: %v", err)
	}
}
