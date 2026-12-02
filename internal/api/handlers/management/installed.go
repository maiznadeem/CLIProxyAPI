package management

import (
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/inventory"
	log "github.com/sirupsen/logrus"
	"golang.org/x/sync/singleflight"
)

const installedCacheTTL = 60 * time.Second

// installedCache serves the installed-tooling inventory. Scans walk the disk,
// so the encoded result is kept for a minute and concurrent callers share one
// scan.
type installedCache struct {
	scan func() (*inventory.Inventory, error)
	now  func() time.Time

	mu   sync.Mutex
	body []byte
	at   time.Time
	sf   singleflight.Group
}

func newInstalledCache(scan func() (*inventory.Inventory, error), now func() time.Time) *installedCache {
	return &installedCache{scan: scan, now: now}
}

// installedAuthDir is set from the handler's config on each request so the scan
// can name claude.ai sync accounts from this proxy's own Claude credentials.
var installedAuthDir atomic.Value

var defaultInstalledCache = newInstalledCache(func() (*inventory.Inventory, error) {
	o := inventory.DefaultOptions()
	if dir, ok := installedAuthDir.Load().(string); ok {
		o.ProxyAuthDir = dir
	}
	return inventory.Scan(o)
}, time.Now)

func (c *installedCache) cached() ([]byte, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.body != nil && c.now().Sub(c.at) < installedCacheTTL {
		return c.body, true
	}
	return nil, false
}

func (c *installedCache) get(refresh bool) ([]byte, error) {
	if !refresh {
		if b, ok := c.cached(); ok {
			return b, nil
		}
	}
	v, err, _ := c.sf.Do("scan", func() (any, error) {
		inv, err := c.scan()
		if err != nil {
			return nil, err
		}
		b, err := json.Marshal(inv)
		if err != nil {
			return nil, err
		}
		c.mu.Lock()
		c.body, c.at = b, c.now()
		c.mu.Unlock()
		return b, nil
	})
	if err != nil {
		return nil, err
	}
	return v.([]byte), nil
}

func (c *installedCache) handle(ctx *gin.Context) {
	refresh := ctx.Query("refresh") == "1"
	body, err := c.get(refresh)
	if err != nil {
		log.Errorf("installed inventory scan failed: %v", err)
		ctx.JSON(http.StatusInternalServerError, gin.H{"error": "inventory scan failed"})
		return
	}
	ctx.Header("Cache-Control", "no-store")
	ctx.Data(http.StatusOK, "application/json; charset=utf-8", body)
}

// GetInstalled reports the agent tooling installed on this machine (Claude
// Code plugins, skills, MCP servers and so on) as a read-only graph. Secret
// values are never included. `?refresh=1` bypasses the 60 s cache.
func (h *Handler) GetInstalled(c *gin.Context) {
	if h != nil && h.cfg != nil {
		installedAuthDir.Store(h.cfg.AuthDir)
	}
	defaultInstalledCache.handle(c)
}
