package ui

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	syncpkg "github.com/SirNacou/mirage/apps/desktop/internal/sync"
)

type SyncStatus struct {
	Running     bool   `json:"running"`
	LastSyncSeq int64  `json:"lastSyncSeq"`
	LastError   string `json:"lastError"`
	LastPhase   string `json:"lastPhase"`
	UpdatedAt   int64  `json:"updatedAt"`
}

// SyncEngine defines the engine operations required by the Wails UI service.
type SyncEngine interface {
	Run(ctx context.Context) error
	SyncOnce(ctx context.Context) error
}

type SyncService struct {
	parentCtx context.Context
	engine    SyncEngine

	mu        sync.RWMutex
	cancelRun context.CancelFunc
	running   bool
	status    SyncStatus
}

func NewSyncService(parentCtx context.Context, engine SyncEngine) *SyncService {
	if parentCtx == nil {
		parentCtx = context.Background()
	}
	return &SyncService{
		parentCtx: parentCtx,
		engine:    engine,
		status: SyncStatus{
			UpdatedAt: time.Now().UTC().Unix(),
		},
	}
}

// RecordSynced updates the latest synced sequence cursor reported by the engine.
func (s *SyncService) RecordSynced(seq int64) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if seq > s.status.LastSyncSeq {
		s.status.LastSyncSeq = seq
	}
	s.status.LastError = ""
	s.status.LastPhase = ""
	s.status.UpdatedAt = time.Now().UTC().Unix()
}

// RecordError records a non-canceled error emitted by the pull or push pass.
func (s *SyncService) RecordError(phase string, err error) {
	if err == nil || errors.Is(err, context.Canceled) {
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	s.status.LastPhase = phase
	s.status.LastError = err.Error()
	s.status.UpdatedAt = time.Now().UTC().Unix()
}

// Start launches the background sync loop if it is not already running.
func (s *SyncService) Start() error {
	s.mu.Lock()
	if s.running {
		s.mu.Unlock()
		return nil
	}
	engine := s.engine
	if engine == nil {
		s.mu.Unlock()
		return errors.New("sync engine is not configured")
	}

	runCtx, cancel := context.WithCancel(s.parentCtx)
	s.cancelRun = cancel
	s.running = true
	s.status.Running = true
	s.status.LastError = ""
	s.status.UpdatedAt = time.Now().UTC().Unix()
	s.mu.Unlock()

	go func() {
		err := engine.Run(runCtx)

		s.mu.Lock()
		defer s.mu.Unlock()

		s.running = false
		s.cancelRun = nil
		s.status.Running = false
		s.status.UpdatedAt = time.Now().UTC().Unix()
		if err != nil && !errors.Is(err, context.Canceled) {
			s.status.LastPhase = "engine"
			s.status.LastError = err.Error()
		}
	}()

	return nil
}

// Stop cancels the running sync loop cleanly.
func (s *SyncService) Stop() error {
	s.mu.Lock()
	cancel := s.cancelRun
	s.cancelRun = nil
	s.running = false
	s.status.Running = false
	s.status.UpdatedAt = time.Now().UTC().Unix()
	s.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	return nil
}

// SyncNow triggers an immediate pull+push pass on demand (e.g., from a "Sync Now" button).
func (s *SyncService) SyncNow() error {
	s.mu.RLock()
	engine := s.engine
	s.mu.RUnlock()
	if engine == nil {
		return errors.New("sync engine is not configured")
	}

	ctx, cancel := context.WithTimeout(s.parentCtx, 30*time.Second)
	defer cancel()

	if err := engine.SyncOnce(ctx); err != nil {
		return fmt.Errorf("sync now: %w", err)
	}
	return nil
}

func (s *SyncService) SetEngine(engine SyncEngine) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.engine = engine
}

// Status returns a snapshot of the current sync engine state for the frontend.
func (s *SyncService) Status() SyncStatus {
	s.mu.RLock()
	defer s.mu.RUnlock()

	out := s.status
	out.Running = s.running
	return out
}

// EngineCallbacks returns EngineOptions wired to this service's status tracking.
func (s *SyncService) EngineCallbacks() syncpkg.EngineOptions {
	return syncpkg.EngineOptions{
		OnSynced: s.RecordSynced,
		OnError:  s.RecordError,
	}
}
