// Package redact strips secrets from coding-agent JSON settings, hook
// commands, argv lists, and URLs before they leave a machine and again on the
// server before storage.
package redact

import (
	"encoding/json"
	"net/url"
	"strings"

	"git.jmann.me/claude/waypoint/internal/lazyre"
)

// Placeholder replaces sensitive values in redacted settings.
const Placeholder = "•••"

var (
	// SecretKeyRE matches key or variable names that hold secrets.
	SecretKeyRE      = lazyre.New(`(?i)(token|secret|password|passwd|api[_-]?key|apikey|auth|credential|private|cookie|session)|(^|[^a-z])(key|pat|jwt|bearer)([^a-z]|$)`)
	secretKeyRE      = SecretKeyRE
	secretAssignRE   = lazyre.New(`([A-Za-z_][A-Za-z0-9_-]*)=('[^']*'|"(?:\\.|[^"\\])*"|\S*)`)
	secretFlagRE     = lazyre.New(`(--?[A-Za-z][A-Za-z0-9_-]*)(\s+)('[^']*'|"(?:\\.|[^"\\])*"|[^\s-]\S*)`)
	attachedHeaderRE = lazyre.New(`(^|\s)-H('[^']*'|"(?:\\.|[^"\\])*"|\S+)`)
	attachedUserRE   = lazyre.New(`(^|\s)-u('[^']*'|"(?:\\.|[^"\\])*"|\S+)`)
	// embeddedURLRE matches a scheme://... token (stopping before whitespace,
	// quotes, or closing delimiters like ) ] } in prose or permission rules).
	embeddedURLRE = lazyre.New(`[A-Za-z][A-Za-z0-9+.-]*://[^\s'"` + "`" + `)\]}]+`)
)

// JSON replaces env values, headers, secret-named keys, inline command secrets,
// and URL credentials/queries/paths in a JSON settings document. Returns ("", false)
// when raw is not valid JSON.
func JSON(raw string) (string, bool) { return jsonRoot(raw, "", false) }

// JSONWithMCPNamesOnly redacts a JSON settings document like JSON and also
// strips every mcpServers entry down to its server name so positional secrets
// in MCP server args cannot leak.
func JSONWithMCPNamesOnly(raw string) (string, bool) { return jsonRoot(raw, "", true) }

// AntigravityHooks redacts an Antigravity hooks.json file whose top-level keys
// are named hook groups mapping directly to event names (like SessionStart).
func AntigravityHooks(raw string) (string, bool) { return jsonRoot(raw, "hooksRoot", false) }

// JSONRoot redacts a JSON settings document starting under startUnder.
func JSONRoot(raw, startUnder string) (string, bool) { return jsonRoot(raw, startUnder, false) }

func jsonRoot(raw, startUnder string, mcpNamesOnly bool) (string, bool) {
	var v any
	if json.Unmarshal([]byte(raw), &v) != nil {
		return "", false
	}
	var walk func(x any, under string) any
	walk = func(x any, under string) any {
		switch t := x.(type) {
		case map[string]any:
			for k, val := range t {
				m, isMap := val.(map[string]any)
				switch {
				case under == "hooksRoot" && isMap && k != "env" && k != "headers":
					// A hook group; an env or headers object beside them is masked.
					t[k] = walk(val, "hooks")
				case mcpNamesOnly && k == "mcpServers" && isMap:
					names := make(map[string]any, len(m))
					for name := range m {
						names[name] = map[string]any{}
					}
					t[k] = names
				case k == "env" || k == "headers" || under == "env":
					if isMap {
						for ek := range m {
							m[ek] = Placeholder
						}
					} else {
						t[k] = Placeholder
					}
				case k == "apiKeyHelper" || k == "awsAuthRefresh" || k == "awsCredentialExport":
					t[k] = Placeholder
				// Secret-named keys take precedence over *command / URL / args
				// handlers so apiKeyCommand, otelAuthHeadersCommand, tokenCommand,
				// etc. stay fully masked. Under hooks, event names ("SessionStart")
				// hold handler arrays and are walked normally.
				case (under != "hooks" || !isArr(val)) && secretKeyRE.MatchString(k):
					if isMap {
						t[k] = walk(val, "env")
					} else {
						t[k] = Placeholder
					}
				case k == "$schema" && isStr(val):
					t[k] = redactSchemaURL(val.(string))
				// command, discoveryCommand, callCommand, serverCommand...
				case strings.HasSuffix(strings.ToLower(k), "command") && isStr(val):
					t[k] = Command(val.(string))
				case strings.HasSuffix(strings.ToLower(k), "command") && isArr(val):
					t[k] = Args(val.([]any))
				case isURLKey(k) && isStr(val):
					t[k] = URL(val.(string))
				case k == "args" && isArr(val):
					t[k] = Args(val.([]any))
				default:
					t[k] = walk(val, k)
				}
			}
			return t
		case string:
			if strings.Contains(t, "://") {
				return redactEmbeddedURLs(t, keepPathContext(under))
			}
		case []any:
			for i := range t {
				if under == "hooks" {
					t[i] = walk(t[i], "hook")
				} else {
					t[i] = walk(t[i], under)
				}
			}
			return t
		}
		return x
	}
	b, err := json.MarshalIndent(walk(v, startUnder), "", "  ")
	if err != nil {
		return "", false
	}
	return string(b) + "\n", true
}

// Command blanks secrets typed inline in a command (API_TOKEN='a b' wp hook,
// --token abc, -H ..., -u user:pass, and embedded URLs), keeping the rest.
func Command(s string) string {
	s = attachedHeaderRE.ReplaceAllString(s, "${1}-H"+Placeholder)
	s = attachedUserRE.ReplaceAllString(s, "${1}-u"+Placeholder)
	s = secretAssignRE.ReplaceAllStringFunc(s, func(m string) string {
		sub := secretAssignRE.FindStringSubmatch(m)
		if secretKeyRE.MatchString(sub[1]) || sub[1] == "header" {
			return sub[1] + "=" + Placeholder
		}
		return m
	})
	s = secretFlagRE.ReplaceAllStringFunc(s, func(m string) string {
		sub := secretFlagRE.FindStringSubmatch(m)
		if secretKeyRE.MatchString(sub[1]) || sub[1] == "-H" || sub[1] == "--header" || sub[1] == "-u" || sub[1] == "--user" {
			return sub[1] + sub[2] + Placeholder
		}
		return m
	})
	if strings.Contains(s, "://") {
		s = redactEmbeddedURLs(s, false)
	}
	return s
}

// Args blanks values after secret-looking flags (--api-key X, -H, -u/--user),
// --flag=value pairs, and embedded URLs.
func Args(args []any) []any {
	hide := false
	for i, a := range args {
		s, ok := a.(string)
		if !ok {
			if hide {
				args[i], hide = Placeholder, false
			}
			continue
		}
		switch {
		case hide:
			args[i], hide = Placeholder, false
		case strings.HasPrefix(s, "-H") && len(s) > 2 && !strings.HasPrefix(s, "--"):
			args[i] = "-H" + Placeholder
		case strings.HasPrefix(s, "-u") && len(s) > 2 && !strings.HasPrefix(s, "--"):
			args[i] = "-u" + Placeholder
		case strings.HasPrefix(s, "-") && strings.Contains(s, "="):
			k, v, _ := strings.Cut(s, "=")
			switch {
			case secretKeyRE.MatchString(k) || k == "--header" || k == "--user":
				args[i] = k + "=" + Placeholder
			case strings.Contains(v, "://"):
				args[i] = k + "=" + redactEmbeddedURLs(v, false)
			}
		case strings.HasPrefix(s, "-") && (secretKeyRE.MatchString(s) || s == "--header" || s == "-H" || s == "--user" || s == "-u"):
			hide = true
		case strings.Contains(s, "://"):
			args[i] = redactEmbeddedURLs(s, false)
		case strings.Contains(s, "="):
			if k, _, _ := strings.Cut(s, "="); secretKeyRE.MatchString(k) {
				args[i] = k + "=" + Placeholder
			}
		}
	}
	return args
}

// URL drops a URL's credentials, query string, fragment, and path (webhook
// URLs carry secrets in paths). Handles schemeless host:port/path endpoints
// and wrapped schemes (e.g. jdbc:postgresql://...) and is idempotent on Placeholder.
func URL(s string) string {
	return redactURL(s, false)
}

func redactURL(s string, keepPath bool) string {
	if s == "" || s == Placeholder {
		return s
	}
	// Wrapped schemes such as jdbc:postgresql://u:pw@h/db or git::https://u:pw@h/r:
	// redact the inner scheme://... while keeping the outer prefix.
	if idx := strings.Index(s, "://"); idx >= 0 {
		if colon := strings.LastIndex(s[:idx], ":"); colon >= 0 {
			prefix := s[:colon+1]
			return prefix + redactURL(s[colon+1:], keepPath)
		}
		u, err := url.Parse(s)
		if err != nil {
			return Placeholder
		}
		if u.RawQuery == "" && u.Fragment == "" && u.RawFragment == "" && u.User == nil && (keepPath || u.Path == "" || u.Path == "/") {
			return s
		}
		u.RawQuery, u.Fragment, u.RawFragment, u.User = "", "", "", nil
		if !keepPath {
			u.Path, u.RawPath = "", ""
		}
		return u.String()
	}
	// Relative path (e.g. "/v1/traces"): keep path unless it carries query/fragment.
	if strings.HasPrefix(s, "/") && !strings.HasPrefix(s, "//") {
		if i := strings.IndexAny(s, "?#"); i >= 0 {
			return s[:i]
		}
		return s
	}
	// Schemeless endpoint (e.g. "u:pw@collector:4317/v1", "127.0.0.1:4317", "localhost/v1"):
	// parse with a synthetic scheme so net/url does not misclassify host:port as Scheme+Opaque.
	target := s
	if strings.HasPrefix(target, "//") {
		target = "https:" + target
	} else {
		target = "https://" + target
	}
	u, err := url.Parse(target)
	if err != nil || u.Host == "" {
		return Placeholder
	}
	if keepPath && u.Path != "" {
		return u.Host + u.Path
	}
	return u.Host
}

func redactEmbeddedURLs(s string, keepPath bool) string {
	return embeddedURLRE.ReplaceAllStringFunc(s, func(tok string) string {
		return redactURL(tok, keepPath)
	})
}

// redactSchemaURL keeps $schema paths intact (e.g. json.schemastore.org/...)
// while stripping any accidental userinfo, query, or fragment.
func redactSchemaURL(s string) string {
	if !strings.Contains(s, "://") {
		return s
	}
	return redactURL(s, true)
}

func keepPathContext(under string) bool {
	switch under {
	case "allow", "deny", "ask", "allowedHttpHookUrls":
		return true
	}
	return false
}

func isStr(v any) bool { _, ok := v.(string); return ok }
func isArr(v any) bool { _, ok := v.([]any); return ok }

func isURLKey(k string) bool {
	low := strings.ToLower(k)
	return low == "url" || low == "uri" || low == "endpoint" ||
		strings.HasSuffix(low, "url") || strings.HasSuffix(low, "uri") || strings.HasSuffix(low, "endpoint")
}
