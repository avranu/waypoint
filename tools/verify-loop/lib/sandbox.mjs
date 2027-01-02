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
 * Per-model network resolution: explicit `config.networkMode` wins; local
 * loopback `basalt-*` models (opencode.jsonc points them at 127.0.0.1) may
 * use `config.localModelNetworkMode` (default 'host', since bridge cannot
 * reach host loopback); ALL cloud/external models default to isolated
 * 'bridge' so a sandboxed worker can never reach host loopback services.
 */
export function resolveNetworkModeForModel(config, model) {
  const explicit = typeof config === 'string' ? config : config?.networkMode;
  if (explicit) return validateNetworkMode(explicit);
  if (String(model || '').startsWith('basalt-')) {
    return validateNetworkMode(config?.localModelNetworkMode || 'host');
  }
  return 'bridge';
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
 * bind-mounted alongside the repo or every git command fails. Per Audit
 * #7528.1/#7563.1, BOTH the gitdir and the commondir (the MAIN repo's `.git`,
 * incl. shared hooks/config/refs/objects) are ALWAYS mounted strictly `:ro`,
 * and in rw mode the `<repo>/.git` pointer file itself is also overlaid `:ro`
 * (see mountRepo) — workers edit working-tree files only and cannot mutate
 * `.git` inside the container. There is no commit-automation code in
 * `tools/verify-loop/` today: any future git staging/commits for read-write
 * adapters would be performed on the host outside the container (the shipped
 * `waypoint-requests` adapter is read-only).
 * Returns `{ gitdir, commondir }` (either may be null).
 */
export function resolveGitWorktreeDirs(repoPath) {
  const out = { gitdir: null, commondir: null };
  if (!repoPath) return out;
  try {
    const gitPath = path.join(repoPath, '.git');
    if (!fs.existsSync(gitPath) || !fs.statSync(gitPath).isFile()) return out;
    const first = String(fs.readFileSync(gitPath, 'utf8').split(/\r?\n/)[0] || '');
    const m = first.match(/^gitdir:\s*(.+)$/);
    if (!m) return out;
    const gitdir = path.resolve(repoPath, m[1].trim());
    if (!fs.existsSync(gitdir)) return out;
    out.gitdir = gitdir;
    const commondirFile = path.join(gitdir, 'commondir');
    if (fs.existsSync(commondirFile)) {
      const commonRel = String(fs.readFileSync(commondirFile, 'utf8').trim().split(/\r?\n/)[0] || '');
      if (commonRel) {
        const commonDir = path.resolve(gitdir, commonRel);
        if (fs.existsSync(commonDir)) out.commondir = commonDir;
      }
    }
  } catch {
    // Best-effort: a plain repo (no worktree file) simply has no extra dirs.
  }
  return out;
}

/** Back-compat helper: flat `[gitdir, commondir]` list (existing dirs only). */
export function listGitWorktreeDirs(repoPath) {
  const { gitdir, commondir } = resolveGitWorktreeDirs(repoPath);
  const dirs = [];
  if (gitdir) dirs.push(gitdir);
  if (commondir && commondir !== gitdir) dirs.push(commondir);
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

export function selectDockerImage({
  preferredImage = '',
  dockerBin = 'docker',
  execFn = execFileSync,
} = {}) {
  const candidates = [];
  if (preferredImage) candidates.push(preferredImage);
  candidates.push(
    'ubuntu:24.04',
    'node:24.20.0-trixie-slim',
    'golang:1.27-bookworm',
    'node:24-bookworm-slim',
    'node:24-slim',
    'debian:bookworm-slim'
  );
  for (const img of candidates) {
    try {
      execFn(dockerBin, ['image', 'inspect', img], {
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
function copyDirRecursive(src, dst) {
  fs.mkdirSync(dst, { recursive: true });
  for (const entry of fs.readdirSync(src, { withFileTypes: true })) {
    const s = path.join(src, entry.name);
    const d = path.join(dst, entry.name);
    if (entry.isDirectory()) copyDirRecursive(s, d);
    else if (entry.isFile()) fs.copyFileSync(s, d);
    else if (entry.isSymbolicLink()) {
      // Dotfile managers (stow/chezmoi) commonly symlink config entries;
      // recreate the link so the sandboxed home matches the host instead of
      // silently dropping files the host actually has.
      try {
        fs.symlinkSync(fs.readlinkSync(s), d);
      } catch {
        // Best-effort: skip links that cannot be recreated.
      }
    }
  }
}

export function prepareSandboxHome(baseDir, hostHome = os.homedir(), options = {}) {
  const includeOpencodeAuth =
    typeof options === 'boolean' ? options : (options?.includeOpencodeAuth ?? true);
  const forHostMode = typeof options === 'boolean' ? false : Boolean(options?.forHostMode ?? false);
  const resolvedBaseDir = path.resolve(baseDir);
  const resolvedHostHome = path.resolve(hostHome);
  fs.mkdirSync(resolvedBaseDir, { recursive: true });
  const sbHome = fs.mkdtempSync(path.join(resolvedBaseDir, 'sb-'));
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

  // Host mode has NO Docker bind mounts, so the ephemeral HOME must receive
  // real copies: host ~/.config/opencode files, and (when requested) the real
  // auth.json directly at xdgData/opencode/auth.json (0400) — never a stub.
  if (forHostMode) {
    try {
      const hostOpencodeConfig = path.join(resolvedHostHome, '.config', 'opencode');
      if (fs.existsSync(hostOpencodeConfig)) {
        copyDirRecursive(hostOpencodeConfig, path.join(xdgConfig, 'opencode'));
      }
    } catch {
      // Best-effort copy.
    }
    if (includeOpencodeAuth) {
      const hostAuth = path.join(resolvedHostHome, '.local', 'share', 'opencode', 'auth.json');
      if (fs.existsSync(hostAuth)) {
        try {
          const target = path.join(xdgData, 'opencode', 'auth.json');
          fs.copyFileSync(hostAuth, target);
          fs.chmodSync(target, 0o400);
        } catch {
          // Best-effort copy.
        }
      }
    }
    return { sbHome, xdgConfig, xdgData, xdgCache, xdgState, tmpDir, authFile: null };
  }

  // Docker mode: auth.json is stored in a SIBLING read-only file outside
  // sb.xdgData (never inside the rw xdgData mount) and bind-mounted :ro over
  // the target path. With includeOpencodeAuth=false (local basalt models) it
  // is not copied at all.
  let authFile = null;
  if (includeOpencodeAuth) {
    const hostAuth = path.join(resolvedHostHome, '.local', 'share', 'opencode', 'auth.json');
    if (fs.existsSync(hostAuth)) {
      try {
        authFile = path.join(resolvedBaseDir, `${path.basename(sbHome)}-auth.json`);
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
  readOnlyFiles = [],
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
  networkMode = 'bridge',
  includeOpencodeAuth = true,
  workdir = '',
}) {
  if (!image) throw new Error('buildSandboxInvocation requires a Docker image');
  if (!stepDir) throw new Error('buildSandboxInvocation requires stepDir');
  if (!Object.values(WORKSPACE_ACCESS).includes(workspaceAccess)) {
    throw new Error(`Invalid workspaceAccess "${workspaceAccess}" (expected none|ro|rw)`);
  }
  const validatedNetworkMode = validateNetworkMode(networkMode);
  const resolvedStepDir = path.resolve(stepDir);
  const resolvedStateDir = stateDir ? path.resolve(stateDir) : path.dirname(resolvedStepDir);
  const resolvedHostHome = path.resolve(hostHome);
  const resolvedWorkdir = workdir ? path.resolve(workdir) : resolvedStepDir;
  const resolvedRubricFile = rubricExtensionsFile ? path.resolve(rubricExtensionsFile) : '';
  fs.mkdirSync(resolvedStepDir, { recursive: true });
  const sb =
    sandboxHome ||
    prepareSandboxHome(path.join(resolvedStateDir, '.sandbox-homes'), resolvedHostHome, { includeOpencodeAuth });

  const args = [
    'run',
    '--rm',
    '--init',
    '--entrypoint',
    '',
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
    resolvedWorkdir,
  ];

  const addedDst = new Set();
  const addMount = (src, dst = src, readonly = true) => {
    if (!src) return;
    const absSrc = path.resolve(src);
    const absDst = path.resolve(dst);
    if (!fs.existsSync(absSrc)) return;
    if (addedDst.has(absDst)) return;
    addedDst.add(absDst);
    args.push('--mount', `type=bind,src=${absSrc},dst=${absDst}${readonly ? ',readonly' : ''}`);
  };

  // 1. Read-only host toolchains & TLS certs (NEVER ~/.config/waypoint or ~/.ssh).
  addMount(path.join(resolvedHostHome, '.bun'), path.join(resolvedHostHome, '.bun'), true);
  addMount(path.join(resolvedHostHome, '.local', 'bin'), path.join(resolvedHostHome, '.local', 'bin'), true);
  addMount('/usr/local', '/usr/local', true);
  addMount('/etc/ssl/certs', '/etc/ssl/certs', true);

  // 2. Isolated ephemeral writable sandbox HOME + XDG dirs with opencode config & .gitconfig overlaid :ro.
  //    $HOME itself is mounted :rw FIRST so child overlays (.gitconfig, xdg*) land cleanly inside it.
  addMount(sb.sbHome, sb.sbHome, false);
  addMount(path.join(resolvedHostHome, '.gitconfig'), path.join(sb.sbHome, '.gitconfig'), true);
  addMount(sb.xdgConfig, sb.xdgConfig, false);
  addMount(path.join(resolvedHostHome, '.config', 'opencode'), path.join(sb.xdgConfig, 'opencode'), true);
  addMount(sb.xdgData, sb.xdgData, false);
  // Strictly read-only auth.json overlay (sibling file outside the rw xdgData mount).
  if (includeOpencodeAuth && sb.authFile && fs.existsSync(sb.authFile)) {
    addMount(sb.authFile, path.join(sb.xdgData, 'opencode', 'auth.json'), true);
  }
  addMount(sb.xdgCache, sb.xdgCache, false);
  addMount(sb.xdgState, sb.xdgState, false);
  const usesHostTmp =
    resolvedStepDir.startsWith('/tmp/') ||
    resolvedStateDir.startsWith('/tmp/') ||
    sb.sbHome.startsWith('/tmp/');
  if (!usesHostTmp) {
    addMount(sb.tmpDir, '/tmp', false);
  }

  // 3. Stage writable output directory (authoritative inputs like evidence.json
  //    and host logs live outside this directory in a host-controlled parent).
  addMount(resolvedStepDir, resolvedStepDir, false);

  // 3b. Authoritative host-controlled inputs (e.g. evidence.json) mounted strictly :ro.
  for (const rf of readOnlyFiles || []) {
    if (rf) addMount(rf, rf, true);
  }

  // 4. Optional persistent rubric-extensions.md (:ro for inner/verifiers, :rw for outer senior pass).
  if (resolvedRubricFile) {
    if (rubricWritable && !fs.existsSync(resolvedRubricFile)) {
      fs.mkdirSync(path.dirname(resolvedRubricFile), { recursive: true });
      fs.writeFileSync(resolvedRubricFile, '# Rubric Extensions\n', 'utf8');
    }
    if (fs.existsSync(resolvedRubricFile)) {
      addMount(resolvedRubricFile, resolvedRubricFile, !rubricWritable);
    }
  }

  // 5. Role-scoped repository mounts (supports rw worktree + ro reference repos simultaneously).
  //    Audit #7528.1/7528.11/#7563.1 STRUCTURAL INVARIANT: sandboxed workers
  //    NEVER receive write access to host `.git` metadata — whether linked
  //    worktree OR plain clone. Workers edit working-tree files only and
  //    cannot mutate `.git` inside the container; `<rp>/.git`, `gitdir`, and
  //    `commondir` are ALWAYS mounted `:ro` (incl. hooks, config,
  //    refs/heads/main, packed-refs), so `git status`/`diff`/`log`/`show`
  //    work read-only. There is no commit-automation code in
  //    `tools/verify-loop/` today: any future git staging/commits for
  //    read-write adapters would be performed on the host outside the
  //    container (the shipped `waypoint-requests` adapter is read-only).
  //    NO `.git` subdir (objects/refs/...) ever mounts `:rw`.
  const mountedWritable = [];
  const mountedReadOnly = [];
  const mountRepo = (rp, readonly) => {
    const absRp = path.resolve(rp);
    addMount(absRp, absRp, readonly);
    // 7563.1: in rw mode ALWAYS overlay `<rp>/.git` itself `:ro` — whether it
    // is the pointer FILE of a linked worktree (otherwise a worker could
    // unlink/overwrite it with a malicious gitdir pointer) or the DIRECTORY
    // of a plain clone (hooks/config/objects/refs stay immutable).
    const dotGit = path.join(absRp, '.git');
    if (!readonly && fs.existsSync(dotGit)) {
      addMount(dotGit, dotGit, true);
    }
    const { gitdir, commondir } = resolveGitWorktreeDirs(absRp);
    if (gitdir) {
      // Linked worktree: gitdir + commondir strictly :ro (never :rw).
      addMount(gitdir, gitdir, true);
      if (commondir) addMount(commondir, commondir, true);
    }
    return absRp;
  };
  if (workspaceAccess !== WORKSPACE_ACCESS.NONE) {
    if (workspaceAccess === WORKSPACE_ACCESS.RW) {
      for (const rp of [...writableRepos, ...repos]) {
        if (rp && fs.existsSync(path.resolve(rp))) {
          const absRp = mountRepo(rp, false);
          if (!mountedWritable.includes(absRp)) mountedWritable.push(absRp);
        }
      }
      for (const rp of readOnlyRepos) {
        const absRp = rp ? path.resolve(rp) : '';
        if (absRp && fs.existsSync(absRp) && !mountedWritable.includes(absRp)) {
          mountRepo(absRp, true);
          if (!mountedReadOnly.includes(absRp)) mountedReadOnly.push(absRp);
        }
      }
    } else {
      for (const rp of [...repos, ...writableRepos, ...readOnlyRepos]) {
        if (rp && fs.existsSync(path.resolve(rp))) {
          const absRp = mountRepo(rp, true);
          if (!mountedReadOnly.includes(absRp)) mountedReadOnly.push(absRp);
        }
      }
    }
  }

  const containerEnv = {
    ...buildSanitizedWaypointEnv(sb),
    TMPDIR: '/tmp',
    SSL_CERT_FILE: '/etc/ssl/certs/ca-certificates.crt',
    PATH: `${path.join(resolvedHostHome, '.bun', 'bin')}:${path.join(resolvedHostHome, '.local', 'bin')}:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin`,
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
    containerName,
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
