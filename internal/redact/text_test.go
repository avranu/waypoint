package redact

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestTextAndTranscriptLineRedaction(t *testing.T) {
	cases := []struct {
		name   string
		in     string
		secret string
	}{
		{"env_secret", "AWS_SECRET_ACCESS_KEY=abcd1234wxyz", "abcd1234wxyz"},                                                    // wp:allow-secret
		{"flag_password", "cmd --password hunter22", "hunter22"},                                                                // wp:allow-secret
		{"flag_auth_eq", "cmd --auth=abcd1234", "abcd1234"},                                                                     // wp:allow-secret
		{"quoted_multiword", "export DB_PASSWORD='my secret passphrase'", "passphrase"},                                         // wp:allow-secret
		{"bearer", "Authorization: Bearer abcdef123456", "abcdef123456"},                                                        // wp:allow-secret
		{"url_pw", "postgres://admin:pw1234@db/app", "pw1234"},                                                                  // wp:allow-secret
		{"github_pat", "ghp_" + strings.Repeat("a1B2", 9), strings.Repeat("a1B2", 9)},                                           // wp:allow-secret
		{"sk_key", "sk-" + strings.Repeat("a1", 12), strings.Repeat("a1", 12)},                                                  // wp:allow-secret
		{"jwt", "eyJhbGciOiJIUzI1.eyJzdWIiOiIxMjM0NTY3.SflKxwRJSMeKKF2QT4", "SflKxwRJSMeKKF2QT4"},                               // wp:allow-secret
		{"pem", "-----BEGIN RSA PRIVATE KEY-----\nMIIEpAIBAAKCAQEA1234\n-----END RSA PRIVATE KEY-----", "MIIEpAIBAAKCAQEA1234"}, // wp:allow-secret
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := Text(tc.in)
			if got == tc.in || strings.Contains(got, tc.secret) {
				t.Fatalf("Text(%q) = %q, still leaks %q", tc.in, got, tc.secret)
			}
			q, err := MarshalString("prefix " + tc.in + " suffix")
			if err != nil {
				t.Fatal(err)
			}
			line := []byte(`{"text":` + string(q) + "}\n")
			out, ok, cnt := TranscriptLineCounted(line, nil)
			if !ok || !json.Valid(out) || cnt.Pattern == 0 || cnt.Total == 0 {
				t.Fatalf("TranscriptLineCounted(%s) = (%q, %v, %+v)", line, out, ok, cnt)
			}
			var m map[string]string
			if err := json.Unmarshal(out, &m); err != nil || strings.Contains(m["text"], tc.secret) {
				t.Fatalf("redacted JSON leaked %q: %s", tc.secret, out)
			}
		})
	}
}

func TestTranscriptLineSecretKeysAndKnown(t *testing.T) {
	known := []string{"my-secret-wp-token-999"}
	line := []byte(`{"api_key":"rawval","author":"Robin","note":"using my-secret-wp-token-999 now","usage":{"input_tokens":42}}` + "\n")
	out, ok, cnt := TranscriptLineCounted(line, known)
	if !ok {
		t.Fatalf("TranscriptLineCounted failed")
	}
	if cnt.Total != 2 || cnt.Key != 1 || cnt.Known != 1 {
		t.Fatalf("counts = %+v, want total=2 key=1 known=1", cnt)
	}
	got := string(out)
	if strings.Contains(got, "rawval") || strings.Contains(got, "my-secret-wp-token-999") {
		t.Fatalf("leaked secret in %s", got)
	}
	if !strings.Contains(got, `"author":"Robin"`) || !strings.Contains(got, `"input_tokens":42`) {
		t.Fatalf("over-redacted safe fields in %s", got)
	}

	// Unicode-escaped secret keys (\u0074oken -> token) must still be redacted.
	escLine := []byte(`{"\u0074oken":"escaped-secret-val","ok":"keep"}` + "\n")
	escOut, ok, escCnt := TranscriptLineCounted(escLine, nil)
	if !ok || escCnt.Key != 1 || strings.Contains(string(escOut), "escaped-secret-val") {
		t.Fatalf("unicode-escaped secret key leaked: out=%s cnt=%+v", escOut, escCnt)
	}
}
