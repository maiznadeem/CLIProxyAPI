package management

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/inventory"
)

type installedClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *installedClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *installedClock) advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

func installedTestRouter(cache *installedCache) *gin.Engine {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.GET("/v8/management/installed", cache.handle)
	return r
}

func installedGET(t *testing.T, r http.Handler, query string) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v8/management/installed"+query, nil))
	return rec
}

func TestInstalledHandlerShapeCacheAndRefresh(t *testing.T) {
	var calls atomic.Int32
	clock := &installedClock{t: time.Unix(1_700_000_000, 0)}
	cache := newInstalledCache(func() (*inventory.Inventory, error) {
		n := calls.Add(1)
		return &inventory.Inventory{
			GeneratedAt: "scan-" + string(rune('0'+n)),
			Apps:        []inventory.App{{ID: "claude_code", Installed: true, ConfigPath: "/c"}},
			Nodes: []*inventory.Node{{
				ID: "pl:a@m", Type: "plugin", Name: "a",
				Loads: map[string]string{"claude_code": "on"}, Reasons: map[string]string{}, Facts: map[string]any{"version": "1"}, Flags: []inventory.Flag{},
			}},
			Edges: [][2]string{{"mk:m", "pl:a@m"}},
		}, nil
	}, clock.now)
	r := installedTestRouter(cache)

	rec := installedGET(t, r, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/json; charset=utf-8" {
		t.Errorf("content type %q", ct)
	}
	var got struct {
		GeneratedAt string `json:"generated_at"`
		Apps        []struct {
			ID        string `json:"id"`
			Installed bool   `json:"installed"`
		} `json:"apps"`
		Nodes []struct {
			ID    string            `json:"id"`
			Type  string            `json:"type"`
			Loads map[string]string `json:"loads"`
			Facts map[string]any    `json:"facts"`
		} `json:"nodes"`
		Edges [][2]string `json:"edges"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if got.GeneratedAt != "scan-1" || len(got.Apps) != 1 || !got.Apps[0].Installed || len(got.Nodes) != 1 || got.Nodes[0].Loads["claude_code"] != "on" || len(got.Edges) != 1 {
		t.Errorf("unexpected body: %s", rec.Body.String())
	}

	// Served from cache within the TTL.
	clock.advance(59 * time.Second)
	if body := installedGET(t, r, "").Body.String(); body != rec.Body.String() || calls.Load() != 1 {
		t.Errorf("cache miss inside TTL: calls=%d", calls.Load())
	}
	// ?refresh=1 forces a scan and replaces the cache.
	refreshed := installedGET(t, r, "?refresh=1")
	if calls.Load() != 2 || refreshed.Body.String() == rec.Body.String() {
		t.Errorf("refresh did not rescan: calls=%d", calls.Load())
	}
	if body := installedGET(t, r, "").Body.String(); body != refreshed.Body.String() || calls.Load() != 2 {
		t.Errorf("cache not updated by refresh: calls=%d", calls.Load())
	}
	// Expires after 60 s.
	clock.advance(61 * time.Second)
	installedGET(t, r, "")
	if calls.Load() != 3 {
		t.Errorf("expired cache not rescanned: calls=%d", calls.Load())
	}
}

func TestInstalledHandlerSharesOneScanAcrossConcurrentRequests(t *testing.T) {
	var calls atomic.Int32
	started, release := make(chan struct{}), make(chan struct{})
	cache := newInstalledCache(func() (*inventory.Inventory, error) {
		if calls.Add(1) == 1 {
			close(started)
		}
		<-release
		return &inventory.Inventory{Apps: []inventory.App{}, Nodes: []*inventory.Node{}, Edges: [][2]string{}}, nil
	}, time.Now)
	r := installedTestRouter(cache)

	const n = 8
	codes := make(chan int, n)
	var wg sync.WaitGroup
	for range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			codes <- installedGET(t, r, "").Code
		}()
	}
	<-started
	close(release)
	wg.Wait()
	close(codes)
	for code := range codes {
		if code != http.StatusOK {
			t.Errorf("status %d", code)
		}
	}
	if calls.Load() != 1 {
		t.Errorf("scan ran %d times for %d concurrent requests, want 1", calls.Load(), n)
	}
}

func TestInstalledHandlerScanErrorIsNotCached(t *testing.T) {
	var calls atomic.Int32
	cache := newInstalledCache(func() (*inventory.Inventory, error) {
		if calls.Add(1) == 1 {
			return nil, errors.New("boom /secret/path")
		}
		return &inventory.Inventory{Apps: []inventory.App{}, Nodes: []*inventory.Node{}, Edges: [][2]string{}}, nil
	}, time.Now)
	r := installedTestRouter(cache)

	rec := installedGET(t, r, "")
	if rec.Code != http.StatusInternalServerError || rec.Body.String() != `{"error":"inventory scan failed"}` {
		t.Errorf("error response: %d %s", rec.Code, rec.Body.String())
	}
	if rec = installedGET(t, r, ""); rec.Code != http.StatusOK || calls.Load() != 2 {
		t.Errorf("retry: %d calls=%d", rec.Code, calls.Load())
	}
}
