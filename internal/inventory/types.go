// Package inventory builds a read-only graph of the agent tooling installed on
// the local machine (Claude Code, T3, Claude Desktop, Codex and a few MCP-only
// clients). It never returns secret values: env values, header values, URL
// query strings and secret-looking arguments are dropped, and the dashboard
// turns the codes below into wording.
package inventory

import (
	"os"
	"path/filepath"
	"time"
)

// App ids.
const (
	AppClaudeCode = "claude_code"
	AppT3         = "t3"
	AppDesktop    = "desktop"
	AppCodex      = "codex"
	AppVSCode     = "vscode"
	AppCursor     = "cursor"
	AppGemini     = "gemini"
	AppOpenCode   = "opencode"
)

// Load states.
const (
	On  = "on"
	Off = "off"
	NA  = "na"
)

// Node types.
const (
	TypeSource      = "source"
	TypeMarketplace = "marketplace"
	TypePlugin      = "plugin"
	TypeSkill       = "skill"
	TypeAgent       = "agent"
	TypeCommand     = "command"
	TypeHook        = "hook"
	TypeMCP         = "mcp"
	TypeExtension   = "extension"
)

// Reason codes.
const (
	ReasonEnabledInSettings   = "enabled_in_settings"
	ReasonDisabledInSettings  = "disabled_in_settings"
	ReasonDisabledByT3        = "disabled_by_t3_override"
	ReasonInherited           = "inherited_from_settings"
	ReasonSkillOverrideOff    = "skill_override_off"
	ReasonPersonalSkill       = "personal_skill_folder"
	ReasonSyncDisabledInT3    = "sync_disabled_in_t3"
	ReasonSyncedFromClaudeAI  = "synced_from_claude_ai"
	ReasonProvisionedByOrg    = "provisioned_by_org"
	ReasonUserMCPConfig       = "user_mcp_config"
	ReasonProjectMCPConfig    = "project_mcp_config"
	ReasonDesktopConfig       = "desktop_config"
	ReasonDesktopExtension    = "desktop_extension"
	ReasonDesktopNoCodePlugin = "desktop_no_code_plugins"
	ReasonCodexConfig         = "codex_config"
	ReasonVSCodeConfig        = "vscode_config"
	ReasonCursorConfig        = "cursor_config"
)

// Flag codes.
const (
	FlagHeavyMarketplace = "heavy_marketplace"
	FlagDuplicate        = "duplicate"
	FlagStaleSyncCopies  = "stale_sync_copies"
	FlagMCPConfigInvalid = "mcp_config_invalid"
)

// Inventory is the JSON document served by the endpoint.
type Inventory struct {
	GeneratedAt string      `json:"generated_at"`
	ScanMs      int64       `json:"scan_ms"`
	Apps        []App       `json:"apps"`
	Nodes       []*Node     `json:"nodes"`
	Edges       [][2]string `json:"edges"`
}

// App reports whether a client application was found on this machine.
type App struct {
	ID         string `json:"id"`
	Installed  bool   `json:"installed"`
	ConfigPath string `json:"config_path"`
}

// Node is one thing in the graph: a source, marketplace, plugin or one of the
// pieces a plugin provides.
type Node struct {
	ID          string            `json:"id"`
	Type        string            `json:"type"`
	Name        string            `json:"name"`
	Group       string            `json:"group,omitempty"`
	SourceKind  string            `json:"source_kind,omitempty"`
	Description string            `json:"description,omitempty"`
	Loads       map[string]string `json:"loads"`
	Reasons     map[string]string `json:"reasons"`
	Facts       map[string]any    `json:"facts"`
	Flags       []Flag            `json:"flags"`
	Dupes       []string          `json:"dupes,omitempty"`
	Offered     []Offered         `json:"offered,omitempty"`
	Actions     []Action          `json:"actions"`

	meta *nodeMeta // where the node came from, for actions and health; never serialized
}

// Node kinds held in nodeMeta.
const (
	kindPlugin = iota + 1
	kindSynced
	kindSkillPlugin
	kindSkillUser
	kindSyncedSkill
	kindMCPUser
	kindMCPProject
	kindMCPDesktop
	kindMCPPlugin
	kindMCPOther
	kindMarketplace
)

// nodeMeta keeps what actions and health checks need to find a node's
// config again. server is the raw MCP entry and may hold secret values, so
// it is only ever used to spawn or contact the server, never returned.
type nodeMeta struct {
	kind       int
	pid        string // plugin id name@marketplace
	plugin     string // plugin name
	name       string // skill, server or marketplace name
	scope      string // plugin install scope
	path       string // personal skill folder
	root       string // personal skills root
	server     map[string]any
	pluginRoot string
	envUnread  bool // the config's env/header values were not read (Codex TOML)
}

// Flag is a finding about a node, expressed as a code plus raw parameters.
type Flag struct {
	Level  string         `json:"level"`
	Code   string         `json:"code"`
	Params map[string]any `json:"params,omitempty"`
}

// Offered is a plugin a marketplace lists.
type Offered struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	Category    string `json:"category"`
	Installed   bool   `json:"installed"`
}

// Options points the scanner at the directories to read. Every field can be
// replaced so tests can use a temporary fixture tree.
type Options struct {
	Home      string // user home directory
	AppData   string // per-user app config root (%APPDATA% on Windows)
	ClaudeDir string // Claude Code config dir (CLAUDE_CONFIG_DIR or ~/.claude)
	CodexDir  string // Codex home (CODEX_HOME or ~/.codex)
	// ProxyAuthDir is this proxy's credential folder. Only the account id and
	// email of claude-*.json files are read, to name claude.ai sync buckets.
	ProxyAuthDir string
	SizeBudget   time.Duration // total time allowed for disk-size walks
	Now          func() time.Time
}

// DefaultOptions resolves the directories from the process environment.
func DefaultOptions() Options {
	home, _ := os.UserHomeDir()
	appData := os.Getenv("APPDATA")
	if appData == "" {
		appData, _ = os.UserConfigDir()
	}
	claude := os.Getenv("CLAUDE_CONFIG_DIR")
	if claude == "" {
		claude = filepath.Join(home, ".claude")
	}
	codex := os.Getenv("CODEX_HOME")
	if codex == "" {
		codex = filepath.Join(home, ".codex")
	}
	return Options{Home: home, AppData: appData, ClaudeDir: claude, CodexDir: codex}
}
