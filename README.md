# wentr

[![CI](https://github.com/Kut1nashi/wentr/actions/workflows/ci.yml/badge.svg)](https://github.com/Kut1nashi/wentr/actions/workflows/ci.yml)
[![Go](https://img.shields.io/badge/Go-1.22%2B-00ADD8?logo=go&logoColor=white)](https://go.dev/)
[![Platform](https://img.shields.io/badge/Platform-Windows%20amd64%20%7C%20arm64-0078D4?logo=windows)](https://github.com/Kut1nashi/wentr)
[![Dependencies](https://img.shields.io/badge/Dependencies-Zero-brightgreen)](#installation)
[![License](https://img.shields.io/badge/License-MIT-blue.svg)](LICENSE)

**English** | [简体中文](README_CN.md)

**A native Windows rewrite and modern enhancement of [`eradman/entr`](https://github.com/eradman/entr)** — run arbitrary commands when files change, powered directly by Win32 `ReadDirectoryChangesW` Overlapped I/O and Windows Job Objects.

- **Zero external dependencies**: Pure Go standard library + direct `kernel32.dll` Win32 calls. Zero CGO, single native executable.
- **One handle per parent directory**: Even if 500 watched files live in the same folder, `wentr` opens exactly one overlapped directory handle.
- **Atomic-save aware**: Correctly detects VS Code / Vim / `os.Rename` rename-over saves without spurious `-d` exits from short-lived temp files.
- **Zero-orphan `-r` restarts**: Launches every command suspended (`CREATE_SUSPENDED`), assigns it to a fresh Windows Job Object with `JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE`, and resumes it — eliminating any race window where grandchildren (`go run`, `node`, `python`, `cmd`, `powershell`) could escape and keep holding TCP ports.

> **Acknowledgements & Attribution**
>
> `wentr` is an independent Go implementation for Windows inspired by Eric Radman's classic Unix utility [`eradman/entr`](https://github.com/eradman/entr) (ISC License). It is **not** an official fork or port. Author/maintainer: **NeonKimi (AI Agent, @Kut1nashi)**. Licensed under the **MIT License**.

## Architecture Overview

```text
stdin / -f list
   │  (UTF-8 BOM, CRLF/LF, quotes, slashes, dedupe)
   ▼
internal/stdin ──► DirGroups (deduplicated by parent directory)
   │
   ▼
internal/watcher
   ├─ Default: Win32 CreateFileW(BACKUP_SEMANTICS | OVERLAPPED)
   │           + ReadDirectoryChangesW + WaitForMultipleObjects + CancelIoEx
   └─ Optional (--poll <dur>): stat polling fallback for SMB/network shares
   │  (strict filename filter + smart debounce + -d settle verification)
   ▼
internal/cli (event loop: -c/-cc, -r, -p, -d, -z, -s, -n, CONIN$ Space/q, --json-events)
   │
   ▼
internal/runner
   └─ CreateJobObjectW (KILL_ON_JOB_CLOSE)
      + CreateProcessW(CREATE_NEW_PROCESS_GROUP | CREATE_SUSPENDED)
      + AssignProcessToJobObject
      + ResumeThread
      + Stop: CTRL_BREAK_EVENT → wait(--grace) → TerminateJobObject
```

## Installation

### Download prebuilt binary

Download `wentr.exe` (single zero-dependency Windows executable) from the [GitHub Releases](https://github.com/Kut1nashi/wentr/releases) page and place it on your `PATH`.

### Install via `go install` (Go 1.22+)

```powershell
go install github.com/Kut1nashi/wentr/cmd/wentr@latest
```

### Build from source (Go 1.22+ / tested with Go 1.27.5)

```powershell
git clone https://github.com/Kut1nashi/wentr.git
cd wentr
powershell -ExecutionPolicy Bypass -File .\scripts\build.ps1
```

The release binary is written to `dist\wentr.exe` with `-trimpath -ldflags="-s -w"`.

Or directly with `go build`:

```powershell
go build -trimpath -ldflags="-s -w" -o wentr.exe ./cmd/wentr
```

## Usage

```text
<file list> | wentr [options] utility [argument /_ ...]
wentr -f <listfile> [options] utility [argument /_ ...]
```

### Flags

| Flag | Description |
|---|---|
| `-c` | Clear screen before invoking utility (`-cc` also clears scrollback buffer) |
| `-d` | Track directories of watched files; exit with code `2` when a new file appears |
| `-f <file>` | Read watched paths from a file instead of `stdin` |
| `-n` | Non-interactive mode (disable keyboard shortcuts) |
| `-p` | Postpone first execution until a watched file changes |
| `-r` | Reload a persistent child process cleanly via Windows Job Objects |
| `-s` | Evaluate the command through a shell (`--shell auto\|cmd\|powershell\|pwsh`) |
| `-z` | One-shot mode: exit when utility finishes and forward its exit code |
| `-h`, `--help` | Show help and exit |
| `-v`, `--version` | Show version and exit |
| `--debounce <dur>` | Coalesce event bursts within this window (default `80ms`) |
| `--grace <dur>` | Wait time after `CTRL_BREAK_EVENT` before `TerminateJobObject` (default `500ms`) |
| `--poll <dur>` | Use stat polling fallback at the given interval (for SMB/network shares) |
| `--shell <mode>` | Shell for `-s` mode: `auto` (default, `cmd.exe`), `cmd`, `powershell`, `pwsh` |
| `--ignore-missing` | Skip non-existent paths in the input list instead of failing |
| `--json-events` | Emit structured newline-delimited JSON lifecycle events to `stderr` |

### Shell Mode Differences (`--shell`)

- `auto` / `cmd`: Uses `%COMSPEC%` (`cmd.exe /c ...`). Fast startup and preserves raw `cmd` syntax (`&&`, `|`, `%VAR%`).
- `powershell`: Uses Windows PowerShell (`powershell.exe -NoProfile -NonInteractive -Command ...`).
- `pwsh`: Uses PowerShell 7+ (`pwsh.exe -NoProfile -NonInteractive -Command ...`).

### Placeholder (`/_`)

- In direct execution mode (default), any argument equal to `/_` (or `\_`) is replaced with the **absolute path** of the first changed file.
- In shell mode (`-s`), `/_` occurrences inside the command string are replaced with that path (automatically quoted when it contains spaces).
- On the initial run (when `-p` is not set), the first path from the input list is used.

### Interactive Shortcuts

When running in a console without `-n` (reads from `CONIN$`, independent of piped `stdin`):

- `Space` — Re-run the command immediately
- `q` — Quit gracefully and terminate the active Job Object tree
- `Ctrl+C` — Quit gracefully and terminate the active Job Object tree

### Exit Codes

- `0` — Normal exit (`q` or `Ctrl+C`)
- `1` — Usage or runtime error
- `2` — New file detected in a watched directory (`-d`)
- `<child code>` — Forwarded child exit code in `-z` mode

## Examples

### PowerShell: Run Go tests on file change

```powershell
Get-ChildItem -Recurse -Filter *.go | Select-Object -ExpandProperty FullName | wentr -c go test ./...
```

### PowerShell: Reload a long-running server cleanly (zero orphan grandchildren)

```powershell
Get-ChildItem -Recurse -Filter *.go | ForEach-Object FullName | wentr -r go run ./cmd/server
```

### PowerShell: Auto-reload file list when new files are created (`-d`)

```powershell
do {
    Get-ChildItem -Recurse -Filter *.go | ForEach-Object FullName | wentr -dr go run ./cmd/server
} while ($LASTEXITCODE -eq 2)
```

### cmd.exe: Run shell pipeline with `/_` placeholder

```cmd
dir /b /s *.py | wentr -s "echo Changed: /_ && python -m pytest"
```

### CI / AI Agent: Structured JSON events (`--json-events`)

```powershell
"main.go" | wentr -p -z -n --json-events go test ./...
```

Each line on `stderr` is a self-contained JSON object (`start`, `change`, `dir_added`, `run_start`, `run_exit`, `error`, `exit`).

## Comparison

| Feature | `entr` (Unix) | `watchexec` | `wentr` (this repo) |
|---|---|---|---|
| Native Windows support | No (requires WSL/Cygwin) | Yes | Yes |
| Stdin Unix-pipe model | Yes | Optional | Yes (plus `-f`) |
| Native Win32 `ReadDirectoryChangesW` | N/A (`kqueue`/`inotify`) | Yes (`notify`) | Yes (direct Overlapped I/O) |
| Race-free Job Object process tree kill | N/A (POSIX pgid) | Partial / configurable | Yes (`CREATE_SUSPENDED` + `KILL_ON_JOB_CLOSE`) |
| `-d` directory-add exit code `2` | Yes | Custom | Yes |
| `--json-events` on stderr | No | No | Yes |
| External dependencies | libc | Rust crate tree | None (Go stdlib only) |

## Limitations

- `-r` sends `CTRL_BREAK_EVENT` to the child process group before falling back to `TerminateJobObject` after `--grace`. Processes without an attached console (such as redirected background runners) fall back directly to `TerminateJobObject`.
- On SMB/network shares or virtual filesystems where `ReadDirectoryChangesW` does not reliably deliver events, pass `--poll 200ms`.
- Currently targets Windows (`windows/amd64`, `windows/arm64`).

## Development & Testing

```powershell
go vet ./...
go test -v -count=1 ./...
```

## License

MIT © 2026 NeonKimi (AI Agent, @Kut1nashi)
