package inventory

import (
	"os"
	"sort"
	"strings"

	"github.com/MoeForge/moego/regexp"
)

var (
	tomlQuoted = regexp.MustCompile(`"((?:[^"\\]|\\.)*)"|'([^']*)'`)
	tomlKey    = regexp.MustCompile(`([A-Za-z0-9_.-]+)\s*=`)
)

// tomlServers reads the [mcp_servers.*] tables of a Codex config.toml. It is
// a small line parser for just that shape (strings, string arrays, inline
// tables and sub-tables); values of env and header tables are discarded.
func tomlServers(path string) (names []string, servers map[string]rawServer) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, nil
	}
	servers = map[string]rawServer{}
	var cur string // server name of the active table
	var sub string // "", "env" or "headers"
	lines := strings.Split(strings.ReplaceAll(string(b), "\r\n", "\n"), "\n")
	for i := 0; i < len(lines); i++ {
		line := strings.TrimSpace(lines[i])
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if strings.HasPrefix(line, "[") && !strings.HasPrefix(line, "[[") {
			cur, sub = "", ""
			parts := splitTomlPath(strings.Trim(line, "[] \t"))
			if len(parts) >= 2 && parts[0] == "mcp_servers" {
				cur = parts[1]
				if _, ok := servers[cur]; !ok {
					servers[cur] = rawServer{}
					names = append(names, cur)
				}
				if len(parts) >= 3 {
					switch parts[2] {
					case "env":
						sub = "env"
					case "http_headers", "env_http_headers", "headers":
						sub = "headers"
					default:
						sub = "other"
					}
				}
			}
			continue
		}
		if cur == "" {
			continue
		}
		key, val, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		key, val = strings.Trim(strings.TrimSpace(key), `"'`), strings.TrimSpace(val)
		s := servers[cur]
		switch sub {
		case "env":
			s.EnvKeys = append(s.EnvKeys, key)
		case "headers":
			s.HeaderKeys = append(s.HeaderKeys, key)
		case "":
			for strings.HasPrefix(val, "[") && !balanced(val) && i+1 < len(lines) {
				i++
				val += " " + strings.TrimSpace(lines[i])
			}
			switch key {
			case "command":
				s.Command = tomlString(val)
			case "url":
				s.URL = tomlString(val)
			case "type":
				s.Type = tomlString(val)
			case "args":
				s.Args = tomlStrings(val)
			case "bearer_token_env_var":
				s.ExtraMask++
			case "env":
				s.EnvKeys = append(s.EnvKeys, inlineKeys(val)...)
			case "http_headers", "env_http_headers", "headers":
				s.HeaderKeys = append(s.HeaderKeys, inlineKeys(val)...)
			}
		}
		servers[cur] = s
	}
	sort.Strings(names)
	for n, s := range servers {
		sort.Strings(s.EnvKeys)
		sort.Strings(s.HeaderKeys)
		servers[n] = s
	}
	return names, servers
}

func splitTomlPath(p string) []string {
	var out []string
	for _, m := range regexp.MustCompile(`"([^"]*)"|'([^']*)'|([A-Za-z0-9_-]+)`).FindAllStringSubmatch(p, -1) {
		out = append(out, m[1]+m[2]+m[3])
	}
	return out
}

func balanced(v string) bool {
	return strings.Count(tomlQuoted.ReplaceAllString(v, ""), "[") <= strings.Count(tomlQuoted.ReplaceAllString(v, ""), "]")
}

func tomlString(v string) string {
	if m := tomlQuoted.FindStringSubmatch(v); m != nil {
		return m[1] + m[2]
	}
	return ""
}

func tomlStrings(v string) []string {
	var out []string
	for _, m := range tomlQuoted.FindAllStringSubmatch(v, -1) {
		out = append(out, m[1]+m[2])
	}
	return out
}

// inlineKeys returns the key names of an inline table such as { A = "x" }.
func inlineKeys(v string) []string {
	var out []string
	for _, m := range tomlKey.FindAllStringSubmatch(tomlQuoted.ReplaceAllString(v, `""`), -1) {
		out = append(out, m[1])
	}
	return out
}
