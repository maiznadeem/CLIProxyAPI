package management

import (
	"bytes"
	"net"
	"net/http"
	"strings"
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
// so the result is kept for a minute and concurrent callers share one scan.
// The cached body never holds per-request fields; can_write and health are
// spliced in on every response.
type installedCache struct {
	scan func() (*inventory.Inventory, error)
	now  func() time.Time
	eng  *inventory.Engine

	mu   sync.Mutex
	inv  *inventory.Inventory
	body []byte
	at   time.Time
	gen  uint64
	sf   singleflight.Group
}

func newInstalledCache(scan func() (*inventory.Inventory, error), now func() time.Time) *installedCache {
	return &installedCache{scan: scan, now: now}
}

// installedAuthDir is set from the handler's config on each request so the scan
// can name claude.ai sync accounts from this proxy's own Claude credentials.
var installedAuthDir atomic.Value

var (
	defaultInstalledOnce  sync.Once
	defaultInstalledCache *installedCache
)

func installedDefault() *installedCache {
	defaultInstalledOnce.Do(func() {
		eng := inventory.NewEngine(inventory.DefaultEngineOptions())
		defaultInstalledCache = newInstalledCache(func() (*inventory.Inventory, error) {
			o := inventory.DefaultOptions()
			if dir, ok := installedAuthDir.Load().(string); ok {
				o.ProxyAuthDir = dir
			}
			return inventory.Scan(o)
		}, time.Now)
		defaultInstalledCache.eng = eng
	})
	return defaultInstalledCache
}

func (c *installedCache) cached() (*inventory.Inventory, []byte, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.body != nil && c.now().Sub(c.at) < installedCacheTTL {
		return c.inv, c.body, true
	}
	return nil, nil, false
}

type installedSnap struct {
	inv  *inventory.Inventory
	body []byte
}

func (c *installedCache) get(refresh bool) (*inventory.Inventory, []byte, error) {
	if !refresh {
		if inv, b, ok := c.cached(); ok {
			return inv, b, nil
		}
	}
	v, err, _ := c.sf.Do("scan", func() (any, error) {
		c.mu.Lock()
		gen := c.gen
		c.mu.Unlock()
		inv, err := c.scan()
		if err != nil {
			return nil, err
		}
		if c.eng != nil {
			c.eng.Annotate(inv)
		}
		b, err := json.Marshal(inv)
		if err != nil {
			return nil, err
		}
		c.mu.Lock()
		if c.gen == gen { // not invalidated while scanning
			c.inv, c.body, c.at = inv, b, c.now()
		}
		c.mu.Unlock()
		return installedSnap{inv, b}, nil
	})
	if err != nil {
		return nil, nil, err
	}
	s := v.(installedSnap)
	return s.inv, s.body, nil
}

// invalidate drops the cached scan so the next request rescans.
func (c *installedCache) invalidate() {
	c.mu.Lock()
	c.inv, c.body, c.gen = nil, nil, c.gen+1
	c.mu.Unlock()
	c.sf.Forget("scan")
}

// isLocalRequest reports whether the TCP peer is a loopback address.
// Forwarding headers are ignored on purpose.
func isLocalRequest(r *http.Request) bool {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	ip := net.ParseIP(strings.Trim(host, "[]"))
	return ip != nil && ip.IsLoopback()
}

func requireLocal(c *gin.Context) bool {
	if isLocalRequest(c.Request) {
		return true
	}
	c.JSON(http.StatusForbidden, gin.H{"error": "local_only"})
	return false
}

func (c *installedCache) handle(ctx *gin.Context) {
	refresh := ctx.Query("refresh") == "1"
	_, body, err := c.get(refresh)
	if err != nil {
		log.Errorf("installed inventory scan failed: %v", err)
		ctx.JSON(http.StatusInternalServerError, gin.H{"error": "inventory scan failed"})
		return
	}
	health := map[string]inventory.Health{}
	if c.eng != nil {
		health = c.eng.HealthResults()
	}
	extra, err := json.Marshal(struct {
		CanWrite bool                        `json:"can_write"`
		Health   map[string]inventory.Health `json:"health"`
	}{isLocalRequest(ctx.Request), health})
	if err != nil || len(body) < 2 || body[0] != '{' {
		ctx.JSON(http.StatusInternalServerError, gin.H{"error": "inventory scan failed"})
		return
	}
	var out bytes.Buffer
	out.Grow(len(body) + len(extra))
	out.Write(extra[:len(extra)-1])
	if len(body) > 2 {
		out.WriteByte(',')
	}
	out.Write(body[1:])
	ctx.Header("Cache-Control", "no-store")
	ctx.Data(http.StatusOK, "application/json; charset=utf-8", out.Bytes())
}

func writeActionError(ctx *gin.Context, e *inventory.ActionError) {
	body := gin.H{"error": e.Code}
	if e.Reason != "" {
		body["reason"] = e.Reason
	}
	ctx.JSON(e.Status, body)
}

func (c *installedCache) handlePreview(ctx *gin.Context) {
	if !requireLocal(ctx) {
		return
	}
	var req struct {
		NodeID string `json:"node_id"`
		Op     string `json:"op"`
		Scope  string `json:"scope"`
	}
	if err := ctx.ShouldBindJSON(&req); err != nil {
		ctx.JSON(http.StatusBadRequest, gin.H{"error": "bad_request"})
		return
	}
	inv, _, err := c.get(false)
	if err != nil {
		ctx.JSON(http.StatusInternalServerError, gin.H{"error": "inventory scan failed"})
		return
	}
	plan, aerr := c.eng.Preview(inv, req.NodeID, req.Op, req.Scope)
	if aerr != nil {
		writeActionError(ctx, aerr)
		return
	}
	ctx.JSON(http.StatusOK, plan)
}

func (c *installedCache) handleApply(ctx *gin.Context) {
	if !requireLocal(ctx) {
		return
	}
	var req struct {
		PlanID string `json:"plan_id"`
	}
	if err := ctx.ShouldBindJSON(&req); err != nil {
		ctx.JSON(http.StatusBadRequest, gin.H{"error": "bad_request"})
		return
	}
	res, aerr := c.eng.Apply(ctx.Request.Context(), req.PlanID)
	if aerr != nil {
		writeActionError(ctx, aerr)
		return
	}
	c.invalidate()
	ctx.JSON(http.StatusOK, res)
}

func (c *installedCache) handleBackups(ctx *gin.Context) {
	ctx.Header("Cache-Control", "no-store")
	ctx.JSON(http.StatusOK, gin.H{"backups": c.eng.Backups()})
}

func (c *installedCache) handleRestore(ctx *gin.Context) {
	if !requireLocal(ctx) {
		return
	}
	var req struct {
		ID string `json:"id"`
	}
	if err := ctx.ShouldBindJSON(&req); err != nil {
		ctx.JSON(http.StatusBadRequest, gin.H{"error": "bad_request"})
		return
	}
	res, aerr := c.eng.Restore(req.ID)
	if aerr != nil {
		writeActionError(ctx, aerr)
		return
	}
	c.invalidate()
	ctx.JSON(http.StatusOK, res)
}

func (c *installedCache) handleHealth(ctx *gin.Context) {
	if !requireLocal(ctx) {
		return
	}
	var req struct {
		NodeIDs []string `json:"node_ids"`
	}
	if ctx.Request.ContentLength != 0 {
		if err := ctx.ShouldBindJSON(&req); err != nil {
			ctx.JSON(http.StatusBadRequest, gin.H{"error": "bad_request"})
			return
		}
	}
	inv, _, err := c.get(false)
	if err != nil {
		ctx.JSON(http.StatusInternalServerError, gin.H{"error": "inventory scan failed"})
		return
	}
	ctx.JSON(http.StatusOK, gin.H{"health": c.eng.CheckHealth(ctx.Request.Context(), inv, req.NodeIDs)})
}

func (h *Handler) installed() *installedCache {
	if h != nil && h.cfg != nil {
		installedAuthDir.Store(h.cfg.AuthDir)
	}
	return installedDefault()
}

// GetInstalled reports the agent tooling installed on this machine (Claude
// Code plugins, skills, MCP servers and so on) as a graph with the actions
// each node supports. Secret values are never included. `?refresh=1`
// bypasses the 60 s cache.
func (h *Handler) GetInstalled(c *gin.Context) { h.installed().handle(c) }

// PreviewInstalledAction builds a change plan (local requests only).
func (h *Handler) PreviewInstalledAction(c *gin.Context) { h.installed().handlePreview(c) }

// ApplyInstalledAction applies a previewed plan after backing up its files
// (local requests only).
func (h *Handler) ApplyInstalledAction(c *gin.Context) { h.installed().handleApply(c) }

// ListInstalledBackups lists the backups taken by apply and restore.
func (h *Handler) ListInstalledBackups(c *gin.Context) { h.installed().handleBackups(c) }

// RestoreInstalledBackup puts a backup's files back (local requests only).
func (h *Handler) RestoreInstalledBackup(c *gin.Context) { h.installed().handleRestore(c) }

// CheckInstalledHealth probes MCP servers (local requests only).
func (h *Handler) CheckInstalledHealth(c *gin.Context) { h.installed().handleHealth(c) }
