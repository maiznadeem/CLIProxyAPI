package inventory

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"
)

const fakeMCPEnv = "INVENTORY_FAKE_MCP"

// TestMain lets the test binary act as a fake stdio MCP server when started
// with INVENTORY_FAKE_MCP set.
func TestMain(m *testing.M) {
	if mode := os.Getenv(fakeMCPEnv); mode != "" {
		fakeMCPServer(mode)
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func fakeMCPServer(mode string) {
	if pidFile := os.Getenv("FAKE_PID_FILE"); pidFile != "" {
		f, _ := os.OpenFile(pidFile, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
		_, _ = fmt.Fprintln(f, os.Getpid())
		_ = f.Close()
	}
	switch mode {
	case "exit":
		os.Exit(3)
	case "sleep":
		time.Sleep(time.Minute)
		return
	case "hang":
		// Start a grandchild so the test can check the whole tree is killed.
		child := exec.Command(os.Args[0])
		child.Env = append(os.Environ(), fakeMCPEnv+"=sleep")
		_ = child.Start()
		time.Sleep(time.Minute)
		return
	}
	if os.Getenv("SECRET_ENV") != "s3cret" {
		os.Exit(4) // the configured env must reach the server
	}
	in := bufio.NewScanner(os.Stdin)
	for in.Scan() {
		line := in.Text()
		fmt.Fprintln(os.Stderr, "stderr noise SECRET_ENV=s3cret")
		switch {
		case strings.Contains(line, `"initialize"`):
			fmt.Println(`{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":"2025-06-18","capabilities":{},"serverInfo":{"name":"fake"}}}`)
		case strings.Contains(line, `"tools/list"`):
			fmt.Println(`{"jsonrpc":"2.0","id":2,"result":{"tools":[{"name":"a"},{"name":"b"},{"name":"c"}]}}`)
		}
	}
}

func healthEngine(t *testing.T) *Engine {
	return NewEngine(EngineOptions{BackupRoot: t.TempDir(), HealthTO: 3 * time.Second})
}

func mcpTestNode(id, transport string, server map[string]any) *Node {
	return &Node{ID: id, Type: TypeMCP, Facts: map[string]any{"transport": transport}, meta: &nodeMeta{kind: kindMCPOther, server: server}}
}

func TestHealthHTTP(t *testing.T) {
	var gotAuth []string
	mux := http.NewServeMux()
	mux.HandleFunc("/ok", func(w http.ResponseWriter, r *http.Request) {
		gotAuth = append(gotAuth, r.Header.Get("Authorization")+r.URL.RawQuery)
		body, _ := io.ReadAll(r.Body)
		if r.Method != http.MethodPost || !strings.Contains(string(body), `"initialize"`) {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "event: message\ndata: {\"jsonrpc\":\"2.0\",\"id\":1,\"result\":{\"capabilities\":{}}}\n\n")
	})
	mux.HandleFunc("/auth", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusUnauthorized) })
	mux.HandleFunc("/forbidden", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusForbidden) })
	mux.HandleFunc("/boom", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusInternalServerError) })
	mux.HandleFunc("/noresult", func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, `{"jsonrpc":"2.0"}`) })
	mux.HandleFunc("/slow", func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body) // lets the server notice the client hanging up
		select {
		case <-r.Context().Done():
		case <-time.After(10 * time.Second):
		}
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	closed := "http://" + ln.Addr().String() + "/mcp"
	_ = ln.Close()

	inv := &Inventory{Nodes: []*Node{
		mcpTestNode("ok", "http", map[string]any{"url": strings.Replace(srv.URL, "http://", "http://user:pw@", 1) + "/ok?token=SECRET", "headers": map[string]any{"Authorization": "Bearer SECRET"}}),
		mcpTestNode("auth", "http", map[string]any{"url": srv.URL + "/auth"}),
		mcpTestNode("forbidden", "sse", map[string]any{"url": srv.URL + "/forbidden"}),
		mcpTestNode("boom", "http", map[string]any{"url": srv.URL + "/boom"}),
		mcpTestNode("noresult", "http", map[string]any{"url": srv.URL + "/noresult"}),
		mcpTestNode("closed", "http", map[string]any{"url": closed}),
		mcpTestNode("slow", "http", map[string]any{"url": srv.URL + "/slow"}),
		mcpTestNode("noconf", "http", nil),
		{ID: "not-mcp", Type: TypePlugin},
	}}
	inv.Nodes[6].meta.server["x"] = 1
	eng := healthEngine(t)
	eng.o.HealthTO = time.Second
	got := eng.CheckHealth(context.Background(), inv, nil)
	want := map[string]Health{
		"ok":        {Status: HealthOK},
		"auth":      {Status: HealthAuthRequired},
		"forbidden": {Status: HealthAuthRequired},
		"boom":      {Status: HealthFailed, ErrorCode: "http_500"},
		"noresult":  {Status: HealthFailed, ErrorCode: "no_result"},
		"closed":    {Status: HealthFailed, ErrorCode: "unreachable"},
		"slow":      {Status: HealthTimeout},
		"noconf":    {Status: HealthUnsupported, ErrorCode: "no_config"},
	}
	if len(got) != len(want) {
		t.Errorf("got %d results: %v", len(got), got)
	}
	for id, w := range want {
		g := got[id]
		if g.Status != w.Status || g.ErrorCode != w.ErrorCode || g.CheckedAt == "" {
			t.Errorf("%s: got %+v want %+v", id, g, w)
		}
	}
	if len(gotAuth) != 1 || gotAuth[0] != "" {
		t.Errorf("credentials sent: %q", gotAuth)
	}
	if stored := eng.HealthResults(); len(stored) != len(want) || stored["ok"].Status != HealthOK {
		t.Errorf("results not stored: %v", stored)
	}
	// A targeted check only touches the named ids.
	if one := eng.CheckHealth(context.Background(), inv, []string{"auth", "not-mcp", "missing"}); len(one) != 1 {
		t.Errorf("targeted check: %v", one)
	}
}

func processAlive(pid int) bool {
	if runtime.GOOS == "windows" {
		out, _ := exec.Command("tasklist", "/FI", "PID eq "+strconv.Itoa(pid), "/NH").Output()
		return strings.Contains(string(out), " "+strconv.Itoa(pid)+" ")
	}
	return exec.Command("kill", "-0", strconv.Itoa(pid)).Run() == nil
}

func TestHealthStdio(t *testing.T) {
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	pidFile := filepath.Join(t.TempDir(), "pids")
	// Warm up: the first start of a fresh test binary can be slow while it is scanned.
	warm := exec.Command(self, "-test.run=^$")
	warm.Env = append(os.Environ(), fakeMCPEnv+"=exit")
	_ = warm.Run()
	stdio := func(id, mode string) *Node {
		return mcpTestNode(id, "stdio", map[string]any{
			"command": self,
			"args":    []any{"-test.run=^$"},
			"env":     map[string]any{fakeMCPEnv: mode, "SECRET_ENV": "s3cret", "FAKE_PID_FILE": pidFile},
		})
	}
	inv := &Inventory{Nodes: []*Node{
		stdio("ok", "ok"),
		stdio("exit", "exit"),
		stdio("hang", "hang"),
		mcpTestNode("missing", "stdio", map[string]any{"command": "definitely-not-a-real-binary-xyz"}),
		{ID: "codex", Type: TypeMCP, Facts: map[string]any{"transport": "stdio"}, meta: &nodeMeta{kind: kindMCPOther, envUnread: true, server: map[string]any{"command": self}}},
	}}
	eng := healthEngine(t)
	eng.o.HealthTO = 6 * time.Second
	start := time.Now()
	got := eng.CheckHealth(context.Background(), inv, nil)
	if took := time.Since(start); took > 20*time.Second {
		t.Errorf("health took %v", took)
	}
	if g := got["ok"]; g.Status != HealthOK || g.Tools == nil || *g.Tools != 3 || g.ErrorCode != "" {
		t.Errorf("ok: %+v", g)
	}
	if g := got["exit"]; g.Status != HealthFailed || g.ErrorCode != "exited" {
		t.Errorf("exit: %+v", g)
	}
	if g := got["hang"]; g.Status != HealthTimeout {
		t.Errorf("hang: %+v", g)
	}
	if g := got["missing"]; g.Status != HealthFailed || g.ErrorCode != "not_found" {
		t.Errorf("missing: %+v", g)
	}
	if g := got["codex"]; g.Status != HealthUnsupported || g.ErrorCode != "env_not_read" {
		t.Errorf("codex: %+v", g)
	}
	for id, h := range got {
		if s := fmt.Sprintf("%+v", h); strings.Contains(s, "s3cret") || strings.Contains(s, "noise") {
			t.Errorf("%s leaks: %s", id, s)
		}
	}

	// Every spawned process, including the hang case's grandchild, is gone.
	b, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatal(err)
	}
	pids := strings.Fields(string(b))
	if len(pids) < 4 { // ok, exit, hang, hang's child
		t.Errorf("expected at least 4 pids, got %v", pids)
	}
	deadline := time.Now().Add(5 * time.Second)
	for _, p := range pids {
		pid, _ := strconv.Atoi(p)
		for processAlive(pid) && time.Now().Before(deadline) {
			time.Sleep(100 * time.Millisecond)
		}
		if processAlive(pid) {
			t.Errorf("process %d still running", pid)
		}
	}
}

func TestExpandVars(t *testing.T) {
	t.Setenv("INV_TEST_VAR", "v1")
	got := expandVars("${CLAUDE_PLUGIN_ROOT}/s.js ${INV_TEST_VAR} ${INV_UNSET:-dflt}", "/root")
	if got != "/root/s.js v1 dflt" {
		t.Errorf("got %q", got)
	}
}
