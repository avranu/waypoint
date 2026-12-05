package main

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
)

func TestSafetyReleaseCLI(t *testing.T) {
	var paths, bodies []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.Method+" "+r.URL.Path)
		body, _ := io.ReadAll(r.Body)
		bodies = append(bodies, strings.TrimSpace(string(body)))
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/api/v1/issues/WP-99/safety/release" {
			http.Error(w, `{"error":"not found"}`, http.StatusNotFound)
			return
		}
		if r.URL.Path == "/api/v1/issues/WP-12/safety/release" {
			_, _ = w.Write([]byte(`{"released":true}`))
			return
		}
		_, _ = w.Write([]byte(`{"released":false}`))
	}))
	defer srv.Close()

	t.Setenv("WAYPOINT_SERVER", srv.URL)
	t.Setenv("WAYPOINT_TOKEN", "wpt_x")
	var out, errBuf bytes.Buffer
	c, err := newCLI(&out, &errBuf)
	if err != nil {
		t.Fatal(err)
	}
	if err := cmdSafetyRelease(c, []string{"wp-12@aaa", "WP-13@bbb"}); err != nil {
		t.Fatalf("cmdSafetyRelease: %v", err)
	}
	wantPaths := []string{
		"POST /api/v1/issues/WP-12/safety/release",
		"POST /api/v1/issues/WP-13/safety/release",
	}
	if !reflect.DeepEqual(paths, wantPaths) {
		t.Fatalf("requests = %v, want %v", paths, wantPaths)
	}
	if got := out.String(); !strings.Contains(got, "WP-12: safety screen released (task remains unreviewed).") ||
		!strings.Contains(got, "WP-13: no safety screen hold was waiting.") {
		t.Errorf("output = %q", got)
	}
	if want := []string{`{"expected_hash":"aaa"}`, `{"expected_hash":"bbb"}`}; !reflect.DeepEqual(bodies, want) {
		t.Errorf("bodies = %v, want %v", bodies, want)
	}
	// A bad argument anywhere releases nothing.
	paths = nil
	for _, bad := range []string{"not-a-key", "WP-14"} {
		if err := cmdSafetyRelease(c, []string{"WP-12@aaa", bad}); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
	if len(paths) != 0 {
		t.Errorf("released before refusing a bad argument: %v", paths)
	}
	// A later failure still says what was released.
	err = cmdSafetyRelease(c, []string{"WP-12@aaa", "WP-99@ccc"})
	if err == nil || !strings.Contains(err.Error(), "WP-99") || !strings.Contains(err.Error(), "WP-12: safety screen released") {
		t.Errorf("partial failure = %v", err)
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
