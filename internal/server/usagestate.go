package server

import (
	"context"
	"log"
	"time"
)

// The console's usage statistics (metrics.go in telemetry) are kept in
// memory. EnableUsageState reads them back from a file at start, and
// StartStateSaver and SaveUsageState write them out, so a restart does not
// empty the overview.

// EnableUsageState restores the saved statistics from path and keeps saving
// to it. Statistics of accounts that no longer exist are dropped. A file that
// cannot be read leaves the statistics empty and is replaced by the next
// save. Call it before the server takes requests.
func (s *Server) EnableUsageState(path string) (restored bool, err error) {
	s.usagePath = path
	restored, err = s.metrics.Load(path)
	if err != nil {
		return false, err
	}
	keep := make(map[string]bool)
	for _, a := range s.store.AccountsSnapshot() {
		keep[a.ID] = true
	}
	s.metrics.DropAccountsExcept(keep)
	return restored, nil
}

// SaveUsageState writes the statistics now when they changed since the last
// save. It does nothing until EnableUsageState has named a file, nor once a
// successor has taken the file over.
func (s *Server) SaveUsageState() error {
	if s.usagePath == "" || s.handedOff() {
		return nil
	}
	return s.metrics.Save(s.usagePath)
}

// StartStateSaver saves the statistics and the prompt cache every interval
// until ctx ends. The caller saves once more after its last request has
// finished (FlushState).
func (s *Server) StartStateSaver(ctx context.Context, interval time.Duration) {
	if s.usagePath == "" && s.promptCachePath == "" || interval <= 0 {
		return
	}
	ticker := time.NewTicker(interval)
	go func() {
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				for _, save := range []func() error{s.SaveUsageState, s.SavePromptCacheState} {
					if err := save(); err != nil {
						log.Printf("[quick2api] WARNING: %v", err)
					}
				}
			}
		}
	}()
}
