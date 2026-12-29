package stdin

import (
	"bufio"
	"bytes"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// Options controls how input file lists are parsed and validated.
type Options struct {
	IgnoreMissing bool
	BaseDir       string // Optional base directory for resolving relative paths (defaults to cwd).
}

// DirGroup groups watched entries sharing the same parent directory so the
// native ReadDirectoryChangesW watcher opens only one handle per directory.
type DirGroup struct {
	Dir         string              // Canonical absolute directory path (first-seen casing).
	Key         string              // Lowercase canonical directory path for Windows comparisons.
	Files       map[string]string   // Lowercase base filename -> canonical full path.
	WatchDirAdd bool                // True when the directory itself was explicitly passed.
}

// WatchList holds the normalized, deduplicated entries parsed from stdin or -f.
type WatchList struct {
	Files     []string             // Ordered unique absolute file paths (first-seen casing).
	Dirs      []string             // Ordered unique absolute directory paths explicitly provided.
	DirGroups map[string]*DirGroup // Keyed by lowercase canonical directory path.
	Missing   []string             // Paths that did not exist (populated when IgnoreMissing is true).
}

// AllEntries returns all watched files and directories in input order.
func (w *WatchList) AllEntries() []string {
	out := make([]string, 0, len(w.Files)+len(w.Dirs))
	out = append(out, w.Files...)
	out = append(out, w.Dirs...)
	return out
}

// FirstPath returns the first watched file (or directory if no files exist).
func (w *WatchList) FirstPath() string {
	if len(w.Files) > 0 {
		return w.Files[0]
	}
	if len(w.Dirs) > 0 {
		return w.Dirs[0]
	}
	return ""
}

// Parse reads newline-delimited paths from r and builds a validated WatchList.
func Parse(r io.Reader, opts Options) (*WatchList, error) {
	data, err := io.ReadAll(r)
	if err != nil {
		return nil, fmt.Errorf("read input list: %w", err)
	}
	// Strip UTF-8 BOM if present (common in Windows PowerShell 5.1 pipelines/files).
	data = bytes.TrimPrefix(data, []byte{0xEF, 0xBB, 0xBF})

	wl := &WatchList{
		DirGroups: make(map[string]*DirGroup),
	}
	seenFiles := make(map[string]struct{})
	seenDirs := make(map[string]struct{})
	var missing []string

	scanner := bufio.NewScanner(bytes.NewReader(data))
	// Allow very long Windows paths (up to 64 KiB per line).
	scanner.Buffer(make([]byte, 0, 4096), 64*1024)

	for scanner.Scan() {
		line := cleanLine(scanner.Text())
		if line == "" {
			continue
		}

		absPath, err := resolvePath(line, opts.BaseDir)
		if err != nil {
			return nil, fmt.Errorf("invalid path %q: %w", line, err)
		}

		info, err := os.Stat(absPath)
		if err != nil {
			if os.IsNotExist(err) {
				if opts.IgnoreMissing {
					wl.Missing = append(wl.Missing, absPath)
					continue
				}
				missing = append(missing, absPath)
				continue
			}
			return nil, fmt.Errorf("stat %q: %w", absPath, err)
		}

		key := strings.ToLower(absPath)
		if info.IsDir() {
			if _, ok := seenDirs[key]; ok {
				continue
			}
			seenDirs[key] = struct{}{}
			wl.Dirs = append(wl.Dirs, absPath)
			dg := getOrCreateGroup(wl.DirGroups, absPath)
			dg.WatchDirAdd = true
			continue
		}

		if _, ok := seenFiles[key]; ok {
			continue
		}
		seenFiles[key] = struct{}{}
		wl.Files = append(wl.Files, absPath)

		parent := filepath.Dir(absPath)
		dg := getOrCreateGroup(wl.DirGroups, parent)
		baseKey := strings.ToLower(filepath.Base(absPath))
		dg.Files[baseKey] = absPath
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("scan input list: %w", err)
	}

	if len(missing) > 0 {
		return nil, fmt.Errorf("missing watched path(s): %s", strings.Join(missing, ", "))
	}
	if len(wl.Files) == 0 && len(wl.Dirs) == 0 {
		return nil, fmt.Errorf("no files to watch (empty input list)")
	}
	return wl, nil
}

// ParseFile reads a newline-delimited path list from disk.
func ParseFile(path string, opts Options) (*WatchList, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("open list file %q: %w", path, err)
	}
	defer f.Close()
	return Parse(f, opts)
}

func cleanLine(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	// Strip matching surrounding single or double quotes.
	if len(s) >= 2 {
		if (s[0] == '"' && s[len(s)-1] == '"') || (s[0] == '\'' && s[len(s)-1] == '\'') {
			s = strings.TrimSpace(s[1 : len(s)-1])
		}
	}
	return s
}

func resolvePath(p, baseDir string) (string, error) {
	// Normalize both forward and backward slashes to OS separator.
	normalized := filepath.FromSlash(strings.ReplaceAll(p, "\\", "/"))
	if !filepath.IsAbs(normalized) && baseDir != "" {
		normalized = filepath.Join(baseDir, normalized)
	}
	abs, err := filepath.Abs(normalized)
	if err != nil {
		return "", err
	}
	return filepath.Clean(abs), nil
}

func getOrCreateGroup(groups map[string]*DirGroup, dir string) *DirGroup {
	clean := filepath.Clean(dir)
	key := strings.ToLower(clean)
	if dg, ok := groups[key]; ok {
		return dg
	}
	dg := &DirGroup{
		Dir:   clean,
		Key:   key,
		Files: make(map[string]string),
	}
	groups[key] = dg
	return dg
}
