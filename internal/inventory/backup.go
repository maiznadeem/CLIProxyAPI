package inventory

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/MoeForge/moego/json"
)

// BackupFile maps an original path to its copy. Absent marks a file that did
// not exist when the backup was taken; restoring removes it again.
type BackupFile struct {
	Original string `json:"original"`
	Backup   string `json:"backup"`
	Absent   bool   `json:"absent,omitempty"`
}

// Manifest is manifest.json inside a backup folder.
type Manifest struct {
	ID        string       `json:"id"`
	CreatedAt string       `json:"created_at"`
	NodeID    string       `json:"node_id"`
	Op        string       `json:"op"`
	Scope     string       `json:"scope"`
	Files     []BackupFile `json:"files"`
}

// BackupInfo is one row of the backups list.
type BackupInfo struct {
	ID        string `json:"id"`
	CreatedAt string `json:"created_at"`
	NodeID    string `json:"node_id"`
	Op        string `json:"op"`
	Scope     string `json:"scope"`
	Files     int    `json:"files"`
}

// mirrorPath maps an absolute path under dir, the drive letter becoming a
// folder: C:\Users\x\f -> dir\C\Users\x\f.
func mirrorPath(dir, abs string) string {
	vol := filepath.VolumeName(abs)
	rest := strings.TrimPrefix(abs, vol)
	vol = strings.NewReplacer(":", "", `\`, "_", "/", "_").Replace(vol)
	return filepath.Join(dir, vol, rest)
}

// backup copies paths into a new backup folder (moving them when move is
// set) and writes the manifest. It returns the backup id.
func (e *Engine) backup(nodeID, op, scope string, paths []string, move bool) (string, error) {
	now := e.o.Now()
	base := now.Format("20060102-150405") + "-" + op
	id, dir := base, filepath.Join(e.o.BackupRoot, base)
	for n := 2; ; n++ {
		if _, err := os.Stat(dir); errors.Is(err, fs.ErrNotExist) {
			break
		}
		id = fmt.Sprintf("%s-%d", base, n)
		dir = filepath.Join(e.o.BackupRoot, id)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	man := Manifest{ID: id, CreatedAt: now.Format(time.RFC3339), NodeID: nodeID, Op: op, Scope: scope, Files: []BackupFile{}}
	for _, p := range paths {
		abs, err := filepath.Abs(p)
		if err != nil {
			return "", err
		}
		dst := mirrorPath(dir, abs)
		if _, err := os.Lstat(abs); errors.Is(err, fs.ErrNotExist) {
			man.Files = append(man.Files, BackupFile{Original: abs, Backup: dst, Absent: true})
			continue
		}
		if move {
			err = movePath(abs, dst)
		} else {
			err = copyPath(abs, dst)
		}
		if err != nil {
			return "", err
		}
		man.Files = append(man.Files, BackupFile{Original: abs, Backup: dst})
	}
	b, err := json.MarshalIndent(man, "", "  ")
	if err != nil {
		return "", err
	}
	if err := os.WriteFile(filepath.Join(dir, "manifest.json"), b, 0o600); err != nil {
		return "", err
	}
	e.pruneBackups(id)
	return id, nil
}

// maxBackups is how many backups are kept; older ones are deleted when a new
// one is taken, so the folder cannot grow without limit.
const maxBackups = 50

// pruneBackups deletes every backup beyond the newest maxBackups, never keep.
func (e *Engine) pruneBackups(keep string) {
	all := e.allBackups()
	for i := maxBackups; i < len(all); i++ {
		if all[i].ID != keep {
			_ = os.RemoveAll(filepath.Join(e.o.BackupRoot, all[i].ID))
		}
	}
}

// Backups lists backups newest first, at most maxBackups.
func (e *Engine) Backups() []BackupInfo {
	out := e.allBackups()
	if len(out) > maxBackups {
		out = out[:maxBackups]
	}
	return out
}

func (e *Engine) allBackups() []BackupInfo {
	out := []BackupInfo{}
	ents, err := os.ReadDir(e.o.BackupRoot)
	if err != nil {
		return out
	}
	for _, ent := range ents {
		if !ent.IsDir() {
			continue
		}
		m, err := e.manifest(ent.Name())
		if err != nil {
			continue
		}
		out = append(out, BackupInfo{ID: m.ID, CreatedAt: m.CreatedAt, NodeID: m.NodeID, Op: m.Op, Scope: m.Scope, Files: len(m.Files)})
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].CreatedAt != out[j].CreatedAt {
			return out[i].CreatedAt > out[j].CreatedAt
		}
		return out[i].ID > out[j].ID
	})
	return out
}

func (e *Engine) manifest(id string) (*Manifest, error) {
	if id == "" || id != filepath.Base(id) || strings.ContainsAny(id, `/\:`) || strings.HasPrefix(id, ".") {
		return nil, fs.ErrNotExist
	}
	b, err := os.ReadFile(filepath.Join(e.o.BackupRoot, id, "manifest.json"))
	if err != nil {
		return nil, err
	}
	var m Manifest
	if err := json.Unmarshal(b, &m); err != nil {
		return nil, err
	}
	m.ID = id
	return &m, nil
}

// RestoreResult is the response of Restore.
type RestoreResult struct {
	OK       bool     `json:"ok"`
	BackupID string   `json:"backup_id"`
	Restored []string `json:"restored"`
}

// Restore backs up the current state of every file in backup id, then puts
// the backed-up copies back.
func (e *Engine) Restore(id string) (*RestoreResult, *ActionError) {
	e.applyMu.Lock()
	defer e.applyMu.Unlock()
	m, err := e.manifest(id)
	if err != nil {
		return nil, actErr(404, "unknown_backup", "")
	}
	root := filepath.Join(e.o.BackupRoot, id)
	originals := make([]string, 0, len(m.Files))
	for _, f := range m.Files {
		if !f.Absent && !within(root, f.Backup) {
			return nil, actErr(400, "bad_backup", "")
		}
		originals = append(originals, f.Original)
	}
	safety, err := e.backup(m.NodeID, "restore", m.Scope, originals, false)
	if err != nil {
		return nil, actErr(500, "backup_failed", "")
	}
	res := &RestoreResult{OK: true, BackupID: safety, Restored: []string{}}
	for _, f := range m.Files {
		if f.Absent {
			if err := os.RemoveAll(f.Original); err != nil {
				return nil, actErr(500, "write_failed", "")
			}
			res.Restored = append(res.Restored, f.Original)
			continue
		}
		st, err := os.Stat(f.Backup)
		if err != nil {
			return nil, actErr(500, "backup_missing", "")
		}
		if st.IsDir() {
			if err := os.RemoveAll(f.Original); err != nil {
				return nil, actErr(500, "write_failed", "")
			}
			err = copyPath(f.Backup, f.Original)
		} else {
			var b []byte
			if b, err = os.ReadFile(f.Backup); err == nil {
				err = atomicWrite(f.Original, b)
			}
		}
		if err != nil {
			return nil, actErr(500, "write_failed", "")
		}
		res.Restored = append(res.Restored, f.Original)
	}
	return res, nil
}

func within(root, p string) bool {
	rel, err := filepath.Rel(root, p)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel)
}

// movePath renames src to dst, copying then removing across volumes.
func movePath(src, dst string) error {
	if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
		return err
	}
	if err := os.Rename(src, dst); err == nil {
		return nil
	}
	if err := copyPath(src, dst); err != nil {
		return err
	}
	return os.RemoveAll(src)
}

// copyPath copies a file or a folder tree. Symlinks are not followed.
func copyPath(src, dst string) error {
	st, err := os.Lstat(src)
	if err != nil {
		return err
	}
	if !st.IsDir() {
		return copyFile(src, dst, st.Mode().Perm())
	}
	return filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(src, p)
		target := filepath.Join(dst, rel)
		switch {
		case d.IsDir():
			return os.MkdirAll(target, 0o755)
		case d.Type().IsRegular():
			info, err := d.Info()
			if err != nil {
				return err
			}
			return copyFile(p, target, info.Mode().Perm())
		}
		return nil // links and devices are skipped
	})
}

func copyFile(src, dst string, mode fs.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode|0o200)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		return err
	}
	return out.Close()
}
