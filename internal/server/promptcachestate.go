package server

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"quick2api/internal/config"
	"quick2api/internal/tempfiles"
)

// The virtual prompt cache (billing.go) is kept in memory like the
// statistics. EnablePromptCacheState reads it back from a file at start, and
// StartStateSaver and FlushState write it out, so an update or restart does
// not bill each conversation in progress its prompt as a cache write again.

// EnablePromptCacheState restores the prompt cache saved at path, without
// the prefixes that expired meanwhile, and keeps saving to it. A file that
// cannot be read leaves the cache empty and is replaced by the next save.
// Call it before the server takes requests.
func (s *Server) EnablePromptCacheState(path string) (restored bool, err error) {
	s.promptCachePath = path
	_, _ = tempfiles.Sweep(filepath.Dir(path), "."+filepath.Base(path)+"-*.tmp", tempfiles.StaleAge)
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("read prompt cache: %w", err)
	}
	if err := s.promptCache.Load(data); err != nil {
		return false, fmt.Errorf("prompt cache %s: %w", path, err)
	}
	return true, nil
}

// SavePromptCacheState writes the prompt cache now when a request changed it
// since the last save. It does nothing until EnablePromptCacheState has
// named a file, nor once a successor has taken the file over.
func (s *Server) SavePromptCacheState() error {
	if s.promptCachePath == "" || s.handedOff() {
		return nil
	}
	if err := s.promptCache.Save(func(data []byte) error { return config.WriteFileAtomic(s.promptCachePath, data) }); err != nil {
		return fmt.Errorf("save prompt cache: %w", err)
	}
	return nil
}
