package inventory

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/MoeForge/moego/json"
)

// Health statuses.
const (
	HealthOK           = "ok"
	HealthAuthRequired = "auth_required"
	HealthFailed       = "failed"
	HealthTimeout      = "timeout"
	HealthUnsupported  = "unsupported"
)

// Health is the result of one MCP server check. It never carries env values
// or server output; failures are codes.
type Health struct {
	Status    string `json:"status"`
	Ms        int64  `json:"ms"`
	Tools     *int   `json:"tools,omitempty"`
	ErrorCode string `json:"error_code,omitempty"`
	CheckedAt string `json:"checked_at"`
}

const initializeReq = `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"cli-proxy-api-health","version":"1.0.0"}}}`

// HealthResults returns a copy of the stored results.
func (e *Engine) HealthResults() map[string]Health {
	e.hmu.Lock()
	defer e.hmu.Unlock()
	out := make(map[string]Health, len(e.health))
	for k, v := range e.health {
		out[k] = v
	}
	return out
}

// CheckHealth checks the MCP nodes named in ids (every MCP node when empty),
// four at a time, and stores the results. Unknown or non-MCP ids are skipped.
func (e *Engine) CheckHealth(ctx context.Context, inv *Inventory, ids []string) map[string]Health {
	var targets []*Node
	if len(ids) == 0 {
		for _, n := range inv.Nodes {
			if n.Type == TypeMCP {
				targets = append(targets, n)
			}
		}
	} else {
		seen := map[string]bool{}
		for _, id := range ids {
			if n := findNode(inv, id); n != nil && n.Type == TypeMCP && !seen[id] {
				seen[id] = true
				targets = append(targets, n)
			}
		}
	}
	out := make(map[string]Health, len(targets))
	var mu sync.Mutex
	var wg sync.WaitGroup
	sem := make(chan struct{}, e.o.HealthWorkers)
	for _, n := range targets {
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			h := e.checkOne(ctx, n)
			mu.Lock()
			out[n.ID] = h
			mu.Unlock()
		}()
	}
	wg.Wait()
	e.hmu.Lock()
	for k, v := range out {
		e.health[k] = v
	}
	e.hmu.Unlock()
	return out
}

func (e *Engine) checkOne(ctx context.Context, n *Node) Health {
	start := e.o.Now()
	ctx, cancel := context.WithTimeout(ctx, e.o.HealthTO)
	defer cancel()
	h := Health{Status: HealthUnsupported, ErrorCode: "no_config"}
	if m := n.meta; m != nil && m.server != nil {
		raw := serverFromMap(m.server)
		transport := asStr(n.Facts["transport"])
		switch {
		case m.envUnread:
			h = Health{Status: HealthUnsupported, ErrorCode: "env_not_read"}
		case raw.URL != "" && (transport == "http" || transport == "sse"):
			h = e.checkHTTP(ctx, raw.URL)
		case raw.Command != "" && transport == "stdio":
			h = e.checkStdio(ctx, m, raw)
		}
	}
	h.Ms = e.o.Now().Sub(start).Milliseconds()
	h.CheckedAt = e.o.Now().UTC().Format(time.RFC3339)
	return h
}

// checkHTTP posts initialize with no credentials: userinfo, query, fragment
// and configured headers are all left out.
func (e *Engine) checkHTTP(ctx context.Context, raw string) Health {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return Health{Status: HealthUnsupported, ErrorCode: "bad_url"}
	}
	u.User, u.RawQuery, u.Fragment, u.RawFragment = nil, "", "", ""
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u.String(), strings.NewReader(initializeReq))
	if err != nil {
		return Health{Status: HealthFailed, ErrorCode: "bad_url"}
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("MCP-Protocol-Version", "2025-06-18")
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Do(req)
	if err != nil {
		if isTimeout(ctx, err) {
			return Health{Status: HealthTimeout}
		}
		return Health{Status: HealthFailed, ErrorCode: "unreachable"}
	}
	defer func() { _ = resp.Body.Close() }()
	switch {
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		return Health{Status: HealthAuthRequired}
	case resp.StatusCode < 200 || resp.StatusCode > 299:
		return Health{Status: HealthFailed, ErrorCode: fmt.Sprintf("http_%d", resp.StatusCode)}
	}
	// The answer is JSON or an SSE stream; read lines until a JSON-RPC result.
	sc := bufio.NewScanner(io.LimitReader(resp.Body, 1<<20))
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	for sc.Scan() {
		line := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(sc.Text()), "data:"))
		if msg, ok := parseRPC(line); ok && msg.ID == "1" {
			if msg.Result != nil {
				return Health{Status: HealthOK}
			}
			return Health{Status: HealthFailed, ErrorCode: "init_error"}
		}
	}
	if isTimeout(ctx, sc.Err()) {
		return Health{Status: HealthTimeout}
	}
	return Health{Status: HealthFailed, ErrorCode: "no_result"}
}

func isTimeout(ctx context.Context, err error) bool {
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return true
	}
	var ne net.Error
	return err != nil && errors.As(err, &ne) && ne.Timeout()
}

type rpcMsg struct {
	ID     string
	Result map[string]any
	Error  any
}

func parseRPC(line string) (rpcMsg, bool) {
	if !strings.HasPrefix(line, "{") {
		return rpcMsg{}, false
	}
	var m map[string]any
	if json.Unmarshal([]byte(line), &m) != nil {
		return rpcMsg{}, false
	}
	id := ""
	switch v := m["id"].(type) {
	case float64:
		id = fmt.Sprintf("%d", int64(v))
	case string:
		id = v
	}
	res, _ := m["result"].(map[string]any)
	if res == nil {
		if _, ok := m["result"]; ok {
			res = map[string]any{}
		}
	}
	return rpcMsg{ID: id, Result: res, Error: m["error"]}, true
}

// expandVars resolves ${CLAUDE_PLUGIN_ROOT}, ${VAR} and ${VAR:-default}.
func expandVars(s, pluginRoot string) string {
	return os.Expand(s, func(k string) string {
		name, def, hasDef := strings.Cut(k, ":-")
		if name == "CLAUDE_PLUGIN_ROOT" && pluginRoot != "" {
			return pluginRoot
		}
		if v, ok := os.LookupEnv(name); ok && v != "" {
			return v
		}
		if hasDef {
			return def
		}
		return ""
	})
}

// checkStdio spawns the server with its configured env over the process env,
// sends initialize, then initialized and tools/list, and kills the whole
// process tree afterwards. stderr is discarded.
func (e *Engine) checkStdio(ctx context.Context, m *nodeMeta, raw rawServer) Health {
	command, args := expandVars(raw.Command, m.pluginRoot), make([]string, 0, len(raw.Args))
	for _, a := range raw.Args {
		args = append(args, expandVars(a, m.pluginRoot))
	}
	if len(args) == 0 && !isFile(command) {
		if f := strings.Fields(command); len(f) > 1 {
			command, args = f[0], f[1:]
		}
	}
	env := os.Environ()
	for _, key := range []string{"env", "environment"} {
		vars := asMap(m.server[key])
		for _, k := range sortedKeys(vars) {
			env = append(env, k+"="+expandVars(fmt.Sprint(vars[k]), m.pluginRoot))
		}
	}
	bin, err := exec.LookPath(command)
	if err != nil {
		return Health{Status: HealthFailed, ErrorCode: "not_found"}
	}
	cmd := exec.Command(bin, args...)
	cmd.Env = env
	if m.pluginRoot != "" {
		cmd.Dir = m.pluginRoot
	}
	cmd.Stderr = io.Discard
	cmd.WaitDelay = 2 * time.Second
	hideWindow(cmd)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return Health{Status: HealthFailed, ErrorCode: "spawn_failed"}
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return Health{Status: HealthFailed, ErrorCode: "spawn_failed"}
	}
	if err := cmd.Start(); err != nil {
		return Health{Status: HealthFailed, ErrorCode: "spawn_failed"}
	}
	// The reader owns stdout until EOF; Wait runs only after it, so output
	// written just before exit is not lost.
	stop, waited := make(chan struct{}), make(chan struct{})
	msgs := make(chan rpcMsg, 8)
	go func() {
		defer close(waited)
		sc := bufio.NewScanner(stdout)
		sc.Buffer(make([]byte, 64<<10), 8<<20)
		for sc.Scan() {
			msg, ok := parseRPC(strings.TrimSpace(sc.Text()))
			if !ok || msg.ID == "" {
				continue
			}
			select {
			case msgs <- msg:
			case <-stop:
			}
		}
		close(msgs)
		_, _ = io.Copy(io.Discard, stdout)
		_ = cmd.Wait()
	}()
	defer func() {
		close(stop)
		_ = stdin.Close()
		e.o.KillTree(cmd.Process.Pid)
		<-waited
	}()

	send := func(s string) bool {
		_, err := io.WriteString(stdin, s+"\n")
		return err == nil
	}
	if !send(initializeReq) {
		return Health{Status: HealthFailed, ErrorCode: "exited"}
	}
	return e.awaitStdio(ctx, msgs, send)
}

func (e *Engine) awaitStdio(ctx context.Context, msgs <-chan rpcMsg, send func(string) bool) Health {
	h := Health{}
	for {
		select {
		case <-ctx.Done():
			if h.Status == HealthOK {
				return h // tools/list did not answer in time
			}
			return Health{Status: HealthTimeout}
		case msg, ok := <-msgs:
			if !ok {
				if h.Status == HealthOK {
					return h
				}
				return Health{Status: HealthFailed, ErrorCode: "exited"}
			}
			switch msg.ID {
			case "1":
				if msg.Result == nil {
					return Health{Status: HealthFailed, ErrorCode: "init_error"}
				}
				h.Status = HealthOK
				send(`{"jsonrpc":"2.0","method":"notifications/initialized"}`)
				if !send(`{"jsonrpc":"2.0","id":2,"method":"tools/list","params":{}}`) {
					return h
				}
			case "2":
				if tools, ok := msg.Result["tools"].([]any); ok {
					n := len(tools)
					h.Tools = &n
				}
				return h
			}
		}
	}
}
