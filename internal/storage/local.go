package storage

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// LocalStore implements Store using the local filesystem.
// Objects are stored in a two-level directory structure: /ab/cd/abcd1234...
type LocalStore struct {
	basePath string
	mu       sync.RWMutex
}

func NewLocalStore(basePath string) (*LocalStore, error) {
	if err := os.MkdirAll(basePath, 0755); err != nil {
		return nil, fmt.Errorf("creating base path: %w", err)
	}
	return &LocalStore{basePath: basePath}, nil
}

func (s *LocalStore) objectPath(oid string) string {
	// Store as /ab/cd/abcdef1234...
	if len(oid) < 4 {
		return filepath.Join(s.basePath, oid)
	}
	return filepath.Join(s.basePath, oid[:2], oid[2:4], oid)
}

func (s *LocalStore) Exists(ctx context.Context, oid string) (bool, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	path := s.objectPath(oid)
	_, err := os.Stat(path)
	if os.IsNotExist(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

func (s *LocalStore) Get(ctx context.Context, oid string) (io.ReadCloser, int64, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	path := s.objectPath(oid)

	info, err := os.Stat(path)
	if err != nil {
		return nil, 0, fmt.Errorf("stat object: %w", err)
	}

	f, err := os.Open(path)
	if err != nil {
		return nil, 0, fmt.Errorf("opening object: %w", err)
	}

	// Update access time for LRU tracking (best effort)
	go s.touchAccessTime(path)

	return f, info.Size(), nil
}

func (s *LocalStore) Put(ctx context.Context, oid string, size int64, r io.Reader) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	path := s.objectPath(oid)
	dir := filepath.Dir(path)

	if err := os.MkdirAll(dir, 0755); err != nil {
		return fmt.Errorf("creating directory: %w", err)
	}

	// Write to temp file first, then rename for atomicity
	tmpFile, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return fmt.Errorf("creating temp file: %w", err)
	}
	tmpPath := tmpFile.Name()
	defer func() {
		tmpFile.Close()
		os.Remove(tmpPath) // Clean up on failure
	}()

	// Hash while writing to verify OID
	hasher := sha256.New()
	writer := io.MultiWriter(tmpFile, hasher)

	written, err := io.Copy(writer, r)
	if err != nil {
		return fmt.Errorf("writing object: %w", err)
	}

	if written != size {
		return fmt.Errorf("size mismatch: expected %d, got %d", size, written)
	}

	// Verify OID
	actualOID := hex.EncodeToString(hasher.Sum(nil))
	if actualOID != oid {
		return fmt.Errorf("OID mismatch: expected %s, got %s", oid, actualOID)
	}

	if err := tmpFile.Close(); err != nil {
		return fmt.Errorf("closing temp file: %w", err)
	}

	// Atomic rename
	if err := os.Rename(tmpPath, path); err != nil {
		return fmt.Errorf("renaming temp file: %w", err)
	}

	log.Printf("[DEBUG] cached LFS object oid=%s size=%d", oid, size)
	return nil
}

func (s *LocalStore) Delete(ctx context.Context, oid string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	path := s.objectPath(oid)
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("removing object: %w", err)
	}
	return nil
}

func (s *LocalStore) Size(ctx context.Context) (int64, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	var total int64
	err := filepath.Walk(s.basePath, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if !info.IsDir() {
			total += info.Size()
		}
		return nil
	})
	return total, err
}

func (s *LocalStore) touchAccessTime(path string) {
	// Update mtime for LRU tracking
	_ = os.Chtimes(path, time.Now(), time.Now())
}
