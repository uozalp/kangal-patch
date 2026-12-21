// Package snapshotstore uploads etcd snapshots to object storage and prunes old ones.
package snapshotstore

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"path"
	"slices"
	"strings"
)

// Extensions of the stored objects.
const (
	SnapshotSuffix = ".snapshot"
	checksumSuffix = ".sha256"
)

// MinSize is the smallest believable snapshot; anything smaller means the stream was cut short.
const MinSize = 64 * 1024

// Store is the object storage snapshots are kept in.
type Store interface {
	// Put streams body to key without holding all of it in memory.
	Put(ctx context.Context, key string, body io.Reader) error
	// Size returns the size of the object at key, as reported by the storage.
	Size(ctx context.Context, key string) (int64, error)
	// List returns the keys under prefix.
	List(ctx context.Context, prefix string) ([]string, error)
	// Delete removes keys; missing keys are not an error.
	Delete(ctx context.Context, keys ...string) error
}

// Result describes an uploaded snapshot.
type Result struct {
	Size   int64
	SHA256 string
}

// Key returns the object key of a snapshot: <prefix>/<cluster>/<plan>/<time>-<version>.snapshot.
func Key(prefix, cluster, plan, timestamp, version string) string {
	return path.Join(prefix, cluster, plan, timestamp+"-"+version+SnapshotSuffix)
}

// Folder returns the folder holding the snapshots of one plan.
func Folder(prefix, cluster, plan string) string {
	return path.Join(prefix, cluster, plan) + "/"
}

type countWriter struct{ n int64 }

func (c *countWriter) Write(p []byte) (int, error) { c.n += int64(len(p)); return len(p), nil }

// Upload streams r to key, stores its SHA-256 at <key>.sha256 and verifies the object. An object
// that fails verification is deleted.
func Upload(ctx context.Context, s Store, key string, r io.Reader) (Result, error) {
	hash, count := sha256.New(), &countWriter{}
	if err := s.Put(ctx, key, io.TeeReader(r, io.MultiWriter(hash, count))); err != nil {
		return Result{}, fmt.Errorf("failed to upload snapshot: %w", err)
	}
	res := Result{Size: count.n, SHA256: hex.EncodeToString(hash.Sum(nil))}

	if err := verify(ctx, s, key, res); err != nil {
		// Best effort: the verification error is what matters.
		_ = s.Delete(context.WithoutCancel(ctx), key)
		return Result{}, err
	}
	sum := res.SHA256 + "  " + path.Base(key) + "\n"
	if err := s.Put(ctx, key+checksumSuffix, strings.NewReader(sum)); err != nil {
		return Result{}, fmt.Errorf("failed to upload checksum: %w", err)
	}
	return res, nil
}

func verify(ctx context.Context, s Store, key string, res Result) error {
	if res.Size < MinSize {
		return fmt.Errorf("snapshot is only %d bytes, the stream was cut short", res.Size)
	}
	stored, err := s.Size(ctx, key)
	if err != nil {
		return fmt.Errorf("failed to verify snapshot: %w", err)
	}
	if stored != res.Size {
		return fmt.Errorf("stored snapshot is %d bytes, expected %d", stored, res.Size)
	}
	return nil
}

// Prune deletes the oldest snapshots in folder beyond retain, with their checksums. Zero keeps all.
// Keys sort by their RFC3339 UTC timestamp, so the order of the keys is the order in time.
func Prune(ctx context.Context, s Store, folder string, retain int) error {
	if retain <= 0 {
		return nil
	}
	keys, err := s.List(ctx, folder)
	if err != nil {
		return fmt.Errorf("failed to list snapshots: %w", err)
	}
	keys = slices.DeleteFunc(keys, func(k string) bool { return !strings.HasSuffix(k, SnapshotSuffix) })
	if len(keys) <= retain {
		return nil
	}
	slices.Sort(keys)
	var old []string
	for _, k := range keys[:len(keys)-retain] {
		old = append(old, k, k+checksumSuffix)
	}
	return s.Delete(ctx, old...)
}

// Probe proves folder is writable and deletable by writing and removing a small object.
func Probe(ctx context.Context, s Store, folder string) error {
	key := folder + ".kangal-probe"
	if err := s.Put(ctx, key, strings.NewReader("probe")); err != nil {
		return fmt.Errorf("cannot write to the bucket: %w", err)
	}
	if err := s.Delete(ctx, key); err != nil {
		return errors.Join(errors.New("cannot delete from the bucket"), err)
	}
	return nil
}
