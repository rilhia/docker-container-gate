package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// appConfig is what the owner has decided about one container.
type appConfig struct {
	Port      int        `json:"port,omitempty"`      // 0 means the container's only exposed port
	RootPort  int        `json:"root_port,omitempty"` // the gateway port the app is served on
	Mode      accessMode `json:"mode"`
	People    []string   `json:"people,omitempty"`
	UpdatedBy string     `json:"updated_by,omitempty"`
	UpdatedAt string     `json:"updated_at,omitempty"`
}

// store keeps the owner's decisions in one small JSON file. An empty path
// keeps them in memory, which the tests use.
type store struct {
	mu   sync.Mutex
	path string
	apps map[string]appConfig
}

// openStore loads path, or starts empty. A file that is not valid JSON is moved
// aside rather than overwritten, so a bad hand edit cannot destroy the settings.
func openStore(path string) (*store, error) {
	s := &store{path: path, apps: map[string]appConfig{}}
	if path == "" {
		return s, nil
	}
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return s, nil
	}
	if err != nil {
		return nil, err
	}
	var d struct {
		Apps map[string]appConfig `json:"apps"`
	}
	if err := json.Unmarshal(b, &d); err != nil {
		aside := fmt.Sprintf("%s.corrupt-%d", path, time.Now().Unix())
		if rerr := os.Rename(path, aside); rerr != nil {
			return nil, fmt.Errorf("store %s is not valid JSON (%v) and could not be moved aside: %w", path, err, rerr)
		}
		log.Printf("store %s was not valid JSON (%v), moved to %s and started empty", path, err, aside)
		return s, nil
	}
	if d.Apps != nil {
		s.apps = d.Apps
	}
	return s, nil
}

func (s *store) app(name string) (appConfig, bool) {
	if s == nil {
		return appConfig{}, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	c, ok := s.apps[name]
	return c, ok
}

// portUser returns the app that already uses a gateway port, other than except.
func (s *store) portUser(port int, except string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	for name, c := range s.apps {
		if name != except && c.RootPort == port {
			return name
		}
	}
	return ""
}

func (s *store) setApp(name string, c appConfig) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.apps[name] = c
	return s.save()
}

func (s *store) deleteApp(name string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.apps, name)
	return s.save()
}

// save writes to a temporary file and renames it, so a crash never leaves half a file.
func (s *store) save() error {
	if s.path == "" {
		return nil
	}
	b, err := json.MarshalIndent(map[string]any{"apps": s.apps}, "", "  ")
	if err != nil {
		return err
	}
	dir := filepath.Dir(s.path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".store-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(append(b, '\n')); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmp.Name(), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), s.path)
}
