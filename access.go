package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sync"
)

type accessAccount struct {
	ID          int64
	Username    string
	DisplayName string
	Granted     bool
}

type accessRegistry struct {
	mu       sync.Mutex
	mirrorMu sync.Mutex
	admin    int64
	path     string
	issuer   string
	users    map[int64]accessAccount
	mirror   func(context.Context, []byte) error
	logger   *slog.Logger
}

type accessState struct {
	Issuer string                  `json:"issuer"`
	Users  map[int64]accessAccount `json:"users"`
}

func openAccessRegistry(dir, issuer string, admin int64) (*accessRegistry, error) {
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	registry := &accessRegistry{
		admin: admin, issuer: issuer, path: filepath.Join(dir, "access.json"),
		users: make(map[int64]accessAccount),
	}
	data, err := os.ReadFile(registry.path)
	if errors.Is(err, os.ErrNotExist) {
		return registry, nil
	}
	if err != nil {
		return nil, err
	}
	var state accessState
	if err := json.Unmarshal(data, &state); err != nil || state.Issuer != issuer || state.Users == nil {
		return nil, errors.New("invalid Deplyt access state or PhotoLib origin has changed")
	}
	for id, user := range state.Users {
		if id <= 0 || id != user.ID || user.Username == "" {
			return nil, errors.New("invalid Deplyt access account")
		}
	}
	registry.users = state.Users
	return registry, nil
}

func (s *accessRegistry) allowed(id int64) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return id == s.admin || s.users[id].Granted
}

func (s *accessRegistry) register(user photoLibUser) error {
	if user.ID == s.admin {
		return nil
	}
	s.mu.Lock()
	previous := s.users[user.ID]
	account := accessAccount{user.ID, user.Username, user.DisplayName, previous.Granted}
	if previous == account {
		s.mu.Unlock()
		return nil
	}
	err := s.saveLocked(account)
	mirror, logger := s.mirror, s.logger
	s.mu.Unlock()
	if err != nil {
		return err
	}
	s.mirrorLatest(mirror, logger)
	return nil
}

func (s *accessRegistry) list() []accessAccount {
	s.mu.Lock()
	defer s.mu.Unlock()
	accounts := make([]accessAccount, 0, len(s.users))
	for id, user := range s.users {
		if id != s.admin {
			accounts = append(accounts, user)
		}
	}
	slices.SortFunc(accounts, func(a, b accessAccount) int {
		if a.Granted != b.Granted {
			if a.Granted {
				return 1
			}
			return -1
		}
		return cmp.Compare(a.ID, b.ID)
	})
	return accounts
}

func (s *accessRegistry) update(id int64, grant bool) error {
	s.mu.Lock()
	account, exists := s.users[id]
	if !exists || id == s.admin {
		s.mu.Unlock()
		return os.ErrNotExist
	}
	if account.Granted == grant {
		s.mu.Unlock()
		return nil
	}
	account.Granted = grant
	err := s.saveLocked(account)
	mirror, logger := s.mirror, s.logger
	s.mu.Unlock()
	if err != nil {
		return err
	}
	s.mirrorLatest(mirror, logger)
	return nil
}

func (s *accessRegistry) setMirror(mirror func(context.Context, []byte) error, logger *slog.Logger) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.mirror = mirror
	s.logger = logger
}

func (s *accessRegistry) snapshotJSON() ([]byte, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.users) == 0 {
		return nil, false, nil
	}
	data, err := json.MarshalIndent(accessState{Issuer: s.issuer, Users: maps.Clone(s.users)}, "", "  ")
	if err != nil {
		return nil, false, err
	}
	return data, true, nil
}

func (s *accessRegistry) merge(state accessState) (int, error) {
	if state.Issuer != s.issuer || state.Users == nil {
		return 0, errors.New("invalid Deplyt access state or PhotoLib origin has changed")
	}
	for id, user := range state.Users {
		if id <= 0 || id != user.ID || user.Username == "" {
			return 0, errors.New("invalid Deplyt access account")
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	next := maps.Clone(s.users)
	added := 0
	for id, user := range state.Users {
		if id == s.admin {
			continue
		}
		if _, exists := next[id]; exists {
			continue
		}
		next[id] = user
		added++
	}
	if added == 0 {
		return 0, nil
	}
	if _, err := s.writeLocal(next); err != nil {
		return 0, err
	}
	s.users = next
	return added, nil
}

// Keep the in-memory state aligned with the file if a write fails.
func (s *accessRegistry) saveLocked(account accessAccount) error {
	next := maps.Clone(s.users)
	next[account.ID] = account
	if _, err := s.writeLocal(next); err != nil {
		return err
	}
	s.users = next
	return nil
}

func (s *accessRegistry) mirrorLatest(mirror func(context.Context, []byte) error, logger *slog.Logger) {
	if mirror == nil {
		return
	}
	s.mirrorMu.Lock()
	defer s.mirrorMu.Unlock()
	data, ok, err := s.snapshotJSON()
	if err != nil {
		if logger != nil {
			logger.Warn("encode access state for OSS mirror", "error", err)
		}
		return
	}
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), ossStateWriteTimeout)
	defer cancel()
	if err := mirror(ctx, data); err != nil && logger != nil {
		logger.Warn("mirror access state to OSS", "error", err)
	}
}

func (s *accessRegistry) writeLocal(users map[int64]accessAccount) ([]byte, error) {
	data, err := json.MarshalIndent(accessState{Issuer: s.issuer, Users: users}, "", "  ")
	if err != nil {
		return nil, err
	}
	file, err := os.CreateTemp(filepath.Dir(s.path), ".access-*")
	if err != nil {
		return nil, err
	}
	defer os.Remove(file.Name())
	_, writeErr := file.Write(data)
	syncErr := file.Sync()
	closeErr := file.Close()
	if err := errors.Join(writeErr, syncErr, closeErr); err != nil {
		return nil, fmt.Errorf("write access state: %w", err)
	}
	if err := os.Rename(file.Name(), s.path); err != nil {
		return nil, err
	}
	return data, nil
}
