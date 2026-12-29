package watcher

import (
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/Kut1nashi/wentr/internal/stdin"
)

type pollWatcher struct {
	wl        *stdin.WatchList
	opts      Options
	events    chan Event
	errors    chan error
	stopCh    chan struct{}
	debouncer *debouncer

	wg        sync.WaitGroup
	closeOnce sync.Once
}

func newPollWatcher(wl *stdin.WatchList, opts Options) (*pollWatcher, error) {
	pw := &pollWatcher{
		wl:     wl,
		opts:   opts,
		events: make(chan Event, 64),
		errors: make(chan error, 16),
		stopCh: make(chan struct{}),
	}
	pw.debouncer = newDebouncer(opts.Debounce, pw.events, pw.stopCh)
	pw.wg.Add(1)
	go pw.loop()
	return pw, nil
}

func (p *pollWatcher) Events() <-chan Event { return p.events }
func (p *pollWatcher) Errors() <-chan error { return p.errors }
func (p *pollWatcher) Mode() string         { return "poll" }
func (p *pollWatcher) DirHandleCount() int  { return 0 }

func (p *pollWatcher) Close() error {
	p.closeOnce.Do(func() {
		close(p.stopCh)
		p.wg.Wait()
		p.debouncer.close()
		close(p.events)
		close(p.errors)
	})
	return nil
}

func (p *pollWatcher) loop() {
	defer p.wg.Done()

	fileStamps := make(map[string]fileStamp, len(p.wl.Files))
	for _, f := range p.wl.Files {
		if info, err := os.Stat(f); err == nil {
			fileStamps[strings.ToLower(f)] = fileStamp{size: info.Size(), modTime: info.ModTime().UnixNano()}
		}
	}

	dirEntries := make(map[string]map[string]struct{}, len(p.wl.DirGroups))
	if p.opts.WatchDirAdd {
		for key, dg := range p.wl.DirGroups {
			entries, err := os.ReadDir(dg.Dir)
			if err != nil {
				continue
			}
			set := make(map[string]struct{}, len(entries))
			for _, e := range entries {
				set[strings.ToLower(e.Name())] = struct{}{}
			}
			dirEntries[key] = set
		}
	}

	ticker := time.NewTicker(p.opts.Poll)
	defer ticker.Stop()

	for {
		select {
		case <-p.stopCh:
			return
		case <-ticker.C:
			for _, f := range p.wl.Files {
				info, err := os.Stat(f)
				if err != nil {
					continue
				}
				key := strings.ToLower(f)
				cur := fileStamp{size: info.Size(), modTime: info.ModTime().UnixNano()}
				prev, ok := fileStamps[key]
				if !ok || prev != cur {
					fileStamps[key] = cur
					p.debouncer.addModified(f)
				}
			}

			if p.opts.WatchDirAdd {
				for key, dg := range p.wl.DirGroups {
					entries, err := os.ReadDir(dg.Dir)
					if err != nil {
						continue
					}
					known := dirEntries[key]
					if known == nil {
						known = make(map[string]struct{})
						dirEntries[key] = known
					}
					for _, e := range entries {
						nameKey := strings.ToLower(e.Name())
						if _, ok := known[nameKey]; !ok {
							known[nameKey] = struct{}{}
							if _, isWatched := dg.Files[nameKey]; !isWatched {
								p.debouncer.addDirAdded(filepath.Join(dg.Dir, e.Name()), 0)
							}
						}
					}
				}
			}
		}
	}
}
