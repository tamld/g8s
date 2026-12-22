package sandbox

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// A seeded provider config only has to authenticate the agent and choose its
// model. Everything else an operator keeps there (MCP servers, hooks, plugins,
// trusted projects, sandbox defaults) would hand the operator's own tools to
// the worker, so the copy keeps an allowlist and drops the rest.

// codexConfigKeys are the root keys and tables kept in a copied config.toml.
var codexConfigKeys = map[string]bool{
	"model":                              true,
	"model_provider":                     true,
	"model_providers":                    true,
	"model_reasoning_effort":             true,
	"model_reasoning_summary":            true,
	"model_supports_reasoning_summaries": true,
	"model_verbosity":                    true,
	"model_context_window":               true,
	"model_max_output_tokens":            true,
	"model_auto_compact_token_limit":     true,
	"model_catalog_json":                 true,
	"service_tier":                       true,
	"disable_response_storage":           true,
	"preferred_auth_method":              true,
	"forced_login_method":                true,
	"forced_chatgpt_workspace_id":        true,
	"cli_auth_credentials_store":         true,
	"chatgpt_base_url":                   true,
	"openai_base_url":                    true,
	"windows":                            true, // which Windows sandbox codex uses for its own commands
	"suppress_unstable_features_warning": true,
	"check_for_update_on_startup":        true,
}

// openCodeConfigKeys are the top-level keys kept in a copied opencode.json.
// Permission rules stay: they are the operator's own restrictions, and the
// preflight checks the rules that result.
var openCodeConfigKeys = map[string]bool{
	"$schema": true, "model": true, "small_model": true,
	"provider": true, "providers": true, "disabled_providers": true, "enabled_providers": true,
	"permission": true, "permissions": true, "policies": true,
	"autoupdate": true, "share": true, "username": true,
}

// commandCodeDroppedKeys can start programs or widen permissions.
var commandCodeDroppedKeys = []string{"mcpServers", "mcp", "hooks", "plugins", "enabledPlugins", "mods", "permissions"}

// filterProviderSeed returns the content to write into the worker's home.
func filterProviderSeed(rel string, data []byte) ([]byte, error) {
	switch rel {
	case ".codex/auth.json":
		return filterCodexLogin(data, time.Now())
	case ".local/share/opencode/auth.json":
		return filterOpenCodeAuthFile(data, time.Now())
	case ".codex/config.toml":
		return filterCodexConfig(data)
	case ".config/opencode/opencode.json":
		return filterJSONObject(data, func(key string) bool { return openCodeConfigKeys[key] })
	case ".commandcode/config.json", ".commandcode/settings.json":
		return filterJSONObject(data, func(key string) bool {
			for _, dropped := range commandCodeDroppedKeys {
				if strings.EqualFold(key, dropped) {
					return false
				}
			}
			return true
		})
	}
	return data, nil
}

func filterJSONObject(data []byte, keep func(string) bool) ([]byte, error) {
	var object map[string]json.RawMessage
	if err := json.Unmarshal(StripJSONComments(data), &object); err != nil {
		return nil, fmt.Errorf("parse config: %w", err)
	}
	for key := range object {
		if !keep(key) {
			delete(object, key)
		}
	}
	return json.MarshalIndent(object, "", "  ")
}

// StripJSONComments turns JSONC into JSON: it removes comments and trailing
// commas outside strings.
func StripJSONComments(data []byte) []byte {
	out := make([]byte, 0, len(data))
	for i := 0; i < len(data); i++ {
		c := data[i]
		switch {
		case c == '"':
			start := i
			for i++; i < len(data) && data[i] != '"'; i++ {
				if data[i] == '\\' {
					i++
				}
			}
			out = append(out, data[start:min(i+1, len(data))]...)
		case c == '/' && i+1 < len(data) && data[i+1] == '/':
			for i < len(data) && data[i] != '\n' {
				i++
			}
			out = append(out, '\n')
		case c == '/' && i+1 < len(data) && data[i+1] == '*':
			for i += 2; i+1 < len(data) && (data[i] != '*' || data[i+1] != '/'); i++ {
				continue
			}
			i++
			out = append(out, ' ')
		case c == '}' || c == ']':
			end := len(out)
			for end > 0 && strings.IndexByte(" \t\r\n", out[end-1]) >= 0 {
				end--
			}
			if end > 0 && out[end-1] == ',' {
				out = append(out[:end-1], out[end:]...)
			}
			out = append(out, c)
		default:
			out = append(out, c)
		}
	}
	return out
}

func filterCodexConfig(data []byte) ([]byte, error) {
	lines := strings.SplitAfter(strings.ReplaceAll(string(data), "\r\n", "\n"), "\n")
	var out strings.Builder
	table := "" // root key of the current table; "" is the root
	for i := 0; i < len(lines); {
		line := strings.TrimSpace(lines[i])
		if line == "" || strings.HasPrefix(line, "#") {
			i++
			continue
		}
		if strings.HasPrefix(line, "[") {
			key, err := tomlRootKey(strings.TrimLeft(line, "[ \t"))
			if err != nil {
				return nil, fmt.Errorf("line %d: %w", i+1, err)
			}
			table = key
			if codexConfigKeys[table] {
				out.WriteString(lines[i])
			}
			i++
			continue
		}
		key, err := tomlRootKey(line)
		if err != nil {
			return nil, fmt.Errorf("line %d: %w", i+1, err)
		}
		if table != "" {
			key = table
		}
		statement, next, err := tomlStatement(lines, i)
		if err != nil {
			return nil, fmt.Errorf("line %d: %w", i+1, err)
		}
		if codexConfigKeys[key] {
			out.WriteString(statement)
		}
		i = next
	}
	return []byte(out.String()), nil
}

// tomlRootKey returns the first segment of a dotted TOML key.
func tomlRootKey(s string) (string, error) {
	if s == "" {
		return "", errors.New("missing key")
	}
	if s[0] == '"' || s[0] == '\'' {
		end := strings.IndexByte(s[1:], s[0])
		if end < 0 || strings.Contains(s[1:end+1], `\`) {
			return "", errors.New("unsupported quoted key")
		}
		return s[1 : end+1], nil
	}
	end := strings.IndexAny(s, ".=] \t")
	if end <= 0 {
		return "", errors.New("invalid key")
	}
	return s[:end], nil
}

// tomlStatement joins the lines of one key/value pair. Arrays, inline tables
// and triple-quoted strings can span lines, and their content can look like a
// table header.
func tomlStatement(lines []string, start int) (string, int, error) {
	var text strings.Builder
	depth, quote := 0, ""
	for i := start; i < len(lines); i++ {
		line := lines[i]
		text.WriteString(line)
		for j := 0; j < len(line); j++ {
			if quote != "" {
				if line[j] == '\\' && quote[0] == '"' {
					j++
				} else if strings.HasPrefix(line[j:], quote) {
					j += len(quote) - 1
					quote = ""
				}
				continue
			}
			switch c := line[j]; c {
			case '"', '\'':
				quote = string(c)
				if triple := strings.Repeat(quote, 3); strings.HasPrefix(line[j:], triple) {
					quote = triple
				}
				j += len(quote) - 1
			case '[', '{':
				depth++
			case ']', '}':
				depth--
			case '#':
				j = len(line)
			}
		}
		if len(quote) == 1 {
			return "", 0, errors.New("unterminated string")
		}
		if quote == "" && depth <= 0 {
			return text.String(), i + 1, nil
		}
	}
	return "", 0, errors.New("unterminated value")
}
