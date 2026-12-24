package config

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/fsnotify/fsnotify"
	"gopkg.in/yaml.v3"
)

// Store holds the current config behind an atomic pointer and reloads it
// from disk on demand or on filesystem change.
type Store struct {
	path string
	ptr  atomic.Pointer[Config]

	mu       sync.Mutex
	lastHash [sha256.Size]byte
}

// LoadFile parses and validates a config file. Unknown fields are rejected.
func LoadFile(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read config: %w", err)
	}
	var c Config
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&c); err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	if err := Validate(&c); err != nil {
		return nil, fmt.Errorf("validate %s:\n%w", path, err)
	}
	return &c, nil
}

// NewStore loads the initial config and returns a ready store.
func NewStore(path string) (*Store, error) {
	s := &Store{path: path}
	cfg, err := LoadFile(path)
	if err != nil {
		return nil, err
	}
	s.ptr.Store(cfg)
	s.lastHash = sha256.Sum256(mustRead(path))
	return s, nil
}

// Get returns the current config snapshot. Never nil after NewStore.
func (s *Store) Get() *Config { return s.ptr.Load() }

// Reload re-reads the file; on any error the previous config is kept.
// A no-op (identical content) is skipped. Returns true if swapped.
func (s *Store) Reload() (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	data, err := os.ReadFile(s.path)
	if err != nil {
		return false, fmt.Errorf("read config: %w", err)
	}
	hash := sha256.Sum256(data)
	if hash == s.lastHash {
		return false, nil
	}
	cfg := &Config{}
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(cfg); err != nil {
		return false, fmt.Errorf("parse %s: %w", s.path, err)
	}
	if err := Validate(cfg); err != nil {
		return false, fmt.Errorf("validate %s:\n%w", s.path, err)
	}
	s.ptr.Store(cfg)
	s.lastHash = hash
	return true, nil
}

// Watch blocks until ctx is cancelled, reloading the config on every
// filesystem change to the file (debounced). Reload errors are logged and
// the previous config stays in effect.
func (s *Store) Watch(ctx context.Context) {
	watcher, err := fsnotify.NewWatcher()
	if err != nil {
		slog.Error("config watch: cannot create watcher", "err", err)
		return
	}
	defer func() { _ = watcher.Close() }()

	abs, err := filepath.Abs(s.path)
	if err != nil {
		slog.Error("config watch: cannot resolve path", "path", s.path, "err", err)
		return
	}
	dir := filepath.Dir(abs)
	base := filepath.Base(abs)
	if err := watcher.Add(dir); err != nil {
		slog.Error("config watch: cannot watch dir", "dir", dir, "err", err)
		return
	}

	const debounce = 300 * time.Millisecond
	timer := time.NewTimer(time.Hour)
	if !timer.Stop() {
		<-timer.C
	}

	for {
		select {
		case <-ctx.Done():
			return
		case ev, ok := <-watcher.Events:
			if !ok {
				return
			}
			if filepath.Base(ev.Name) != base {
				continue
			}
			if ev.Op&(fsnotify.Write|fsnotify.Create|fsnotify.Rename|fsnotify.Chmod) == 0 {
				continue
			}
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			timer.Reset(debounce)
		case err, ok := <-watcher.Errors:
			if !ok {
				return
			}
			slog.Error("config watch error", "err", err)
		case <-timer.C:
			swapped, err := s.Reload()
			if err != nil {
				slog.Error("config reload failed, keeping previous config", "err", err)
				continue
			}
			if swapped {
				slog.Info("config reloaded", "path", s.path)
			}
		}
	}
}

func mustRead(path string) []byte {
	data, _ := os.ReadFile(path)
	return data
}
