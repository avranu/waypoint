package harness

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func installAt(t *testing.T, a Adapter, path string, opts InstallOpts) InstallResult {
	t.Helper()
	res, err := a.Install(path, opts)
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func readText(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestCursorInstallKeepsOtherHooks(t *testing.T) {
	a := ByName("cursor-agent")
	home := t.TempDir()
	path := a.ConfigPath(home, func(string) string { return "/elsewhere" })
	if path != filepath.Join(home, ".cursor", "hooks.json") {
		t.Fatalf("path %s", path)
	}
	mine := `{"version":1,"hooks":{"preToolUse":[{"command":"./mine.sh"}],"stop":[{"command":"./stop.sh"}]}}`
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(mine), 0o600); err != nil {
		t.Fatal(err)
	}
	if res := installAt(t, a, path, InstallOpts{Exe: "/old/wp", OnlyIfInstalled: true}); res.Present || res.Changed || readText(t, path) != mine {
		t.Fatalf("a refresh installed it: %+v", res)
	}
	installAt(t, a, path, InstallOpts{Exe: "/old/wp"})
	installAt(t, a, path, InstallOpts{Exe: "/new dir/wp"})
	if res := installAt(t, a, path, InstallOpts{Exe: "/new dir/wp"}); res.Changed || !res.Present {
		t.Errorf("installed twice: %+v", res)
	}
	var doc struct {
		Version int `json:"version"`
		Hooks   map[string][]struct {
			Command    string `json:"command"`
			FailClosed bool   `json:"failClosed"`
			Timeout    int    `json:"timeout"`
		} `json:"hooks"`
	}
	if err := json.Unmarshal([]byte(readText(t, path)), &doc); err != nil {
		t.Fatal(err)
	}
	pre := doc.Hooks["preToolUse"]
	if doc.Version != 1 || len(pre) != 2 || pre[0].Command != "./mine.sh" || len(doc.Hooks["stop"]) != 1 {
		t.Fatalf("hooks: %+v", doc)
	}
	if w := pre[1]; !strings.Contains(w.Command, "/new dir/wp") || !strings.HasSuffix(w.Command, "hook run --harness cursor --kind pre-tool") || !w.FailClosed || w.Timeout == 0 {
		t.Errorf("wp's hook: %+v", w)
	}
	// Someone's edit that lets calls through when the hook breaks is put right.
	if err := os.WriteFile(path, []byte(strings.Replace(readText(t, path), `"failClosed": true`, `"failClosed": false`, 1)), 0o600); err != nil {
		t.Fatal(err)
	}
	if res := installAt(t, a, path, InstallOpts{Exe: "/new dir/wp"}); !res.Changed {
		t.Error("failClosed false counted as installed")
	}
	installAt(t, a, path, InstallOpts{Uninstall: true})
	if s := readText(t, path); strings.Contains(s, "hook run") || !strings.Contains(s, "./mine.sh") || !strings.Contains(s, "./stop.sh") {
		t.Errorf("after uninstall: %s", s)
	}
	for _, bad := range []string{"{not json", `{"hooks":[]}`, `{"hooks":{"preToolUse":{}}}`} {
		if err := os.WriteFile(path, []byte(bad), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := a.Install(path, InstallOpts{Exe: "/wp"}); err == nil || readText(t, path) != bad {
			t.Errorf("%s: err %v, now %s", bad, err, readText(t, path))
		}
	}
}

func TestOpencodeInstall(t *testing.T) {
	a := ByName("opencode")
	path := a.ConfigPath("/home/x", func(k string) string { return map[string]string{"XDG_CONFIG_HOME": t.TempDir()}[k] })
	if !strings.HasSuffix(path, filepath.Join("opencode", "plugins", "waypoint.js")) {
		t.Fatalf("path %s", path)
	}
	if res := installAt(t, a, path, InstallOpts{Exe: "/wp", OnlyIfInstalled: true}); res.Changed {
		t.Error("a refresh installed it")
	}
	installAt(t, a, path, InstallOpts{Exe: "/old/wp"})
	if res := installAt(t, a, path, InstallOpts{Exe: `/new "dir"/wp`}); !res.Changed || !res.Present {
		t.Errorf("not updated: %+v", res)
	}
	if res := installAt(t, a, path, InstallOpts{Exe: `/new "dir"/wp`}); res.Changed {
		t.Errorf("written twice: %+v", res)
	}
	if s := readText(t, path); !strings.Contains(s, `const WP = "/new \"dir\"/wp"`) {
		t.Errorf("the program isn't quoted: %s", s)
	}
	installAt(t, a, path, InstallOpts{Uninstall: true})
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Errorf("still there: %v", err)
	}
	if err := os.WriteFile(path, []byte("export default {}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Install(path, InstallOpts{Exe: "/wp"}); err == nil {
		t.Error("replaced a plugin that isn't wp's")
	}
	installAt(t, a, path, InstallOpts{Uninstall: true})
	if readText(t, path) != "export default {}\n" {
		t.Error("removed a plugin that isn't wp's")
	}
}

// The plugin, run by Node as OpenCode 1 and 2 do, tells wp who is calling what,
// and refuses the call when wp does or can't say.
func TestOpencodePlugin(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("no node")
	}
	dir := t.TempDir()
	saw := filepath.Join(dir, "saw.json")
	wp := func(name, body string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte("#!/bin/sh\n"+body+"\n"), 0o700); err != nil { // #nosec G306 -- a fake wp the test runs
			t.Fatal(err)
		}
		return p
	}
	const driver = `
const p = (await import(process.argv[2])).default
let before
const call = { sessionID: "s1", id: "c1", callID: "c1", tool: process.argv[4] }
if (process.argv[3] === "2") {
  await p.setup({
    tool: { hook: async (name, fn) => { if (name === "execute.before") before = () => fn({ ...call, input: { command: "ls" } }) } },
    session: { get: async () => ({ model: { id: "m-1", variant: "high" }, location: { directory: "/w" } }) },
    mcp: { list: async () => ({ data: [{ name: "my.srv" }] }) },
  })
} else {
  const h = await p.server({ client: { mcp: { status: async () => ({ data: { "my.srv": {} } }) } }, directory: "/w" })
  await h["chat.params"]({ sessionID: "s1", agent: "build", model: { id: "m-1" }, message: { model: { variant: "high" } } }, { options: {} })
  await h["chat.params"]({ sessionID: "s1", agent: "title", model: { id: "small" }, message: {} }, { options: {} })
  before = () => h["tool.execute.before"](call, { args: { command: "ls" } })
}
try { await before(); console.log("ran") } catch (e) { console.log("refused: " + e.message) }
`
	drive := filepath.Join(dir, "drive.mjs")
	if err := os.WriteFile(drive, []byte(driver), 0o600); err != nil {
		t.Fatal(err)
	}
	plugin := filepath.Join(dir, "plugin.mjs")
	run := func(exe, version, tool string) string {
		t.Helper()
		_ = os.Remove(plugin)
		installAt(t, ByName("opencode"), plugin, InstallOpts{Exe: exe})
		out, err := exec.Command(node, drive, plugin, version, tool).CombinedOutput() // #nosec G204 -- the test's own files
		if err != nil {
			t.Fatalf("%v: %s", err, out)
		}
		return strings.TrimSpace(string(out))
	}
	allow := wp("allow", "cat > '"+saw+"'; echo '{\"decision\":\"allow\"}'")
	for _, version := range []string{"1", "2"} {
		if out := run(allow, version, "bash"); out != "ran" {
			t.Errorf("v%s allowed: %s", version, out)
		}
		ev, err := ByName("opencode").Decode([]byte(readText(t, saw)))
		if err != nil || ev.Model != "m-1" || string(ev.EffortRaw) != `{"level":"high"}` || ev.SessionID != "s1" || ev.Cwd != "/w" || ev.ToolName != ToolBash || !strings.Contains(string(ev.ToolInput), `"command":"ls"`) {
			t.Errorf("v%s: wp was told %+v (%v)", version, ev, err)
		}
		run(allow, version, "my_srv_look")
		if ev, _ := ByName("opencode").Decode([]byte(readText(t, saw))); ev.ToolName != "mcp__my_srv__look" {
			t.Errorf("v%s: an MCP tool is %q", version, ev.ToolName)
		}
		for exe, want := range map[string]string{
			wp("deny", `cat >/dev/null; echo '{"decision":"deny","reason":"not you"}'`): "refused: not you",
			wp("silent", "cat >/dev/null"):   "couldn't run",
			wp("broken", "exit 3"):           "couldn't run",
			filepath.Join(dir, "missing-wp"): "couldn't run",
		} {
			if out := run(exe, version, "bash"); !strings.HasPrefix(out, "refused: ") || !strings.Contains(out, want) {
				t.Errorf("v%s, %s: %s", version, filepath.Base(exe), out)
			}
		}
	}

	// c12512: OpenCode 1 plugin refreshes LRU order so an active session
	// survives 500+ newer sessions without losing its model.
	const lruDriver = `
const p = (await import(process.argv[2])).default
const h = await p.server({ client: { mcp: { status: async () => ({ data: {} }) } }, directory: "/w" })
await h["chat.params"]({ sessionID: "active", agent: "build", model: { id: "m-active" }, message: { model: { variant: "high" } } }, { options: {} })
for (let i = 0; i < 300; i++) {
  await h["chat.params"]({ sessionID: "old-" + i, agent: "build", model: { id: "m-other" }, message: {} }, { options: {} })
}
// Refresh active session before exceeding 500 total sessions.
await h["chat.params"]({ sessionID: "active", agent: "build", model: { id: "m-active" }, message: { model: { variant: "high" } } }, { options: {} })
for (let i = 0; i < 300; i++) {
  await h["chat.params"]({ sessionID: "new-" + i, agent: "build", model: { id: "m-other" }, message: {} }, { options: {} })
}
await h["tool.execute.before"]({ sessionID: "active", callID: "c2", tool: "bash" }, { args: { command: "ls" } })
console.log("ok")
`
	lruPath := filepath.Join(dir, "lru.mjs")
	if err := os.WriteFile(lruPath, []byte(lruDriver), 0o600); err != nil {
		t.Fatal(err)
	}
	_ = os.Remove(plugin)
	installAt(t, ByName("opencode"), plugin, InstallOpts{Exe: allow})
	if out, err := exec.Command(node, lruPath, plugin).CombinedOutput(); err != nil || strings.TrimSpace(string(out)) != "ok" { // #nosec G204 -- the test's own files
		t.Fatalf("v1 lru: %v: %s", err, out)
	}
	if ev, err := ByName("opencode").Decode([]byte(readText(t, saw))); err != nil || ev.Model != "m-active" || string(ev.EffortRaw) != `{"level":"high"}` {
		t.Errorf("v1 lru evicted active session: %+v (%v)", ev, err)
	}
}
