package sync

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"
)

const defaultRemotePollInterval = 5 * time.Second

// SyncRunner is satisfied by *Puller.
type SyncRunner interface {
	PullOnce(ctx context.Context) (int64, error)
}

// PushRunner is satisfied by *Pusher.
type PushRunner interface {
	PushOnce(ctx context.Context) error
}

// ChangeSource is satisfied by *Watcher.
type ChangeSource interface {
	Changes() <-chan struct{}
	Run(ctx context.Context) error
}

type EngineOptions struct {
	RemotePollInterval time.Duration
	OnError            func(phase string, err error)
	OnSynced           func(seq int64)
}

// Engine coordinates remote pulls, local pushes, and filesystem change signals.
type Engine struct {
	puller             SyncRunner
	pusher             PushRunner
	watcher            ChangeSource
	remotePollInterval time.Duration
	onError            func(phase string, err error)
	onSynced           func(seq int64)

	// mu serializes sync passes so PullOnce and PushOnce never run concurrently.
	mu sync.Mutex
}

func NewEngine(
	puller SyncRunner,
	pusher PushRunner,
	watcher ChangeSource,
	opts EngineOptions,
) *Engine {
	poll := opts.RemotePollInterval
	if poll <= 0 {
		poll = defaultRemotePollInterval
	}

	return &Engine{
		puller:             puller,
		pusher:             pusher,
		watcher:            watcher,
		remotePollInterval: poll,
		onError:            opts.OnError,
		onSynced:           opts.OnSynced,
	}
}

// SyncOnce runs a single serialized cycle: pull remote changes first, then push local changes.
func (e *Engine) SyncOnce(ctx context.Context) error {
	e.mu.Lock()
	defer e.mu.Unlock()

	var seq int64
	if e.puller != nil {
		var err error
		seq, err = e.puller.PullOnce(ctx)
		if err != nil {
			e.reportError("pull", err)
			return fmt.Errorf("pull pass: %w", err)
		}
	}

	if e.pusher != nil {
		if err := e.pusher.PushOnce(ctx); err != nil {
			e.reportError("push", err)
			return fmt.Errorf("push pass: %w", err)
		}
	}

	if e.onSynced != nil {
		e.onSynced(seq)
	}

	return nil
}

// Run starts the filesystem watcher and loops until ctx is canceled.
func (e *Engine) Run(ctx context.Context) error {
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	var wg sync.WaitGroup
	watcherErrCh := make(chan error, 1)

	if e.watcher != nil {
		wg.Go(func() {
			if err := e.watcher.Run(runCtx); err != nil && !errors.Is(err, context.Canceled) {
				watcherErrCh <- fmt.Errorf("watcher: %w", err)
			}
		})
	}

	// Run an initial sync pass right away so local/remote state reconciles on startup.
	_ = e.SyncOnce(runCtx)

	remoteTicker := time.NewTicker(e.remotePollInterval)
	defer remoteTicker.Stop()

	var changesCh <-chan struct{}
	if e.watcher != nil {
		changesCh = e.watcher.Changes()
	}

	var runErr error
	for {
		select {
		case <-ctx.Done():
			cancel()
			wg.Wait()
			return ctx.Err()

		case err := <-watcherErrCh:
			runErr = err
			cancel()
			wg.Wait()
			return runErr

		case <-changesCh:
			// Local filesystem changed: pull any newer remote updates first, then push local edits.
			_ = e.SyncOnce(runCtx)

		case <-remoteTicker.C:
			// Periodic check for remote changes even when no local files changed.
			_ = e.SyncOnce(runCtx)
		}
	}
}

func (e *Engine) reportError(phase string, err error) {
	if err == nil || errors.Is(err, context.Canceled) {
		return
	}
	if e.onError != nil {
		e.onError(phase, err)
	}
}
