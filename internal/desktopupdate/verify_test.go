package desktopupdate

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"testing"

	"github.com/crueber/weave/internal/relsign"
)

func sumOf(b []byte) string { h := sha256.Sum256(b); return hex.EncodeToString(h[:]) }

func TestParseSums(t *testing.T) {
	a, b := sumOf([]byte("a")), sumOf([]byte("b"))
	got, err := ParseSums([]byte(a + "  Weave-v1.0.0-macos-universal.dmg\n" + b + " *weave.AppImage\n\n"))
	if err != nil {
		t.Fatal(err)
	}
	if got["Weave-v1.0.0-macos-universal.dmg"] != a || got["weave.AppImage"] != b {
		t.Fatalf("%v", got)
	}
	for _, bad := range []string{"", "nothex  x\n", "zz" + a[2:] + "  x\n", a + "\n"} {
		if _, err := ParseSums([]byte(bad)); !errors.Is(err, ErrVerify) {
			t.Errorf("%q: err %v", bad, err)
		}
	}
	if _, err := ParseSums([]byte(a + "  x.dmg\n" + b + "  x.dmg\n")); !errors.Is(err, ErrVerify) {
		t.Fatalf("conflicting duplicate accepted: %v", err)
	}
	if _, err := ParseSums([]byte(a + "  x.dmg\n" + a + " *x.dmg\n")); err != nil {
		t.Fatalf("identical duplicate rejected: %v", err)
	}
}

func TestCheckSum(t *testing.T) {
	table := map[string]string{"x.dmg": sumOf([]byte("good"))}
	if err := CheckSum(table, "x.dmg", sumOf([]byte("good"))); err != nil {
		t.Fatal(err)
	}
	if err := CheckSum(table, "x.dmg", sumOf([]byte("evil"))); !errors.Is(err, ErrVerify) {
		t.Fatalf("bad checksum accepted: %v", err)
	}
	if err := CheckSum(table, "y.dmg", sumOf([]byte("good"))); !errors.Is(err, ErrVerify) {
		t.Fatalf("unlisted file accepted: %v", err)
	}
}

func TestVerifySums(t *testing.T) {
	seed, pubText, err := relsign.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	sums := []byte(sumOf([]byte("x")) + "  x.dmg\n")
	sigB64, err := relsign.Sign(seed, sums)
	if err != nil {
		t.Fatal(err)
	}
	if err := VerifySums(pubText, sums, []byte(sigB64+"\n")); err != nil {
		t.Fatalf("base64 signature: %v", err)
	}
	// Also test raw 64-byte signature
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	rawSig := ed25519.Sign(priv, sums)
	if err := VerifySums(base64.StdEncoding.EncodeToString(pub), sums, rawSig); err != nil {
		t.Fatalf("raw signature: %v", err)
	}
	if err := VerifySums(pubText, append([]byte("tampered"), sums...), []byte(sigB64)); !errors.Is(err, ErrVerify) {
		t.Fatalf("tampered sums accepted: %v", err)
	}
	if err := VerifySums(pubText, sums, []byte("not a signature")); !errors.Is(err, ErrVerify) {
		t.Fatalf("junk accepted: %v", err)
	}
}
