package sync

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/fsnotify/fsnotify"
)

const (
	defaultDebounceDelay = 250 * time.Millisecond
	defaultPollInterval  = 30 * time.Second
)

type WatcherOptions struct {
	DebounceDelay time.Duration
	PollInterval  time.Duration
}

// Watcher monitors syncRoot for filesystem changes and emits debounced change signals.
type Watcher struct {
	syncRoot      string
	debounceDelay time.Duration
	pollInterval  time.Duration

	mu      sync.Mutex
	fsw     *fsnotify.Watcher
	changes chan struct{}
}

func NewWatcher(syncRoot string, opts WatcherOptions) (*Watcher, error) {
	fsw, err := fsnotify.NewWatcher()
	if err != nil {
		return nil, fmt.Errorf("create fsnotify watcher: %w", err)
	}

	debounce := opts.DebounceDelay
	if debounce <= 0 {
		debounce = defaultDebounceDelay
	}

	poll := opts.PollInterval
	if poll <= 0 {
		poll = defaultPollInterval
	}

	return &Watcher{
		syncRoot:      filepath.Clean(syncRoot),
		debounceDelay: debounce,
		pollInterval:  poll,
		fsw:           fsw,
		changes:       make(chan struct{}, 1),
	}, nil
}

// Changes returns a coalesced signal channel whenever filesystem events settle or a fallback poll ticks.
func (w *Watcher) Changes() <-chan struct{} {
	return w.changes
}

// Run adds directory watches recursively and processes events until ctx is canceled.
func (w *Watcher) Run(ctx context.Context) error {
	defer w.fsw.Close()

	if err := w.addWatchRecursive(w.syncRoot); err != nil {
		return fmt.Errorf("watch sync root: %w", err)
	}

	// Trigger an initial signal so pre-existing local files are evaluated on startup.
	w.notify()

	var (
		timer   *time.Timer
		timerCh <-chan time.Time
	)
	stopTimer := func() {
		if timer != nil {
			timer.Stop()
			timer = nil
			timerCh = nil
		}
	}
	resetTimer := func() {
		stopTimer()
		timer = time.NewTimer(w.debounceDelay)
		timerCh = timer.C
	}
	defer stopTimer()

	ticker := time.NewTicker(w.pollInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()

		case err, ok := <-w.fsw.Errors:
			if !ok {
				return nil
			}
			if err != nil {
				return fmt.Errorf("fsnotify error: %w", err)
			}

		case ev, ok := <-w.fsw.Events:
			if !ok {
				return nil
			}
			if w.shouldIgnoreEvent(ev) {
				continue
			}

			// When a new directory appears, watch it and its children so nested changes aren't missed.
			if ev.Has(fsnotify.Create) {
				if info, err := os.Stat(ev.Name); err == nil && info.IsDir() {
					_ = w.addWatchRecursive(ev.Name)
				}
			}

			resetTimer()

		case <-timerCh:
			stopTimer()
			w.notify()

		case <-ticker.C:
			w.notify()
		}
	}
}

func (w *Watcher) addWatchRecursive(root string) error {
	return filepath.WalkDir(root, func(fullPath string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if !d.IsDir() {
			return nil
		}

		relToRoot, err := filepath.Rel(w.syncRoot, fullPath)
		if err != nil {
			return err
		}
		if relToRoot != "." && isIgnoredRelPath(filepath.ToSlash(relToRoot)) {
			return filepath.SkipDir
		}

		return w.fsw.Add(fullPath)
	})
}

func (w *Watcher) shouldIgnoreEvent(ev fsnotify.Event) bool {
	relToRoot, err := filepath.Rel(w.syncRoot, ev.Name)
	if err != nil || relToRoot == "." {
		return true
	}
	if strings.HasPrefix(relToRoot, ".."+string(os.PathSeparator)) || relToRoot == ".." {
		return true
	}
	return isIgnoredRelPath(filepath.ToSlash(relToRoot))
}

func (w *Watcher) notify() {
	select {
	case w.changes <- struct{}{}:
	default:
	}
}
