package inventory

import (
	"os"
	"path/filepath"
	"testing"
)

func TestBackupsArePrunedToNewestMax(t *testing.T) {
	f := newEngineFixture(t)
	src := filepath.Join(t.TempDir(), "settings.json")
	if err := os.WriteFile(src, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	var first, last string
	for i := 0; i < maxBackups+5; i++ {
		id, err := f.eng.backup("n", "disable", "t3", []string{src}, false)
		if err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			first = id
		}
		last = id
	}
	ents, err := os.ReadDir(f.backup)
	if err != nil {
		t.Fatal(err)
	}
	if len(ents) != maxBackups {
		t.Fatalf("kept %d backups, want %d", len(ents), maxBackups)
	}
	if _, err := os.Stat(filepath.Join(f.backup, first)); !os.IsNotExist(err) {
		t.Fatalf("oldest backup %s still present", first)
	}
	if got := f.eng.Backups(); len(got) != maxBackups || got[0].ID != last {
		t.Fatalf("list = %d entries, newest %q; want %d, newest %q", len(got), got[0].ID, maxBackups, last)
	}
}
