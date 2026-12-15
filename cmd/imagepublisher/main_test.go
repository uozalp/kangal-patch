package main

import (
	"bytes"
	"context"
	"io"
	"log"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ulikunitz/xz"
)

type fakeCloud struct {
	images       []image
	snapshot     string
	imported     []byte
	registered   string
	snapshotTags map[string]string
	imageTags    map[string]string
}

func (f *fakeCloud) Images(context.Context, map[string]string) ([]image, error) { return f.images, nil }

func (f *fakeCloud) Snapshot(context.Context, map[string]string) (string, error) {
	return f.snapshot, nil
}

func (f *fakeCloud) ImportSnapshot(_ context.Context, _ string, body io.Reader, tags map[string]string) (string, error) {
	f.snapshotTags = tags
	var err error
	f.imported, err = io.ReadAll(body)
	return "snap-new", err
}

func (f *fakeCloud) RegisterImage(_ context.Context, name, _, snapshot string, tags map[string]string) (string, error) {
	f.imageTags = tags
	f.registered = name + "@" + snapshot
	return "ami-new", nil
}

func xzImage(t *testing.T, raw string) func(context.Context, string) (io.ReadCloser, error) {
	t.Helper()
	var buf bytes.Buffer
	w, err := xz.NewWriter(&buf)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write([]byte(raw)); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return func(_ context.Context, url string) (io.ReadCloser, error) {
		if !strings.HasSuffix(url, "/abcdef0123/v1.12.3/aws-amd64.raw.xz") {
			t.Errorf("url = %s", url)
		}
		return io.NopCloser(&buf), nil
	}
}

// syncBuffer is a bytes.Buffer safe to share with the logging goroutine.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func TestProgressLogsUntilTheDiskImageIsRead(t *testing.T) {
	logs := &syncBuffer{}
	log.SetOutput(logs)
	defer log.SetOutput(os.Stderr)

	disk := newCountingReader(strings.NewReader(strings.Repeat("y", 2<<20)))
	finished := make(chan struct{})
	go func() {
		logProgress(context.Background(), disk, time.Millisecond)
		close(finished)
	}()
	time.Sleep(20 * time.Millisecond)
	if _, err := io.Copy(io.Discard, disk); err != nil {
		t.Fatal(err)
	}
	select {
	case <-finished:
	case <-time.After(time.Second):
		t.Fatal("progress logging did not stop at the end of the disk image")
	}
	if out := logs.String(); !strings.Contains(out, "uploading: 0.0 GiB of the disk image read") || !strings.Contains(out, "finished reading the disk image: 0.0 GiB in") {
		t.Fatalf("log = %q", out)
	}
}

func TestPublish(t *testing.T) {
	ctx := context.Background()
	cfg := config{version: "v1.12.3", schematic: "abcdef0123", arch: "amd64", cluster: "prod", bucket: "b"}
	now := time.Unix(1700000000, 0)
	old, newer := time.Unix(1, 0), time.Unix(2, 0)

	t.Run("imports the decompressed image and registers it", func(t *testing.T) {
		c := &fakeCloud{}
		id, err := publish(ctx, c, xzImage(t, "talos disk"), cfg, now)
		if err != nil || id != "ami-new" {
			t.Fatalf("id=%s err=%v", id, err)
		}
		if string(c.imported) != "talos disk" || c.registered != "talos-v1.12.3-amd64-abcdef0-prod-20231114-2213@snap-new" {
			t.Fatalf("imported=%q registered=%s", c.imported, c.registered)
		}
		if c.snapshotTags["Name"] != "talos-v1.12.3-amd64-abcdef0" || c.snapshotTags["kangalpatch.ozalp.dk/cluster"] != "" ||
			c.imageTags["Name"] != "talos-v1.12.3-amd64-abcdef0-prod" || c.imageTags["kangalpatch.ozalp.dk/cluster"] != "prod" {
			t.Fatalf("snapshot tags %v, image tags %v", c.snapshotTags, c.imageTags)
		}
	})

	t.Run("reuses the newest image at this version", func(t *testing.T) {
		c := &fakeCloud{images: []image{{id: "ami-old", created: old, version: "v1.12.2"}, {id: "ami-cur", created: newer, version: "v1.12.3"}}}
		if id, err := publish(ctx, c, nil, cfg, now); err != nil || id != "ami-cur" || c.registered != "" {
			t.Fatalf("id=%s err=%v registered=%s", id, err, c.registered)
		}
	})

	t.Run("a rollback registers a newer image from the existing snapshot", func(t *testing.T) {
		c := &fakeCloud{snapshot: "snap-old", images: []image{{id: "ami-cur", created: old, version: "v1.12.3"}, {id: "ami-next", created: newer, version: "v1.12.4"}}}
		if id, err := publish(ctx, c, nil, cfg, now); err != nil || id != "ami-new" || !strings.HasSuffix(c.registered, "@snap-old") || c.imported != nil {
			t.Fatalf("id=%s err=%v registered=%s", id, err, c.registered)
		}
	})
}
