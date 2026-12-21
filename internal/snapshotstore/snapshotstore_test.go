package snapshotstore

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"slices"
	"strings"
	"testing"
)

type memStore struct {
	objects map[string][]byte
	putErr  error
	// shrink makes the stored object one byte short, as a truncated upload would.
	shrink bool
}

func (m *memStore) Put(_ context.Context, key string, body io.Reader) error {
	data, err := io.ReadAll(body)
	if err != nil {
		return err
	}
	if m.putErr != nil {
		return m.putErr
	}
	if m.shrink && strings.HasSuffix(key, SnapshotSuffix) {
		data = data[1:]
	}
	if m.objects == nil {
		m.objects = map[string][]byte{}
	}
	m.objects[key] = data
	return nil
}

func (m *memStore) Size(_ context.Context, key string) (int64, error) {
	return int64(len(m.objects[key])), nil
}

func (m *memStore) List(_ context.Context, prefix string) ([]string, error) {
	var keys []string
	for k := range m.objects {
		if strings.HasPrefix(k, prefix) {
			keys = append(keys, k)
		}
	}
	return keys, nil
}

func (m *memStore) Delete(_ context.Context, keys ...string) error {
	for _, k := range keys {
		delete(m.objects, k)
	}
	return nil
}

func TestKey(t *testing.T) {
	for _, prefix := range []string{"prod", "prod/", ""} {
		got := Key(prefix, "eu-1", "plan", "2026-01-02T03:04:05Z", "v1.11.2")
		want := strings.TrimPrefix(strings.TrimSuffix(prefix, "/")+"/eu-1/plan/2026-01-02T03:04:05Z-v1.11.2.snapshot", "/")
		if got != want {
			t.Errorf("prefix %q: got %q, want %q", prefix, got, want)
		}
	}
}

func TestUpload(t *testing.T) {
	data := bytes.Repeat([]byte("etcd"), MinSize) // 4 * MinSize bytes
	sum := sha256.Sum256(data)

	t.Run("stores the object and its checksum", func(t *testing.T) {
		s := &memStore{}
		res, err := Upload(context.Background(), s, "a/b.snapshot", bytes.NewReader(data))
		if err != nil {
			t.Fatal(err)
		}
		want := hex.EncodeToString(sum[:])
		if res.Size != int64(len(data)) || res.SHA256 != want {
			t.Fatalf("got %+v", res)
		}
		if got := string(s.objects["a/b.snapshot.sha256"]); got != want+"  b.snapshot\n" {
			t.Fatalf("checksum file = %q", got)
		}
	})

	for name, tc := range map[string]struct {
		store   *memStore
		data    []byte
		wantErr string
	}{
		"too small":     {&memStore{}, []byte("tiny"), "cut short"},
		"size mismatch": {&memStore{shrink: true}, data, "expected"},
		"auth failure":  {&memStore{putErr: errors.New("AccessDenied")}, data, "AccessDenied"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := Upload(context.Background(), tc.store, "a/b.snapshot", bytes.NewReader(tc.data))
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("err = %v, want it to contain %q", err, tc.wantErr)
			}
			if len(tc.store.objects) != 0 {
				t.Fatalf("a failed upload must leave nothing behind, got %v", tc.store.objects)
			}
		})
	}
}

func TestPrune(t *testing.T) {
	s := &memStore{objects: map[string][]byte{}}
	for _, ts := range []string{"01", "02", "03", "04"} {
		s.objects["p/c/plan/"+ts+".snapshot"] = nil
		s.objects["p/c/plan/"+ts+".snapshot.sha256"] = nil
	}
	s.objects["p/c/other/01.snapshot"] = nil

	if err := Prune(context.Background(), s, Folder("p", "c", "plan"), 2); err != nil {
		t.Fatal(err)
	}
	keys, _ := s.List(context.Background(), "")
	slices.Sort(keys)
	want := []string{"p/c/other/01.snapshot", "p/c/plan/03.snapshot", "p/c/plan/03.snapshot.sha256", "p/c/plan/04.snapshot", "p/c/plan/04.snapshot.sha256"}
	if !slices.Equal(keys, want) {
		t.Fatalf("got %v, want %v", keys, want)
	}

	if err := Prune(context.Background(), s, Folder("p", "c", "plan"), 0); err != nil || len(s.objects) != len(want) {
		t.Fatalf("retain 0 must keep everything: %v, %d objects", err, len(s.objects))
	}
}

func TestProbe(t *testing.T) {
	s := &memStore{}
	if err := Probe(context.Background(), s, "p/c/plan/"); err != nil || len(s.objects) != 0 {
		t.Fatalf("err = %v, objects = %v", err, s.objects)
	}
	if err := Probe(context.Background(), &memStore{putErr: errors.New("denied")}, "p/"); err == nil {
		t.Fatal("an unwritable bucket must fail the probe")
	}
}
