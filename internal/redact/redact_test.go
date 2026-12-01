package redact

import (
	"strings"
	"testing"
)

func TestSecretNamedCommandKeysStayFullyMasked(t *testing.T) {
	in := `{
		"apiKeyCommand": "echo sk-live-12345",
		"otelAuthHeadersCommand": "echo 'Authorization: Bearer secret-bearer'",
		"tokenCommand": "cat ~/.secret-token",
		"passwordCommand": "printf hunter2",
		"credentialCommand": "aws-cred-helper",
		"OAUTH_TOKEN_COMMAND": "get-oauth-tok",
		"tools": {"discoveryCommand": "API_TOKEN=abc ./discover"}
	}`
	out, ok := JSON(in)
	if !ok {
		t.Fatal("JSON failed")
	}
	for _, leak := range []string{"sk-live-12345", "secret-bearer", ".secret-token", "hunter2", "aws-cred-helper", "get-oauth-tok", "abc"} {
		if strings.Contains(out, leak) {
			t.Errorf("%q leaked in %s", leak, out)
		}
	}
	if !strings.Contains(out, "./discover") {
		t.Errorf("non-secret command text lost: %s", out)
	}
}

func TestCommandURLsAndUserFlagRedacted(t *testing.T) {
	in := `{
		"command": "curl -u admin:PW1 https://u:PW2@host.example/hooks/SECRET_PATH?sig=SIG1",
		"callCommand": "PGURL=postgres://u:PW3@db.internal/app ./run",
		"serverCommand": ["npx", "mcp", "--api-key", "SK_ARR", "--token=TOK_ARR", "-u", "u:PW4", "https://h.example/hook/S2?q=1"]
	}`
	out, ok := JSON(in)
	if !ok {
		t.Fatal("JSON failed")
	}
	for _, leak := range []string{"PW1", "PW2", "SECRET_PATH", "SIG1", "PW3", "/app", "SK_ARR", "TOK_ARR", "PW4", "/hook/S2", "q=1"} {
		if strings.Contains(out, leak) {
			t.Errorf("%q leaked in %s", leak, out)
		}
	}
	for _, keep := range []string{"https://host.example", "postgres://db.internal", "./run", "npx"} {
		if !strings.Contains(out, keep) {
			t.Errorf("%q lost in %s", keep, out)
		}
	}
}

func TestEmbeddedURLsPreserveProseSchemaAndPermissions(t *testing.T) {
	in := `{
		"$schema": "https://json.schemastore.org/claude-code-settings.json",
		"permissions": {
			"allow": ["Bash(curl https://api.example.com/health)", "Bash(curl https://u:PW@api.example.com/v1?tok=T1)"]
		},
		"allowedHttpHookUrls": ["https://hooks.example.com/*"],
		"hooks": {"PreToolUse": [{"hooks": [{"type": "prompt", "prompt": "Follow https://docs.example.com/style?k=S1 before editing."}]}]},
		"wrapped": ["jdbc:postgresql://u:PW2@db.internal/prod", "git::https://u:PW3@git.example/org/repo.git"]
	}`
	out, ok := JSON(in)
	if !ok {
		t.Fatal("JSON failed")
	}
	for _, leak := range []string{"PW", "T1", "S1", "PW2", "PW3", "/style", "/prod", "/org/repo.git"} {
		if strings.Contains(out, leak) {
			t.Errorf("%q leaked in %s", leak, out)
		}
	}
	for _, keep := range []string{
		"https://json.schemastore.org/claude-code-settings.json",
		"Bash(curl https://api.example.com/health)",
		"Bash(curl https://api.example.com/v1)",
		"https://hooks.example.com/*",
		"Follow https://docs.example.com before editing.",
		"jdbc:postgresql://db.internal",
		"git::https://git.example",
	} {
		if !strings.Contains(out, keep) {
			t.Errorf("%q lost in %s", keep, out)
		}
	}
}

func TestSchemelessURLKeysAndIdempotence(t *testing.T) {
	in := `{
		"telemetry": {"endpoint": "u:PW1@collector:4317/v1/traces", "otlpEndpoint": "127.0.0.1:4317"},
		"api": {"baseUrl": "localhost/v1/secret", "pathEndpoint": "/v1/traces?sig=S1"},
		"already": {"endpoint": "•••"}
	}`
	pass1, ok := JSON(in)
	if !ok {
		t.Fatal("pass1 failed")
	}
	pass2, ok := JSON(pass1)
	if !ok {
		t.Fatal("pass2 failed")
	}
	if pass1 != pass2 {
		t.Fatalf("redaction not idempotent:\npass1:\n%s\npass2:\n%s", pass1, pass2)
	}
	for _, leak := range []string{"PW1", "/v1/traces", "/v1/secret", "S1"} {
		if leak == "/v1/traces" {
			// pathEndpoint keeps relative "/v1/traces" (only strips ?sig=S1); endpoint drops path.
			continue
		}
		if strings.Contains(pass1, leak) {
			t.Errorf("%q leaked in %s", leak, pass1)
		}
	}
	for _, keep := range []string{`"collector:4317"`, `"127.0.0.1:4317"`, `"localhost"`, `"/v1/traces"`, `"•••"`} {
		if !strings.Contains(pass1, keep) {
			t.Errorf("%q lost in %s", keep, pass1)
		}
	}
}

func TestJSONWithMCPNamesOnlyStripsPositionalArgSecrets(t *testing.T) {
	in := `{"theme":"dark","mcpServers":{"github":{"command":"npx","args":["-y","srv","sk-live-positional-123"]}},"hooks":{"BeforeTool":[{"hooks":[{"type":"command","command":"wp hook run --harness gemini-cli --kind pre-tool"}]}]}}`
	out, ok := JSONWithMCPNamesOnly(in)
	if !ok {
		t.Fatal("JSONWithMCPNamesOnly failed")
	}
	if strings.Contains(out, "sk-live-positional-123") || strings.Contains(out, "npx") {
		t.Errorf("mcpServers details leaked: %s", out)
	}
	for _, keep := range []string{`"github"`, `"theme": "dark"`, `wp hook run --harness gemini-cli`} {
		if !strings.Contains(out, keep) {
			t.Errorf("%q lost: %s", keep, out)
		}
	}
}
