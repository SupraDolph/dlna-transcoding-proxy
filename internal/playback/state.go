// Package playback holds the small amount of per-renderer state required
// when a proxy-generated stream has capabilities the physical renderer does
// not expose itself (for example pause for a non-seekable HTTP stream).
package playback

import (
	"context"
	"sync"
)

// State is safe for concurrent use by SOAP handlers and stream handlers.
// It deliberately stores no media URL, metadata or persistent state.
type State struct {
	mu            sync.Mutex
	paused        bool
	resume        chan struct{}
	activeStreams int
	volume        *int
}

func NewState() *State {
	resume := make(chan struct{})
	close(resume) // open gate: playback is not paused initially
	return &State{resume: resume}
}

// BeginStream marks one proxy-generated stream as active and returns an
// idempotent cleanup function.
func (s *State) BeginStream() func() {
	s.mu.Lock()
	s.activeStreams++
	s.mu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			s.mu.Lock()
			s.activeStreams--
			s.mu.Unlock()
		})
	}
}

func (s *State) HasActiveStream() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.activeStreams > 0
}

func (s *State) Pause() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.paused {
		return
	}
	s.paused = true
	s.resume = make(chan struct{})
}

func (s *State) Play() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.paused {
		return
	}
	close(s.resume)
	s.paused = false
}

func (s *State) IsPaused() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.paused
}

// WaitUntilPlaying blocks stream output while paused, but returns promptly
// when the HTTP request is cancelled.
func (s *State) WaitUntilPlaying(ctx context.Context) error {
	s.mu.Lock()
	resume := s.resume
	s.mu.Unlock()
	select {
	case <-resume:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *State) SetVolume(volume int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.volume = &volume
}

func (s *State) Volume() (int, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.volume == nil {
		return 0, false
	}
	return *s.volume, true
}
