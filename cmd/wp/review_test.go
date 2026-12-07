package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
)

func TestSafetyReleaseCLI(t *testing.T) {
	type req struct {
		path string
		body map[string]any
	}
	var gotReqs []req
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		gotReqs = append(gotReqs, req{r.Method + " " + r.URL.Path, body})
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v1/issues/WP-12/safety/release":
			_, _ = w.Write([]byte(`{"released":true}`))
		case "/api/v1/issues/WP-13/safety/release":
			_, _ = w.Write([]byte(`{"released":false}`))
		default:
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":"not found"}`))
		}
	}))
	defer srv.Close()

	t.Setenv("WAYPOINT_SERVER", srv.URL)
	t.Setenv("WAYPOINT_TOKEN", "wpt_x")
	run := func(args ...string) (string, error) {
		var out, errBuf bytes.Buffer
		c, err := newCLI(&out, &errBuf)
		if err != nil {
			t.Fatal(err)
		}
		err = cmdSafetyRelease(c, args)
		return out.String(), err
	}

	// Missing --hash and --force must fail without sending any request.
	if _, err := run("WP-12"); err == nil || len(gotReqs) != 0 {
		t.Fatalf("missing hash/force: err=%v reqs=%v", err, gotReqs)
	}
	// Bad later key must fail validation BEFORE any POST is sent.
	if _, err := run("--force", "WP-12", "not-a-key"); err == nil || len(gotReqs) != 0 {
		t.Fatalf("bad second key sent requests: err=%v reqs=%v", err, gotReqs)
	}
	// Single key with --hash sends expected_hash.
	out, err := run("wp-12", "--hash", "abc123")
	if err != nil {
		t.Fatalf("--hash release: %v", err)
	}
	if len(gotReqs) != 1 || gotReqs[0].path != "POST /api/v1/issues/WP-12/safety/release" || gotReqs[0].body["expected_hash"] != "abc123" {
		t.Fatalf("--hash request = %+v", gotReqs)
	}
	if !strings.Contains(out, "WP-12: safety screen released (task remains unreviewed).") {
		t.Errorf("--hash output = %q", out)
	}

	// Multiple keys with --force sends force:true for each key.
	gotReqs = nil
	out, err = run("--force", "wp-12", "WP-13")
	if err != nil {
		t.Fatalf("--force release: %v", err)
	}
	if len(gotReqs) != 2 || gotReqs[0].body["force"] != true || gotReqs[1].body["force"] != true {
		t.Fatalf("--force requests = %+v", gotReqs)
	}
	if !strings.Contains(out, "WP-12: safety screen released (task remains unreviewed).") ||
		!strings.Contains(out, "WP-13: no safety screen hold was waiting.") {
		t.Errorf("--force output = %q", out)
	}

	// If a later key fails on the server, already-released keys are still printed (text and JSON).
	gotReqs = nil
	out, err = run("--force", "WP-12", "WP-999")
	if err == nil {
		t.Fatal("expected error for WP-999")
	}
	if !strings.Contains(out, "WP-12: safety screen released (task remains unreviewed).") {
		t.Errorf("partial failure hid earlier release: %q", out)
	}
	gotReqs = nil
	out, err = run("--json", "--force", "WP-12", "WP-999")
	if err == nil {
		t.Fatal("expected JSON error for WP-999")
	}
	var partial struct {
		Results []struct {
			Key      string `json:"key"`
			Released bool   `json:"released"`
		} `json:"results"`
	}
	if jerr := json.Unmarshal([]byte(out), &partial); jerr != nil {
		t.Fatalf("partial failure JSON invalid (%v): %q", jerr, out)
	}
	if len(partial.Results) != 1 || partial.Results[0].Key != "WP-12" || !partial.Results[0].Released {
		t.Errorf("partial failure JSON results = %+v, want WP-12 released", partial.Results)
	}
}

func TestReviewTargets(t *testing.T) {
	for ref, want := range map[string][][2]string{
		"APP-12":       {{"issue", "APP-12"}},
		"close:app-12": {{"close", "APP-12"}},
		"close:app12":  {{"close", "APP12"}},
		"close:12":     nil,
		"comment:123":  {{"comment", "123"}},
		"term:45":      {{"glossary", "45"}},
	} {
		if got := reviewTargets(ref); !reflect.DeepEqual(got, want) {
			t.Errorf("reviewTargets(%q) = %v, want %v", ref, got, want)
		}
	}
}

func TestRiskTargets(t *testing.T) {
	c := &cli{}
	for ref, want := range map[string][][2]string{
		"APP-12":       {{"issue", "APP-12"}},
		"comment:123":  {{"comment", "123"}},
		"term:45":      {{"glossary", "45"}},
		"ADR7":         {{"design", "ADR7"}},
		"APP-ADR7":     {{"design", "APP-ADR7"}},
		"design:12":    {{"design", "12"}},
		"#7":           {{"page", "7"}},
		"close:APP-12": nil,
		"pr:x":         nil,
		"prompt:88":    {{"prompt", "88"}},
		"message:#88":  {{"prompt", "88"}},
		"automation:5": {{"automation", "5"}},
		"automation:x": nil,
	} {
		got, err := c.riskTargets(scopeFlags{}, ref)
		if !reflect.DeepEqual(got, want) || (want == nil) != (err != nil) {
			t.Errorf("riskTargets(%q) = %v, %v; want %v", ref, got, err, want)
		}
	}
}
