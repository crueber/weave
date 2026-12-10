package db

import (
	"context"
	"path/filepath"
	"testing"
)

func TestConfigCache(t *testing.T) {
	d, err := Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()

	ctx := context.Background()
	// Miss is cached negatively.
	if v, ok, err := d.GetConfigRaw(ctx, "k1"); err != nil || ok || v != "" {
		t.Fatalf("initial miss: %q %v %v", v, ok, err)
	}
	if _, err := d.ExecContext(ctx, `INSERT INTO config(key,value) VALUES('k1','v1')`); err != nil {
		t.Fatal(err)
	}
	// Cached miss remains until invalidated.
	if v, ok, err := d.GetConfigRaw(ctx, "k1"); err != nil || ok || v != "" {
		t.Fatalf("expected cached miss, got %q %v %v", v, ok, err)
	}
	d.InvalidateConfig("k1")
	if v, ok, err := d.GetConfigRaw(ctx, "k1"); err != nil || !ok || v != "v1" {
		t.Fatalf("after invalidate: %q %v %v", v, ok, err)
	}
	if _, err := d.ExecContext(ctx, `UPDATE config SET value='v2' WHERE key='k1'`); err != nil {
		t.Fatal(err)
	}
	d.InvalidateConfig()
	if v, ok, err := d.GetConfigRaw(ctx, "k1"); err != nil || !ok || v != "v2" {
		t.Fatalf("after full invalidate: %q %v %v", v, ok, err)
	}
}
