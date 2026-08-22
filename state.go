package main

import (
	"sync"
	"time"
)

type runtimeState struct {
	mu sync.Mutex

	startedAt           time.Time
	childState          string
	childStartedAt      *time.Time
	childExitedAt       *time.Time
	childExitCode       *int
	acceleratorState    string
	acceleratorDevices  int
	modelReady          bool
	modelReadyAt        *time.Time
	activeRequests      uint64
	totalRequests       uint64
	lastRequestStarted  *time.Time
	lastRequestFinished *time.Time
	idleShutdownPending bool
}

type statusSnapshot struct {
	Status                  string     `json:"status"`
	ChildState              string     `json:"child_state"`
	ChildStartedAt          *time.Time `json:"child_started_at,omitempty"`
	ChildExitedAt           *time.Time `json:"child_exited_at,omitempty"`
	ChildExitCode           *int       `json:"child_exit_code,omitempty"`
	AcceleratorState        string     `json:"accelerator_state"`
	AcceleratorDeviceCount  int        `json:"accelerator_device_count"`
	ModelReady              bool       `json:"model_ready"`
	ModelReadyAt            *time.Time `json:"model_ready_at,omitempty"`
	ActiveRequests          uint64     `json:"active_requests"`
	TotalRequests           uint64     `json:"total_requests"`
	LastRequestStartedAt    *time.Time `json:"last_request_started_at,omitempty"`
	LastRequestFinishedAt   *time.Time `json:"last_request_finished_at,omitempty"`
	IdleShutdownPending     bool       `json:"idle_shutdown_pending"`
	SupervisorStartedAt     time.Time  `json:"supervisor_started_at"`
	SupervisorUptimeSeconds int64      `json:"supervisor_uptime_seconds"`
}

func newRuntimeState(now time.Time) *runtimeState {
	return &runtimeState{
		startedAt:        now.UTC(),
		childState:       "starting",
		acceleratorState: "unchecked",
	}
}

func (s *runtimeState) markAcceleratorReady(deviceCount int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.acceleratorState = "ready"
	s.acceleratorDevices = deviceCount
}

func (s *runtimeState) markAcceleratorUnavailable() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.acceleratorState = "unavailable"
	s.acceleratorDevices = 0
}

func (s *runtimeState) markChildRunning(now time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()

	now = now.UTC()
	s.childState = "running"
	s.childStartedAt = &now
	s.childExitedAt = nil
	s.childExitCode = nil
}

func (s *runtimeState) markChildExited(now time.Time, exitCode int) {
	s.mu.Lock()
	defer s.mu.Unlock()

	now = now.UTC()
	s.childState = "exited"
	s.childExitedAt = &now
	s.childExitCode = &exitCode
	s.modelReady = false
}

func (s *runtimeState) setModelReady(ready bool, now time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.childState == "exited" {
		return
	}
	if ready && !s.modelReady {
		now = now.UTC()
		s.modelReadyAt = &now
	}
	s.modelReady = ready
}

func (s *runtimeState) canProxy() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.childState == "running" && s.modelReady && !s.idleShutdownPending
}

func (s *runtimeState) childExited() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.childState == "exited"
}

func (s *runtimeState) beginRequest(now time.Time) (func(), bool) {
	s.mu.Lock()
	if s.childState != "running" || !s.modelReady || s.idleShutdownPending {
		s.mu.Unlock()
		return nil, false
	}
	now = now.UTC()
	s.activeRequests++
	s.totalRequests++
	s.lastRequestStarted = &now
	s.mu.Unlock()

	return func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		finishedAt := time.Now().UTC()
		if s.activeRequests > 0 {
			s.activeRequests--
		}
		s.lastRequestFinished = &finishedAt
	}, true
}

func (s *runtimeState) claimIdleShutdown(now time.Time, idleTimeout time.Duration) bool {
	s.mu.Lock()
	defer s.mu.Unlock()

	if idleTimeout <= 0 || s.idleShutdownPending || !s.modelReady || s.activeRequests != 0 {
		return false
	}
	baseline := s.modelReadyAt
	if s.lastRequestFinished != nil {
		baseline = s.lastRequestFinished
	}
	if baseline == nil || now.Before(baseline.Add(idleTimeout)) {
		return false
	}
	s.idleShutdownPending = true
	return true
}

func (s *runtimeState) cancelIdleShutdown() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.idleShutdownPending = false
}

func (s *runtimeState) snapshot(now time.Time) statusSnapshot {
	s.mu.Lock()
	defer s.mu.Unlock()

	return statusSnapshot{
		Status:                  "ok",
		ChildState:              s.childState,
		ChildStartedAt:          s.childStartedAt,
		ChildExitedAt:           s.childExitedAt,
		ChildExitCode:           s.childExitCode,
		AcceleratorState:        s.acceleratorState,
		AcceleratorDeviceCount:  s.acceleratorDevices,
		ModelReady:              s.modelReady,
		ModelReadyAt:            s.modelReadyAt,
		ActiveRequests:          s.activeRequests,
		TotalRequests:           s.totalRequests,
		LastRequestStartedAt:    s.lastRequestStarted,
		LastRequestFinishedAt:   s.lastRequestFinished,
		IdleShutdownPending:     s.idleShutdownPending,
		SupervisorStartedAt:     s.startedAt,
		SupervisorUptimeSeconds: int64(now.Sub(s.startedAt).Seconds()),
	}
}
