// Command imagepublisher publishes a Talos Image Factory image as an AWS AMI for Karpenter. It runs
// as a Job created by the operator and reports {"imageID": "ami-..."} in its termination message.
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"maps"
	"net/http"
	"os"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ulikunitz/xz"

	patchv1alpha1 "github.com/uozalp/kangal-patch/api/v1alpha1"
)

const terminationLog = "/dev/termination-log"

type config struct {
	version, schematic, arch, cluster, bucket string
}

type image struct {
	id      string
	created time.Time
	version string
}

// cloud is the part of AWS the publisher uses.
type cloud interface {
	// Images returns the own AMIs carrying all tags.
	Images(ctx context.Context, tags map[string]string) ([]image, error)
	// Snapshot returns an own completed snapshot carrying all tags, "" when there is none.
	Snapshot(ctx context.Context, tags map[string]string) (string, error)
	// ImportSnapshot stages body in S3 under key, imports it as a snapshot tagged with tags and
	// removes the staged object.
	ImportSnapshot(ctx context.Context, key string, body io.Reader, tags map[string]string) (string, error)
	// RegisterImage registers an AMI booting snapshotID and waits until it is available.
	RegisterImage(ctx context.Context, name, arch, snapshotID string, tags map[string]string) (string, error)
}

func main() {
	cfg := config{
		version:   os.Getenv("TALOS_VERSION"),
		schematic: os.Getenv("SCHEMATIC_ID"),
		arch:      os.Getenv("ARCH"),
		cluster:   os.Getenv("CLUSTER_NAME"),
		bucket:    os.Getenv("BUCKET"),
	}
	if slices.Contains([]string{cfg.version, cfg.schematic, cfg.arch, cfg.cluster, cfg.bucket}, "") {
		fail(fmt.Errorf("TALOS_VERSION, SCHEMATIC_ID, ARCH, CLUSTER_NAME and BUCKET are required"))
	}
	ctx := context.Background()
	aws, err := newAWS(ctx, cfg.bucket)
	if err != nil {
		fail(err)
	}
	id, err := publish(ctx, aws, download, cfg, time.Now())
	if err != nil {
		fail(err)
	}
	out, _ := json.Marshal(map[string]string{"imageID": id})
	log.Printf("published %s", id)
	if err := os.WriteFile(terminationLog, out, 0o644); err != nil {
		fail(err)
	}
}

func fail(err error) {
	log.Print(err)
	_ = os.WriteFile(terminationLog, []byte(err.Error()), 0o644)
	os.Exit(1)
}

// publish returns the AMI of cfg, registering one unless the newest AMI of the schematic, cluster
// and architecture already runs the version. A rollback or re-publish therefore registers a new
// AMI, which becomes the newest one Karpenter selects.
func publish(ctx context.Context, c cloud, get func(context.Context, string) (io.ReadCloser, error), cfg config, now time.Time) (string, error) {
	images, err := c.Images(ctx, map[string]string{
		patchv1alpha1.TagSchematic: cfg.schematic, patchv1alpha1.TagCluster: cfg.cluster, patchv1alpha1.TagArch: cfg.arch,
	})
	if err != nil {
		return "", err
	}
	if len(images) > 0 {
		newest := slices.MaxFunc(images, func(a, b image) int { return a.created.Compare(b.created) })
		if newest.version == cfg.version {
			log.Printf("%s is already the newest image", newest.id)
			return newest.id, nil
		}
	}

	identity := map[string]string{patchv1alpha1.TagTalosVersion: cfg.version, patchv1alpha1.TagSchematic: cfg.schematic, patchv1alpha1.TagArch: cfg.arch}
	snapshot, err := c.Snapshot(ctx, identity)
	if err != nil {
		return "", err
	}
	// The Name tag is what the console shows. It is left out of the lookup above so that snapshots
	// without it are still found. Snapshots are shared by the clusters, so theirs has no cluster; the
	// AMI is per cluster, so its Name tag and its name, which must be unique in the account and region,
	// carry it, and the name also the time (a rollback registers again).
	display := fmt.Sprintf("talos-%s-%s-%s", cfg.version, cfg.arch, cfg.schematic[:min(7, len(cfg.schematic))])
	tags := map[string]string{"Name": display}
	maps.Copy(tags, identity)
	name := fmt.Sprintf("%s-%s-%s", display, cfg.cluster, now.UTC().Format("20060102-1504"))
	if snapshot == "" {
		url := fmt.Sprintf("https://factory.talos.dev/image/%s/%s/aws-%s.raw.xz", cfg.schematic, cfg.version, cfg.arch)
		log.Printf("importing %s", url)
		body, err := get(ctx, url)
		if err != nil {
			return "", err
		}
		defer func() { _ = body.Close() }()
		decompressed, err := xz.NewReader(body)
		if err != nil {
			return "", fmt.Errorf("failed to read %s: %w", url, err)
		}
		disk := newCountingReader(decompressed)
		progressCtx, stopProgress := context.WithCancel(ctx)
		defer stopProgress()
		go logProgress(progressCtx, disk, progressInterval)
		if snapshot, err = c.ImportSnapshot(ctx, name+".raw", disk, tags); err != nil {
			return "", err
		}
	}

	imageTags := maps.Clone(tags)
	imageTags["Name"] = display + "-" + cfg.cluster
	imageTags[patchv1alpha1.TagCluster] = cfg.cluster
	log.Printf("registering %s from %s", name, snapshot)
	return c.RegisterImage(ctx, name, cfg.arch, snapshot, imageTags)
}

// progressInterval is how often the upload progress is logged.
const progressInterval = 30 * time.Second

// countingReader counts the bytes read through it and closes eof once the stream ends.
type countingReader struct {
	r    io.Reader
	read atomic.Int64
	once sync.Once
	eof  chan struct{}
}

func newCountingReader(r io.Reader) *countingReader {
	return &countingReader{r: r, eof: make(chan struct{})}
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.read.Add(int64(n))
	if err != nil {
		c.once.Do(func() { close(c.eof) })
	}
	return n, err
}

// logProgress logs how much of the disk image has been read every interval, with the average rate,
// until it has been read to its end or ctx ends. The total is not known beforehand, and the share of
// the compressed download says little: the decompressed disk is mostly empty and far larger.
func logProgress(ctx context.Context, disk *countingReader, interval time.Duration) {
	start := time.Now()
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-disk.eof:
			log.Printf("finished reading the disk image: %.1f GiB in %s", gib(disk.read.Load()), time.Since(start).Round(time.Second))
			return
		case <-ctx.Done():
			return
		case <-ticker.C:
			read := disk.read.Load()
			log.Printf("uploading: %.1f GiB of the disk image read (%.0f MiB/s)", gib(read), float64(read)/(1<<20)/time.Since(start).Seconds())
		}
	}
}

func gib(n int64) float64 { return float64(n) / (1 << 30) }

func download(ctx context.Context, url string) (io.ReadCloser, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		_ = resp.Body.Close()
		return nil, fmt.Errorf("GET %s: %s", url, resp.Status)
	}
	return resp.Body, nil
}
