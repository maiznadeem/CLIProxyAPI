package inventory

import (
	"net/url"
	"path/filepath"
	"sort"
	"strings"
)

// rawServer is an MCP server entry reduced to what we may show. Values of env
// and headers are never kept, only their names.
type rawServer struct {
	Command    string
	Args       []string
	URL        string
	Type       string
	EnvKeys    []string
	HeaderKeys []string
	ExtraMask  int // secret-bearing settings with no name to show (for example a bearer env var)
}

// mcpInfo is the safe summary stored on a node.
type mcpInfo struct {
	Transport string
	Target    string
	EnvKeys   []string
	Masked    int
	Valid     bool
	DupKey    string
}

func serverFromMap(m map[string]any) rawServer {
	s := rawServer{URL: asStr(m["url"]), Type: asStr(m["type"])}
	if s.URL == "" {
		s.URL = asStr(m["serverUrl"])
	}
	switch c := m["command"].(type) {
	case string:
		s.Command = c
	case []any: // OpenCode: command is the whole argv
		for i, a := range c {
			if i == 0 {
				s.Command = asStr(a)
			} else {
				s.Args = append(s.Args, asStr(a))
			}
		}
	}
	for _, a := range asList(m["args"]) {
		s.Args = append(s.Args, asStr(a))
	}
	s.EnvKeys = append(s.EnvKeys, sortedKeys(asMap(m["env"]))...)
	s.EnvKeys = append(s.EnvKeys, sortedKeys(asMap(m["environment"]))...)
	s.HeaderKeys = sortedKeys(asMap(m["headers"]))
	if asStr(m["bearer_token_env_var"]) != "" {
		s.ExtraMask++
	}
	return s
}

// secretArgs filters out secret-looking arguments. A bare flag such as
// --token also takes the following value with it.
func secretArgs(args []string) (kept []string, masked int) {
	for i := 0; i < len(args); i++ {
		a := args[i]
		if secretRe.MatchString(a) {
			masked++
			if strings.HasPrefix(a, "-") && !strings.Contains(a, "=") && i+1 < len(args) && !strings.HasPrefix(args[i+1], "-") {
				i++
			}
			continue
		}
		if strings.Contains(a, "://") {
			clean, changed := sanitizeURL(a)
			if changed {
				masked++
			}
			a = clean
		} else if k, v, ok := strings.Cut(a, "="); ok && looksOpaque(v) {
			masked++
			a = k + "=" + redacted
		} else if looksOpaque(a) {
			masked++
			a = redacted
		}
		kept = append(kept, a)
	}
	return kept, masked
}

func summarizeMCP(s rawServer) mcpInfo {
	info := mcpInfo{EnvKeys: append([]string(nil), s.EnvKeys...), Valid: s.Command != "" || s.URL != ""}
	sort.Strings(info.EnvKeys)
	for _, k := range s.EnvKeys {
		if secretRe.MatchString(k) {
			info.Masked++
		}
	}
	for _, k := range s.HeaderKeys {
		if secretRe.MatchString(k) {
			info.Masked++
		}
	}
	info.Masked += s.ExtraMask

	switch strings.ToLower(s.Type) {
	case "local", "stdio":
		info.Transport = "stdio"
	case "remote", "http", "streamable-http", "streamable_http":
		info.Transport = "http"
	case "sse":
		info.Transport = "sse"
	default:
		switch {
		case s.Command != "":
			info.Transport = "stdio"
		case s.URL != "":
			info.Transport = "http"
		default:
			info.Transport = "unknown"
		}
	}

	if s.URL != "" {
		clean, changed := sanitizeURL(s.URL)
		if changed {
			info.Masked++
		}
		info.Target = truncate(clean, 160)
		if u, err := url.Parse(clean); err == nil && u.Host != "" {
			info.DupKey = strings.ToLower(u.Host) + strings.TrimRight(u.Path, "/")
		} else {
			info.DupKey = strings.ToLower(clean)
		}
		return info
	}
	// A command string may carry its own arguments ("npx foo --token x").
	// Keep the program, and run the rest through the same filter as Args.
	cmd, inline := s.Command, []string(nil)
	if fields := strings.Fields(s.Command); len(fields) > 1 && !isFile(s.Command) {
		cmd, inline = fields[0], fields[1:]
	}
	kept, m := secretArgs(append(inline, s.Args...))
	info.Masked += m
	shown := kept
	if len(shown) > 4 {
		shown = shown[:4]
	}
	info.Target = truncate(strings.TrimSpace(strings.Join(append([]string{cmd}, shown...), " ")), 160)
	info.DupKey = commandKey(cmd, kept)
	return info
}

var (
	shellWrappers = map[string]bool{"cmd": true, "powershell": true, "pwsh": true, "sh": true, "bash": true}
	shellFlags    = map[string]bool{"/c": true, "/k": true, "-c": true, "-command": true, "-noprofile": true, "-nologo": true}
	pkgRunners    = map[string]bool{"npx": true, "bunx": true, "pnpx": true, "uvx": true, "pipx": true, "pnpm": true, "yarn": true, "bun": true, "npm": true}
	runnerVerbs   = map[string]bool{"dlx": true, "exec": true, "x": true, "run": true}
)

func baseCommand(cmd string) string {
	b := strings.ToLower(filepath.Base(strings.ReplaceAll(cmd, "\\", "/")))
	for _, ext := range []string{".exe", ".cmd", ".bat", ".ps1"} {
		b = strings.TrimSuffix(b, ext)
	}
	return b
}

// commandKey normalises a stdio command to something two configs can share:
// the package name for npx/uvx style runners, otherwise command plus the first
// positional argument.
func commandKey(cmd string, args []string) string {
	base := baseCommand(cmd)
	for shellWrappers[base] && len(args) > 0 {
		for len(args) > 0 && shellFlags[strings.ToLower(args[0])] {
			args = args[1:]
		}
		if len(args) == 0 {
			break
		}
		base, args = baseCommand(args[0]), args[1:]
	}
	var positional []string
	for _, a := range args {
		if !strings.HasPrefix(a, "-") && !strings.HasPrefix(a, "/") {
			positional = append(positional, a)
		}
	}
	for pkgRunners[base] && len(positional) > 0 && runnerVerbs[positional[0]] {
		positional = positional[1:]
	}
	if len(positional) == 0 {
		return base
	}
	first := strings.ToLower(strings.ReplaceAll(positional[0], "\\", "/"))
	if pkgRunners[base] {
		if i := strings.LastIndex(first, "@"); i > 0 {
			first = first[:i]
		}
		return first
	}
	// The script is what identifies the server; later positionals are options
	// (account names, tool filters) that differ between copies of the same thing.
	return base + " " + first
}

var genericScripts = map[string]bool{"index": true, "main": true, "server": true, "cli": true, "app": true, "run": true}

// familyOf gives a short readable name for a duplicate group key.
func familyOf(key string) string {
	if _, script, ok := strings.Cut(key, " "); ok {
		if _, pkg, found := strings.Cut(script, "node_modules/"); found {
			parts := strings.Split(pkg, "/")
			if strings.HasPrefix(parts[0], "@") && len(parts) > 1 {
				return parts[0] + "/" + parts[1]
			}
			return parts[0]
		}
		if rest, ok := strings.CutPrefix(script, "mcp:"); ok { // ${CLAUDE_PLUGIN_ROOT}, resolved by mcpNode
			name, _, _ := strings.Cut(rest, "@")
			return name
		}
		dir, file := filepath.Split(strings.TrimRight(script, "/"))
		stem := strings.TrimSuffix(file, filepath.Ext(file))
		if genericScripts[stem] && dir != "" {
			stem = filepath.Base(strings.TrimRight(dir, "/"))
		}
		if stem != "" && stem != "." {
			return stem
		}
		return key
	}
	k := key
	if strings.HasPrefix(k, "@") {
		if scope, _, ok := strings.Cut(k[1:], "/"); ok {
			return scope
		}
	}
	if i := strings.Index(k, "/"); i > 0 {
		k = k[:i] // host of a URL key
	}
	k = strings.TrimSuffix(k, "-mcp")
	k = strings.TrimPrefix(k, "mcp-")
	return k
}
