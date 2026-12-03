package inventory

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// Ops, scopes and codes used by actions.
const (
	OpEnable  = "enable"
	OpDisable = "disable"
	OpUpdate  = "update"
	OpRemove  = "remove"

	ScopeClaudeCode = AppClaudeCode
	ScopeT3         = AppT3
	ScopeDesktop    = AppDesktop
	ScopeEverywhere = "everywhere"

	KindEdit    = "edit"
	KindCommand = "command"
	KindMove    = "move"

	ReasonAlreadyEnabled  = "already_enabled"
	ReasonAlreadyDisabled = "already_disabled"
	ReasonNotUserScope    = "not_user_scope"
	ReasonManagedByOrg    = "managed_by_org"
	ReasonNoCLI           = "no_cli"
	ReasonAppNotInstalled = "app_not_installed"
	ReasonLinkedFolder    = "linked_folder"
	ReasonMissingConfig   = "missing_config"

	WarnT3OverrideWins   = "t3_override_wins"
	WarnFileCreated      = "file_created"
	WarnNoReinstall      = "restore_does_not_reinstall"
	WarnPluginStillOff   = "plugin_disabled"
	WarnMayPromptCommand = "may_need_confirmation"
)

// Action is one operation the dashboard may offer on a node. Scopes that
// share the same availability are grouped; a scope whose availability differs
// gets its own Action with the same op.
type Action struct {
	Op        string   `json:"op"`
	Scopes    []string `json:"scopes"`
	Available bool     `json:"available"`
	Reason    string   `json:"reason,omitempty"`
}

// Runner runs argv without a shell and returns combined output and the exit
// code. err is set only when the program could not run at all.
type Runner func(ctx context.Context, argv []string) (out []byte, exitCode int, err error)

// EngineOptions configures actions, backups and health checks. Every field
// can be replaced in tests.
type EngineOptions struct {
	Scan          Options
	BackupRoot    string
	Run           Runner
	LookPath      func(string) (string, error)
	Now           func() time.Time
	CommandTO     time.Duration
	HealthTO      time.Duration
	PlanTTL       time.Duration
	HealthWorkers int
	KillTree      func(pid int)
}

// DefaultEngineOptions resolves paths from the environment.
func DefaultEngineOptions() EngineOptions {
	o := DefaultOptions()
	return EngineOptions{Scan: o, BackupRoot: filepath.Join(o.Home, ".cli-proxy-api", "installed-backups")}
}

// Engine previews and applies changes, keeps backups and runs health checks.
type Engine struct {
	o EngineOptions

	mu    sync.Mutex
	plans map[string]*Plan

	applyMu sync.Mutex

	hmu    sync.Mutex
	health map[string]Health
}

// NewEngine fills defaults into o.
func NewEngine(o EngineOptions) *Engine {
	if o.LookPath == nil {
		o.LookPath = exec.LookPath
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.CommandTO <= 0 {
		o.CommandTO = 120 * time.Second
	}
	if o.HealthTO <= 0 {
		o.HealthTO = 20 * time.Second
	}
	if o.PlanTTL <= 0 {
		o.PlanTTL = 10 * time.Minute
	}
	if o.HealthWorkers <= 0 {
		o.HealthWorkers = 4
	}
	if o.KillTree == nil {
		o.KillTree = killTree
	}
	if o.Run == nil {
		o.Run = execRunner(o.LookPath, o.KillTree)
	}
	return &Engine{o: o, plans: map[string]*Plan{}, health: map[string]Health{}}
}

// ActionError is an error with an HTTP status and codes for the response.
type ActionError struct {
	Status int
	Code   string
	Reason string
}

func (e *ActionError) Error() string { return e.Code }

func actErr(status int, code, reason string) *ActionError {
	return &ActionError{Status: status, Code: code, Reason: reason}
}

// ---- config state ----

// cfgState is a fresh read of the files actions edit.
type cfgState struct {
	settingsPath, overridesPath, desktopPath string
	settings, overrides, desktop             map[string]any
	t3, cli                                  bool
}

func (e *Engine) state() *cfgState {
	o := e.o.Scan
	st := &cfgState{
		settingsPath:  filepath.Join(o.ClaudeDir, "settings.json"),
		overridesPath: filepath.Join(o.ClaudeDir, "t3-claude-overrides.json"),
	}
	if o.AppData != "" {
		st.desktopPath = filepath.Join(o.AppData, "Claude", "claude_desktop_config.json")
		st.desktop = readMap(st.desktopPath)
	}
	st.settings = readMap(st.settingsPath)
	st.overrides = readMap(st.overridesPath)
	st.t3 = o.Home != "" && isDir(filepath.Join(o.Home, ".t3", "userdata"))
	_, err := e.o.LookPath("claude")
	st.cli = err == nil
	return st
}

func (st *cfgState) ccOn(pid string) bool {
	v, _ := asMap(st.settings["enabledPlugins"])[pid].(bool)
	return v
}

func (st *cfgState) t3On(pid string) bool {
	if v, ok := asMap(st.overrides["enabledPlugins"])[pid].(bool); ok {
		return v
	}
	return st.ccOn(pid)
}

// skillOffKeys lists the skillOverrides keys that currently switch the skill
// off, matching the scanner: plugin skills by "plugin:skill" or bare name,
// personal skills by the part after the last colon.
func (st *cfgState) skillOffKeys(m *nodeMeta) []string {
	var keys []string
	for k, v := range asMap(st.overrides["skillOverrides"]) {
		if v != "off" {
			continue
		}
		switch m.kind {
		case kindSkillPlugin:
			if k == m.plugin+":"+m.name || k == m.name {
				keys = append(keys, k)
			}
		case kindSkillUser:
			if k[strings.LastIndex(k, ":")+1:] == m.name {
				keys = append(keys, k)
			}
		}
	}
	sort.Strings(keys)
	return keys
}

// ---- availability ----

type scopeAvail struct {
	scope  string
	ok     bool
	reason string
}

func avail(scope string, ok bool, reason string) scopeAvail {
	if ok {
		reason = ""
	}
	return scopeAvail{scope, ok, reason}
}

// group folds per-scope availability into Actions, keeping scope order.
func group(op string, items []scopeAvail) []Action {
	var out []Action
	for _, it := range items {
		merged := false
		for i := range out {
			if out[i].Available == it.ok && out[i].Reason == it.reason {
				out[i].Scopes = append(out[i].Scopes, it.scope)
				merged = true
				break
			}
		}
		if !merged {
			out = append(out, Action{Op: op, Scopes: []string{it.scope}, Available: it.ok, Reason: it.reason})
		}
	}
	return out
}

func blocked(reason string, ops map[string][]string, order ...string) []Action {
	var out []Action
	for _, op := range order {
		out = append(out, Action{Op: op, Scopes: ops[op], Available: false, Reason: reason})
	}
	return out
}

// scopesFor is the per-op availability of n, or nil when n supports no op.
func (st *cfgState) scopesFor(n *Node, op string) []scopeAvail {
	m := n.meta
	if m == nil {
		return nil
	}
	want := op == OpEnable
	already := ReasonAlreadyDisabled
	if want {
		already = ReasonAlreadyEnabled
	}
	cli := func(scope string) []scopeAvail { return []scopeAvail{avail(scope, st.cli, ReasonNoCLI)} }
	switch m.kind {
	case kindPlugin:
		switch op {
		case OpEnable, OpDisable:
			cc := st.ccOn(m.pid) != want
			t3 := st.t3 && st.t3On(m.pid) != want
			t3Reason := already
			if !st.t3 {
				t3Reason = ReasonAppNotInstalled
			}
			every := cc || t3
			if !st.t3 {
				every = false
			}
			return []scopeAvail{avail(ScopeClaudeCode, cc, already), avail(ScopeT3, t3, t3Reason), avail(ScopeEverywhere, every, t3Reason)}
		case OpUpdate, OpRemove:
			return cli(ScopeClaudeCode)
		}
	case kindSkillPlugin, kindSkillUser:
		switch op {
		case OpEnable, OpDisable:
			if !st.t3 {
				return []scopeAvail{avail(ScopeT3, false, ReasonAppNotInstalled)}
			}
			off := len(st.skillOffKeys(m)) > 0
			return []scopeAvail{avail(ScopeT3, off == want, already)}
		case OpRemove:
			if m.kind != kindSkillUser {
				return nil
			}
			return []scopeAvail{avail(ScopeClaudeCode, !linkedBelow(m.root, m.path), ReasonLinkedFolder)}
		}
	case kindMCPUser:
		if op == OpRemove {
			return cli(ScopeClaudeCode)
		}
	case kindMCPDesktop:
		if op == OpRemove {
			_, ok := asMap(st.desktop["mcpServers"])[m.name]
			return []scopeAvail{avail(ScopeDesktop, ok, ReasonMissingConfig)}
		}
	case kindMarketplace:
		if op == OpUpdate {
			return cli(ScopeClaudeCode)
		}
	}
	return nil
}

// actionsFor computes the Actions shown on n.
func (st *cfgState) actionsFor(n *Node) []Action {
	m := n.meta
	if m == nil {
		return []Action{}
	}
	switch m.kind {
	case kindSynced:
		return blocked(ReasonSyncedFromClaudeAI, map[string][]string{
			OpEnable: {ScopeClaudeCode, ScopeT3}, OpDisable: {ScopeClaudeCode, ScopeT3}, OpRemove: {ScopeClaudeCode}},
			OpEnable, OpDisable, OpRemove)
	case kindSyncedSkill:
		return blocked(ReasonSyncedFromClaudeAI, map[string][]string{OpEnable: {ScopeT3}, OpDisable: {ScopeT3}}, OpEnable, OpDisable)
	case kindMCPProject:
		return blocked(ReasonNotUserScope, map[string][]string{OpRemove: {ScopeClaudeCode}}, OpRemove)
	case kindPlugin:
		if m.scope != "user" {
			reason := ReasonNotUserScope
			if m.scope == "managed" {
				reason = ReasonManagedByOrg
			}
			return blocked(reason, map[string][]string{
				OpEnable: {ScopeClaudeCode, ScopeT3, ScopeEverywhere}, OpDisable: {ScopeClaudeCode, ScopeT3, ScopeEverywhere},
				OpUpdate: {ScopeClaudeCode}, OpRemove: {ScopeClaudeCode}}, OpEnable, OpDisable, OpUpdate, OpRemove)
		}
	}
	out := []Action{}
	for _, op := range []string{OpEnable, OpDisable, OpUpdate, OpRemove} {
		if items := st.scopesFor(n, op); items != nil {
			out = append(out, group(op, items)...)
		}
	}
	return out
}

// Annotate fills nodes[].actions from a fresh read of the config files.
func (e *Engine) Annotate(inv *Inventory) {
	st := e.state()
	for _, n := range inv.Nodes {
		n.Actions = st.actionsFor(n)
	}
}

// linkedBelow reports whether path or any folder between root and path is a
// symlink or junction; moving those would move the link, not the skill.
func linkedBelow(root, path string) bool {
	rel, err := filepath.Rel(root, path)
	if err != nil || strings.HasPrefix(rel, "..") {
		return true
	}
	cur := root
	for _, part := range strings.Split(rel, string(filepath.Separator)) {
		cur = filepath.Join(cur, part)
		st, err := os.Lstat(cur)
		if err != nil || st.Mode()&fs.ModeSymlink != 0 || st.Mode()&fs.ModeIrregular != 0 {
			return true
		}
	}
	return false
}

// ---- plans ----

// PlanFile is one file (or folder, for move) a plan touches.
type PlanFile struct {
	Path         string `json:"path"`
	SHA256Before string `json:"sha256_before"`
	Diff         string `json:"diff"`
}

// Plan is a previewed change waiting for apply.
type Plan struct {
	ID       string     `json:"plan_id"`
	NodeID   string     `json:"node_id"`
	Op       string     `json:"op"`
	Scope    string     `json:"scope"`
	Kind     string     `json:"kind"`
	Files    []PlanFile `json:"files"`
	Command  []string   `json:"command,omitempty"`
	Restart  []string   `json:"restart"`
	Warnings []string   `json:"warnings"`

	after   map[string][]byte // edit: new content per path
	move    string            // move: folder to move into the backup
	expires time.Time
}

func findNode(inv *Inventory, id string) *Node {
	if inv == nil {
		return nil
	}
	for _, n := range inv.Nodes {
		if n.ID == id {
			return n
		}
	}
	return nil
}

func validScope(s string) bool {
	switch s {
	case ScopeClaudeCode, ScopeT3, ScopeDesktop, ScopeEverywhere:
		return true
	}
	return false
}

func validOp(s string) bool {
	switch s {
	case OpEnable, OpDisable, OpUpdate, OpRemove:
		return true
	}
	return false
}

// Preview builds a plan for op on node in scope. inv supplies the node; the
// files are read fresh.
func (e *Engine) Preview(inv *Inventory, nodeID, op, scope string) (*Plan, *ActionError) {
	n := findNode(inv, nodeID)
	if n == nil {
		return nil, actErr(400, "unknown_node", "")
	}
	if !validOp(op) {
		return nil, actErr(400, "unsupported_op", "")
	}
	if !validScope(scope) {
		return nil, actErr(400, "bad_scope", "")
	}
	st := e.state()
	var match *Action
	for _, a := range st.actionsFor(n) {
		if a.Op != op {
			continue
		}
		for _, s := range a.Scopes {
			if s == scope {
				a := a
				match = &a
			}
		}
	}
	if match == nil {
		for _, a := range st.actionsFor(n) {
			if a.Op == op {
				return nil, actErr(400, "bad_scope", "")
			}
		}
		return nil, actErr(400, "unsupported_op", "")
	}
	if !match.Available {
		return nil, actErr(409, "not_available", match.Reason)
	}

	p := &Plan{NodeID: nodeID, Op: op, Scope: scope, Restart: []string{}, Warnings: []string{}, after: map[string][]byte{}}
	m := n.meta
	o := e.o.Scan
	var err error
	switch m.kind {
	case kindPlugin:
		switch op {
		case OpEnable, OpDisable:
			p.Kind = KindEdit
			val := "false"
			if op == OpEnable {
				val = "true"
			}
			if scope == ScopeClaudeCode || scope == ScopeEverywhere {
				err = p.edit(st.settingsPath, func(doc string) (string, error) {
					return jsonSet(doc, []string{"enabledPlugins", m.pid}, val)
				})
				p.addRestart(AppClaudeCode)
				if _, ok := asMap(st.overrides["enabledPlugins"])[m.pid].(bool); ok && scope == ScopeClaudeCode && st.t3 {
					p.Warnings = append(p.Warnings, WarnT3OverrideWins)
				} else if st.t3 {
					p.addRestart(AppT3)
				}
			}
			if err == nil && (scope == ScopeT3 || scope == ScopeEverywhere) {
				err = p.edit(st.overridesPath, func(doc string) (string, error) {
					return jsonSet(doc, []string{"enabledPlugins", m.pid}, val)
				})
				p.addRestart(AppT3)
			}
		case OpUpdate:
			p.Kind = KindCommand
			p.Command = []string{"claude", "plugin", "update", m.pid}
			p.Warnings = append(p.Warnings, WarnMayPromptCommand)
			err = p.backupFiles(st.settingsPath, filepath.Join(o.ClaudeDir, "plugins", "installed_plugins.json"))
			p.addRestart(AppClaudeCode, AppT3)
		case OpRemove:
			p.Kind = KindCommand
			p.Command = []string{"claude", "plugin", "uninstall", m.pid}
			p.Warnings = append(p.Warnings, WarnNoReinstall)
			err = p.backupFiles(st.settingsPath, filepath.Join(o.ClaudeDir, "plugins", "installed_plugins.json"))
			p.addRestart(AppClaudeCode, AppT3)
		}
	case kindSkillPlugin, kindSkillUser:
		switch op {
		case OpEnable, OpDisable:
			p.Kind = KindEdit
			keys := st.skillOffKeys(m)
			err = p.edit(st.overridesPath, func(doc string) (string, error) {
				if op == OpDisable {
					key := m.name
					if m.kind == kindSkillPlugin {
						key = m.plugin + ":" + m.name
					}
					return jsonSet(doc, []string{"skillOverrides", key}, `"off"`)
				}
				for _, k := range keys {
					var err error
					if doc, err = jsonDelete(doc, []string{"skillOverrides", k}); err != nil {
						return "", err
					}
				}
				return doc, nil
			})
			if m.kind == kindSkillPlugin && op == OpEnable && !st.t3On(m.pid) {
				p.Warnings = append(p.Warnings, WarnPluginStillOff)
			}
			p.addRestart(AppT3)
		case OpRemove:
			p.Kind = KindMove
			p.move = m.path
			sum, herr := hashPath(m.path)
			err = herr
			p.Files = append(p.Files, PlanFile{Path: m.path, SHA256Before: sum})
			p.addRestart(AppClaudeCode, AppT3)
		}
	case kindMCPUser:
		p.Kind = KindCommand
		p.Command = []string{"claude", "mcp", "remove", "-s", "user", m.name}
		cj := filepath.Join(o.ClaudeDir, ".claude.json")
		if !isFile(cj) && filepath.Base(o.ClaudeDir) == ".claude" {
			cj = filepath.Join(filepath.Dir(o.ClaudeDir), ".claude.json")
		}
		err = p.backupFiles(cj)
		p.addRestart(AppClaudeCode, AppT3)
	case kindMCPDesktop:
		p.Kind = KindEdit
		err = p.edit(st.desktopPath, func(doc string) (string, error) {
			return jsonDelete(doc, []string{"mcpServers", m.name})
		})
		p.addRestart(AppDesktop)
	case kindMarketplace:
		p.Kind = KindCommand
		p.Command = []string{"claude", "plugin", "marketplace", "update", m.name}
		err = p.backupFiles(filepath.Join(o.ClaudeDir, "plugins", "known_marketplaces.json"))
		p.addRestart(AppClaudeCode, AppT3)
	default:
		return nil, actErr(400, "unsupported_op", "")
	}
	if err != nil {
		return nil, actErr(409, "not_available", "config_unreadable")
	}
	p.ID = newID()
	p.expires = e.o.Now().Add(e.o.PlanTTL)
	e.mu.Lock()
	for id, old := range e.plans {
		if e.o.Now().After(old.expires) {
			delete(e.plans, id)
		}
	}
	e.plans[p.ID] = p
	e.mu.Unlock()
	return p, nil
}

func (p *Plan) addRestart(apps ...string) {
	for _, a := range apps {
		found := false
		for _, r := range p.Restart {
			found = found || r == a
		}
		if !found {
			p.Restart = append(p.Restart, a)
		}
	}
}

// edit reads path, applies fn and records the new content and a masked diff.
// Two edits of one path chain.
func (p *Plan) edit(path string, fn func(string) (string, error)) error {
	before, err := os.ReadFile(path)
	exists := err == nil
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if !exists {
		p.Warnings = append(p.Warnings, WarnFileCreated)
	}
	after, err := fn(string(before))
	if err != nil {
		return err
	}
	p.after[path] = []byte(after)
	diff := unifiedDiff(filepath.Base(path), maskJSON(string(before)), maskJSON(after))
	p.Files = append(p.Files, PlanFile{Path: path, SHA256Before: hashBytes(before, exists), Diff: diff})
	return nil
}

func (p *Plan) backupFiles(paths ...string) error {
	for _, path := range paths {
		sum, err := hashPath(path)
		if err != nil {
			return err
		}
		p.Files = append(p.Files, PlanFile{Path: path, SHA256Before: sum})
	}
	return nil
}

func hashBytes(b []byte, exists bool) string {
	if !exists {
		return ""
	}
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

// hashPath hashes a file, or a folder as its sorted relative paths and file
// contents. A missing path hashes to "".
func hashPath(path string) (string, error) {
	st, err := os.Stat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if !st.IsDir() {
		b, err := os.ReadFile(path)
		if err != nil {
			return "", err
		}
		return hashBytes(b, true), nil
	}
	h := sha256.New()
	err = filepath.WalkDir(path, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(path, p)
		_, _ = h.Write([]byte(filepath.ToSlash(rel) + "\x00"))
		if d.Type().IsRegular() {
			b, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			s := sha256.Sum256(b)
			_, _ = h.Write(s[:])
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func newID() string {
	var b [12]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// ApplyResult is the response of Apply.
type ApplyResult struct {
	OK       bool     `json:"ok"`
	BackupID string   `json:"backup_id"`
	Changed  []string `json:"changed,omitempty"`
	Output   string   `json:"output,omitempty"`
	Error    string   `json:"error,omitempty"`
	Restart  []string `json:"restart"`
}

const outputMax = 4 << 10

// Apply runs a previewed plan once. Every file is re-hashed first; any change
// since preview aborts before anything is written.
func (e *Engine) Apply(ctx context.Context, planID string) (*ApplyResult, *ActionError) {
	e.mu.Lock()
	p := e.plans[planID]
	if p != nil && e.o.Now().After(p.expires) {
		delete(e.plans, planID)
		p = nil
	}
	e.mu.Unlock()
	if p == nil {
		return nil, actErr(400, "unknown_plan", "")
	}
	e.applyMu.Lock()
	defer e.applyMu.Unlock()
	for _, f := range p.Files {
		sum, err := hashPath(f.Path)
		if err != nil || sum != f.SHA256Before {
			return nil, actErr(409, "changed_since_preview", "")
		}
	}
	e.mu.Lock()
	delete(e.plans, planID)
	e.mu.Unlock()

	paths := make([]string, len(p.Files))
	for i, f := range p.Files {
		paths[i] = f.Path
	}
	res := &ApplyResult{Restart: p.Restart}
	switch p.Kind {
	case KindEdit:
		b, err := e.backup(p.NodeID, p.Op, p.Scope, paths, false)
		if err != nil {
			return nil, actErr(500, "backup_failed", "")
		}
		res.BackupID = b
		for _, path := range paths {
			if err := atomicWrite(path, p.after[path]); err != nil {
				return nil, actErr(500, "write_failed", "")
			}
			res.Changed = append(res.Changed, path)
		}
		res.OK = true
	case KindMove:
		b, err := e.backup(p.NodeID, p.Op, p.Scope, paths, true)
		if err != nil {
			return nil, actErr(500, "backup_failed", "")
		}
		res.BackupID, res.OK, res.Changed = b, true, paths
	case KindCommand:
		if _, err := e.o.LookPath(p.Command[0]); err != nil {
			return nil, actErr(409, "not_available", ReasonNoCLI)
		}
		b, err := e.backup(p.NodeID, p.Op, p.Scope, paths, false)
		if err != nil {
			return nil, actErr(500, "backup_failed", "")
		}
		res.BackupID = b
		cctx, cancel := context.WithTimeout(ctx, e.o.CommandTO)
		defer cancel()
		out, code, runErr := e.o.Run(cctx, p.Command)
		res.Output = trimOutput(maskText(string(out)))
		if runErr != nil || code != 0 {
			res.Error = "command_failed"
			return res, nil
		}
		res.OK = true
		for _, path := range paths {
			if sum, _ := hashPath(path); sum != hashOf(p.Files, path) {
				res.Changed = append(res.Changed, path)
			}
		}
	}
	return res, nil
}

func hashOf(files []PlanFile, path string) string {
	for _, f := range files {
		if f.Path == path {
			return f.SHA256Before
		}
	}
	return ""
}

func trimOutput(s string) string {
	s = strings.TrimSpace(s)
	if len(s) > outputMax {
		s = s[len(s)-outputMax:]
	}
	return s
}

// atomicWrite writes b to a temp file next to path and renames it over path.
func atomicWrite(path string, b []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	mode := fs.FileMode(0o644)
	if st, err := os.Stat(path); err == nil {
		mode = st.Mode().Perm()
	}
	f, err := os.CreateTemp(dir, "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer func() { _ = os.Remove(tmp) }()
	if _, err := f.Write(b); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	_ = os.Chmod(tmp, mode)
	return os.Rename(tmp, path)
}

// execRunner runs argv[0] from PATH with the process environment, no shell,
// and kills the whole tree on timeout.
func execRunner(lookPath func(string) (string, error), kill func(int)) Runner {
	return func(ctx context.Context, argv []string) ([]byte, int, error) {
		bin, err := lookPath(argv[0])
		if err != nil {
			return nil, -1, err
		}
		cmd := exec.Command(bin, argv[1:]...)
		cmd.Env = os.Environ()
		hideWindow(cmd)
		var buf limitedBuffer
		cmd.Stdout, cmd.Stderr = &buf, &buf
		if err := cmd.Start(); err != nil {
			return nil, -1, err
		}
		done := make(chan error, 1)
		go func() { done <- cmd.Wait() }()
		select {
		case err = <-done:
		case <-ctx.Done():
			kill(cmd.Process.Pid)
			<-done
			return buf.Bytes(), -1, ctx.Err()
		}
		if ee := (*exec.ExitError)(nil); errors.As(err, &ee) {
			return buf.Bytes(), ee.ExitCode(), nil
		}
		if err != nil {
			return buf.Bytes(), -1, err
		}
		return buf.Bytes(), 0, nil
	}
}

// limitedBuffer keeps the last 64 KB written to it.
type limitedBuffer struct {
	mu  sync.Mutex
	buf []byte
}

func (l *limitedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.buf = append(l.buf, p...)
	if over := len(l.buf) - 64<<10; over > 0 {
		l.buf = l.buf[over:]
	}
	return len(p), nil
}

func (l *limitedBuffer) Bytes() []byte {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]byte(nil), l.buf...)
}
