import { execFileSync } from 'node:child_process';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';

export const SANDBOX_MODES = Object.freeze({
  DOCKER: 'docker',
  HOST: 'host',
});

export const WORKSPACE_ACCESS = Object.freeze({
  NONE: 'none',
  RO: 'ro',
  RW: 'rw',
});

export const SANDBOX_NETWORK_MODES = Object.freeze(['none', 'bridge', 'host']);

export function validateNetworkMode(networkMode) {
  const m = String(networkMode || '').trim().toLowerCase();
  if (!SANDBOX_NETWORK_MODES.includes(m)) {
    throw new Error(
      `Invalid networkMode "${networkMode}"; expected one of ${SANDBOX_NETWORK_MODES.join('|')}`
    );
  }
  return m;
}

/**
 * Sanitized Waypoint env for sandboxed workers (host and Docker modes alike):
 * ephemeral HOME/XDG plus explicitly emptied Waypoint credentials so a worker
 * can never spend the operator's Waypoint token or config.
 */
export function buildSanitizedWaypointEnv(sb) {
  return {
    HOME: sb.sbHome,
    XDG_CONFIG_HOME: sb.xdgConfig,
    XDG_DATA_HOME: sb.xdgData,
    XDG_CACHE_HOME: sb.xdgCache,
    XDG_STATE_HOME: sb.xdgState,
    WP_TOKEN: '',
    WAYPOINT_TOKEN: '',
    WAYPOINT_CONFIG_DIR: path.join(sb.xdgConfig, 'waypoint-disabled'),
  };
}

/**
 * For a linked git worktree, `<repo>/.git` is a FILE containing
 * `gitdir: <abs path>`. Inside Docker that gitdir (and its commondir) must be
 * bind-mounted alongside the repo or every git command fails. Returns the
 * extra directories to mount (gitdir first, then resolved commondir).
 */
export function resolveGitWorktreeDirs(repoPath) {
  const dirs = [];
  if (!repoPath) return dirs;
  try {
    const gitPath = path.join(repoPath, '.git');
    if (!fs.existsSync(gitPath) || !fs.statSync(gitPath).isFile()) return dirs;
    const first = String(fs.readFileSync(gitPath, 'utf8').split(/\r?\n/)[0] || '');
    const m = first.match(/^gitdir:\s*(.+)$/);
    if (!m) return dirs;
    const gitdir = path.resolve(repoPath, m[1].trim());
    if (fs.existsSync(gitdir)) dirs.push(gitdir);
    const commondirFile = path.join(gitdir, 'commondir');
    if (fs.existsSync(commondirFile)) {
      const commonRel = String(fs.readFileSync(commondirFile, 'utf8').trim().split(/\r?\n/)[0] || '');
      if (commonRel) {
        const commonDir = path.resolve(gitdir, commonRel);
        if (fs.existsSync(commonDir) && !dirs.includes(commonDir)) dirs.push(commonDir);
      }
    }
  } catch {
    // Best-effort: a plain repo (no worktree file) simply has no extra dirs.
  }
  return dirs;
}

export function validateSandboxMode(mode) {
  const m = String(mode || '').trim().toLowerCase();
  if (!Object.values(SANDBOX_MODES).includes(m)) {
    throw new Error(`Invalid sandboxMode "${mode}"; expected one of ${Object.values(SANDBOX_MODES).join('|')}`);
  }
  return m;
}

export function isDockerAvailable(dockerBin = 'docker') {
  try {
    execFileSync(dockerBin, ['info', '--format', '{{.ServerVersion}}'], {
      stdio: ['ignore', 'pipe', 'ignore'],
      timeout: 5000,
    });
    return true;
  } catch {
    return false;
  }
}

export function selectDockerImage({ preferredImage = '', dockerBin = 'docker' } = {}) {
  const candidates = [];
  if (preferredImage) candidates.push(preferredImage);
  candidates.push('ubuntu:24.04', 'node:24.20.0-trixie-slim', 'golang:1.27-bookworm');
  for (const img of candidates) {
    try {
      execFileSync(dockerBin, ['image', 'inspect', img], {
        stdio: 'ignore',
        timeout: 5000,
      });
      return img;
    } catch {
      // Try next cached image.
    }
  }
  return '';
}

/**
 * Prepares an ephemeral per-attempt isolated home/XDG directory so concurrent workers
 * and stall probes never share mutable XDG state or poison later runs.
 * Copies ONLY opencode's auth.json (never ~/.config/waypoint tokens or ~/.ssh).
 */
export function prepareSandboxHome(baseDir, hostHome = os.homedir(), options = {}) {
  const includeOpencodeAuth =
    typeof options === 'boolean' ? options : (options?.includeOpencodeAuth ?? true);
  fs.mkdirSync(baseDir, { recursive: true });
  const sbHome = fs.mkdtempSync(path.join(baseDir, 'sb-'));
  const xdgConfig = path.join(sbHome, 'xdg-config');
  const xdgData = path.join(sbHome, 'xdg-data');
  const xdgCache = path.join(sbHome, 'xdg-cache');
  const xdgState = path.join(sbHome, 'xdg-state');
  const tmpDir = path.join(sbHome, 'tmp');

  for (const d of [
    sbHome,
    xdgConfig,
    path.join(xdgConfig, 'opencode'),
    path.join(xdgData, 'opencode'),
    xdgCache,
    xdgState,
    tmpDir,
  ]) {
    fs.mkdirSync(d, { recursive: true });
  }
  // Pre-create user-owned mountpoint stubs so Docker never creates root:root stubs inside sbHome.
  const gitconfigStub = path.join(sbHome, '.gitconfig');
  if (!fs.existsSync(gitconfigStub)) fs.writeFileSync(gitconfigStub, '', 'utf8');

  // auth.json is stored in a SIBLING read-only file outside sb.xdgData (never
  // inside the rw xdgData mount) and bind-mounted :ro over the target path.
  // With includeOpencodeAuth=false (local basalt models) it is not copied at all.
  let authFile = null;
  if (includeOpencodeAuth) {
    const hostAuth = path.join(hostHome, '.local', 'share', 'opencode', 'auth.json');
    if (fs.existsSync(hostAuth)) {
      try {
        authFile = path.join(baseDir, `${path.basename(sbHome)}-auth.json`);
        fs.copyFileSync(hostAuth, authFile);
        fs.chmodSync(authFile, 0o400);
        const authStub = path.join(xdgData, 'opencode', 'auth.json');
        if (!fs.existsSync(authStub)) fs.writeFileSync(authStub, '', 'utf8');
      } catch {
        authFile = null;
        // Best-effort copy; local basalt endpoint works without OpenCode auth.json.
      }
    }
  }

  return { sbHome, xdgConfig, xdgData, xdgCache, xdgState, tmpDir, authFile };
}

export function cleanupSandboxHome(sb) {
  if (!sb?.sbHome) return;
  try {
    fs.rmSync(sb.sbHome, { recursive: true, force: true });
  } catch {
    // Best-effort cleanup.
  }
  if (sb.authFile) {
    try {
      fs.rmSync(sb.authFile, { force: true });
    } catch {
      // Best-effort cleanup.
    }
  }
}

export function sanitizeContainerName(prefix, title) {
  const slug = String(title || 'worker')
    .toLowerCase()
    .replace(/[^a-z0-9_.-]+/g, '-')
    .replace(/^-+|-+$/g, '')
    .slice(0, 36);
  return `${prefix}-${slug || 'worker'}-${process.pid}-${Date.now().toString(36)}`;
}

/**
 * Wraps an opencode verification/audit/UAT worker in a hardened ephemeral Docker sandbox:
 *  - Host $HOME, ~/.ssh, and ~/.config/waypoint are NEVER mounted.
 *  - Per-stage repo roles:
 *      - `writableRepos`: mounted `:rw` ONLY when `workspaceAccess === 'rw'` (isolated worktree)
 *      - `readOnlyRepos`: ALWAYS mounted `:ro` whenever `workspaceAccess !== 'none'`
 *      - `workspaceAccess === 'none'`: mounts NO repositories at all
 *  - Pre-creates `rubricExtensionsFile` when `rubricWritable: true` so outer passes can write it.
 *  - Enforces `--cap-drop=ALL`, `--security-opt=no-new-privileges`, `--pids-limit=512`, `--memory`, `--cpus`.
 */
export function buildSandboxInvocation({
  image,
  containerName,
  innerCmd,
  innerArgs,
  stepDir,
  stateDir,
  workspaceAccess = WORKSPACE_ACCESS.RO,
  writableRepos = [],
  readOnlyRepos = [],
  repos = [], // legacy alias: mounted rw iff workspaceAccess==='rw', else ro
  rubricExtensionsFile = '',
  rubricWritable = false,
  memoryLimit = '4g',
  cpuLimit = '2',
  hostHome = os.homedir(),
  uid = typeof process.getuid === 'function' ? process.getuid() : 1000,
  gid = typeof process.getgid === 'function' ? process.getgid() : 1000,
  envOverrides = {},
  dockerBin = 'docker',
  sandboxHome = null,
  networkMode = 'host',
  includeOpencodeAuth = true,
}) {
  if (!image) throw new Error('buildSandboxInvocation requires a Docker image');
  if (!stepDir) throw new Error('buildSandboxInvocation requires stepDir');
  if (!Object.values(WORKSPACE_ACCESS).includes(workspaceAccess)) {
    throw new Error(`Invalid workspaceAccess "${workspaceAccess}" (expected none|ro|rw)`);
  }
  const validatedNetworkMode = validateNetworkMode(networkMode);
  fs.mkdirSync(stepDir, { recursive: true });
  const sb =
    sandboxHome ||
    prepareSandboxHome(path.join(stateDir, '.sandbox-homes'), hostHome, { includeOpencodeAuth });

  const args = [
    'run',
    '--rm',
    '--init',
    '--name',
    containerName,
    '--user',
    `${uid}:${gid}`,
    '--cap-drop=ALL',
    '--security-opt=no-new-privileges',
    '--pids-limit=512',
    '--memory',
    String(memoryLimit),
    '--cpus',
    String(cpuLimit),
    `--network=${validatedNetworkMode}`,
    '-w',
    stepDir,
  ];

  const addedDst = new Set();
  const addMount = (src, dst = src, readonly = true) => {
    if (!src || !fs.existsSync(src)) return;
    if (addedDst.has(dst)) return;
    addedDst.add(dst);
    args.push('--mount', `type=bind,src=${src},dst=${dst}${readonly ? ',readonly' : ''}`);
  };

  // 1. Read-only host toolchains & TLS certs (NEVER ~/.config/waypoint or ~/.ssh).
  addMount(path.join(hostHome, '.bun'), path.join(hostHome, '.bun'), true);
  addMount(path.join(hostHome, '.local', 'bin'), path.join(hostHome, '.local', 'bin'), true);
  addMount('/usr/local', '/usr/local', true);
  addMount('/etc/ssl/certs', '/etc/ssl/certs', true);

  // 2. Isolated ephemeral writable sandbox HOME + XDG dirs with opencode config & .gitconfig overlaid :ro.
  //    $HOME itself is mounted :rw FIRST so child overlays (.gitconfig, xdg*) land cleanly inside it.
  addMount(sb.sbHome, sb.sbHome, false);
  addMount(path.join(hostHome, '.gitconfig'), path.join(sb.sbHome, '.gitconfig'), true);
  addMount(sb.xdgConfig, sb.xdgConfig, false);
  addMount(path.join(hostHome, '.config', 'opencode'), path.join(sb.xdgConfig, 'opencode'), true);
  addMount(sb.xdgData, sb.xdgData, false);
  // Strictly read-only auth.json overlay (sibling file outside the rw xdgData mount).
  if (includeOpencodeAuth && sb.authFile && fs.existsSync(sb.authFile)) {
    addMount(sb.authFile, path.join(sb.xdgData, 'opencode', 'auth.json'), true);
  }
  addMount(sb.xdgCache, sb.xdgCache, false);
  addMount(sb.xdgState, sb.xdgState, false);
  const usesHostTmp =
    stepDir.startsWith('/tmp/') || stateDir.startsWith('/tmp/') || sb.sbHome.startsWith('/tmp/');
  if (!usesHostTmp) {
    addMount(sb.tmpDir, '/tmp', false);
  }

  // 3. Step artifacts directory (writable workspace for evidence.json + output.json).
  addMount(stepDir, stepDir, false);

  // 4. Optional persistent rubric-extensions.md (:ro for inner/verifiers, :rw for outer senior pass).
  if (rubricExtensionsFile) {
    if (rubricWritable && !fs.existsSync(rubricExtensionsFile)) {
      fs.mkdirSync(path.dirname(rubricExtensionsFile), { recursive: true });
      fs.writeFileSync(rubricExtensionsFile, '# Rubric Extensions\n', 'utf8');
    }
    if (fs.existsSync(rubricExtensionsFile)) {
      addMount(rubricExtensionsFile, rubricExtensionsFile, !rubricWritable);
    }
  }

  // 5. Role-scoped repository mounts (supports rw worktree + ro reference repos simultaneously).
  //    Linked-worktree gitdir/commondir dirs ride along with the SAME ro/rw permission as their repo.
  const mountedWritable = [];
  const mountedReadOnly = [];
  const mountRepo = (rp, readonly) => {
    addMount(rp, rp, readonly);
    for (const extraDir of resolveGitWorktreeDirs(rp)) {
      addMount(extraDir, extraDir, readonly);
    }
  };
  if (workspaceAccess !== WORKSPACE_ACCESS.NONE) {
    if (workspaceAccess === WORKSPACE_ACCESS.RW) {
      for (const rp of [...writableRepos, ...repos]) {
        if (rp && fs.existsSync(rp)) {
          mountRepo(rp, false);
          if (!mountedWritable.includes(rp)) mountedWritable.push(rp);
        }
      }
      for (const rp of readOnlyRepos) {
        if (rp && fs.existsSync(rp) && !mountedWritable.includes(rp)) {
          mountRepo(rp, true);
          if (!mountedReadOnly.includes(rp)) mountedReadOnly.push(rp);
        }
      }
    } else {
      for (const rp of [...repos, ...writableRepos, ...readOnlyRepos]) {
        if (rp && fs.existsSync(rp)) {
          mountRepo(rp, true);
          if (!mountedReadOnly.includes(rp)) mountedReadOnly.push(rp);
        }
      }
    }
  }

  const containerEnv = {
    ...buildSanitizedWaypointEnv(sb),
    TMPDIR: '/tmp',
    SSL_CERT_FILE: '/etc/ssl/certs/ca-certificates.crt',
    PATH: `${path.join(hostHome, '.bun', 'bin')}:${path.join(hostHome, '.local', 'bin')}:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin`,
    ...envOverrides,
  };

  for (const [k, v] of Object.entries(containerEnv)) {
    if (v === undefined || v === null) continue;
    args.push('-e', `${k}=${String(v)}`);
  }

  args.push(image, innerCmd, ...innerArgs);
  return {
    cmd: dockerBin,
    args,
    sandboxHome: sb,
    workspaceAccess,
    networkMode: validatedNetworkMode,
    writableRepos: mountedWritable,
    readOnlyRepos: mountedReadOnly,
    mountedRepos: [...mountedWritable, ...mountedReadOnly],
  };
}

/**
 * Strict read-only wrapper over buildSandboxInvocation (forces workspaceAccess='ro').
 */
export function buildReadOnlySandboxInvocation(opts) {
  return buildSandboxInvocation({
    ...opts,
    workspaceAccess: WORKSPACE_ACCESS.RO,
    writableRepos: [],
    rubricWritable: false,
  });
}

export function stopDockerContainerSafe(containerName, dockerBin = 'docker') {
  if (!containerName) return;
  try {
    execFileSync(dockerBin, ['rm', '-f', containerName], {
      stdio: 'ignore',
      timeout: 10_000,
    });
  } catch {
    // Already exited/removed.
  }
}

export function inspectDockerContainer(containerName, dockerBin = 'docker') {
  if (!containerName) return { cpuPercent: 0, procs: '' };
  let cpuPercent = 0;
  let procs = '';
  try {
    const out = execFileSync(
      dockerBin,
      ['stats', '--no-stream', '--format', '{{.CPUPerc}}', containerName],
      { encoding: 'utf8', stdio: ['ignore', 'pipe', 'ignore'], timeout: 5000 }
    );
    const num = Number.parseFloat(String(out || '').trim().replace('%', ''));
    if (Number.isFinite(num)) cpuPercent = num;
  } catch {
    // Container may have just exited.
  }
  try {
    procs = execFileSync(dockerBin, ['top', containerName, '-eo', 'pid,ppid,pcpu,etime,args'], {
      encoding: 'utf8',
      stdio: ['ignore', 'pipe', 'ignore'],
      timeout: 5000,
    }).trim();
  } catch {
    // Ignore.
  }
  return { cpuPercent, procs };
}
