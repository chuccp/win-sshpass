# CLAUDE.md

This file provides guidance to Claude Code (claude.ai/code) when working with code in this repository.

## Build

```bash
# Windows
go build -o win-sshpass.exe ./cmd/sshpass

# Linux / macOS
go build -o win-sshpass ./cmd/sshpass

# Cross-compile
GOOS=linux   GOARCH=amd64 CGO_ENABLED=0 go build -o win-sshpass ./cmd/sshpass
GOOS=windows GOARCH=amd64               go build -o win-sshpass.exe ./cmd/sshpass
GOOS=darwin  GOARCH=arm64               go build -o win-sshpass ./cmd/sshpass
```

## Architecture

The project is a reusable Go SDK (`package sshpass`) plus a CLI entry point.
The root package is the stable public facade. Implementations live in Go
`internal` packages, so callers must not import them directly.

- Root facade files (`args.go`, `client.go`, `config.go`, `hash.go`, `keygen.go`,
  `ssh.go`, `update.go`, `util.go`) re-export the public SDK and
  preserve existing types and function signatures.
- `internal/api` owns `Client`, options, operation timeouts, signals, and
  cross-capability operations such as scp/rsync and forwarding methods.
- `internal/config` owns configuration loading, defaults, merge, normalization,
  and validation.
- `internal/connect` owns dialing, authentication, known_hosts, proxies, and
  ssh-agent support.
- `internal/session` runs commands and interactive shells, including PTY sizing
  and platform-specific terminal resize handling.
- `internal/transfer` owns SFTP uploads/downloads, resume, progress, and timeout
  activity. `internal/copycmd` adapts scp/rsync syntax to a transfer provider.
- `internal/rzsz` coordinates the interactive-shell rz/sz fallback over narrow
  terminal and file-transfer contracts.
- `internal/forward` manages local and remote port-forwarding tunnels.
- `internal/operation` defines caller-supplied progress and file-selection
  ports shared by capabilities.
- `internal/arguments`, `internal/checksum`, `internal/keygen`, and
  `internal/selfupdate` contain the remaining local capabilities.
- `cmd/sshpass/main.go` starts `cmd/sshpass/internal/cli`. The CLI package owns
  flags, dispatch, JSON output, keygen/update subcommands, and configuration
  assembly.
- `cmd/sshpass/internal/ui` owns progress rendering and platform file dialogs.
- `cmd/sshpass/internal/webapp` owns Web sessions, files, terminals, MCP, and
  embedded templates/static assets.
- `version.go` remains in the root package because release builds write it
  there.

CLI, Web, and UI packages use only the root public SDK. Internal capability
packages do not import the root package, the CLI, or a complete `Client`;
`internal/api` supplies their narrow operation inputs and coordinates shared
connection state.

The library avoids process-level side effects: no `os.Exit`, no global signal
registration (unless `WithSignalHandler` is used), and all I/O streams are
injectable via options.

### Detached commands (`--bg`)

`ssh host 'nohup ./server &'` hangs the client: the background process inherits
the session's stdout/stderr, so the SSH channel never reaches EOF and the
command appears to wait for the service to exit. `Client.Exec`/`ExecCapture`
therefore rewrite the command through `BackgroundCommand` when
`Config.Background` is set (`--bg`, or `background: true` in a config file),
which starts it via `setsid` (falling back to `nohup`) with all streams
redirected. Such commands must redirect their own output, e.g.
`--bg './server > /tmp/server.log 2>&1'`.

### Self-update (`update`)

`win-sshpass update` resolves the newest release, compares it with the running
`Version` and only downloads when the release is newer (or `-force` /
`-version` says so). Flags are subcommand-local (`update -check`), not global.

Release lookup has two routes (`resolveRelease`):

1. **github.com** (preferred, `releaseFromWeb`): one HEAD to
   `github.com/<repo>/releases/latest` answers 302 with the tag in `Location`;
   the asset URL is then derived from the tag, since the workflow names every
   archive `win-sshpass-<tag>[-<goos>]-<arch>.<ext>`. No token, no API quota,
   and it works where `api.github.com` is blocked.

   The download always uses the tag-pinned
   `/releases/download/<tag>/<asset>`, never `/releases/latest/download/<asset>`:
   the latter resolves to whatever is newest when the transfer starts, so a
   release published between the version check and the download would serve a
   build other than the one that was compared (or 404, since the older asset is
   not attached to the new release). The fake release server in
   `update_test.go` deliberately does not route `/releases/latest/download/`,
   so a regression there fails the tests.
2. **api.github.com** (fallback): authoritative asset list, so a release that
   is missing a build for this platform is reported precisely.

Asset names come from the release workflow (`win-sshpass-<tag>-<arch>.zip` on
Windows, `win-sshpass-<tag>-<goos>-<arch>.tar.gz` elsewhere) and are matched by
suffix in `SelectReleaseAsset`. The `.msi`/`.pkg` installers are never selected:
they are applied by the OS package manager, not by swapping a file. Keep these
names in sync with `.github/workflows/release.yml` when it changes — route 1
depends on them.

Two platform details shape `SelfUpdate`:

- The swap is a *rename*, which cannot cross filesystems, so the downloaded
  binary is staged inside the target's directory. Staging happens before the
  download so an unwritable install directory fails fast instead of after a
  multi-megabyte transfer.
- Windows cannot overwrite a running `.exe` but can rename it: the old binary is
  parked as `<target>.old` and deleted at the start of the next update. On Unix
  the rename is atomic and the running process keeps the old inode.

A release download has *no* total deadline: GitHub throttles these transfers
hard in some regions (measured here at 6–11 KB/s, i.e. ~9 minutes for the
3.4 MiB amd64 archive), and a wall-clock cap fails downloads that are
progressing fine. It is bounded by `downloadStallTimeout` (2 minutes of
silence) instead, backed by the transport's dial and response-header timeouts.

The download is checked (size + executable magic) before it replaces anything,
so a failed or intercepted download cannot leave the user without a working
binary. A binary installed by scoop/winget/MSI is *not* meant to self-update;
`privilegedInstallHint` adds a pointer to the package manager when the install
directory looks privileged.

## Platform Support

- **Windows**: full support including zenity file dialogs for rz/sz.
- **macOS**: full support including native Finder file dialogs for rz/sz (via zenity/osascript).
- **Linux**: full support; rz/sz falls back to stdin path input (no GUI dialog).
- Terminal resize uses SIGWINCH on Unix, polling on Windows.
- SDK (`package sshpass`) is fully cross-platform; platform-specific code is
  isolated behind build tags in `cmd/sshpass/internal/ui`,
  `internal/session`, `internal/connect`, and `internal/selfupdate`.

## Dependencies

- `golang.org/x/crypto/ssh` - SSH protocol
- `github.com/pkg/sftp` - SFTP file transfer
- `github.com/ncruces/zenity` - file dialogs (Windows/macOS, build-tagged)
- `github.com/schollz/progressbar/v3` - CLI progress bar (all platforms)

## Release

Push a `v*` tag to trigger GitHub Actions workflow that builds Windows (zip + MSI),
Linux (tar.gz), and macOS (tar.gz) binaries and creates a release:

```bash
git tag v1.0.0
git push origin v1.0.0
```

## Git Bash Path Note

Remote paths starting with `/` get converted by Git Bash. Use `//` prefix (e.g., `//root/file.txt`) to avoid this.
