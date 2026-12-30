package cli

import (
	"fmt"
	"strings"
	"time"

	"github.com/Kut1nashi/wentr/internal/runner"
)

// Version is overridden at link time via -ldflags "-X github.com/Kut1nashi/wentr/internal/cli.Version=...".
var Version = "0.1.1"

// Options holds parsed command-line configuration.
type Options struct {
	ClearScreen    int  // 0 = off, 1 = clear screen, 2+ = clear screen + scrollback
	Restart        bool // -r
	Postpone       bool // -p
	DirWatch       bool // -d
	OneShot        bool // -z
	ShellMode      bool // -s
	NonInteractive bool // -n
	IgnoreMissing  bool // --ignore-missing
	JSONEvents     bool // --json-events
	ShowHelp       bool // -h / --help
	ShowVersion    bool // -v / --version

	ListFile string           // -f <file>
	Debounce time.Duration    // --debounce (default 80ms)
	Grace    time.Duration    // --grace (default 500ms)
	Poll     time.Duration    // --poll (0 = native Win32 ReadDirectoryChangesW)
	Shell    runner.ShellMode // --shell (auto|cmd|powershell|pwsh)

	Command []string
}

// ParseArgs parses entr-compatible flags and stops at the first non-flag argument
// (or "--") so flags meant for the target utility pass through untouched.
func ParseArgs(args []string) (Options, error) {
	opts := Options{
		Debounce: 80 * time.Millisecond,
		Grace:    500 * time.Millisecond,
		Shell:    runner.ShellAuto,
	}

	i := 0
	for i < len(args) {
		arg := args[i]
		if arg == "--" {
			i++
			break
		}
		if len(arg) < 2 || arg[0] != '-' {
			break
		}

		// Long flags
		if strings.HasPrefix(arg, "--") {
			name, val, hasEq := strings.Cut(arg[2:], "=")
			nextVal := func() (string, error) {
				if hasEq {
					return val, nil
				}
				if i+1 >= len(args) {
					return "", fmt.Errorf("flag --%s requires a value", name)
				}
				i++
				return args[i], nil
			}

			switch name {
			case "help":
				opts.ShowHelp = true
			case "version":
				opts.ShowVersion = true
			case "ignore-missing":
				opts.IgnoreMissing = true
			case "json-events":
				opts.JSONEvents = true
			case "debounce":
				s, err := nextVal()
				if err != nil {
					return opts, err
				}
				d, err := time.ParseDuration(s)
				if err != nil || d < 0 {
					return opts, fmt.Errorf("invalid --debounce duration %q", s)
				}
				opts.Debounce = d
			case "grace":
				s, err := nextVal()
				if err != nil {
					return opts, err
				}
				d, err := time.ParseDuration(s)
				if err != nil || d < 0 {
					return opts, fmt.Errorf("invalid --grace duration %q", s)
				}
				opts.Grace = d
			case "poll":
				s, err := nextVal()
				if err != nil {
					return opts, err
				}
				d, err := time.ParseDuration(s)
				if err != nil || d <= 0 {
					return opts, fmt.Errorf("invalid --poll duration %q (must be > 0)", s)
				}
				opts.Poll = d
			case "shell":
				s, err := nextVal()
				if err != nil {
					return opts, err
				}
				sm, err := runner.ParseShellMode(s)
				if err != nil {
					return opts, err
				}
				opts.Shell = sm
			case "file":
				s, err := nextVal()
				if err != nil {
					return opts, err
				}
				opts.ListFile = s
			default:
				return opts, fmt.Errorf("unknown flag --%s", name)
			}
			i++
			continue
		}

		// Short flags (support combined clusters like -cr, -dz, -cc, -fFILE)
		cluster := arg[1:]
		for j := 0; j < len(cluster); j++ {
			ch := cluster[j]
			switch ch {
			case 'c':
				opts.ClearScreen++
			case 'r':
				opts.Restart = true
			case 'p':
				opts.Postpone = true
			case 'd':
				opts.DirWatch = true
			case 'z':
				opts.OneShot = true
			case 's':
				opts.ShellMode = true
			case 'n':
				opts.NonInteractive = true
			case 'h':
				opts.ShowHelp = true
			case 'v':
				opts.ShowVersion = true
			case 'f':
				rest := cluster[j+1:]
				if strings.HasPrefix(rest, "=") {
					opts.ListFile = rest[1:]
					j = len(cluster)
				} else if rest != "" {
					opts.ListFile = rest
					j = len(cluster)
				} else {
					if i+1 >= len(args) {
						return opts, fmt.Errorf("flag -f requires a file path")
					}
					i++
					opts.ListFile = args[i]
				}
			default:
				return opts, fmt.Errorf("unknown flag -%c", ch)
			}
		}
		i++
	}

	if i < len(args) {
		opts.Command = args[i:]
	}
	return opts, nil
}

// UsageText returns the CLI help text.
func UsageText() string {
	return `wentr - run arbitrary commands when files change (native Windows rewrite of entr)

Usage:
  <file list> | wentr [options] utility [argument /_ ...]
  wentr -f <listfile> [options] utility [argument /_ ...]

Options:
  -c                   Clear screen before invoking utility (use -cc to also clear scrollback)
  -d                   Track directories of watched files; exit with code 2 when new files appear
  -f <file>            Read watched paths from a file instead of stdin
  -n                   Non-interactive mode (disable keyboard shortcuts)
  -p                   Postpone first execution until a watched file changes
  -r                   Reload a persistent child process cleanly using Windows Job Objects
  -s                   Evaluate the command using a shell (--shell auto|cmd|powershell|pwsh)
  -z                   One-shot mode: exit when utility finishes and forward its exit code
  -h, --help           Show this help message and exit
  -v, --version        Show version and exit

  --debounce <dur>     Debounce window to coalesce bursts of events (default 80ms)
  --grace <dur>        Graceful shutdown wait before TerminateJobObject (default 500ms)
  --poll <dur>         Use stat polling fallback at given interval (for SMB/network shares)
  --shell <mode>       Shell for -s mode: auto, cmd, powershell, pwsh (default auto)
  --ignore-missing     Skip non-existent paths in the input list instead of exiting
  --json-events        Emit structured newline-delimited JSON lifecycle events to stderr

Placeholder:
  /_                   Replaced with the absolute path of the first changed file

Interactive keys (disabled by -n or when no console is attached):
  Space                Re-run the command immediately
  q                    Quit gracefully and terminate the active process tree
  Ctrl+C               Quit gracefully and terminate the active process tree

Exit codes:
  0                    Normal exit (q or Ctrl+C)
  1                    Usage or runtime error
  2                    New file detected in a watched directory (-d)
  <child code>         Forwarded exit code in -z mode
`
}
