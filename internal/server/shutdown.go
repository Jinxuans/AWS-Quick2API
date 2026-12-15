package server

import (
	"errors"
	"time"
)

// The signal path mirrors the self-update drain: new guarded requests get
// 503 server_restarting, the ones in flight may finish, and whatever is still
// running when the grace ends is canceled so each client receives the error
// shape of its protocol instead of a dropped connection.

// BeginShutdown turns new API requests away while the ones already admitted
// keep running. The listeners are closed by the caller.
func (s *Server) BeginShutdown() { s.update.draining.Store(true) }

// WaitInflight waits until every admitted guarded request has returned and
// reports whether they all did within grace. A non-positive grace only
// reports the current state.
func (s *Server) WaitInflight(grace time.Duration) bool {
	if grace <= 0 {
		return s.update.inflight.Load() == 0
	}
	deadline := time.Now().Add(grace)
	for s.update.inflight.Load() > 0 {
		if !time.Now().Before(deadline) {
			return false
		}
		time.Sleep(50 * time.Millisecond)
	}
	return true
}

// CancelInflight cancels the contexts of the requests still running, so their
// turns stop and the handlers write a server_restarting error frame.
func (s *Server) CancelInflight() {
	s.shutdownCancelling.Store(true)
	s.shutdownCancel()
}

// FlushState writes the state the server owns: usage statistics, the prompt
// cache, key policies and console sessions. The caller runs it after the
// drain, before exiting. It writes nothing once BeginHandoff ran: the
// successor owns the files.
func (s *Server) FlushState() error {
	err := s.saveBooks()
	s.FlushAdminSessions()
	return err
}

// saveBooks writes the usage statistics, the prompt cache and the key
// policies.
func (s *Server) saveBooks() error {
	var errs []error
	if err := s.SaveUsageState(); err != nil {
		errs = append(errs, err)
	}
	if err := s.SavePromptCacheState(); err != nil {
		errs = append(errs, err)
	}
	if err := s.FlushKeyPolicies(); err != nil {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

// FlushAdminSessions rewrites the persisted console sign-ins now.
func (s *Server) FlushAdminSessions() { s.adminAuth.flush() }
