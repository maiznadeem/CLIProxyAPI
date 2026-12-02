package inventory

import (
	"io"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/regexp"
)

// bomMark is the UTF-8 byte order mark as a string.
var bomMark = string(rune(0xFEFF))

var (
	secretRe = regexp.MustCompile(`(?i)(key|token|secret|password|auth|bearer)`)
	frontKey = regexp.MustCompile(`^([A-Za-z_-]+):[ \t]*(.*)$`)
)

// readMap parses a JSON object file; a missing or invalid file yields nil.
func readMap(path string) map[string]any {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	b = []byte(strings.TrimPrefix(string(b), bomMark))
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		return nil
	}
	return m
}

func isDir(p string) bool {
	st, err := os.Stat(p)
	return err == nil && st.IsDir()
}

func isFile(p string) bool {
	st, err := os.Stat(p)
	return err == nil && st.Mode().IsRegular()
}

func asMap(v any) map[string]any {
	m, _ := v.(map[string]any)
	return m
}

func asStr(v any) string {
	s, _ := v.(string)
	return s
}

func asList(v any) []any {
	l, _ := v.([]any)
	return l
}

func sortedKeys(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func truncate(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n])
}

// readFront returns the frontmatter keys of a markdown file and its size.
func readFront(path string) (map[string]string, int64, bool) {
	f, err := os.Open(path)
	if err != nil {
		return nil, 0, false
	}
	defer func() { _ = f.Close() }()
	st, err := f.Stat()
	if err != nil {
		return nil, 0, false
	}
	buf, _ := io.ReadAll(io.LimitReader(f, 32*1024))
	return parseFront(string(buf)), st.Size(), true
}

func parseFront(txt string) map[string]string {
	meta := map[string]string{}
	txt = strings.ReplaceAll(strings.TrimPrefix(txt, bomMark), "\r\n", "\n")
	if !strings.HasPrefix(txt, "---") {
		return meta
	}
	nl := strings.Index(txt, "\n")
	if nl < 0 || strings.TrimSpace(txt[3:nl]) != "" {
		return meta
	}
	rest := txt[nl+1:]
	if end := strings.Index(rest, "\n---"); end >= 0 {
		rest = rest[:end]
	}
	lines := strings.Split(rest, "\n")
	for i := 0; i < len(lines); i++ {
		m := frontKey.FindStringSubmatch(lines[i])
		if m == nil {
			continue
		}
		val := strings.TrimSpace(m[2])
		switch val {
		case ">", ">-", ">+", "|", "|-", "|+":
			var parts []string
			for i+1 < len(lines) && (lines[i+1] == "" || lines[i+1][0] == ' ' || lines[i+1][0] == '\t') {
				i++
				if t := strings.TrimSpace(lines[i]); t != "" {
					parts = append(parts, t)
				}
			}
			val = strings.Join(parts, " ")
		default:
			if len(val) >= 2 && (val[0] == '"' || val[0] == '\'') && val[len(val)-1] == val[0] {
				val = val[1 : len(val)-1]
			}
		}
		meta[m[1]] = val
	}
	return meta
}

const redacted = "[redacted]"

var (
	userinfoRe     = regexp.MustCompile(`://[^/?#\s]*@`)
	secretPrefixRe = regexp.MustCompile(`(?i)^(sk-|sk_|ghp_|gho_|ghu_|ghs_|github_pat_|glpat-|xox[abprs]-|ya29\.|eyJ|AKIA|AIza)`)
)

// looksOpaque reports whether a single value reads like a credential: a known
// key prefix, or a long run of letters and digits with few separators (paths,
// package names and kebab-case words have many). UUIDs are left alone.
func looksOpaque(v string) bool {
	if secretPrefixRe.MatchString(v) {
		return true
	}
	if len(v) < 24 || strings.ContainsAny(v, `/\ :@`) {
		return false
	}
	letters, digits, seps := 0, 0, 0
	for _, r := range v {
		switch {
		case r >= '0' && r <= '9':
			digits++
		case (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z'):
			letters++
		case r == '-' || r == '_' || r == '.':
			seps++
		case r == '+' || r == '=':
		default:
			return false
		}
	}
	return letters > 0 && digits > 0 && seps <= 2
}

// sanitizeURL drops userinfo, query and fragment, and redacts path segments
// that look like credentials. It fails closed: a value that contains "://"
// but does not parse is redacted whole. changed reports whether anything was
// removed.
func sanitizeURL(raw string) (clean string, changed bool) {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" || u.Opaque != "" {
		if strings.Contains(raw, "://") {
			return redacted, true
		}
		s := userinfoRe.ReplaceAllString(raw, "://")
		if i := strings.IndexAny(s, "?#"); i >= 0 {
			s = s[:i]
		}
		return s, s != raw
	}
	changed = u.RawQuery != "" || u.User != nil || u.Fragment != ""
	u.RawQuery, u.Fragment, u.User, u.RawFragment = "", "", nil, ""
	segs := strings.Split(u.Path, "/")
	for i, seg := range segs {
		if looksOpaque(seg) {
			segs[i] = redacted
			changed = true
		}
	}
	// Built by hand so the marker is not percent-encoded.
	return u.Scheme + "://" + u.Host + strings.Join(segs, "/"), changed
}

// findSkillDirs finds folders holding a SKILL.md below root. Symlinked folders
// are followed (skills are often linked in); depth bounds any cycle.
func findSkillDirs(root string, maxDepth int, skip func(rel string) bool) []string {
	var out []string
	var walk func(dir string, depth int)
	walk = func(dir string, depth int) {
		if isFile(filepath.Join(dir, "SKILL.md")) {
			out = append(out, dir)
			return
		}
		if depth >= maxDepth {
			return
		}
		ents, err := os.ReadDir(dir)
		if err != nil {
			return
		}
		for _, e := range ents {
			name := e.Name()
			if strings.HasPrefix(name, ".") || strings.Contains(name, "~g") {
				continue
			}
			p := filepath.Join(dir, name)
			if !isDir(p) {
				continue
			}
			if skip != nil {
				if rel, err := filepath.Rel(root, p); err == nil && skip(filepath.ToSlash(rel)) {
					continue
				}
			}
			walk(p, depth+1)
		}
	}
	walk(root, 0)
	sort.Strings(out)
	return out
}

// sizeJob is a deferred directory size measurement.
type sizeJob struct {
	node *Node
	path string
}

// runSizeJobs measures every job in parallel and stores facts["bytes"].
// Symlinks are never followed, and a shared deadline bounds the whole run; a
// measurement that did not finish is omitted rather than reported short.
func runSizeJobs(jobs []sizeJob, budget time.Duration) {
	if len(jobs) == 0 {
		return
	}
	deadline := time.Now().Add(budget)
	sem := make(chan struct{}, 8)
	var wg sync.WaitGroup
	results := make([]int64, len(jobs))
	done := make([]bool, len(jobs))
	for i, j := range jobs {
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			results[i], done[i] = dirSize(j.path, deadline)
		}()
	}
	wg.Wait()
	for i, j := range jobs {
		if done[i] {
			j.node.Facts["bytes"] = results[i]
		}
	}
}

func dirSize(root string, deadline time.Time) (int64, bool) {
	var total int64
	complete := true
	n := 0
	_ = filepath.WalkDir(root, func(_ string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if n++; n%256 == 0 && time.Now().After(deadline) {
			complete = false
			return fs.SkipAll
		}
		if d.Type()&fs.ModeSymlink != 0 || d.IsDir() {
			return nil
		}
		if info, err := d.Info(); err == nil {
			total += info.Size()
		}
		return nil
	})
	return total, complete
}
