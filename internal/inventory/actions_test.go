package inventory

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/MoeForge/moego/json"
)

func TestJSONSetPreservesLayout(t *testing.T) {
	src := "{\r\n  \"a\": 1,\r\n  \"enabledPlugins\": {\r\n    \"x@m\": true,\r\n    \"y@m\": false\r\n  },\r\n  \"skillOverrides\": {},\r\n  \"z\": [1, 2]\r\n}\r\n"
	got, err := jsonSet(src, []string{"enabledPlugins", "x@m"}, "false")
	if err != nil || got != strings.Replace(src, `"x@m": true`, `"x@m": false`, 1) {
		t.Fatalf("replace: %v\n%q", err, got)
	}
	got, err = jsonSet(src, []string{"enabledPlugins", "new.k@m"}, "true")
	want := strings.Replace(src, "\"y@m\": false\r\n", "\"y@m\": false,\r\n    \"new.k@m\": true\r\n", 1)
	if err != nil || got != want {
		t.Fatalf("insert: %v\n%q\nwant %q", err, got, want)
	}
	got, err = jsonSet(src, []string{"skillOverrides", "s"}, `"off"`)
	want = strings.Replace(src, `"skillOverrides": {}`, "\"skillOverrides\": {\r\n    \"s\": \"off\"\r\n  }", 1)
	if err != nil || got != want {
		t.Fatalf("empty object: %v\n%q", err, got)
	}
	got, err = jsonSet("{\n  \"a\": 1\n}\n", []string{"enabledPlugins", "p@m"}, "false")
	if err != nil || got != "{\n  \"a\": 1,\n  \"enabledPlugins\": {\n    \"p@m\": false\n  }\n}\n" {
		t.Fatalf("missing parent: %v\n%q", err, got)
	}
	got, err = jsonSet("", []string{"enabledPlugins", "p@m"}, "true")
	if err != nil || !json.Valid([]byte(got)) || jsonGet(got, "enabledPlugins", "p@m") != "true" {
		t.Fatalf("empty file: %v %q", err, got)
	}
	if _, err := jsonSet("{\"a\": [", []string{"a"}, "1"); err == nil {
		t.Fatal("invalid json accepted")
	}
}

func TestJSONDelete(t *testing.T) {
	src := "{\n  \"m\": {\n    \"a\": 1,\n    \"b\": 2,\n    \"c\": 3\n  }\n}\n"
	for key, want := range map[string]string{
		"a": "{\n  \"m\": {\n    \"b\": 2,\n    \"c\": 3\n  }\n}\n",
		"b": "{\n  \"m\": {\n    \"a\": 1,\n    \"c\": 3\n  }\n}\n",
		"c": "{\n  \"m\": {\n    \"a\": 1,\n    \"b\": 2\n  }\n}\n",
		"x": src,
	} {
		got, err := jsonDelete(src, []string{"m", key})
		if err != nil || got != want {
			t.Errorf("delete %s: %v\n%q", key, err, got)
		}
	}
	got, _ := jsonDelete("{\"m\": {\"only\": 1}}", []string{"m", "only"})
	if got != `{"m": {}}` {
		t.Errorf("only member: %q", got)
	}
	if got, err := jsonDelete(src, []string{"nope", "a"}); err != nil || got != src {
		t.Errorf("missing parent: %v %q", err, got)
	}
}

func TestMaskJSON(t *testing.T) {
	src := `{"env": {"API_KEY": "plain", "HOME": "/x"}, "token": "abc", "args": ["--x", "sk-ant-abcdef123456"], "url": "https://h/p?key=1", "skillOverrides": {"auth-helper": "off"}, "n": 1}`
	got := maskJSON(src)
	for _, leak := range []string{`"plain"`, `"/x"`, `"abc"`, "sk-ant-abcdef123456", "key=1"} {
		if strings.Contains(got, leak) {
			t.Errorf("leaked %s: %s", leak, got)
		}
	}
	for _, keep := range []string{`"HOME": "[redacted]"`, `"--x"`, `"auth-helper": "off"`, `"n": 1`} {
		if !strings.Contains(got, keep) {
			t.Errorf("lost %s: %s", keep, got)
		}
	}
}

func TestUnifiedDiff(t *testing.T) {
	a := "{\n  \"a\": 1,\n  \"b\": 2,\n  \"c\": 3,\n  \"d\": 4,\n  \"e\": 5\n}\n"
	b := strings.Replace(a, `"c": 3`, `"c": 30`, 1)
	got := unifiedDiff("f.json", a, b)
	want := "--- a/f.json\n+++ b/f.json\n@@ -1,7 +1,7 @@\n {\n   \"a\": 1,\n   \"b\": 2,\n-  \"c\": 3,\n+  \"c\": 30,\n   \"d\": 4,\n   \"e\": 5\n }\n"
	if got != want {
		t.Errorf("diff:\n%s\nwant:\n%s", got, want)
	}
	if unifiedDiff("f", a, a) != "" {
		t.Error("diff of equal texts not empty")
	}
}

// ---- engine ----

type fakeRun struct {
	calls [][]string
	out   string
	code  int
	touch string // file the fake command rewrites, like the real CLI would
}

func (f *fakeRun) run(_ context.Context, argv []string) ([]byte, int, error) {
	f.calls = append(f.calls, argv)
	if f.touch != "" {
		b, _ := os.ReadFile(f.touch)
		_ = os.WriteFile(f.touch, append(b, ' '), 0o644)
	}
	return []byte(f.out), f.code, nil
}

type engineFixture struct {
	*fixture
	eng    *Engine
	run    *fakeRun
	backup string
	cli    bool
}

func newEngineFixture(t *testing.T) *engineFixture {
	f := &engineFixture{fixture: newFixture(t), run: &fakeRun{}, cli: true}
	f.backup = filepath.Join(t.TempDir(), "backups")
	clock := time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)
	f.eng = NewEngine(EngineOptions{
		Scan:       f.opts,
		BackupRoot: f.backup,
		Run:        f.run.run,
		LookPath: func(name string) (string, error) {
			if f.cli {
				return "/bin/" + name, nil
			}
			return "", errors.New("not found")
		},
		Now: func() time.Time { clock = clock.Add(time.Second); return clock },
	})
	return f
}

func (f *engineFixture) inv(t *testing.T) *Inventory {
	inv := f.scan(t)
	f.eng.Annotate(inv)
	return inv
}

func actionsOf(t *testing.T, inv *Inventory, id string) map[string]Action {
	out := map[string]Action{}
	for _, a := range nodeByID(t, inv, id).Actions {
		for _, s := range a.Scopes {
			out[a.Op+"/"+s] = a
		}
	}
	return out
}

func wantAction(t *testing.T, acts map[string]Action, key string, ok bool, reason string) {
	t.Helper()
	a, found := acts[key]
	if !found {
		t.Errorf("%s: missing (have %v)", key, acts)
		return
	}
	if a.Available != ok || a.Reason != reason {
		t.Errorf("%s: available=%v reason=%q, want %v %q", key, a.Available, a.Reason, ok, reason)
	}
}

func TestActionsPerNodeType(t *testing.T) {
	f := newEngineFixture(t)
	inv := f.inv(t)

	a := actionsOf(t, inv, "pl:alpha@mk1") // on in Claude Code, inherited on in T3
	wantAction(t, a, "enable/claude_code", false, ReasonAlreadyEnabled)
	wantAction(t, a, "enable/t3", false, ReasonAlreadyEnabled)
	wantAction(t, a, "enable/everywhere", false, ReasonAlreadyEnabled)
	wantAction(t, a, "disable/claude_code", true, "")
	wantAction(t, a, "disable/everywhere", true, "")
	wantAction(t, a, "update/claude_code", true, "")
	wantAction(t, a, "remove/claude_code", true, "")
	if len(nodeByID(t, inv, "pl:alpha@mk1").Actions) != 4 { // enable (blocked), disable, update, remove
		t.Errorf("alpha actions not grouped: %+v", nodeByID(t, inv, "pl:alpha@mk1").Actions)
	}

	b := actionsOf(t, inv, "pl:beta@mk1") // on in Claude Code, off by T3 override
	wantAction(t, b, "enable/t3", true, "")
	wantAction(t, b, "enable/claude_code", false, ReasonAlreadyEnabled)
	wantAction(t, b, "enable/everywhere", true, "")
	wantAction(t, b, "disable/t3", false, ReasonAlreadyDisabled)

	s := actionsOf(t, inv, "pl:sync:orgabcd1234_user12345678:foo")
	wantAction(t, s, "enable/t3", false, ReasonSyncedFromClaudeAI)
	wantAction(t, s, "remove/claude_code", false, ReasonSyncedFromClaudeAI)

	sk := actionsOf(t, inv, "skill:user:off-skill")
	wantAction(t, sk, "enable/t3", true, "")
	wantAction(t, sk, "disable/t3", false, ReasonAlreadyDisabled)
	wantAction(t, sk, "remove/claude_code", true, "")
	wantAction(t, actionsOf(t, inv, "skill:alpha@mk1:ns-skill"), "enable/t3", true, "")
	ps := actionsOf(t, inv, "skill:alpha@mk1:s1")
	wantAction(t, ps, "disable/t3", true, "")
	if _, ok := ps["remove/claude_code"]; ok {
		t.Error("plugin skill offers remove")
	}
	wantAction(t, actionsOf(t, inv, "skill:sync:orgabcd1234_user12345678:synced-skill"), "disable/t3", false, ReasonSyncedFromClaudeAI)

	wantAction(t, actionsOf(t, inv, "mcp:user:pw-user"), "remove/claude_code", true, "")
	wantAction(t, actionsOf(t, inv, "mcp:project:/work/proj:p1"), "remove/claude_code", false, ReasonNotUserScope)
	wantAction(t, actionsOf(t, inv, "mcp:desktop:ezsfs"), "remove/desktop", true, "")
	wantAction(t, actionsOf(t, inv, "mk:mk1"), "update/claude_code", true, "")
	for _, id := range []string{"mcp:alpha@mk1:pw", "skill:codex:cs", "mcp:codex:cx", "ext:desktop:ant.dir.figma", "src:settings"} {
		if n := nodeByID(t, inv, id); n.Actions == nil || len(n.Actions) != 0 {
			t.Errorf("%s: want empty actions, got %+v", id, n.Actions)
		}
	}

	f.cli = false
	inv = f.inv(t)
	wantAction(t, actionsOf(t, inv, "pl:alpha@mk1"), "update/claude_code", false, ReasonNoCLI)
	wantAction(t, actionsOf(t, inv, "mcp:user:pw-user"), "remove/claude_code", false, ReasonNoCLI)
	wantAction(t, actionsOf(t, inv, "mk:mk1"), "update/claude_code", false, ReasonNoCLI)

	// T3 missing: its scopes are blocked, not hidden.
	if err := os.RemoveAll(filepath.Join(f.opts.Home, ".t3")); err != nil {
		t.Fatal(err)
	}
	inv = f.inv(t)
	wantAction(t, actionsOf(t, inv, "pl:alpha@mk1"), "disable/t3", false, ReasonAppNotInstalled)
	wantAction(t, actionsOf(t, inv, "skill:user:mine"), "disable/t3", false, ReasonAppNotInstalled)

	// Project-scoped and managed plugin installs.
	for scope, reason := range map[string]string{"project": ReasonNotUserScope, "managed": ReasonManagedByOrg} {
		n := &Node{ID: "pl:x@y", meta: &nodeMeta{kind: kindPlugin, pid: "x@y", scope: scope}}
		for _, a := range f.eng.state().actionsFor(n) {
			if a.Available || a.Reason != reason {
				t.Errorf("%s plugin: %+v", scope, a)
			}
		}
	}
}

func TestPreviewErrors(t *testing.T) {
	f := newEngineFixture(t)
	inv := f.inv(t)
	for _, tc := range []struct{ node, op, scope, code, reason string }{
		{"nope", OpDisable, ScopeT3, "unknown_node", ""},
		{"pl:alpha@mk1", "explode", ScopeT3, "unsupported_op", ""},
		{"pl:alpha@mk1", OpDisable, "mars", "bad_scope", ""},
		{"pl:alpha@mk1", OpDisable, ScopeDesktop, "bad_scope", ""},
		{"mcp:alpha@mk1:pw", OpRemove, ScopeClaudeCode, "unsupported_op", ""},
		{"pl:alpha@mk1", OpEnable, ScopeClaudeCode, "not_available", ReasonAlreadyEnabled},
		{"pl:sync:orgabcd1234_user12345678:foo", OpRemove, ScopeClaudeCode, "not_available", ReasonSyncedFromClaudeAI},
	} {
		_, err := f.eng.Preview(inv, tc.node, tc.op, tc.scope)
		if err == nil || err.Code != tc.code || err.Reason != tc.reason {
			t.Errorf("%+v: got %+v", tc, err)
		}
	}
}

func readFile(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestEditPreviewApplyBackupRestore(t *testing.T) {
	f := newEngineFixture(t)
	over := filepath.Join(f.claude, "t3-claude-overrides.json")
	settings := filepath.Join(f.claude, "settings.json")
	// A secret in the edited file must never show up in the diff.
	write(t, over, "{\n  \"syncClaudeAiPlugins\": false,\n  \"apiToken\": \"tok-SECRETVALUE-1\",\n  \"enabledPlugins\": {\n    \"beta@mk1\": false\n  },\n  \"skillOverrides\": {\"off-skill\": \"off\", \"alpha:ns-skill\": \"off\"}\n}\n")
	origOver, origSettings := readFile(t, over), readFile(t, settings)

	p, aerr := f.eng.Preview(f.inv(t), "pl:alpha@mk1", OpDisable, ScopeEverywhere)
	if aerr != nil {
		t.Fatal(aerr)
	}
	if p.Kind != KindEdit || len(p.Files) != 2 || p.Command != nil {
		t.Fatalf("plan: %+v", p)
	}
	if !reflect.DeepEqual(p.Restart, []string{AppClaudeCode, AppT3}) {
		t.Errorf("restart %v", p.Restart)
	}
	for _, fl := range p.Files {
		if strings.Contains(fl.Diff, "SECRETVALUE") || len(fl.SHA256Before) != 64 {
			t.Errorf("file %s: sha=%q diff=%s", fl.Path, fl.SHA256Before, fl.Diff)
		}
	}
	if d := p.Files[1].Diff; !strings.Contains(d, "+    \"alpha@mk1\": false") || !strings.Contains(d, "-    \"beta@mk1\": false\n+    \"beta@mk1\": false,") || !strings.Contains(d, redacted) {
		t.Errorf("overrides diff:\n%s", d)
	}
	if d := p.Files[0].Diff; !strings.Contains(d, `-	  "enabledPlugins": {"alpha@mk1": true,`) || !strings.Contains(d, `+	  "enabledPlugins": {"alpha@mk1": false,`) {
		t.Errorf("settings diff:\n%s", d)
	}
	if readFile(t, over) != origOver {
		t.Fatal("preview wrote the file")
	}

	res, aerr := f.eng.Apply(context.Background(), p.ID)
	if aerr != nil || !res.OK || len(res.Changed) != 2 || res.BackupID == "" {
		t.Fatalf("apply: %+v %+v", res, aerr)
	}
	gotOver := readFile(t, over)
	if !strings.Contains(gotOver, "\"beta@mk1\": false,\n    \"alpha@mk1\": false\n") || !strings.Contains(gotOver, "tok-SECRETVALUE-1") {
		t.Errorf("overrides after apply:\n%s", gotOver)
	}
	if strings.Index(gotOver, "syncClaudeAiPlugins") > strings.Index(gotOver, "enabledPlugins") {
		t.Error("key order changed")
	}
	if jsonGet(readFile(t, settings), "enabledPlugins", "alpha@mk1") != "false" {
		t.Error("settings not edited")
	}
	if _, aerr := f.eng.Apply(context.Background(), p.ID); aerr == nil || aerr.Code != "unknown_plan" {
		t.Errorf("plan reused: %+v", aerr)
	}

	// Manifest mirrors absolute paths, drive letter as a folder.
	var man Manifest
	if err := json.Unmarshal([]byte(readFile(t, filepath.Join(f.backup, res.BackupID, "manifest.json"))), &man); err != nil {
		t.Fatal(err)
	}
	if man.ID != res.BackupID || man.NodeID != "pl:alpha@mk1" || man.Op != OpDisable || man.Scope != ScopeEverywhere || len(man.Files) != 2 {
		t.Fatalf("manifest %+v", man)
	}
	for _, fl := range man.Files {
		if fl.Backup != mirrorPath(filepath.Join(f.backup, res.BackupID), fl.Original) {
			t.Errorf("backup path %s for %s", fl.Backup, fl.Original)
		}
	}
	if readFile(t, man.Files[1].Backup) != origOver {
		t.Error("backup content differs from original")
	}
	if !strings.HasPrefix(res.BackupID, "20261203-") || !strings.HasSuffix(res.BackupID, "-disable") {
		t.Errorf("backup id %s", res.BackupID)
	}

	list := f.eng.Backups()
	if len(list) != 1 || list[0].ID != res.BackupID || list[0].Files != 2 {
		t.Fatalf("backups %+v", list)
	}

	rr, aerr := f.eng.Restore(res.BackupID)
	if aerr != nil || !rr.OK || len(rr.Restored) != 2 || rr.BackupID == res.BackupID {
		t.Fatalf("restore %+v %+v", rr, aerr)
	}
	if readFile(t, over) != origOver || readFile(t, settings) != origSettings {
		t.Error("restore did not bring back the originals")
	}
	list = f.eng.Backups()
	if len(list) != 2 || list[0].ID != rr.BackupID || list[0].Op != "restore" {
		t.Errorf("safety backup not listed first: %+v", list)
	}
	if _, aerr := f.eng.Restore("../x"); aerr == nil || aerr.Code != "unknown_backup" {
		t.Errorf("traversal id: %+v", aerr)
	}
}

func TestSkillToggleAndChangedSincePreview(t *testing.T) {
	f := newEngineFixture(t)
	over := filepath.Join(f.claude, "t3-claude-overrides.json")
	inv := f.inv(t)

	p, aerr := f.eng.Preview(inv, "skill:alpha@mk1:s1", OpDisable, ScopeT3)
	if aerr != nil {
		t.Fatal(aerr)
	}
	if _, aerr := f.eng.Apply(context.Background(), p.ID); aerr != nil {
		t.Fatal(aerr)
	}
	if jsonGet(readFile(t, over), "skillOverrides", "alpha:s1") != `"off"` {
		t.Errorf("skill not disabled: %s", readFile(t, over))
	}

	// Enabling removes the off key.
	p, aerr = f.eng.Preview(inv, "skill:user:off-skill", OpEnable, ScopeT3)
	if aerr != nil {
		t.Fatal(aerr)
	}
	if !strings.Contains(p.Files[0].Diff, "-\t  \"skillOverrides\": {\"off-skill\": \"off\", \"alpha:ns-skill\": \"off\", \"alpha:s1\": \"off\"}\n+\t  \"skillOverrides\": {\"alpha:ns-skill\": \"off\", \"alpha:s1\": \"off\"}") {
		t.Errorf("enable diff:\n%s", p.Files[0].Diff)
	}
	// Someone else edits the file between preview and apply.
	before := readFile(t, over)
	write(t, over, before+" ")
	if _, aerr := f.eng.Apply(context.Background(), p.ID); aerr == nil || aerr.Status != 409 || aerr.Code != "changed_since_preview" {
		t.Fatalf("want 409 changed_since_preview, got %+v", aerr)
	}
	if readFile(t, over) != before+" " {
		t.Error("file written despite mismatch")
	}
	if ents, _ := os.ReadDir(f.backup); len(ents) != 1 {
		t.Errorf("backup taken despite mismatch: %d", len(ents))
	}
}

func TestDesktopRemoveCreatesNoSecretDiff(t *testing.T) {
	f := newEngineFixture(t)
	p, aerr := f.eng.Preview(f.inv(t), "mcp:desktop:ezsfs", OpRemove, ScopeDesktop)
	if aerr != nil {
		t.Fatal(aerr)
	}
	if p.Kind != KindEdit || strings.Contains(p.Files[0].Diff, "SECRETROOT") || !strings.Contains(p.Files[0].Diff, `"ROOTS": "[redacted]"`) {
		t.Errorf("desktop diff:\n%s", p.Files[0].Diff)
	}
	if _, aerr := f.eng.Apply(context.Background(), p.ID); aerr != nil {
		t.Fatal(aerr)
	}
	cfg := readFile(t, filepath.Join(f.opts.AppData, "Claude", "claude_desktop_config.json"))
	if cfg != `{"mcpServers": {}}` {
		t.Errorf("desktop config %q", cfg)
	}
}

func TestCommandPreviewApply(t *testing.T) {
	f := newEngineFixture(t)
	installed := filepath.Join(f.claude, "plugins", "installed_plugins.json")
	f.run.touch = installed
	f.run.out = "Updated alpha. token=abcdef0123456789abcdef0123 done\n"
	inv := f.inv(t)

	p, aerr := f.eng.Preview(inv, "pl:alpha@mk1", OpUpdate, ScopeClaudeCode)
	if aerr != nil {
		t.Fatal(aerr)
	}
	if p.Kind != KindCommand || !reflect.DeepEqual(p.Command, []string{"claude", "plugin", "update", "alpha@mk1"}) || len(p.Files) != 2 || p.Files[0].Diff != "" {
		t.Fatalf("plan %+v", p)
	}
	res, aerr := f.eng.Apply(context.Background(), p.ID)
	if aerr != nil || !res.OK || res.BackupID == "" {
		t.Fatalf("apply %+v %+v", res, aerr)
	}
	if len(f.run.calls) != 1 || !reflect.DeepEqual(f.run.calls[0], p.Command) {
		t.Errorf("runner calls %v", f.run.calls)
	}
	if strings.Contains(res.Output, "abcdef0123456789") || !strings.Contains(res.Output, "token=[redacted]") {
		t.Errorf("output not masked: %q", res.Output)
	}
	if !reflect.DeepEqual(res.Changed, []string{installed}) {
		t.Errorf("changed %v", res.Changed)
	}

	// Failure keeps the backup and reports command_failed.
	f.run.code, f.run.out, f.run.touch = 1, strings.Repeat("e", 10000), ""
	for _, tc := range []struct{ node, op string }{{"mcp:user:pw-user", OpRemove}, {"mk:mk1", OpUpdate}, {"pl:gamma@mk2", OpRemove}} {
		p, aerr := f.eng.Preview(f.inv(t), tc.node, tc.op, ScopeClaudeCode)
		if aerr != nil {
			t.Fatal(tc, aerr)
		}
		res, aerr := f.eng.Apply(context.Background(), p.ID)
		if aerr != nil || res.OK || res.Error != "command_failed" || res.BackupID == "" || len(res.Output) != outputMax {
			t.Errorf("%v: %+v %+v", tc, res, aerr)
		}
	}
	want := [][]string{{"claude", "mcp", "remove", "-s", "user", "pw-user"}, {"claude", "plugin", "marketplace", "update", "mk1"}, {"claude", "plugin", "uninstall", "gamma@mk2"}}
	if !reflect.DeepEqual(f.run.calls[1:], want) {
		t.Errorf("argv %v", f.run.calls[1:])
	}
}

func TestMoveSkillAndRestore(t *testing.T) {
	f := newEngineFixture(t)
	dir := filepath.Join(f.claude, "skills", "mine")
	write(t, filepath.Join(dir, "extra", "notes.txt"), "keep me")
	p, aerr := f.eng.Preview(f.inv(t), "skill:user:mine", OpRemove, ScopeClaudeCode)
	if aerr != nil {
		t.Fatal(aerr)
	}
	if p.Kind != KindMove || len(p.Files) != 1 || p.Files[0].Path != dir || p.Files[0].SHA256Before == "" {
		t.Fatalf("plan %+v", p)
	}
	res, aerr := f.eng.Apply(context.Background(), p.ID)
	if aerr != nil || !res.OK {
		t.Fatalf("apply %+v %+v", res, aerr)
	}
	if isDir(dir) {
		t.Fatal("skill folder still there")
	}
	moved := mirrorPath(filepath.Join(f.backup, res.BackupID), dir)
	if readFile(t, filepath.Join(moved, "extra", "notes.txt")) != "keep me" {
		t.Fatal("folder not in backup")
	}
	if _, aerr := f.eng.Restore(res.BackupID); aerr != nil {
		t.Fatal(aerr)
	}
	if readFile(t, filepath.Join(dir, "extra", "notes.txt")) != "keep me" || !isFile(filepath.Join(dir, "SKILL.md")) {
		t.Error("folder not restored")
	}
}

func TestRestoreRemovesCreatedFile(t *testing.T) {
	f := newEngineFixture(t)
	over := filepath.Join(f.claude, "t3-claude-overrides.json")
	if err := os.Remove(over); err != nil {
		t.Fatal(err)
	}
	p, aerr := f.eng.Preview(f.inv(t), "pl:gamma@mk2", OpEnable, ScopeT3)
	if aerr != nil {
		t.Fatal(aerr)
	}
	if p.Files[0].SHA256Before != "" || !reflect.DeepEqual(p.Warnings, []string{WarnFileCreated}) {
		t.Errorf("plan %+v", p)
	}
	res, aerr := f.eng.Apply(context.Background(), p.ID)
	if aerr != nil || !isFile(over) {
		t.Fatalf("apply %+v", aerr)
	}
	if _, aerr := f.eng.Restore(res.BackupID); aerr != nil {
		t.Fatal(aerr)
	}
	if isFile(over) {
		t.Error("created file not removed on restore")
	}
}

func TestPlanExpires(t *testing.T) {
	f := newEngineFixture(t)
	now := time.Now()
	f.eng.o.Now = func() time.Time { return now }
	p, aerr := f.eng.Preview(f.inv(t), "pl:alpha@mk1", OpDisable, ScopeT3)
	if aerr != nil {
		t.Fatal(aerr)
	}
	now = now.Add(11 * time.Minute)
	if _, aerr := f.eng.Apply(context.Background(), p.ID); aerr == nil || aerr.Code != "unknown_plan" {
		t.Errorf("expired plan applied: %+v", aerr)
	}
}
