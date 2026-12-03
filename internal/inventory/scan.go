package inventory

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

const (
	defaultSizeBudget = 10 * time.Second
	descMax           = 400
)

// heavyMarketplaceBytes is the folder size above which a marketplace is flagged.
var heavyMarketplaceBytes int64 = 200 << 20

var allApps = []string{AppClaudeCode, AppT3, AppDesktop, AppCodex, AppVSCode, AppCursor, AppGemini, AppOpenCode}

type scanner struct {
	o       Options
	nodes   []*Node
	idx     map[string]*Node
	edges   [][2]string
	jobs    []sizeJob
	dupKeys map[string]string // node id -> normalised MCP target
	apps    map[string]string // app id -> config path when installed
	t3      bool
	over    map[string]any // t3-claude-overrides.json
	emails  map[string]string
}

// proxyAccountEmails maps Claude account ids to emails from this proxy's own
// claude-*.json credentials. Only those two fields are read; tokens are not.
func (s *scanner) proxyAccountEmails() map[string]string {
	if s.emails != nil {
		return s.emails
	}
	s.emails = map[string]string{}
	if s.o.ProxyAuthDir == "" {
		return s.emails
	}
	files, _ := filepath.Glob(filepath.Join(s.o.ProxyAuthDir, "claude-*.json"))
	for _, f := range files {
		m := readMap(f)
		id, email := strings.ToLower(asStr(m["account_uuid"])), asStr(m["email"])
		if id != "" && email != "" {
			s.emails[id] = email
		}
	}
	return s.emails
}

// Scan reads the agent tooling under the directories in o. A missing app or
// file is reported as not installed or skipped; it is never an error.
func Scan(o Options) (*Inventory, error) {
	start := time.Now()
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.SizeBudget <= 0 {
		o.SizeBudget = defaultSizeBudget
	}
	s := &scanner{o: o, idx: map[string]*Node{}, dupKeys: map[string]string{}, apps: map[string]string{}}
	s.detectApps()
	if _, ok := s.apps[AppClaudeCode]; ok {
		s.claudeCode()
	}
	s.desktop()
	s.codex()
	s.jsonClients()
	runSizeJobs(s.jobs, o.SizeBudget)
	s.flagHeavy()
	s.flagDuplicates()
	s.rollUpSourceLoads()

	inv := &Inventory{Nodes: s.nodes, Edges: s.edges, Apps: []App{}}
	if inv.Nodes == nil {
		inv.Nodes = []*Node{}
	}
	if inv.Edges == nil {
		inv.Edges = [][2]string{}
	}
	for _, id := range allApps {
		p, ok := s.apps[id]
		inv.Apps = append(inv.Apps, App{ID: id, Installed: ok, ConfigPath: p})
	}
	inv.GeneratedAt = o.Now().Format(time.RFC3339)
	inv.ScanMs = time.Since(start).Milliseconds()
	return inv, nil
}

func (s *scanner) detectApps() {
	home := s.o.Home
	candidates := map[string]string{AppClaudeCode: s.o.ClaudeDir, AppCodex: s.o.CodexDir}
	if home != "" {
		candidates[AppT3] = filepath.Join(home, ".t3", "userdata")
		candidates[AppCursor] = filepath.Join(home, ".cursor")
		candidates[AppGemini] = filepath.Join(home, ".gemini")
		candidates[AppOpenCode] = filepath.Join(home, ".config", "opencode")
	}
	if s.o.AppData != "" {
		candidates[AppDesktop] = filepath.Join(s.o.AppData, "Claude")
		candidates[AppVSCode] = filepath.Join(s.o.AppData, "Code", "User")
	}
	for id, p := range candidates {
		if p != "" && isDir(p) {
			s.apps[id] = p
		}
	}
	_, s.t3 = s.apps[AppT3]
}

// ---- graph helpers ----

func (s *scanner) node(id, typ, name string) *Node {
	base := id
	for n := 2; s.idx[id] != nil; n++ {
		id = fmt.Sprintf("%s#%d", base, n)
	}
	n := &Node{
		ID: id, Type: typ, Name: name,
		Loads:   map[string]string{AppClaudeCode: NA, AppT3: NA, AppDesktop: NA, AppCodex: NA, AppVSCode: NA},
		Reasons: map[string]string{},
		Facts:   map[string]any{},
		Flags:   []Flag{},
		Actions: []Action{},
	}
	s.idx[id] = n
	s.nodes = append(s.nodes, n)
	return n
}

func (s *scanner) link(parent, child *Node) {
	s.edges = append(s.edges, [2]string{parent.ID, child.ID})
}

func (n *Node) set(app, state, reason string) {
	n.Loads[app] = state
	if reason != "" {
		n.Reasons[app] = reason
	} else {
		delete(n.Reasons, app)
	}
}

func (n *Node) inherit(from *Node) {
	for k, v := range from.Loads {
		n.Loads[k] = v
	}
	for k, v := range from.Reasons {
		n.Reasons[k] = v
	}
}

func (s *scanner) source(id, name, group, kind, path string) *Node {
	n := s.node(id, TypeSource, name)
	n.Group, n.SourceKind = group, kind
	if path != "" {
		n.Facts["path"] = path
	}
	return n
}

func (s *scanner) measure(n *Node, path string) {
	if isDir(path) {
		s.jobs = append(s.jobs, sizeJob{node: n, path: path})
	}
}

func (s *scanner) mcpNode(id, name string, raw rawServer, definedIn string) *Node {
	info := summarizeMCP(raw)
	n := s.node(id, TypeMCP, name)
	n.Facts["transport"] = info.Transport
	n.Facts["target"] = info.Target
	if len(info.EnvKeys) > 0 {
		n.Facts["env_keys"] = info.EnvKeys
	}
	n.Facts["secrets_masked"] = info.Masked
	n.Facts["defined_in"] = definedIn
	if !info.Valid {
		n.Flags = append(n.Flags, Flag{Level: "bad", Code: FlagMCPConfigInvalid})
	} else if info.DupKey != "" {
		// ${CLAUDE_PLUGIN_ROOT} differs per plugin; resolve it to the plugin so two
		// plugins' unrelated server/index.mjs files are not called duplicates.
		key := strings.ReplaceAll(info.DupKey, "${claude_plugin_root}", strings.TrimSuffix(id, name))
		s.dupKeys[n.ID] = key
	}
	return n
}

func (s *scanner) mcpFromMap(servers map[string]any, idPrefix, definedIn string, parent *Node, setup func(*Node)) {
	for _, name := range sortedKeys(servers) {
		m := asMap(servers[name])
		if m == nil {
			continue
		}
		n := s.mcpNode(idPrefix+name, name, serverFromMap(m), definedIn)
		n.meta = &nodeMeta{kind: kindMCPOther, name: name, server: m}
		setup(n)
		if parent != nil {
			s.link(parent, n)
		}
	}
}

// ---- Claude Code ----

type claudeCtx struct {
	dir        string
	settings   map[string]any
	enabled    map[string]any
	skillFull  map[string]bool
	skillShort map[string]bool
	syncOff    bool
}

func (s *scanner) claudeCode() {
	c := &claudeCtx{dir: s.o.ClaudeDir, skillFull: map[string]bool{}, skillShort: map[string]bool{}}
	c.settings = readMap(filepath.Join(c.dir, "settings.json"))
	c.enabled = asMap(c.settings["enabledPlugins"])
	s.over = readMap(filepath.Join(c.dir, "t3-claude-overrides.json"))
	for k, v := range asMap(s.over["skillOverrides"]) {
		if v == "off" {
			c.skillFull[k] = true
			c.skillShort[k[strings.LastIndex(k, ":")+1:]] = true
		}
	}
	if v, ok := s.over["syncClaudeAiPlugins"].(bool); ok && !v {
		c.syncOff = true
	}

	cj := readMap(filepath.Join(c.dir, ".claude.json"))
	cjPath := filepath.Join(c.dir, ".claude.json")
	if cj == nil && filepath.Base(c.dir) == ".claude" {
		cjPath = filepath.Join(filepath.Dir(c.dir), ".claude.json")
		cj = readMap(cjPath)
	}

	s.marketplacesAndPlugins(c)
	s.personalSkills(c)
	s.syncBuckets(c, asMap(cj["oauthAccount"]))
	s.settingsHooks(c)
	s.claudeJSONMCP(cj, cjPath)
}

func (s *scanner) t3Plugin(pid string, settingsOn bool) (string, string) {
	if !s.t3 {
		return NA, ""
	}
	if v, ok := asMap(s.over["enabledPlugins"])[pid].(bool); ok {
		if !v {
			return Off, ReasonDisabledByT3
		}
		return On, ReasonEnabledInSettings
	}
	if settingsOn {
		return On, ReasonInherited
	}
	return Off, ReasonDisabledInSettings
}

func (s *scanner) pluginLoads(n *Node, c *claudeCtx, pid string) {
	on, _ := c.enabled[pid].(bool)
	if on {
		n.set(AppClaudeCode, On, ReasonEnabledInSettings)
	} else {
		n.set(AppClaudeCode, Off, ReasonDisabledInSettings)
	}
	st, why := s.t3Plugin(pid, on)
	n.set(AppT3, st, why)
	n.set(AppDesktop, NA, ReasonDesktopNoCodePlugin)
}

// applySkillOverride turns a skill off in T3 when skillOverrides says so.
func (s *scanner) applySkillOverride(n *Node, off bool) {
	if off && n.Loads[AppT3] == On {
		n.set(AppT3, Off, ReasonSkillOverrideOff)
	}
}

func (s *scanner) marketplacesAndPlugins(c *claudeCtx) {
	known := readMap(filepath.Join(c.dir, "plugins", "known_marketplaces.json"))
	extra := asMap(c.settings["extraKnownMarketplaces"])
	installed := asMap(readMap(filepath.Join(c.dir, "plugins", "installed_plugins.json"))["plugins"])

	names := map[string]bool{}
	for k := range known {
		names[k] = true
	}
	for k := range extra {
		names[k] = true
	}
	for pid := range installed {
		_, mk, _ := strings.Cut(pid, "@")
		if mk != "" {
			names[mk] = true
		}
	}
	mkNames := make([]string, 0, len(names))
	for k := range names {
		mkNames = append(mkNames, k)
	}
	sort.Strings(mkNames)

	// plugin ids per marketplace
	pids := make([]string, 0, len(installed))
	for pid := range installed {
		pids = append(pids, pid)
	}
	sort.Strings(pids)
	installedByMk := map[string]map[string]bool{}
	for _, pid := range pids {
		name, mk, _ := strings.Cut(pid, "@")
		if installedByMk[mk] == nil {
			installedByMk[mk] = map[string]bool{}
		}
		installedByMk[mk][name] = true
	}

	marketNodes := map[string]*Node{}
	offeredDesc := map[string]map[string]string{}
	sources := map[string]*Node{}
	for _, mk := range mkNames {
		entry := asMap(known[mk])
		if entry == nil {
			entry = asMap(extra[mk])
		}
		src := asMap(entry["source"])
		repo, kind := "", "github"
		switch {
		case asStr(src["repo"]) != "":
			repo = asStr(src["repo"])
		case asStr(src["url"]) != "":
			repo, _ = sanitizeURL(asStr(src["url"]))
		case asStr(src["path"]) != "":
			repo, kind = asStr(src["path"]), "folder"
		}
		loc := asStr(entry["installLocation"])
		if loc == "" {
			loc = filepath.Join(c.dir, "plugins", "marketplaces", mk)
		}
		manifest := readMap(filepath.Join(loc, ".claude-plugin", "marketplace.json"))

		m := s.node("mk:"+mk, TypeMarketplace, mk)
		m.meta = &nodeMeta{kind: kindMarketplace, name: mk}
		var offered []Offered
		offeredDesc[mk] = map[string]string{}
		for _, p := range asList(manifest["plugins"]) {
			pm := asMap(p)
			name := asStr(pm["name"])
			if name == "" {
				continue
			}
			offeredDesc[mk][name] = asStr(pm["description"])
			offered = append(offered, Offered{Name: name, Description: truncate(asStr(pm["description"]), 200),
				Category: asStr(pm["category"]), Installed: installedByMk[mk][name]})
		}
		m.Offered = offered
		m.Facts["offered_count"] = len(offered)
		m.Facts["installed_count"] = len(installedByMk[mk])
		m.Facts["path"] = loc
		if owner := asStr(asMap(manifest["owner"])["name"]); owner != "" {
			m.Facts["owner"] = owner
		}
		if repo != "" {
			m.Facts["repository"] = repo
		}
		if v := asStr(entry["lastUpdated"]); v != "" {
			m.Facts["last_refreshed"] = v
		}
		if v, ok := entry["autoUpdate"].(bool); ok {
			m.Facts["auto_update"] = v
		} else {
			m.Facts["auto_update"] = nil
		}
		m.set(AppClaudeCode, On, ReasonEnabledInSettings)
		m.set(AppDesktop, NA, ReasonDesktopNoCodePlugin)
		s.measure(m, loc)
		marketNodes[mk] = m

		sid := "src:" + repo
		if repo == "" {
			sid = "src:local:" + mk
		}
		srcNode := sources[sid]
		if srcNode == nil {
			name := repo
			if name == "" {
				name = mk
			}
			srcNode = s.source(sid, name, "marketplaces", kind, "")
			if kind == "github" && repo != "" {
				srcNode.Facts["repository"] = repo
			} else if repo != "" {
				srcNode.Facts["path"] = repo
			}
			sources[sid] = srcNode
		}
		s.link(srcNode, m)
	}

	t3AllOff := map[string]bool{}
	t3Any := map[string]bool{}
	for _, pid := range pids {
		name, mk, _ := strings.Cut(pid, "@")
		arr := asList(installed[pid])
		inst := asMap(installed[pid])
		if len(arr) > 0 {
			inst = asMap(arr[0])
		}
		path := asStr(inst["installPath"])
		pj := map[string]any(nil)
		if path != "" && isDir(path) {
			pj = readMap(filepath.Join(path, ".claude-plugin", "plugin.json"))
		}
		p := s.node("pl:"+pid, TypePlugin, name)
		s.pluginLoads(p, c, pid)
		desc := asStr(pj["description"])
		if desc == "" {
			desc = offeredDesc[mk][name]
		}
		p.Description = truncate(desc, descMax)
		version := asStr(inst["version"])
		if version == "" {
			version = asStr(pj["version"])
		}
		p.Facts["marketplace"] = mk
		p.Facts["version"] = version
		if v := asStr(inst["gitCommitSha"]); v != "" {
			p.Facts["commit"] = truncate(v, 10)
		}
		scope := asStr(inst["scope"])
		if scope == "" {
			scope = "user"
		}
		p.Facts["scope"] = scope
		p.meta = &nodeMeta{kind: kindPlugin, pid: pid, plugin: name, scope: scope}
		if a := pluginAuthor(pj["author"]); a != "" {
			p.Facts["author"] = a
		}
		if v := asStr(inst["installedAt"]); v != "" {
			p.Facts["installed_at"] = v
		}
		if v := asStr(inst["lastUpdated"]); v != "" {
			p.Facts["updated_at"] = v
		}
		if path != "" {
			p.Facts["path"] = path
			s.measure(p, path)
		}
		if p.Loads[AppT3] != NA {
			t3Any[mk] = true
			if p.Loads[AppT3] == On {
				t3AllOff[mk] = false
			} else if _, seen := t3AllOff[mk]; !seen {
				t3AllOff[mk] = true
			}
		}
		if m := marketNodes[mk]; m != nil {
			s.link(m, p)
		}
		if pj != nil || (path != "" && isDir(path)) {
			s.pluginContents(c, p, pid, name, mk, path, pj)
		}
	}
	for mk, m := range marketNodes {
		switch {
		case !s.t3:
		case t3Any[mk] && t3AllOff[mk]:
			m.set(AppT3, Off, ReasonDisabledByT3)
		default:
			m.set(AppT3, On, ReasonInherited)
		}
	}
}

func pluginAuthor(v any) string {
	if m := asMap(v); m != nil {
		return asStr(m["name"])
	}
	return asStr(v)
}

func (s *scanner) pluginContents(c *claudeCtx, p *Node, pid, name, mk, root string, pj map[string]any) {
	add := func(typ, id, nm, desc string) *Node {
		n := s.node(id, typ, nm)
		n.inherit(p)
		n.Description = truncate(desc, descMax)
		n.Facts["marketplace"] = mk
		s.link(p, n)
		return n
	}
	// skills
	if ents, err := os.ReadDir(filepath.Join(root, "skills")); err == nil {
		for _, e := range ents {
			sk := filepath.Join(root, "skills", e.Name(), "SKILL.md")
			meta, size, ok := readFront(sk)
			if !ok {
				continue
			}
			nm := meta["name"]
			if nm == "" {
				nm = e.Name()
			}
			n := add(TypeSkill, "skill:"+pid+":"+nm, nm, meta["description"])
			n.meta = &nodeMeta{kind: kindSkillPlugin, pid: pid, plugin: name, name: nm}
			n.Facts["context_tokens"] = size / 4
			s.applySkillOverride(n, c.skillFull[name+":"+nm] || c.skillFull[nm])
		}
	}
	// commands
	cmdRoot := filepath.Join(root, "commands")
	_ = filepath.WalkDir(cmdRoot, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.EqualFold(filepath.Ext(path), ".md") {
			return nil
		}
		meta, _, _ := readFront(path)
		rel, _ := filepath.Rel(cmdRoot, path)
		rel = strings.TrimSuffix(filepath.ToSlash(rel), filepath.Ext(rel))
		add(TypeCommand, "command:"+pid+":"+rel, filepath.Base(rel), meta["description"])
		return nil
	})
	// agents
	if ents, err := os.ReadDir(filepath.Join(root, "agents")); err == nil {
		for _, e := range ents {
			if e.IsDir() || !strings.EqualFold(filepath.Ext(e.Name()), ".md") {
				continue
			}
			meta, _, _ := readFront(filepath.Join(root, "agents", e.Name()))
			nm := meta["name"]
			if nm == "" {
				nm = strings.TrimSuffix(e.Name(), filepath.Ext(e.Name()))
			}
			n := add(TypeAgent, "agent:"+pid+":"+nm, nm, meta["description"])
			if meta["model"] != "" {
				n.Facts["model"] = meta["model"]
			}
		}
	}
	// hooks
	hooks := asMap(readMap(filepath.Join(root, "hooks", "hooks.json"))["hooks"])
	s.addHooks(hooks, "hook:"+pid+":", "hooks.json", p, func(h *Node) {
		h.inherit(p)
		h.Facts["marketplace"] = mk
	})
	// MCP servers
	servers := map[string]any{}
	if mj := readMap(filepath.Join(root, ".mcp.json")); mj != nil {
		if sv := asMap(mj["mcpServers"]); sv != nil {
			mj = sv
		}
		for k, v := range mj {
			if asMap(v) != nil {
				servers[k] = v
			}
		}
	}
	definedIn := ".mcp.json"
	if sv := asMap(pj["mcpServers"]); sv != nil {
		for k, v := range sv {
			servers[k] = v
		}
		if len(servers) == len(sv) {
			definedIn = "plugin.json"
		}
	}
	s.mcpFromMap(servers, "mcp:"+pid+":", definedIn, p, func(n *Node) {
		n.meta.kind, n.meta.pid, n.meta.pluginRoot = kindMCPPlugin, pid, root
		n.inherit(p)
		n.Facts["marketplace"] = mk
	})
}

// addHooks adds one node per configured hook command.
func (s *scanner) addHooks(hooks map[string]any, idPrefix, definedIn string, parent *Node, setup func(*Node)) {
	i := 0
	for _, ev := range sortedKeys(hooks) {
		for _, blk := range asList(hooks[ev]) {
			b := asMap(blk)
			matcher := asStr(b["matcher"])
			for _, h := range asList(b["hooks"]) {
				hm := asMap(h)
				name := ev
				if matcher != "" {
					name += " · " + matcher
				}
				n := s.node(fmt.Sprintf("%s%d", idPrefix, i), TypeHook, name)
				i++
				n.Facts["event"] = ev
				n.Facts["matcher"] = matcher
				n.Facts["runs"] = asStr(hm["type"])
				n.Facts["defined_in"] = definedIn
				setup(n)
				s.link(parent, n)
			}
		}
	}
}

func (s *scanner) personalSkills(c *claudeCtx) {
	root := filepath.Join(c.dir, "skills")
	dirs := findSkillDirs(root, 3, func(rel string) bool { return rel == "synced" })
	if len(dirs) == 0 {
		return
	}
	src := s.source("src:local-skills", "Personal skills", "local", "folder", root)
	for _, d := range dirs {
		meta, size, ok := readFront(filepath.Join(d, "SKILL.md"))
		if !ok {
			continue
		}
		nm := meta["name"]
		if nm == "" {
			nm = filepath.Base(d)
		}
		n := s.node("skill:user:"+nm, TypeSkill, nm)
		n.meta = &nodeMeta{kind: kindSkillUser, name: nm, path: d, root: root}
		n.Description = truncate(meta["description"], descMax)
		rel, _ := filepath.Rel(root, d)
		n.Facts["path"] = d
		n.Facts["scope"] = "user"
		n.Facts["context_tokens"] = size / 4
		n.Facts["folder"] = filepath.ToSlash(rel)
		n.set(AppClaudeCode, On, ReasonPersonalSkill)
		if s.t3 {
			n.set(AppT3, On, ReasonPersonalSkill)
		}
		n.set(AppDesktop, NA, "")
		s.applySkillOverride(n, c.skillShort[nm])
		s.link(src, n)
	}
}

func (s *scanner) syncBuckets(c *claudeCtx, acct map[string]any) {
	root := filepath.Join(c.dir, "plugins", "synced")
	ents, err := os.ReadDir(root)
	if err != nil {
		return
	}
	for _, e := range ents {
		base := e.Name()
		bucket := filepath.Join(root, base)
		org, user, ok := strings.Cut(base, "_")
		if !ok || strings.HasPrefix(base, ".") || !isDir(bucket) {
			continue
		}
		sub, _ := os.ReadDir(bucket)
		copies := map[string]int{}
		current := map[string]string{} // plugin -> dir holding its manifest
		plain := map[string]bool{}
		var names []string
		stale, total := 0, 0
		for _, d := range sub {
			if strings.HasPrefix(d.Name(), ".") || !isDir(filepath.Join(bucket, d.Name())) {
				continue
			}
			total++
			nm, gen, hasGen := strings.Cut(d.Name(), "~")
			if hasGen && strings.HasPrefix(gen, "g") {
				stale++
			}
			if copies[nm] == 0 {
				names = append(names, nm)
			}
			copies[nm]++
			// Prefer the unsuffixed folder; otherwise the last (highest) ~gN.
			if !hasGen {
				current[nm], plain[nm] = d.Name(), true
			} else if !plain[nm] {
				current[nm] = d.Name()
			}
		}
		sort.Strings(names)

		label := "claude.ai user " + truncate(user, 8)
		email := ""
		if asStr(acct["accountUuid"]) == user {
			email = asStr(acct["emailAddress"])
		}
		if email == "" {
			email = s.proxyAccountEmails()[strings.ToLower(user)]
		}
		if email != "" {
			label = email
		}
		src := s.source("src:sync:"+base, label, "sync", "claude_ai_sync", bucket)
		src.Facts["organization"] = truncate(org, 8)
		src.Facts["user"] = truncate(user, 8)
		if email != "" {
			src.Facts["account_email"] = email
		}
		src.Facts["copies"] = total
		src.Facts["stale_copies"] = stale
		src.Facts["installed_count"] = len(names)
		src.set(AppClaudeCode, On, ReasonSyncedFromClaudeAI)
		switch {
		case !s.t3:
		case c.syncOff:
			src.set(AppT3, Off, ReasonSyncDisabledInT3)
		default:
			src.set(AppT3, On, ReasonSyncedFromClaudeAI)
		}
		src.set(AppDesktop, On, ReasonProvisionedByOrg)
		s.measure(src, bucket)
		if stale > 0 {
			src.Flags = append(src.Flags, Flag{Level: "info", Code: FlagStaleSyncCopies, Params: map[string]any{"count": stale}})
		}

		for _, nm := range names {
			p := s.node("pl:sync:"+base+":"+nm, TypePlugin, nm)
			p.meta = &nodeMeta{kind: kindSynced, name: nm}
			p.inherit(src)
			p.Facts["copies"] = copies[nm]
			p.Facts["path"] = filepath.Join(bucket, current[nm])
			pj := readMap(filepath.Join(bucket, current[nm], ".claude-plugin", "plugin.json"))
			p.Description = truncate(asStr(pj["description"]), descMax)
			if v := asStr(pj["version"]); v != "" {
				p.Facts["version"] = v
			}
			if a := pluginAuthor(pj["author"]); a != "" {
				p.Facts["author"] = a
			}
			s.link(src, p)
		}
		skillRoot := filepath.Join(c.dir, "skills", "synced", base)
		for _, d := range findSkillDirs(skillRoot, 4, nil) {
			meta, size, ok := readFront(filepath.Join(d, "SKILL.md"))
			if !ok {
				continue
			}
			nm := meta["name"]
			if nm == "" {
				nm = filepath.Base(d)
			}
			n := s.node("skill:sync:"+base+":"+nm, TypeSkill, nm)
			n.meta = &nodeMeta{kind: kindSyncedSkill, name: nm}
			n.inherit(src)
			n.Description = truncate(meta["description"], descMax)
			n.Facts["context_tokens"] = size / 4
			s.link(src, n)
		}
	}
}

func (s *scanner) settingsHooks(c *claudeCtx) {
	hooks := asMap(c.settings["hooks"])
	if len(hooks) == 0 {
		return
	}
	path := filepath.Join(c.dir, "settings.json")
	src := s.source("src:settings", "Claude Code settings", "local", "config_file", path)
	s.addHooks(hooks, "hook:user:", "settings.json", src, func(h *Node) {
		h.set(AppClaudeCode, On, ReasonEnabledInSettings)
		if s.t3 {
			h.set(AppT3, On, ReasonInherited)
		}
		h.set(AppDesktop, NA, "")
	})
}

func (s *scanner) claudeJSONMCP(cj map[string]any, path string) {
	if cj == nil {
		return
	}
	user := asMap(cj["mcpServers"])
	projects := asMap(cj["projects"])
	hasProject := false
	for _, p := range projects {
		if len(asMap(asMap(p)["mcpServers"])) > 0 {
			hasProject = true
		}
	}
	if len(user) == 0 && !hasProject {
		return
	}
	src := s.source("src:claude-json", "Claude Code user config", "local", "config_file", path)
	s.mcpFromMap(user, "mcp:user:", ".claude.json", src, func(n *Node) {
		n.meta.kind = kindMCPUser
		n.Facts["scope"] = "user"
		n.set(AppClaudeCode, On, ReasonUserMCPConfig)
		if s.t3 {
			n.set(AppT3, On, ReasonUserMCPConfig)
		}
	})
	for _, proj := range sortedKeys(projects) {
		servers := asMap(asMap(projects[proj])["mcpServers"])
		s.mcpFromMap(servers, "mcp:project:"+proj+":", ".claude.json", src, func(n *Node) {
			n.meta.kind = kindMCPProject
			n.Facts["scope"] = "project"
			n.Facts["path"] = proj
			n.set(AppClaudeCode, On, ReasonProjectMCPConfig)
			if s.t3 {
				n.set(AppT3, On, ReasonProjectMCPConfig)
			}
		})
	}
}

// ---- other apps ----

func (s *scanner) desktop() {
	dir, ok := s.apps[AppDesktop]
	if !ok {
		return
	}
	cfg := filepath.Join(dir, "claude_desktop_config.json")
	servers := asMap(readMap(cfg)["mcpServers"])
	extRoot := filepath.Join(dir, "Claude Extensions")
	exts, _ := os.ReadDir(extRoot)
	if len(servers) == 0 && len(exts) == 0 {
		return
	}
	src := s.source("src:desktop", "Claude Desktop", "local", "app_config", dir)
	s.mcpFromMap(servers, "mcp:desktop:", "claude_desktop_config.json", src, func(n *Node) {
		n.meta.kind = kindMCPDesktop
		n.set(AppDesktop, On, ReasonDesktopConfig)
	})
	for _, e := range exts {
		p := filepath.Join(extRoot, e.Name())
		if !isDir(p) || strings.HasPrefix(e.Name(), ".") {
			continue
		}
		man := readMap(filepath.Join(p, "manifest.json"))
		nm := asStr(man["display_name"])
		if nm == "" {
			nm = asStr(man["name"])
		}
		if nm == "" {
			nm = e.Name()[strings.LastIndex(e.Name(), ".")+1:]
		}
		n := s.node("ext:desktop:"+e.Name(), TypeExtension, nm)
		n.Description = truncate(asStr(man["description"]), descMax)
		n.Facts["path"] = p
		n.Facts["package"] = e.Name()
		if v := asStr(man["version"]); v != "" {
			n.Facts["version"] = v
		}
		if a := pluginAuthor(man["author"]); a != "" {
			n.Facts["author"] = a
		}
		n.set(AppDesktop, On, ReasonDesktopExtension)
		s.link(src, n)
	}
}

func (s *scanner) codex() {
	dir, ok := s.apps[AppCodex]
	if !ok {
		return
	}
	names, servers := tomlServers(filepath.Join(dir, "config.toml"))
	skills := findSkillDirs(filepath.Join(dir, "skills"), 2, nil)
	if len(names) == 0 && len(skills) == 0 {
		return
	}
	src := s.source("src:codex", "Codex", "local", "app_config", dir)
	for _, nm := range names {
		raw := servers[nm]
		n := s.mcpNode("mcp:codex:"+nm, nm, raw, "config.toml")
		args := make([]any, len(raw.Args))
		for i, a := range raw.Args {
			args[i] = a
		}
		n.meta = &nodeMeta{kind: kindMCPOther, name: nm, envUnread: len(raw.EnvKeys) > 0 || len(raw.HeaderKeys) > 0,
			server: map[string]any{"command": raw.Command, "args": args, "url": raw.URL, "type": raw.Type}}
		n.set(AppCodex, On, ReasonCodexConfig)
		s.link(src, n)
	}
	for _, d := range skills {
		meta, size, ok := readFront(filepath.Join(d, "SKILL.md"))
		if !ok {
			continue
		}
		nm := meta["name"]
		if nm == "" {
			nm = filepath.Base(d)
		}
		n := s.node("skill:codex:"+nm, TypeSkill, nm)
		n.Description = truncate(meta["description"], descMax)
		n.Facts["path"] = d
		n.Facts["context_tokens"] = size / 4
		n.set(AppCodex, On, ReasonPersonalSkill)
		s.link(src, n)
	}
}

// jsonClients reads the MCP-only clients that keep a JSON config.
func (s *scanner) jsonClients() {
	type client struct {
		app, name, file, key, reason string
	}
	clients := []client{
		{AppVSCode, "VS Code", filepath.Join(s.o.AppData, "Code", "User", "mcp.json"), "servers", ReasonVSCodeConfig},
		{AppCursor, "Cursor", filepath.Join(s.o.Home, ".cursor", "mcp.json"), "mcpServers", ReasonCursorConfig},
		{AppGemini, "Gemini CLI", filepath.Join(s.o.Home, ".gemini", "settings.json"), "mcpServers", ReasonUserMCPConfig},
		{AppOpenCode, "OpenCode", filepath.Join(s.o.Home, ".config", "opencode", "opencode.json"), "mcp", ReasonUserMCPConfig},
	}
	for _, c := range clients {
		if _, ok := s.apps[c.app]; !ok {
			continue
		}
		servers := asMap(readMap(c.file)[c.key])
		if len(servers) == 0 {
			continue
		}
		src := s.source("src:"+c.app, c.name, "local", "config_file", c.file)
		s.mcpFromMap(servers, "mcp:"+c.app+":", filepath.Base(c.file), src, func(n *Node) {
			n.set(c.app, On, c.reason)
		})
	}
}

// ---- flags ----

func (s *scanner) flagHeavy() {
	for _, n := range s.nodes {
		if n.Type != TypeMarketplace {
			continue
		}
		if b, ok := n.Facts["bytes"].(int64); ok && b > heavyMarketplaceBytes {
			n.Flags = append(n.Flags, Flag{Level: "warn", Code: FlagHeavyMarketplace, Params: map[string]any{"bytes": b}})
		}
	}
}

func allSynced(g []*Node) bool {
	for _, n := range g {
		if !strings.HasPrefix(n.ID, "pl:sync:") {
			return false
		}
	}
	return true
}

// rollUpSourceLoads gives a source that has no load state of its own the
// combined state of its direct children for each app: on if any child loads,
// off if children exist there but all are blocked, n/a otherwise.
func (s *scanner) rollUpSourceLoads() {
	kids := map[string][]*Node{}
	for _, e := range s.edges {
		if c := s.idx[e[1]]; c != nil {
			kids[e[0]] = append(kids[e[0]], c)
		}
	}
	for _, n := range s.nodes {
		if n.Type != TypeSource {
			continue
		}
		set := false
		for _, v := range n.Loads {
			if v != "na" {
				set = true
				break
			}
		}
		if set || len(kids[n.ID]) == 0 {
			continue
		}
		loads := map[string]string{}
		for app := range n.Loads {
			loads[app] = "na"
		}
		for _, c := range kids[n.ID] {
			for app, v := range c.Loads {
				switch {
				case v == "on":
					loads[app] = "on"
				case v == "off" && loads[app] != "on":
					loads[app] = "off"
				case loads[app] == "":
					loads[app] = "na"
				}
			}
		}
		n.Loads = loads
	}
}

func (s *scanner) flagDuplicates() {
	groups := map[string][]*Node{}
	for _, n := range s.nodes {
		switch n.Type {
		case TypeMCP:
			if k := s.dupKeys[n.ID]; k != "" {
				groups["mcp|"+k] = append(groups["mcp|"+k], n)
			}
		case TypePlugin, TypeExtension:
			groups["pl|"+strings.ToLower(n.Name)] = append(groups["pl|"+strings.ToLower(n.Name)], n)
		}
	}
	keys := make([]string, 0, len(groups))
	for k := range groups {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		g := groups[k]
		if len(g) < 2 || allSynced(g) {
			continue // org-provisioned copies of one plugin in several claude.ai orgs are not the user's duplicates
		}
		family := strings.TrimPrefix(k, "pl|")
		if strings.HasPrefix(k, "mcp|") {
			family = familyOf(strings.TrimPrefix(k, "mcp|"))
		}
		for _, n := range g {
			n.Flags = append(n.Flags, Flag{Level: "warn", Code: FlagDuplicate, Params: map[string]any{"family": family, "count": len(g)}})
			for _, o := range g {
				if o != n {
					n.Dupes = append(n.Dupes, o.ID)
				}
			}
		}
	}
}
