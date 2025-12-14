package storage

import (
	"context"
	"io"
)

// Store defines the interface for LFS object storage.
// Implementations can be local disk, S3, Azure Blob, etc.
type Store interface {
	// Exists checks if an object exists in the store
	Exists(ctx context.Context, oid string) (bool, error)

	// Get retrieves an object by OID. Caller must close the reader.
	Get(ctx context.Context, oid string) (io.ReadCloser, int64, error)

	// Put stores an object. The store should verify the OID (SHA256) matches content.
	Put(ctx context.Context, oid string, size int64, r io.Reader) error

	// Delete removes an object from the store
	Delete(ctx context.Context, oid string) error

	// Size returns the total size of cached objects in bytes
	Size(ctx context.Context) (int64, error)
}

// Metadata about a cached object
type ObjectMeta struct {
	OID        string
	Size       int64
	CachedAt   int64 // unix timestamp
	LastAccess int64 // unix timestamp for LRU eviction
}
