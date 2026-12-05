package main

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
)

func TestSafetyReleaseCLI(t *testing.T) {
	var paths []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.Method+" "+r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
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
	if err := cmdSafetyRelease(c, []string{"wp-12", "WP-13"}); err != nil {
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
	if err := cmdSafetyRelease(c, []string{"not-a-key"}); err == nil {
		t.Error("invalid key accepted")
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
