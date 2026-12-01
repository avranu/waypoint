package transcript

import (
	"reflect"
	"strings"
	"testing"
)

// Audit 2117.1: $'…' ends only at an unescaped quote, so what follows it is
// read as commands and redirects.
func TestParseShellAnsiQuote(t *testing.T) {
	cmds := ParseShell(`echo $'\'' ; sudo id`)
	if len(cmds) != 2 || cmds[0].Words[1] != "'" || cmds[1].Words[0] != "sudo" {
		t.Fatalf("got %d commands: %+v", len(cmds), cmds)
	}
	cmds = ParseShell(`echo $'a\'b\n' > /r/x.go`)
	if len(cmds) != 1 || cmds[0].Words[1] != "a'b\n" || len(cmds[0].Redirs) != 1 || cmds[0].Redirs[0] != "/r/x.go" {
		t.Fatalf("got %+v", cmds)
	}
	if wrote, known := (&ShellSession{}).Edit(`echo $'a\'b' > /r/x.go`, "/r"); !wrote || !known {
		t.Errorf("the redirect after $'a\\'b' is a write: %v %v", wrote, known)
	}
}

// Audit 2117.2: bash -c behind options that take a value.
func TestShellDashCPastValueOptions(t *testing.T) {
	for _, c := range []struct {
		args   string
		script string
		ok     bool
	}{
		{"-c S", "S", true},
		{"-lc S", "S", true},
		{"-ce S", "S", true},
		{"-o pipefail -c S", "S", true},
		{"-eo pipefail -c S", "S", true},
		{"-euo pipefail -c S", "S", true},
		{"+O extglob -c S", "S", true},
		{"--norc --rcfile x -c S", "S", true},
		{"-e script.sh", "", false},
		{"-o pipefail script.sh", "", false},
	} {
		if s, ok := ShellDashC(strings.Fields(c.args)); s != c.script || ok != c.ok {
			t.Errorf("ShellDashC(%s) = %q %v, want %q %v", c.args, s, ok, c.script, c.ok)
		}
	}
	if wrote, known := (&ShellSession{}).Edit(`bash -euo pipefail -c 'echo x > a.go'`, "/r"); !wrote || !known {
		t.Errorf("the write in bash -euo pipefail -c is read: %v %v", wrote, known)
	}
}

// Audit 2117.5 and the same thing elsewhere: an option's value (or a
// directory an option moves the write to) is not a file written in the
// command's directory.
func TestShellEditOptionValuesAreNoFiles(t *testing.T) {
	for _, c := range []struct {
		cmd          string
		wrote, known bool
	}{
		// sed: BSD -i '' and -i .bak take a word of their own.
		{`sed -i '' 's/a/b/' /srv/other/a.go`, false, true},
		{`sed -i .bak 's/a/b/' /srv/other/a.go`, false, true},
		{`sed -i '' 's/a/b/' a.go`, true, true},
		{`sed -i 's/a/b/' a.go`, true, true},
		{`sed --line-length 80 -i 's/a/b/' /tmp/a.go`, false, true},
		// cp and mv: -t DIR is where every operand goes; -S's suffix is no file.
		{`cp -t /tmp/s a.go b.go`, false, true},
		{`cp --target-directory=/tmp/s a.go`, false, true},
		{`cp -t pkg /tmp/s/a.go`, true, true},
		{`mv -S .orig /tmp/a /tmp/b`, false, true},
		// formatters: a flag's value is no file.
		{`black -l 100 /tmp/x.py`, false, true},
		{`black --line-length 100 x.py`, true, true},
		{`black -c 'x=1'`, false, true},
		{`rustfmt --edition 2021 /tmp/x.rs`, false, true},
		{`rustfmt --emit stdout x.rs`, false, true},
		{`ruff format --line-length 100 /tmp/x.py`, false, true},
		{`eslint --fix --ext .ts /tmp/s`, false, true},
		{`eslint --fix -c cfg.json src`, true, true},
		// find: its own options before the root.
		{`find -L /tmp/s -name '*.go' -exec sed -i s/a/b/ {} +`, false, true},
		{`find -L /tmp/s -name '*.go' | xargs sed -i s/a/b/`, false, true},
		{`find -name '*.go' -exec sed -i s/a/b/ {} +`, true, true},
		// curl --output-dir places the file.
		{`curl -o x.js --output-dir /tmp/s https://x/y`, false, true},
		{`curl -o x.js https://x/y`, true, true},
		// git rm --cached leaves the file alone.
		{`git rm --cached a.go`, false, true},
		{`git rm a.go`, true, true},
		// patch -o - prints.
		{`patch -o - a.go < fix.diff`, false, true},
		// A runner or go given a directory runs the tool there.
		{`pnpm -C /tmp/s exec prettier --write .`, false, true},
		{`yarn --cwd /tmp/s eslint --fix src`, false, true},
		{`uv run --directory /tmp/s ruff format`, false, true},
		{`pnpm -C web exec prettier --write .`, true, true},
		{`go -C /tmp/s fmt ./...`, false, true},
		{`go -C sub fmt ./...`, true, true},
		{`cargo fmt --manifest-path /tmp/s/Cargo.toml`, false, true},
		{`cargo fmt`, true, true},
	} {
		if wrote, known := (&ShellSession{}).Edit(c.cmd, "/r"); wrote != c.wrote || known != c.known {
			t.Errorf("Edit(%q) = %v, %v, want %v, %v", c.cmd, wrote, known, c.wrote, c.known)
		}
	}
}

// EditFiles names the files of the work a command wrote, once each.
func TestShellEditFiles(t *testing.T) {
	files, known := (&ShellSession{}).EditFiles(`sed -i s/a/b/ a.go b.go && echo x > /r/a.go && echo y > /tmp/c && patch -d sub -p1 < fix.diff`, "/r")
	if want := []string{"/r/a.go", "/r/b.go", "/r/sub/*"}; !known || !reflect.DeepEqual(files, want) {
		t.Errorf("EditFiles = %q %v, want %q", files, known, want)
	}
	if files, known := (&ShellSession{}).EditFiles(`ls`, "/r"); files != nil || !known {
		t.Errorf("ls: %q %v", files, known)
	}
}

func TestHeadOfSubcommandFlags(t *testing.T) {
	for _, c := range []struct {
		words []string
		want  string
	}{
		{[]string{"docker", "compose", "up"}, "docker compose up"},
		{[]string{"docker", "compose", "-p", "x", "up"}, "docker compose up"},
		{[]string{"docker", "compose", "-f", "compose.yml", "--profile", "dev", "ps"}, "docker compose ps"},
		{[]string{"docker", "compose", "--verbose", "down"}, "docker compose down"},
		{[]string{"kubectl", "rollout", "-n", "prod", "status", "deploy/api"}, "kubectl rollout status"},
		// kubectl's global options take values too (c7375).
		{[]string{"kubectl", "rollout", "-s", "https://k:6443", "restart", "deploy/x"}, "kubectl rollout restart"},
		{[]string{"kubectl", "rollout", "--server", "https://k:6443", "--user", "ci", "status", "deploy/x"}, "kubectl rollout status"},
		{[]string{"kubectl", "--server", "https://k:6443", "rollout", "status"}, "kubectl rollout status"},
		// make takes -j's next word as the count only when it is a number (c7395).
		{[]string{"make", "-j", "test"}, "make test"},
		{[]string{"make", "-j", "4", "test"}, "make test"},
		{[]string{"make", "-j4", "test"}, "make test"},
		{[]string{"make", "--jobs", "8", "build"}, "make build"},
		{[]string{"gmake", "-C", "sub", "-j", "lint"}, "gmake lint"},
		// An option's value is not where python's options end (c7357).
		{[]string{"python", "-m", "pytest"}, "python -m pytest"},
		{[]string{"python3", "-W", "ignore", "-m", "pytest"}, "python -m pytest"},
		{[]string{"python3", "-X", "dev", "-m", "pytest", "-q"}, "python -m pytest"},
		{[]string{"python3", "-Wignore", "-m", "pytest"}, "python -m pytest"},
		{[]string{"python3", "-c", "-m", "x"}, "python"},
		{[]string{"python3", "build.py", "-m", "x"}, "python"},
		// Attached and clustered options, as python reads them (c7371).
		{[]string{"python3", "-mpytest", "-q"}, "python -m pytest"},
		{[]string{"python3", "-Im", "pytest"}, "python -m pytest"},
		{[]string{"python3", "-B", "-m", "pytest"}, "python -m pytest"},
		{[]string{"python3", "-m"}, "python"},
		{[]string{"python3", "-Bc", "import x", "-m", "y"}, "python"},
		{[]string{"python3", "-cimport x", "-m", "y"}, "python"},
		{[]string{"python3", "--", "-m", "y"}, "python"},
	} {
		if got := HeadOf(c.words); got != c.want {
			t.Errorf("HeadOf(%v) = %q, want %q", c.words, got, c.want)
		}
	}
}

// $'…' decodes numeric escapes as bash does, so $'\x72m' is the command rm
// and $'\x2fr\x2fx.go' the path it names (c7321).
func TestParseShellAnsiNumericEscapes(t *testing.T) {
	for in, want := range map[string]string{
		`$'\x72m'`:        "rm",
		`$'\162\155'`:     "rm",
		`$'rm'`:           "rm",
		`$'\U00000072m'`:  "rm",
		`$'\x2fetc\x2fx'`: "/etc/x",
		`$'\xg'`:          `\xg`,
		`$'\q'`:           `\q`,
		`$'é'`:            "é",
		`$'\cA'`:          "\x01",
		`$'a\0b'`:         "a",
		`$'a\x00b\x41'`:   "a",
		`$'\1012'`:        "A2",
	} {
		cmds := ParseShell("echo " + in)
		if len(cmds) != 1 || len(cmds[0].Words) != 2 || cmds[0].Words[1] != want {
			t.Errorf("%s: got %+v, want %q", in, cmds, want)
		}
	}
	if cmds := ParseShell(`$'\x72m' -rf x`); len(cmds) != 1 || cmds[0].Words[0] != "rm" {
		t.Errorf("command name: %+v", cmds)
	}
	if wrote, known := (&ShellSession{}).Edit(`echo hi > $'\x2fr\x2fx.go'`, "/r"); !wrote || !known {
		t.Errorf("the redirect to $'\\x2fr\\x2fx.go' is a write: %v %v", wrote, known)
	}
}

// A command of only an input redirect is kept, with the file it reads:
// $(< F) is how bash reads F (c7358).
func TestParseShellInputOnly(t *testing.T) {
	cmds := ParseShell(`x=$(< /r/a.go); < /r/b.go`)
	if len(cmds) != 2 || len(cmds[0].Subs) != 1 || len(cmds[0].Subs[0]) != 1 || !reflect.DeepEqual(cmds[0].Subs[0][0].Ins, []string{"/r/a.go"}) ||
		!reflect.DeepEqual(cmds[1].Ins, []string{"/r/b.go"}) {
		t.Fatalf("got %+v", cmds)
	}
}

// The script finders read an interpreter's options as it does: a short
// option's value attached or in the next word, letters clustered (c7371).
func TestInterpreterOptionsAttachedAndClustered(t *testing.T) {
	for _, c := range []struct {
		words  []string
		inline string
		file   string
	}{
		{[]string{"python3", "-cprint(1)"}, "print(1)", ""},
		{[]string{"python3", "-Bc", "print(1)"}, "print(1)", ""},
		{[]string{"python3", "-uc", "open('a','w')"}, "open('a','w')", ""},
		{[]string{"python3", "-Wignore", "-c", "x"}, "x", ""},
		{[]string{"python3", "-W", "ignore", "edit.py"}, "", "edit.py"},
		{[]string{"python3", "-X", "utf8", "edit.py"}, "", "edit.py"},
		{[]string{"python3", "-Xutf8", "edit.py"}, "", "edit.py"},
		{[]string{"python3", "-mpytest", "edit.py"}, "", ""},
		{[]string{"python3", "-Im", "json.tool", "edit.py"}, "", ""},
		{[]string{"python3", "-B", "edit.py", "-c", "x"}, "", "edit.py"},
		{[]string{"node", "-pe", "1"}, "1", ""},
		{[]string{"node", "--eval=fs.writeFileSync('a','')"}, "fs.writeFileSync('a','')", ""},
		{[]string{"node", "--eval", "x"}, "x", ""},
		{[]string{"node", "--require=tsx", "edit.js"}, "", "edit.js"},
		{[]string{"node", "--require", "tsx", "edit.js"}, "", "edit.js"},
		{[]string{"ruby", "-rjson", "-e", "x"}, "x", ""},
		{[]string{"ruby", "-ne", "x"}, "x", ""},
		{[]string{"bun", "run", "edit.ts"}, "", "edit.ts"},
	} {
		if got := InlineScript(c.words, ""); got != c.inline {
			t.Errorf("InlineScript(%q) = %q, want %q", c.words, got, c.inline)
		}
		if got := ScriptFile(c.words); got != c.file {
			t.Errorf("ScriptFile(%q) = %q, want %q", c.words, got, c.file)
		}
	}
	for _, c := range []struct {
		words []string
		want  string
	}{
		{[]string{"python3", "-"}, "e.py"},
		{[]string{"python3", "-B", "-"}, "e.py"},
		{[]string{"python3", "-Wignore"}, "e.py"},
		{[]string{"python3", "-W", "ignore"}, "e.py"},
		{[]string{"python3", "-cx"}, ""},
		{[]string{"python3", "-Bc", "x"}, ""},
		{[]string{"python3", "-mpytest"}, ""},
		{[]string{"python3", "data.py"}, ""},
	} {
		if got := StdinScript(c.words, []string{"e.py"}); got != c.want {
			t.Errorf("StdinScript(%q) = %q, want %q", c.words, got, c.want)
		}
	}
	if wrote, known := (&ShellSession{}).Edit(`python3 -c"open('/r/a.go','w').write('x')"`, "/r"); !wrote || !known {
		t.Errorf("python3 -c\"…\" writes /r/a.go: %v %v", wrote, known)
	}
}
