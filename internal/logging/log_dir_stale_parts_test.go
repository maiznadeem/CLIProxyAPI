package logging

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestRemoveStaleRequestLogParts(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()
	mk := func(name string, age time.Duration, isDir bool) string {
		p := filepath.Join(dir, name)
		if isDir {
			if err := os.MkdirAll(filepath.Join(p, "x"), 0o700); err != nil {
				t.Fatal(err)
			}
		} else if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(p, now.Add(-age), now.Add(-age)); err != nil {
			t.Fatal(err)
		}
		return p
	}
	old := mk("request-log-parts-api-request-1", 48*time.Hour, true)
	fresh := mk("request-log-parts-api-response-2", time.Hour, true)
	other := mk("keep-me", 48*time.Hour, true)
	logFile := mk("request-log-parts-api-request-3.log", 48*time.Hour, false)

	if n := removeStaleRequestLogParts(dir, now.Add(-staleRequestLogPartsAge)); n != 1 {
		t.Fatalf("removed %d, want 1", n)
	}
	if _, err := os.Stat(old); !os.IsNotExist(err) {
		t.Fatal("stale parts folder still present")
	}
	for _, p := range []string{fresh, other, logFile} {
		if _, err := os.Stat(p); err != nil {
			t.Fatalf("%s should be kept: %v", filepath.Base(p), err)
		}
	}
}
