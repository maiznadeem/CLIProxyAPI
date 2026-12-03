package management

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/inventory"
)

func TestIsLocalRequest(t *testing.T) {
	for _, tc := range []struct {
		addr    string
		headers map[string]string
		want    bool
	}{
		{"127.0.0.1:5555", nil, true},
		{"127.9.8.7:1", nil, true},
		{"[::1]:5555", nil, true},
		{"100.64.1.2:5555", nil, false},
		{"192.168.1.10:443", nil, false},
		{"[fe80::1]:80", nil, false},
		{"100.64.1.2:5555", map[string]string{"X-Forwarded-For": "127.0.0.1"}, false},
		{"100.64.1.2:5555", map[string]string{"X-Real-IP": "127.0.0.1", "Forwarded": "for=127.0.0.1"}, false},
		{"garbage", map[string]string{"X-Forwarded-For": "::1"}, false},
		{"", nil, false},
	} {
		r := httptest.NewRequest(http.MethodGet, "/", nil)
		r.RemoteAddr = tc.addr
		for k, v := range tc.headers {
			r.Header.Set(k, v)
		}
		if got := isLocalRequest(r); got != tc.want {
			t.Errorf("%s %v: got %v", tc.addr, tc.headers, got)
		}
	}
}

type installedEnv struct {
	cache  *installedCache
	scans  atomic.Int32
	router *gin.Engine
	claude string
}

// newInstalledEnv builds a temp machine with one plugin and wires the real
// scanner and engine behind the routes.
func newInstalledEnv(t *testing.T) *installedEnv {
	t.Helper()
	root := t.TempDir()
	e := &installedEnv{claude: filepath.Join(root, "claude")}
	home := filepath.Join(root, "home")
	files := map[string]string{
		filepath.Join(e.claude, "settings.json"):                       "{\n  \"enabledPlugins\": {\n    \"alpha@mk\": true\n  }\n}\n",
		filepath.Join(e.claude, "t3-claude-overrides.json"):            "{\n  \"enabledPlugins\": {}\n}\n",
		filepath.Join(e.claude, "plugins", "installed_plugins.json"):   `{"version": 2, "plugins": {"alpha@mk": [{"scope": "user", "version": "1"}]}}`,
		filepath.Join(home, ".t3", "userdata", "keep"):                 "",
		filepath.Join(e.claude, "plugins", "known_marketplaces.json"):  `{}`,
		filepath.Join(root, "appdata", "Claude", "nothing-here.txt"):   "",
		filepath.Join(e.claude, "skills", "mine", "SKILL.md"):          "---\nname: mine\n---\n",
		filepath.Join(e.claude, "plugins", "marketplaces", "mk", "x"):  "",
		filepath.Join(e.claude, ".claude.json"):                        `{"mcpServers": {"web": {"type": "http", "url": "http://127.0.0.1:1/mcp"}}}`,
		filepath.Join(root, "codex", "unused"):                         "",
		filepath.Join(root, "backups", ".keep"):                        "",
		filepath.Join(e.claude, "plugins", "cache", "alpha", "README"): "",
	}
	for p, c := range files {
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(c), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	opts := inventory.Options{Home: home, AppData: filepath.Join(root, "appdata"), ClaudeDir: e.claude, CodexDir: filepath.Join(root, "codex")}
	e.cache = newInstalledCache(func() (*inventory.Inventory, error) {
		e.scans.Add(1)
		return inventory.Scan(opts)
	}, time.Now)
	e.cache.eng = inventory.NewEngine(inventory.EngineOptions{
		Scan:       opts,
		BackupRoot: filepath.Join(root, "backups"),
		LookPath:   func(string) (string, error) { return "", os.ErrNotExist },
		HealthTO:   2 * time.Second,
	})
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.GET("/installed", e.cache.handle)
	r.POST("/installed/actions/preview", e.cache.handlePreview)
	r.POST("/installed/actions/apply", e.cache.handleApply)
	r.GET("/installed/backups", e.cache.handleBackups)
	r.POST("/installed/backups/restore", e.cache.handleRestore)
	r.POST("/installed/health", e.cache.handleHealth)
	e.router = r
	return e
}

func (e *installedEnv) do(t *testing.T, method, path, remote, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.RemoteAddr = remote
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Forwarded-For", "127.0.0.1")
	req.Header.Set("X-Real-IP", "127.0.0.1")
	rec := httptest.NewRecorder()
	e.router.ServeHTTP(rec, req)
	return rec
}

const (
	localAddr  = "127.0.0.1:40000"
	remoteAddr = "100.64.1.2:40000"
)

func TestInstalledWriteRoutesAreLocalOnly(t *testing.T) {
	e := newInstalledEnv(t)
	for _, path := range []string{"/installed/actions/preview", "/installed/actions/apply", "/installed/backups/restore", "/installed/health"} {
		rec := e.do(t, http.MethodPost, path, remoteAddr, `{}`)
		if rec.Code != http.StatusForbidden || rec.Body.String() != `{"error":"local_only"}` {
			t.Errorf("%s from remote: %d %s", path, rec.Code, rec.Body.String())
		}
	}
	if rec := e.do(t, http.MethodGet, "/installed/backups", remoteAddr, ""); rec.Code != http.StatusOK || rec.Body.String() != `{"backups":[]}` {
		t.Errorf("backups from remote: %d %s", rec.Code, rec.Body.String())
	}
}

type installedBody struct {
	CanWrite bool                        `json:"can_write"`
	Health   map[string]inventory.Health `json:"health"`
	Nodes    []struct {
		ID      string             `json:"id"`
		Actions []inventory.Action `json:"actions"`
	} `json:"nodes"`
}

func decodeInstalled(t *testing.T, rec *httptest.ResponseRecorder) installedBody {
	t.Helper()
	var b installedBody
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d %s", rec.Code, rec.Body.String())
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &b); err != nil {
		t.Fatalf("decode %v: %s", err, rec.Body.String())
	}
	return b
}

func actionFor(b installedBody, node, op, scope string) *inventory.Action {
	for _, n := range b.Nodes {
		if n.ID != node {
			continue
		}
		for _, a := range n.Actions {
			for _, s := range a.Scopes {
				if a.Op == op && s == scope {
					return &a
				}
			}
		}
	}
	return nil
}

func TestInstalledCanWriteIsPerRequest(t *testing.T) {
	e := newInstalledEnv(t)
	local := decodeInstalled(t, e.do(t, http.MethodGet, "/installed", localAddr, ""))
	remote := decodeInstalled(t, e.do(t, http.MethodGet, "/installed", remoteAddr, ""))
	if !local.CanWrite || remote.CanWrite || e.scans.Load() != 1 {
		t.Errorf("can_write local=%v remote=%v scans=%d", local.CanWrite, remote.CanWrite, e.scans.Load())
	}
	if local.Health == nil || len(local.Health) != 0 {
		t.Errorf("health %v", local.Health)
	}
	if a := actionFor(local, "pl:alpha@mk", "update", "claude_code"); a == nil || a.Available || a.Reason != "no_cli" {
		t.Errorf("update action %+v", a)
	}
}

func TestInstalledPreviewApplyRestoreFlow(t *testing.T) {
	e := newInstalledEnv(t)
	before := decodeInstalled(t, e.do(t, http.MethodGet, "/installed", localAddr, ""))
	if a := actionFor(before, "pl:alpha@mk", "disable", "t3"); a == nil || !a.Available {
		t.Fatalf("disable/t3 %+v", a)
	}

	rec := e.do(t, http.MethodPost, "/installed/actions/preview", localAddr, `{"node_id":"nope","op":"disable","scope":"t3"}`)
	if rec.Code != http.StatusBadRequest || rec.Body.String() != `{"error":"unknown_node"}` {
		t.Errorf("unknown node: %d %s", rec.Code, rec.Body.String())
	}
	rec = e.do(t, http.MethodPost, "/installed/actions/preview", localAddr, `{"node_id":"pl:alpha@mk","op":"enable","scope":"claude_code"}`)
	if rec.Code != http.StatusConflict || rec.Body.String() != `{"error":"not_available","reason":"already_enabled"}` {
		t.Errorf("not available: %d %s", rec.Code, rec.Body.String())
	}

	rec = e.do(t, http.MethodPost, "/installed/actions/preview", localAddr, `{"node_id":"pl:alpha@mk","op":"disable","scope":"t3"}`)
	var plan struct {
		PlanID string `json:"plan_id"`
		Kind   string `json:"kind"`
		Files  []struct {
			Path, Diff   string
			SHA256Before string `json:"sha256_before"`
		} `json:"files"`
		Restart  []string `json:"restart"`
		Warnings []string `json:"warnings"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &plan); err != nil || rec.Code != http.StatusOK {
		t.Fatalf("preview %d %s", rec.Code, rec.Body.String())
	}
	if plan.Kind != "edit" || len(plan.Files) != 1 || !strings.Contains(plan.Files[0].Diff, `+    "alpha@mk": false`) || plan.Warnings == nil {
		t.Fatalf("plan %s", rec.Body.String())
	}

	rec = e.do(t, http.MethodPost, "/installed/actions/apply", localAddr, `{"plan_id":"`+plan.PlanID+`"}`)
	var applied struct {
		OK       bool     `json:"ok"`
		BackupID string   `json:"backup_id"`
		Changed  []string `json:"changed"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &applied); err != nil || rec.Code != http.StatusOK || !applied.OK || applied.BackupID == "" {
		t.Fatalf("apply %d %s", rec.Code, rec.Body.String())
	}
	// The cache was dropped: the next GET rescans and shows the new state.
	after := decodeInstalled(t, e.do(t, http.MethodGet, "/installed", localAddr, ""))
	if e.scans.Load() != 2 {
		t.Errorf("scans after apply %d", e.scans.Load())
	}
	if a := actionFor(after, "pl:alpha@mk", "disable", "t3"); a == nil || a.Available || a.Reason != "already_disabled" {
		t.Errorf("after apply disable/t3 %+v", a)
	}

	rec = e.do(t, http.MethodGet, "/installed/backups", remoteAddr, "")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), applied.BackupID) {
		t.Errorf("backups %s", rec.Body.String())
	}
	rec = e.do(t, http.MethodPost, "/installed/backups/restore", localAddr, `{"id":"`+applied.BackupID+`"}`)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"ok":true`) {
		t.Fatalf("restore %d %s", rec.Code, rec.Body.String())
	}
	if got, _ := os.ReadFile(filepath.Join(e.claude, "t3-claude-overrides.json")); string(got) != "{\n  \"enabledPlugins\": {}\n}\n" {
		t.Errorf("restored content %q", got)
	}
	restored := decodeInstalled(t, e.do(t, http.MethodGet, "/installed", localAddr, ""))
	if a := actionFor(restored, "pl:alpha@mk", "disable", "t3"); a == nil || !a.Available {
		t.Errorf("after restore disable/t3 %+v", a)
	}
	if rec = e.do(t, http.MethodPost, "/installed/backups/restore", localAddr, `{"id":"missing"}`); rec.Code != http.StatusNotFound {
		t.Errorf("restore missing: %d", rec.Code)
	}
}

func TestInstalledHealthRouteStoresResults(t *testing.T) {
	e := newInstalledEnv(t)
	rec := e.do(t, http.MethodPost, "/installed/health", localAddr, `{"node_ids":["mcp:user:web"]}`)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"mcp:user:web":{"status":"failed"`) || !strings.Contains(rec.Body.String(), `"error_code":"unreachable"`) {
		t.Fatalf("health %d %s", rec.Code, rec.Body.String())
	}
	got := decodeInstalled(t, e.do(t, http.MethodGet, "/installed", remoteAddr, ""))
	if got.Health["mcp:user:web"].Status != "failed" {
		t.Errorf("health not in GET: %v", got.Health)
	}
	// Empty body checks every MCP node.
	if rec = e.do(t, http.MethodPost, "/installed/health", localAddr, ""); rec.Code != http.StatusOK {
		t.Errorf("empty body: %d %s", rec.Code, rec.Body.String())
	}
}
