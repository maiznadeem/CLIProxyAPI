package inventory

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/MoeForge/moego/json"
)

func write(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func jsonStr(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

type fixture struct {
	opts   Options
	claude string
}

// newFixture builds a fake machine: a Claude Code config with two
// marketplaces, three plugins, a claude.ai sync bucket, personal skills, MCP
// servers carrying secrets, plus Desktop and Codex configs.
func newFixture(t *testing.T) *fixture {
	t.Helper()
	root := t.TempDir()
	f := &fixture{claude: filepath.Join(root, "claude")}
	f.opts = Options{
		Home:      filepath.Join(root, "home"),
		AppData:   filepath.Join(root, "appdata"),
		ClaudeDir: f.claude,
		CodexDir:  filepath.Join(root, "codex"),
	}
	c := f.claude
	if err := os.MkdirAll(filepath.Join(f.opts.Home, ".t3", "userdata"), 0o755); err != nil {
		t.Fatal(err)
	}

	write(t, filepath.Join(c, "settings.json"), `{
	  "enabledPlugins": {"alpha@mk1": true, "beta@mk1": true, "gamma@mk2": false},
	  "hooks": {"PreToolUse": [{"matcher": "Bash", "hooks": [{"type": "command", "command": "guard --token SECRETHOOK"}]}]}
	}`)
	write(t, filepath.Join(c, "t3-claude-overrides.json"), `{
	  "syncClaudeAiPlugins": false,
	  "enabledPlugins": {"beta@mk1": false},
	  "skillOverrides": {"off-skill": "off", "alpha:ns-skill": "off"}
	}`)

	mk1, mk2 := filepath.Join(c, "plugins", "marketplaces", "mk1"), filepath.Join(c, "plugins", "marketplaces", "mk2")
	write(t, filepath.Join(c, "plugins", "known_marketplaces.json"), jsonStr(t, map[string]any{
		"mk1": map[string]any{"source": map[string]any{"source": "github", "repo": "org/mk1"}, "installLocation": mk1, "lastUpdated": "2026-11-01T10:00:00Z", "autoUpdate": false},
		"mk2": map[string]any{"source": map[string]any{"source": "github", "repo": "org/mk2"}, "installLocation": mk2},
	}))
	write(t, filepath.Join(mk1, ".claude-plugin", "marketplace.json"), `{"owner": {"name": "Org One"}, "plugins": [
	  {"name": "alpha", "description": "Alpha plugin", "category": "dev"},
	  {"name": "beta", "description": "Beta plugin"},
	  {"name": "offered-only", "description": "Never installed"}]}`)
	write(t, filepath.Join(mk2, ".claude-plugin", "marketplace.json"), `{"plugins": [{"name": "gamma"}]}`)
	write(t, filepath.Join(mk1, "filler.bin"), strings.Repeat("x", 4096))

	alpha, beta, gamma := filepath.Join(c, "plugins", "cache", "alpha"), filepath.Join(c, "plugins", "cache", "beta"), filepath.Join(c, "plugins", "cache", "gamma")
	write(t, filepath.Join(c, "plugins", "installed_plugins.json"), jsonStr(t, map[string]any{"version": 2, "plugins": map[string]any{
		"alpha@mk1": []any{map[string]any{"scope": "user", "installPath": alpha, "version": "1.2.3", "installedAt": "2026-10-01T00:00:00Z", "gitCommitSha": "0123456789abcdef"}},
		"beta@mk1":  []any{map[string]any{"scope": "user", "installPath": beta, "version": "0.1.0"}},
		"gamma@mk2": []any{map[string]any{"scope": "user", "installPath": gamma, "version": "2.0.0"}},
	}}))
	write(t, filepath.Join(alpha, ".claude-plugin", "plugin.json"), `{"description": "Alpha does things", "author": {"name": "Ann"}, "version": "1.2.3"}`)
	write(t, filepath.Join(alpha, "skills", "s1", "SKILL.md"), "---\nname: s1\ndescription: >\n  folded text\n  continues\n---\nbody body body body")
	write(t, filepath.Join(alpha, "skills", "ns-skill", "SKILL.md"), "---\nname: ns-skill\ndescription: \"quoted\"\n---\nx")
	write(t, filepath.Join(alpha, "commands", "c1.md"), "---\ndescription: first\n---\n")
	write(t, filepath.Join(alpha, "commands", "sub", "c2.md"), "no frontmatter")
	write(t, filepath.Join(alpha, "agents", "ag.md"), "---\nname: ag\nmodel: sonnet\ndescription: an agent\n---\n")
	write(t, filepath.Join(alpha, "hooks", "hooks.json"), `{"hooks": {"SessionStart": [{"hooks": [{"type": "command", "command": "x"}]}], "PreToolUse": [{"matcher": "Edit", "hooks": [{"type": "command", "command": "y"}]}]}}`)
	write(t, filepath.Join(alpha, ".mcp.json"), `{"mcpServers": {
	  "pw": {"command": "npx", "args": ["-y", "@playwright/mcp@latest", "--api-key", "SECRETVALUE"]},
	  "remote": {"url": "https://x.example.com/mcp?token=SECRETVALUE"}}}`)
	write(t, filepath.Join(beta, "skills", "b1", "SKILL.md"), "---\nname: b1\n---\n")
	write(t, filepath.Join(gamma, ".claude-plugin", "plugin.json"), `{}`)

	// Personal skills, one of them switched off in T3, plus a synced tree that must not be listed here.
	write(t, filepath.Join(c, "skills", "off-skill", "SKILL.md"), "---\nname: off-skill\ndescription: personal\n---\n")
	write(t, filepath.Join(c, "skills", "mine", "SKILL.md"), "---\nname: mine\n---\n")
	write(t, filepath.Join(c, "skills", "synced", "orgabcd1234_user12345678", "synced-skill", "SKILL.md"), "---\nname: synced-skill\n---\n")

	// claude.ai sync bucket: foo current, bar has two old ~gN copies and no plain folder.
	bucket := filepath.Join(c, "plugins", "synced", "orgabcd1234_user12345678")
	write(t, filepath.Join(bucket, "foo", ".claude-plugin", "plugin.json"), `{"description": "synced foo"}`)
	write(t, filepath.Join(bucket, "foo.meta.json"), `{}`)
	write(t, filepath.Join(bucket, "foo~g2", "x"), "old")
	write(t, filepath.Join(bucket, "bar~g3", "x"), "old")
	write(t, filepath.Join(bucket, "figma", "x"), "x")

	write(t, filepath.Join(c, ".claude.json"), `{
	  "oauthAccount": {"accountUuid": "user12345678", "emailAddress": "me@example.org"},
	  "mcpServers": {
	    "pw-user": {"command": "npx", "args": ["@playwright/mcp@1.2.3"], "env": {"API_KEY": "SECRETENV", "FOO": "plain-value-123"}},
	    "web": {"type": "http", "url": "https://x.example.com/mcp", "headers": {"Authorization": "Bearer SECRETHDR"}},
	    "bad": {}
	  },
	  "projects": {"/work/proj": {"mcpServers": {"p1": {"command": "node", "args": ["server.js", "--password=SECRETPW", "-t", "plain"]}}}}
	}`)

	dir := filepath.Join(f.opts.AppData, "Claude")
	write(t, filepath.Join(dir, "claude_desktop_config.json"), `{"mcpServers": {"ezsfs": {"command": "python", "args": ["srv.py"], "env": {"ROOTS": "SECRETROOT"}}}}`)
	write(t, filepath.Join(dir, "Claude Extensions", "ant.dir.figma", "manifest.json"), `{"display_name": "Figma", "version": "1.0.0", "author": {"name": "Anthropic"}}`)
	write(t, filepath.Join(dir, "Claude Extensions", "local.mcpb.thing"), `not a dir`)

	write(t, filepath.Join(f.opts.CodexDir, "config.toml"), `model = "x"
[mcp_servers.cx]
command = "npx"
args = [
  "-y",
  "@playwright/mcp@latest",
]
[mcp_servers.cx.env]
SECRET_TOKEN = "SECRETTOML"
PLAIN = "v"
[mcp_servers."quoted.name"]
url = "https://codex.example.com/mcp?key=SECRETTOML"
bearer_token_env_var = "SOME_ENV"
`)
	write(t, filepath.Join(f.opts.CodexDir, "skills", "cs", "SKILL.md"), "---\nname: cs\n---\n")

	write(t, filepath.Join(f.opts.Home, ".cursor", "mcp.json"), `{"mcpServers": {"cur": {"command": "uvx", "args": ["some-server"]}}}`)
	return f
}

func (f *fixture) scan(t *testing.T) *Inventory {
	t.Helper()
	inv, err := Scan(f.opts)
	if err != nil {
		t.Fatal(err)
	}
	return inv
}

func nodeByID(t *testing.T, inv *Inventory, id string) *Node {
	t.Helper()
	for _, n := range inv.Nodes {
		if n.ID == id {
			return n
		}
	}
	t.Fatalf("node %q not found", id)
	return nil
}

func hasEdge(inv *Inventory, a, b string) bool {
	for _, e := range inv.Edges {
		if e[0] == a && e[1] == b {
			return true
		}
	}
	return false
}

func hasFlag(n *Node, code string) *Flag {
	for i := range n.Flags {
		if n.Flags[i].Code == code {
			return &n.Flags[i]
		}
	}
	return nil
}

func wantLoad(t *testing.T, n *Node, app, state, reason string) {
	t.Helper()
	if n.Loads[app] != state || n.Reasons[app] != reason {
		t.Errorf("%s loads[%s] = %q/%q, want %q/%q", n.ID, app, n.Loads[app], n.Reasons[app], state, reason)
	}
}

func TestScanPluginGraph(t *testing.T) {
	inv := newFixture(t).scan(t)

	for _, e := range [][2]string{
		{"src:org/mk1", "mk:mk1"},
		{"mk:mk1", "pl:alpha@mk1"},
		{"pl:alpha@mk1", "skill:alpha@mk1:s1"},
		{"pl:alpha@mk1", "command:alpha@mk1:c1"},
		{"pl:alpha@mk1", "command:alpha@mk1:sub/c2"},
		{"pl:alpha@mk1", "agent:alpha@mk1:ag"},
		{"pl:alpha@mk1", "hook:alpha@mk1:0"},
		{"pl:alpha@mk1", "mcp:alpha@mk1:pw"},
		{"mk:mk2", "pl:gamma@mk2"},
	} {
		if !hasEdge(inv, e[0], e[1]) {
			t.Errorf("missing edge %v", e)
		}
	}

	alpha := nodeByID(t, inv, "pl:alpha@mk1")
	if alpha.Facts["version"] != "1.2.3" || alpha.Facts["commit"] != "0123456789" || alpha.Facts["author"] != "Ann" || alpha.Facts["marketplace"] != "mk1" {
		t.Errorf("alpha facts: %v", alpha.Facts)
	}
	if alpha.Description != "Alpha does things" {
		t.Errorf("alpha description %q", alpha.Description)
	}
	if got := nodeByID(t, inv, "skill:alpha@mk1:s1"); got.Description != "folded text continues" || got.Facts["context_tokens"] == nil {
		t.Errorf("folded description / tokens: %q %v", got.Description, got.Facts)
	}
	if got := nodeByID(t, inv, "agent:alpha@mk1:ag"); got.Facts["model"] != "sonnet" {
		t.Errorf("agent model: %v", got.Facts)
	}
	// Hooks are listed in event order.
	if got := nodeByID(t, inv, "hook:alpha@mk1:0"); got.Facts["event"] != "PreToolUse" || got.Facts["matcher"] != "Edit" || got.Facts["runs"] != "command" {
		t.Errorf("hook 0: %v", got.Facts)
	}
	if got := nodeByID(t, inv, "hook:alpha@mk1:1"); got.Facts["event"] != "SessionStart" {
		t.Errorf("hook 1: %v", got.Facts)
	}
	if got := nodeByID(t, inv, "hook:user:0"); got.Facts["event"] != "PreToolUse" || got.Facts["defined_in"] != "settings.json" {
		t.Errorf("settings hook: %v", got.Facts)
	}
}

func TestScanLoadsAndOverrides(t *testing.T) {
	inv := newFixture(t).scan(t)

	alpha := nodeByID(t, inv, "pl:alpha@mk1")
	wantLoad(t, alpha, AppClaudeCode, On, ReasonEnabledInSettings)
	wantLoad(t, alpha, AppT3, On, ReasonInherited)
	wantLoad(t, alpha, AppDesktop, NA, ReasonDesktopNoCodePlugin)

	// T3 override switches beta off while settings.json keeps it on.
	beta := nodeByID(t, inv, "pl:beta@mk1")
	wantLoad(t, beta, AppClaudeCode, On, ReasonEnabledInSettings)
	wantLoad(t, beta, AppT3, Off, ReasonDisabledByT3)
	wantLoad(t, nodeByID(t, inv, "skill:beta@mk1:b1"), AppT3, Off, ReasonDisabledByT3)

	gamma := nodeByID(t, inv, "pl:gamma@mk2")
	wantLoad(t, gamma, AppClaudeCode, Off, ReasonDisabledInSettings)
	wantLoad(t, gamma, AppT3, Off, ReasonDisabledInSettings)

	// skillOverrides: namespaced key hits only that plugin's skill.
	wantLoad(t, nodeByID(t, inv, "skill:alpha@mk1:ns-skill"), AppT3, Off, ReasonSkillOverrideOff)
	wantLoad(t, nodeByID(t, inv, "skill:alpha@mk1:s1"), AppT3, On, ReasonInherited)
	// Personal skills: bare key turns one off, the other stays on.
	wantLoad(t, nodeByID(t, inv, "skill:user:off-skill"), AppT3, Off, ReasonSkillOverrideOff)
	wantLoad(t, nodeByID(t, inv, "skill:user:off-skill"), AppClaudeCode, On, ReasonPersonalSkill)
	wantLoad(t, nodeByID(t, inv, "skill:user:mine"), AppT3, On, ReasonPersonalSkill)
	if hasEdge(inv, "src:local-skills", "skill:user:synced-skill") {
		t.Error("synced skills must not be listed as personal skills")
	}

	// A marketplace whose installed plugins are all off in T3 is off there.
	wantLoad(t, nodeByID(t, inv, "mk:mk2"), AppT3, Off, ReasonDisabledByT3)
	wantLoad(t, nodeByID(t, inv, "mk:mk1"), AppT3, On, ReasonInherited)
}

func TestScanMarketplaceOfferedVsInstalled(t *testing.T) {
	inv := newFixture(t).scan(t)
	mk := nodeByID(t, inv, "mk:mk1")
	if mk.Facts["offered_count"] != 3 || mk.Facts["installed_count"] != 2 {
		t.Errorf("counts: %v", mk.Facts)
	}
	if mk.Facts["owner"] != "Org One" || mk.Facts["repository"] != "org/mk1" || mk.Facts["auto_update"] != false || mk.Facts["last_refreshed"] != "2026-11-01T10:00:00Z" {
		t.Errorf("facts: %v", mk.Facts)
	}
	if mk.Facts["bytes"] == nil {
		t.Error("bytes fact missing")
	}
	installed := map[string]bool{}
	for _, o := range mk.Offered {
		installed[o.Name] = o.Installed
	}
	if len(installed) != 3 || !installed["alpha"] || !installed["beta"] || installed["offered-only"] {
		t.Errorf("offered: %v", mk.Offered)
	}
	if v, ok := nodeByID(t, inv, "mk:mk2").Facts["auto_update"]; !ok || v != nil {
		t.Errorf("unset autoUpdate must be an explicit null, got %v (present=%v)", v, ok)
	}
}

func TestScanHeavyMarketplaceFlag(t *testing.T) {
	old := heavyMarketplaceBytes
	heavyMarketplaceBytes = 1000
	defer func() { heavyMarketplaceBytes = old }()
	inv := newFixture(t).scan(t)
	fl := hasFlag(nodeByID(t, inv, "mk:mk1"), FlagHeavyMarketplace)
	if fl == nil || fl.Level != "warn" || fl.Params["bytes"].(int64) < 4096 {
		t.Errorf("heavy flag: %+v", fl)
	}
	if hasFlag(nodeByID(t, inv, "mk:mk2"), FlagHeavyMarketplace) != nil {
		t.Error("small marketplace must not be flagged")
	}
}

func TestProxyAccountEmailsReadsOnlyIDAndEmail(t *testing.T) {
	dir := t.TempDir()
	body := `{"account_uuid":"ABCD-1","email":"a@example.org","access_token":"SECRETACCESS","refresh_token":"SECRETREFRESH"}`
	if err := os.WriteFile(filepath.Join(dir, "claude-x.json"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "codex-y.json"), []byte(`{"account_uuid":"zz","email":"no@example.org"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	s := &scanner{o: Options{ProxyAuthDir: dir}}
	got := s.proxyAccountEmails()
	if len(got) != 1 || got["abcd-1"] != "a@example.org" {
		t.Errorf("emails=%v", got)
	}
}

func TestScanSyncBucket(t *testing.T) {
	inv := newFixture(t).scan(t)
	src := nodeByID(t, inv, "src:sync:orgabcd1234_user12345678")
	if src.Group != "sync" || src.SourceKind != "claude_ai_sync" {
		t.Errorf("source kind/group: %q %q", src.Group, src.SourceKind)
	}
	if src.Facts["organization"] != "orgabcd1" || src.Facts["user"] != "user1234" || src.Facts["account_email"] != "me@example.org" {
		t.Errorf("ids: %v", src.Facts)
	}
	if src.Facts["copies"] != 4 || src.Facts["stale_copies"] != 2 || src.Facts["installed_count"] != 3 {
		t.Errorf("copy counts: %v", src.Facts)
	}
	if fl := hasFlag(src, FlagStaleSyncCopies); fl == nil || fl.Level != "info" || fl.Params["count"] != 2 {
		t.Errorf("stale flag: %+v", fl)
	}
	// syncClaudeAiPlugins=false in the T3 override.
	wantLoad(t, src, AppT3, Off, ReasonSyncDisabledInT3)
	wantLoad(t, src, AppClaudeCode, On, ReasonSyncedFromClaudeAI)
	wantLoad(t, src, AppDesktop, On, ReasonProvisionedByOrg)

	// foo has a plain folder plus one ~g copy; bar only exists as ~g3.
	foo := nodeByID(t, inv, "pl:sync:orgabcd1234_user12345678:foo")
	if foo.Facts["copies"] != 2 || foo.Description != "synced foo" {
		t.Errorf("foo: %v %q", foo.Facts, foo.Description)
	}
	nodeByID(t, inv, "pl:sync:orgabcd1234_user12345678:bar")
	nodeByID(t, inv, "skill:sync:orgabcd1234_user12345678:synced-skill")
	if !hasEdge(inv, src.ID, foo.ID) {
		t.Error("source -> plugin edge missing")
	}
}

func TestScanMCPSecretsAndDuplicates(t *testing.T) {
	inv := newFixture(t).scan(t)

	pw := nodeByID(t, inv, "mcp:alpha@mk1:pw")
	if pw.Facts["target"] != "npx -y @playwright/mcp@latest" || pw.Facts["secrets_masked"] != 1 || pw.Facts["transport"] != "stdio" {
		t.Errorf("pw: %v", pw.Facts)
	}
	remote := nodeByID(t, inv, "mcp:alpha@mk1:remote")
	if remote.Facts["target"] != "https://x.example.com/mcp" || remote.Facts["secrets_masked"] != 1 || remote.Facts["transport"] != "http" {
		t.Errorf("remote url query must be stripped: %v", remote.Facts)
	}
	user := nodeByID(t, inv, "mcp:user:pw-user")
	keys := user.Facts["env_keys"].([]string)
	if len(keys) != 2 || keys[0] != "API_KEY" || keys[1] != "FOO" || user.Facts["secrets_masked"] != 1 {
		t.Errorf("pw-user env: %v", user.Facts)
	}
	web := nodeByID(t, inv, "mcp:user:web")
	if web.Facts["secrets_masked"] != 1 || web.Facts["target"] != "https://x.example.com/mcp" {
		t.Errorf("web: %v", web.Facts)
	}
	proj := nodeByID(t, inv, "mcp:project:/work/proj:p1")
	if proj.Facts["target"] != "node server.js -t plain" || proj.Facts["secrets_masked"] != 1 || proj.Facts["scope"] != "project" {
		t.Errorf("secret-looking arg must be dropped: %v", proj.Facts)
	}
	wantLoad(t, proj, AppClaudeCode, On, ReasonProjectMCPConfig)
	wantLoad(t, user, AppClaudeCode, On, ReasonUserMCPConfig)

	bad := nodeByID(t, inv, "mcp:user:bad")
	if fl := hasFlag(bad, FlagMCPConfigInvalid); fl == nil || fl.Level != "bad" || bad.Facts["transport"] != "unknown" {
		t.Errorf("invalid config: %+v %v", fl, bad.Facts)
	}

	// Same package (playwright) in a plugin, the user config and Codex.
	cx := nodeByID(t, inv, "mcp:codex:cx")
	for _, n := range []*Node{pw, user, cx} {
		fl := hasFlag(n, FlagDuplicate)
		if fl == nil || fl.Level != "warn" || fl.Params["family"] != "playwright" || fl.Params["count"] != 3 || len(n.Dupes) != 2 {
			t.Errorf("%s duplicate flag: %+v dupes=%v", n.ID, fl, n.Dupes)
		}
	}
	// Same URL host+path despite different query strings.
	for _, n := range []*Node{remote, web} {
		if fl := hasFlag(n, FlagDuplicate); fl == nil || fl.Params["family"] != "x.example.com" || fl.Params["count"] != 2 {
			t.Errorf("%s url duplicate flag: %+v", n.ID, fl)
		}
	}
	if hasFlag(proj, FlagDuplicate) != nil || hasFlag(bad, FlagDuplicate) != nil {
		t.Error("unique servers must not be flagged")
	}
}

func TestScanPluginExtensionNameDuplicate(t *testing.T) {
	// The fixture has a synced plugin "figma" and a Desktop extension "Figma".
	inv := newFixture(t).scan(t)
	ext := nodeByID(t, inv, "ext:desktop:ant.dir.figma")
	syn := nodeByID(t, inv, "pl:sync:orgabcd1234_user12345678:figma")
	for _, n := range []*Node{ext, syn} {
		if fl := hasFlag(n, FlagDuplicate); fl == nil || fl.Params["family"] != "figma" || len(n.Dupes) != 1 {
			t.Errorf("%s: %+v %v", n.ID, fl, n.Dupes)
		}
	}
}

func TestScanOtherApps(t *testing.T) {
	inv := newFixture(t).scan(t)

	apps := map[string]App{}
	for _, a := range inv.Apps {
		apps[a.ID] = a
	}
	for id, want := range map[string]bool{AppClaudeCode: true, AppT3: true, AppDesktop: true, AppCodex: true, AppCursor: true, AppVSCode: false, AppGemini: false, AppOpenCode: false} {
		if apps[id].Installed != want {
			t.Errorf("app %s installed=%v want %v", id, apps[id].Installed, want)
		}
		if !want && apps[id].ConfigPath != "" {
			t.Errorf("app %s not installed but has config path %q", id, apps[id].ConfigPath)
		}
	}
	if len(inv.Apps) != 8 {
		t.Errorf("apps: %d", len(inv.Apps))
	}

	ez := nodeByID(t, inv, "mcp:desktop:ezsfs")
	wantLoad(t, ez, AppDesktop, On, ReasonDesktopConfig)
	wantLoad(t, ez, AppClaudeCode, NA, "")
	if len(ez.Facts["env_keys"].([]string)) != 1 {
		t.Errorf("ezsfs: %v", ez.Facts)
	}
	fig := nodeByID(t, inv, "ext:desktop:ant.dir.figma")
	if fig.Name != "Figma" || fig.Facts["version"] != "1.0.0" || fig.Facts["author"] != "Anthropic" {
		t.Errorf("extension: %v", fig)
	}
	wantLoad(t, fig, AppDesktop, On, ReasonDesktopExtension)
	for _, n := range inv.Nodes {
		if n.ID == "ext:desktop:local.mcpb.thing" {
			t.Error("plain files in Claude Extensions are not extensions")
		}
	}

	cxq := nodeByID(t, inv, "mcp:codex:quoted.name")
	if cxq.Facts["target"] != "https://codex.example.com/mcp" || cxq.Facts["secrets_masked"] != 2 {
		t.Errorf("codex url server: %v", cxq.Facts)
	}
	cx := nodeByID(t, inv, "mcp:codex:cx")
	if cx.Facts["target"] != "npx -y @playwright/mcp@latest" || cx.Facts["secrets_masked"] != 1 {
		t.Errorf("codex stdio server: %v", cx.Facts)
	}
	wantLoad(t, cx, AppCodex, On, ReasonCodexConfig)
	nodeByID(t, inv, "skill:codex:cs")
	wantLoad(t, nodeByID(t, inv, "mcp:cursor:cur"), AppCursor, On, ReasonCursorConfig)
}

func TestScanNeverLeaksSecrets(t *testing.T) {
	inv := newFixture(t).scan(t)
	out := jsonStr(t, inv)
	for _, bad := range []string{"SECRETVALUE", "SECRETENV", "SECRETHDR", "SECRETPW", "SECRETTOML", "SECRETHOOK", "SECRETROOT", "plain-value-123", "token=", "key=", "Bearer ", "SOME_ENV"} {
		if strings.Contains(out, bad) {
			t.Errorf("output leaks %q", bad)
		}
	}
}

func TestScanMissingAppsAreNotErrors(t *testing.T) {
	root := t.TempDir()
	inv, err := Scan(Options{
		Home: filepath.Join(root, "home"), AppData: filepath.Join(root, "appdata"),
		ClaudeDir: filepath.Join(root, "nope", ".claude"), CodexDir: filepath.Join(root, "nope", ".codex"),
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(inv.Apps) != 8 || len(inv.Nodes) != 0 || len(inv.Edges) != 0 {
		t.Errorf("apps=%d nodes=%d edges=%d", len(inv.Apps), len(inv.Nodes), len(inv.Edges))
	}
	for _, a := range inv.Apps {
		if a.Installed || a.ConfigPath != "" {
			t.Errorf("%+v", a)
		}
	}
	out := jsonStr(t, inv)
	if !strings.Contains(out, `"nodes":[]`) || !strings.Contains(out, `"edges":[]`) {
		t.Errorf("empty collections must encode as arrays: %s", out)
	}

	// A Claude dir with garbage files is still not an error.
	bad := filepath.Join(root, "garbage")
	write(t, filepath.Join(bad, "settings.json"), "{not json")
	write(t, filepath.Join(bad, "plugins", "installed_plugins.json"), "[]")
	write(t, filepath.Join(bad, ".claude.json"), "")
	if _, err := Scan(Options{Home: root, AppData: root, ClaudeDir: bad, CodexDir: filepath.Join(root, "x")}); err != nil {
		t.Fatal(err)
	}
}

func TestScanJSONShape(t *testing.T) {
	inv := newFixture(t).scan(t)
	var generic map[string]any
	if err := json.Unmarshal([]byte(jsonStr(t, inv)), &generic); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"generated_at", "scan_ms", "apps", "nodes", "edges"} {
		if _, ok := generic[k]; !ok {
			t.Errorf("missing top-level %q", k)
		}
	}
	for _, raw := range generic["nodes"].([]any) {
		n := raw.(map[string]any)
		for _, k := range []string{"id", "type", "name", "loads", "reasons", "facts", "flags"} {
			if _, ok := n[k]; !ok {
				t.Errorf("node %v missing %q", n["id"], k)
			}
		}
		loads := n["loads"].(map[string]any)
		for _, app := range []string{AppClaudeCode, AppT3, AppDesktop, AppCodex, AppVSCode} {
			if _, ok := loads[app]; !ok {
				t.Errorf("node %v loads missing %q", n["id"], app)
			}
		}
	}
}

func TestCommandKey(t *testing.T) {
	for _, tc := range []struct {
		cmd  string
		args []string
		want string
	}{
		{"npx", []string{"-y", "@playwright/mcp@latest"}, "@playwright/mcp"},
		{"cmd", []string{"/c", "npx", "-y", "mcp-remote@latest"}, "mcp-remote"},
		{`C:\bin\npx.cmd`, []string{"chrome-devtools-mcp@1.9.0", "--autoConnect"}, "chrome-devtools-mcp"},
		{"pnpm", []string{"dlx", "some-pkg@1"}, "some-pkg"},
		{"uvx", []string{"mcp-server-fetch"}, "mcp-server-fetch"},
		{"node", []string{`C:\a\b.js`, "--x"}, "node c:/a/b.js"},
		{"tool.exe", nil, "tool"},
	} {
		if got := commandKey(tc.cmd, tc.args); got != tc.want {
			t.Errorf("commandKey(%q, %v) = %q, want %q", tc.cmd, tc.args, got, tc.want)
		}
	}
}

func TestSanitizeURL(t *testing.T) {
	for _, tc := range []struct {
		in, want string
		changed  bool
	}{
		{"https://h.example/p?token=abc#frag", "https://h.example/p", true},
		{"https://user:pw@h.example/p", "https://h.example/p", true},
		{"https://h.example/p", "https://h.example/p", false},
		{"h.example/p?k=v", "h.example/p", true},
		// Credentials in the path are redacted; ordinary segments stay.
		{"https://hooks.example/services/T0123ABCD/xoxb-123-abc", "https://hooks.example/services/T0123ABCD/[redacted]", true},
		{"https://mcp.example/u/a8F3kQ9zL2mN7pR4tV6wX1yB/mcp", "https://mcp.example/u/[redacted]/mcp", true},
		{"https://mcp.example/12345678-1234-1234-1234-123456789abc/mcp", "https://mcp.example/12345678-1234-1234-1234-123456789abc/mcp", false},
		// Unparseable values that still look like URLs fail closed.
		{"https://user:pw@h ex%zz/p", "[redacted]", true},
	} {
		got, changed := sanitizeURL(tc.in)
		if got != tc.want || changed != tc.changed {
			t.Errorf("sanitizeURL(%q) = %q,%v want %q,%v", tc.in, got, changed, tc.want, tc.changed)
		}
	}
}

func TestSourcesRollUpChildLoads(t *testing.T) {
	inv := newFixture(t).scan(t)
	checked := 0
	for _, n := range inv.Nodes {
		if n.Type != TypeSource || n.Group != "marketplaces" {
			continue
		}
		checked++
		if n.Loads[AppClaudeCode] != "on" {
			t.Errorf("source %s claude_code=%q want on", n.ID, n.Loads[AppClaudeCode])
		}
	}
	if checked == 0 {
		t.Fatal("fixture has no marketplace sources")
	}
}

func TestDuplicateFamiliesAreReadable(t *testing.T) {
	ms := commandKey(`node`, []string{`C:\p\node_modules\@softeria\ms-365-mcp-server\dist\index.js`, "--org-mode", "--enabled-tools", "^(?!(send-mail))"})
	if ms != "node c:/p/node_modules/@softeria/ms-365-mcp-server/dist/index.js" || familyOf(ms) != "@softeria/ms-365-mcp-server" {
		t.Errorf("ms365 key=%q family=%q", ms, familyOf(ms))
	}
	for key, want := range map[string]string{
		"node mcp:outlook-attachments@toolkit:/server/index.mjs": "outlook-attachments",
		"python g:/x/ezsfs-mcp/ezsfs_mcp.py":                     "ezsfs_mcp",
		"node c:/tools/weather/index.js":                         "weather",
		"@playwright/mcp":                                        "playwright",
		"mcp.figma.com/mcp":                                      "mcp.figma.com",
	} {
		if got := familyOf(key); got != want {
			t.Errorf("familyOf(%q)=%q want %q", key, got, want)
		}
	}
}

func TestOpaqueArgsAndInlineCommandAreMasked(t *testing.T) {
	kept, masked := secretArgs([]string{"ghp_abcdefghijklmnop1234", "--opt=Zq8vN3mK5pL7rT9wX2yA4bC6", "a8F3kQ9zL2mN7pR4tV6wX1yB", "@playwright/mcp@latest", "playwright-chrome-maiznadeem616-gmail-com"})
	if strings.Join(kept, " ") != "[redacted] --opt=[redacted] [redacted] @playwright/mcp@latest playwright-chrome-maiznadeem616-gmail-com" || masked != 3 {
		t.Errorf("kept=%v masked=%d", kept, masked)
	}
	info := summarizeMCP(rawServer{Command: "npx some-mcp --token SECRETINLINE a8F3kQ9zL2mN7pR4tV6wX1yB"})
	if strings.Contains(info.Target, "SECRETINLINE") || strings.Contains(info.Target, "a8F3kQ9z") || info.Target != "npx some-mcp [redacted]" || info.Masked != 2 {
		t.Errorf("inline command target=%q masked=%d", info.Target, info.Masked)
	}
}

func TestSecretArgsTakesFlagValue(t *testing.T) {
	// "--token abc" and "--api-key=zzz" are dropped, and so is the URL (its query mentions auth).
	kept, masked := secretArgs([]string{"--token", "abc", "--name", "x", "--api-key=zzz", "https://h/p?auth=1", "https://h/q?page=2"})
	if strings.Join(kept, " ") != "--name x https://h/q" || masked != 4 {
		t.Errorf("kept=%v masked=%d", kept, masked)
	}
}
