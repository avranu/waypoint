package api

import (
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

var cliFileRE = regexp.MustCompile(`^(wp-(linux|darwin|windows)-(amd64|arm64)(\.exe)?|waypoint-sandboxd-linux-(amd64|arm64)|SHA256SUMS)$`)

const installScript = `#!/bin/sh
# Installs wp, the Waypoint command-line client, for {{BASE}}.
# Set WP_INSTALL_DIR to choose where (default ~/.local/bin).
#   curl -fsSL {{BASE}}/cli | sh                 install wp
#   curl -fsSL {{BASE}}/setup | sh               install wp, then set this machine up (wp setup)
#   curl -fsSL {{BASE}}/setup | sh -s -- --yes   the same without questions (wp setup -h for more)
set -eu
base='{{BASE}}'
setup={{SETUP}}
if [ "${1:-}" = setup ]; then setup=1; shift; fi
os=$(uname -s | tr '[:upper:]' '[:lower:]')
arch=$(uname -m)
case "$arch" in
  x86_64|amd64) arch=amd64 ;;
  aarch64|arm64) arch=arm64 ;;
  *) echo "wp: no build for this CPU ($arch)" >&2; exit 1 ;;
esac
case "$os" in
  linux|darwin) ;;
  *) echo "wp: no shell installer for $os; on Windows (PowerShell) run: irm $base/setup.ps1 | iex" >&2; exit 1 ;;
esac
file="wp-$os-$arch"
dir="${WP_INSTALL_DIR:-$HOME/.local/bin}"
mkdir -p "$dir"
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
curl -fsSL "$base/cli/$file" -o "$tmp/$file"
curl -fsSL "$base/cli/SHA256SUMS" -o "$tmp/SHA256SUMS"
want=$(grep " $file\$" "$tmp/SHA256SUMS" | cut -d' ' -f1)
if command -v sha256sum >/dev/null 2>&1; then got=$(sha256sum "$tmp/$file" | cut -d' ' -f1)
else got=$(shasum -a 256 "$tmp/$file" | cut -d' ' -f1); fi
if [ -z "$want" ] || [ "$want" != "$got" ]; then echo "wp: checksum mismatch; not installing" >&2; exit 1; fi
chmod +x "$tmp/$file"
mv "$tmp/$file" "$dir/wp"
"$dir/wp" config server "$base" >/dev/null
echo "Installed wp to $dir/wp, pointed at $base"
case ":$PATH:" in *":$dir:"*) ;; *) echo "Add $dir to your PATH." ;; esac
if [ "$setup" = 1 ]; then
  echo
  rm -rf "$tmp"
  trap - EXIT
  # This script is wp's stdin, so wp setup asks its one question on the
  # terminal (/dev/tty); with no terminal, pass --yes.
  exec "$dir/wp" setup ${1+"$@"}
fi
echo "Next: wp setup (signs in, and sets up the Claude Code hooks and a runner)"
`

const installScriptPS = `# Installs wp, the Waypoint command-line client, for {{BASE}}.
# Set WP_INSTALL_DIR to choose where (default $HOME\.local\bin).
#   irm {{BASE}}/cli.ps1 | iex                 install wp
#   irm {{BASE}}/setup.ps1 | iex               install wp, then set this machine up (wp setup)
#   & ([scriptblock]::Create((irm {{BASE}}/setup.ps1))) --yes   the same without questions
$ErrorActionPreference = 'Stop'
$ProgressPreference = 'SilentlyContinue'
try { [Net.ServicePointManager]::SecurityProtocol = [Net.ServicePointManager]::SecurityProtocol -bor 3072 } catch {}
$base = '{{BASE_PS}}'
$setup = ${{SETUP_PS}}
$setupArgs = @($args)
if ($setupArgs.Count -gt 0 -and $setupArgs[0] -eq 'setup') {
  $setup = $true
  if ($setupArgs.Count -gt 1) { $setupArgs = @($setupArgs[1..($setupArgs.Count - 1)]) } else { $setupArgs = @() }
}
$rawArch = if ($env:PROCESSOR_ARCHITEW6432) { $env:PROCESSOR_ARCHITEW6432 } else { $env:PROCESSOR_ARCHITECTURE }
switch -Regex ($rawArch) {
  '^(AMD64|x86_64|X64)$' { $arch = 'amd64' }
  '^(ARM64|AARCH64)$'    { $arch = 'arm64' }
  default { throw "wp: no build for this CPU ($rawArch)" }
}
$file = "wp-windows-$arch.exe"
$homeDir = if ($HOME) { $HOME } else { $env:USERPROFILE }
$dir = if ($env:WP_INSTALL_DIR) { $env:WP_INSTALL_DIR } else { Join-Path $homeDir '.local\bin' }
New-Item -ItemType Directory -Force -Path $dir | Out-Null
$dest = Join-Path $dir 'wp.exe'
$tmp = Join-Path ([IO.Path]::GetTempPath()) ("wp-install-" + [Guid]::NewGuid().ToString('N'))
New-Item -ItemType Directory -Force -Path $tmp | Out-Null
$tmpFile = Join-Path $tmp $file
$sumsFile = Join-Path $tmp 'SHA256SUMS'
try {
  Invoke-WebRequest -UseBasicParsing -Uri "$base/cli/$file" -OutFile $tmpFile
  Invoke-WebRequest -UseBasicParsing -Uri "$base/cli/SHA256SUMS" -OutFile $sumsFile
  $want = $null
  foreach ($line in Get-Content -Path $sumsFile) {
    if ($line -match '^([0-9a-fA-F]{64})\s+\*?(.+)$') {
      if ($Matches[2].Trim() -eq $file) {
        $want = $Matches[1].ToLowerInvariant()
        break
      }
    }
  }
  $got = (Get-FileHash -Algorithm SHA256 -Path $tmpFile).Hash.ToLowerInvariant()
  if (-not $want -or $want -ne $got) {
    throw 'wp: checksum mismatch; not installing'
  }
  if (Test-Path -LiteralPath $dest) {
    $old = "$dest.old"
    Remove-Item -LiteralPath $old -Force -ErrorAction SilentlyContinue
    if (Test-Path -LiteralPath $old) {
      $old = "$dest.old-$([DateTimeOffset]::UtcNow.ToUnixTimeMilliseconds())"
    }
    Move-Item -LiteralPath $dest -Destination $old -Force
    try {
      Move-Item -LiteralPath $tmpFile -Destination $dest -Force
    } catch {
      Move-Item -LiteralPath $old -Destination $dest -Force -ErrorAction SilentlyContinue
      throw
    }
    Remove-Item -LiteralPath $old -Force -ErrorAction SilentlyContinue
  } else {
    Move-Item -LiteralPath $tmpFile -Destination $dest -Force
  }
} finally {
  Remove-Item -LiteralPath $tmp -Recurse -Force -ErrorAction SilentlyContinue
}
& $dest config server $base | Out-Null
if ($LASTEXITCODE -ne 0) { exit $LASTEXITCODE }
Write-Host "Installed wp to $dest, pointed at $base"
$normDir = $dir.TrimEnd('\', '/')
$userPath = [Environment]::GetEnvironmentVariable('Path', 'User')
$userEntries = @()
if ($userPath) { $userEntries = @($userPath -split ';' | Where-Object { $_ -ne '' }) }
$inUser = $false
foreach ($e in $userEntries) {
  if ($e.TrimEnd('\', '/') -ieq $normDir) { $inUser = $true; break }
}
if (-not $inUser) {
  $newUserPath = if ($userPath) { $userPath.TrimEnd(';') + ';' + $dir } else { $dir }
  [Environment]::SetEnvironmentVariable('Path', $newUserPath, 'User')
  Write-Host "Added $dir to your user PATH."
}
$inSession = $false
foreach ($e in ($env:Path -split ';')) {
  if ($e.TrimEnd('\', '/') -ieq $normDir) { $inSession = $true; break }
}
if (-not $inSession) {
  $env:Path = "$dir;$env:Path"
}
if ($setup) {
  Write-Host ''
  & $dest setup @setupArgs
  if ($LASTEXITCODE -ne 0) { exit $LASTEXITCODE }
} else {
  Write-Host 'Next: wp setup (signs in, and sets up the coding-agent hooks and a runner)'
}
`

func isPowerShellUA(r *http.Request) bool {
	return strings.Contains(strings.ToLower(r.Header.Get("User-Agent")), "powershell")
}

func (s *Server) cliInstall(w http.ResponseWriter, r *http.Request) {
	w.Header().Add("Vary", "User-Agent")
	if isPowerShellUA(r) {
		s.writeInstallScriptPS(w, false)
		return
	}
	s.writeInstallScript(w, "0")
}

// cliSetup is the installer that goes on to `wp setup`.
func (s *Server) cliSetup(w http.ResponseWriter, r *http.Request) {
	w.Header().Add("Vary", "User-Agent")
	if isPowerShellUA(r) {
		s.writeInstallScriptPS(w, true)
		return
	}
	s.writeInstallScript(w, "1")
}

func (s *Server) cliInstallPS(w http.ResponseWriter, r *http.Request) {
	s.writeInstallScriptPS(w, false)
}

func (s *Server) cliSetupPS(w http.ResponseWriter, r *http.Request) {
	s.writeInstallScriptPS(w, true)
}

func (s *Server) writeInstallScript(w http.ResponseWriter, setup string) {
	w.Header().Set("Content-Type", "text/x-shellscript; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	script := strings.NewReplacer("{{BASE}}", s.cfg.BaseURL, "{{SETUP}}", setup).Replace(installScript)
	w.Write([]byte(script)) // #nosec G705 -- a fixed script; BaseURL is operator config
}

func (s *Server) writeInstallScriptPS(w http.ResponseWriter, setup bool) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	setupVal := "false"
	if setup {
		setupVal = "true"
	}
	basePS := strings.ReplaceAll(s.cfg.BaseURL, "'", "''")
	script := strings.NewReplacer(
		"{{BASE}}", s.cfg.BaseURL,
		"{{BASE_PS}}", basePS,
		"{{SETUP_PS}}", setupVal,
	).Replace(installScriptPS)
	w.Write([]byte(script)) // #nosec G705 -- a fixed script; BaseURL is operator config
}

func (s *Server) cliFile(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("file")
	if !cliFileRE.MatchString(name) || s.cfg.CLIDir == "" {
		http.NotFound(w, r)
		return
	}
	path := filepath.Join(s.cfg.CLIDir, name) // #nosec G703 -- name matched cliFileRE: no separators
	if _, err := os.Stat(path); err != nil {  // #nosec G703 -- as above
		http.Error(w, "this server was built without the wp CLI binaries", http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Cache-Control", "no-cache")
	http.ServeFile(w, r, path) // #nosec G703 -- as above
}
