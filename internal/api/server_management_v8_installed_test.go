package api

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/MoeForge/moego/json"
	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/api/handlers/management"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
)

func TestManagementV8InstalledRouteAuthAndReadOnly(t *testing.T) {
	gin.SetMode(gin.TestMode)
	// Point the default scanner at an empty machine so the test never reads the real one.
	empty := t.TempDir()
	t.Setenv("HOME", empty)
	t.Setenv("USERPROFILE", empty)
	t.Setenv("APPDATA", empty)
	t.Setenv("CLAUDE_CONFIG_DIR", filepath.Join(empty, "claude"))
	t.Setenv("CODEX_HOME", filepath.Join(empty, "codex"))

	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte("port: 8317\nremote-management: {secret-key: test-password}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	h := management.NewHandler(cfg, path, nil)
	h.SetLocalPassword("test-password")
	s := &Server{cfg: cfg, engine: gin.New(), mgmt: h}
	s.managementRoutesEnabled.Store(true)
	s.registerManagementRoutes()

	do := func(method, key string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, "/v8/management/installed?refresh=1", nil)
		req.RemoteAddr = "127.0.0.1:1234"
		if key != "" {
			req.Header.Set("Authorization", "Bearer "+key)
		}
		rec := httptest.NewRecorder()
		s.engine.ServeHTTP(rec, req)
		return rec
	}

	if rec := do(http.MethodGet, ""); rec.Code != http.StatusUnauthorized {
		t.Errorf("without key: status %d, want 401", rec.Code)
	}
	rec := do(http.MethodGet, "test-password")
	if rec.Code != http.StatusOK {
		t.Fatalf("with key: status %d: %s", rec.Code, rec.Body.String())
	}
	var body struct {
		Apps  []map[string]any `json:"apps"`
		Nodes []any            `json:"nodes"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || len(body.Apps) != 8 || len(body.Nodes) != 0 {
		t.Errorf("unexpected body (err=%v): %s", err, rec.Body.String())
	}
	for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete} {
		if rec := do(method, "test-password"); rec.Code != http.StatusNotFound {
			t.Errorf("%s: status %d, want 404 (read-only route)", method, rec.Code)
		}
	}
}
