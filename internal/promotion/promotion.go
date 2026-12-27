// Package promotion shares rollout results between clusters through an OCI registry: the upstream
// cluster publishes one small artifact per completed version, the downstream cluster looks it up.
package promotion

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"oras.land/oras-go/v2"
	"oras.land/oras-go/v2/content"
	"oras.land/oras-go/v2/errdef"
	"oras.land/oras-go/v2/registry/remote"
	"oras.land/oras-go/v2/registry/remote/auth"
	"oras.land/oras-go/v2/registry/remote/credentials"
)

const (
	// ArtifactType identifies a promotion record manifest.
	ArtifactType = "application/vnd.kangalpatch.promotion.v1+json"

	annotationStage     = "dk.ozalp.kangalpatch.promotion.stage"
	annotationVersion   = "dk.ozalp.kangalpatch.promotion.version"
	annotationCompleted = "dk.ozalp.kangalpatch.promotion.completedAt"
)

// ErrNotFound means the stage has not published the version.
var ErrNotFound = errors.New("promotion record not found")

// Record states that a stage completed a version.
type Record struct {
	Stage       string    `json:"stage"`
	Version     string    `json:"version"`
	CompletedAt time.Time `json:"completedAt"`
	ClusterName string    `json:"clusterName,omitempty"`
	Nodes       int       `json:"nodes"`
	PlanName    string    `json:"planName"`
}

// Store publishes and looks up promotion records.
type Store interface {
	// Publish stores rec unless its stage and version already have a record, which is never
	// overwritten so completedAt does not move. It reports whether rec was stored.
	Publish(ctx context.Context, rec Record) (created bool, err error)
	// Lookup returns the record of stage and version, or ErrNotFound. It only fills the fields
	// mirrored into the manifest annotations: Stage, Version and CompletedAt.
	Lookup(ctx context.Context, stage, version string) (Record, error)
	// Check verifies the credentials without publishing a record: read access, or write access too.
	Check(ctx context.Context, write bool) error
}

// Tag returns the tag of a record: <stage>-<version>.
func Tag(stage, version string) string { return stage + "-" + version }

// Config locates a record repository.
type Config struct {
	// Repository is "host/path", for example ghcr.io/acme/kangal-promotions.
	Repository string
	// DockerConfig is a dockerconfigjson document holding the credentials. When empty, the Docker
	// configuration of the operator's own environment is used, and anonymous access without one.
	DockerConfig []byte
	// PlainHTTP uses HTTP instead of HTTPS; for tests.
	PlainHTTP bool
}

// OCI is a Store backed by an OCI repository.
type OCI struct{ repo *remote.Repository }

// NewOCI opens the repository of cfg. It does not contact the registry.
func NewOCI(cfg Config) (*OCI, error) {
	repo, err := remote.NewRepository(cfg.Repository)
	if err != nil {
		return nil, fmt.Errorf("invalid promotion repository %q: %w", cfg.Repository, err)
	}
	repo.PlainHTTP = cfg.PlainHTTP

	client := &auth.Client{}
	if len(cfg.DockerConfig) > 0 {
		store, err := credentials.NewMemoryStoreFromDockerConfig(cfg.DockerConfig)
		if err != nil {
			return nil, fmt.Errorf("invalid dockerconfigjson: %w", err)
		}
		client.Credential = credentials.Credential(store)
	} else if store, err := credentials.NewStoreFromDocker(credentials.StoreOptions{}); err == nil {
		client.Credential = credentials.Credential(store)
	}
	repo.Client = client
	return &OCI{repo: repo}, nil
}

// Publish implements Store.
func (s *OCI) Publish(ctx context.Context, rec Record) (bool, error) {
	tag := Tag(rec.Stage, rec.Version)
	if _, err := s.repo.Resolve(ctx, tag); err == nil {
		return false, nil
	} else if !errors.Is(err, errdef.ErrNotFound) {
		return false, err
	}

	data, err := json.Marshal(rec)
	if err != nil {
		return false, err
	}
	layer := content.NewDescriptorFromBytes("application/json", data)
	if err := s.repo.Push(ctx, layer, bytes.NewReader(data)); err != nil {
		return false, fmt.Errorf("failed to push promotion record: %w", err)
	}

	completed := rec.CompletedAt.UTC().Format(time.RFC3339)
	manifest, err := oras.PackManifest(ctx, s.repo, oras.PackManifestVersion1_1, ArtifactType, oras.PackManifestOptions{
		Layers: []ocispec.Descriptor{layer},
		ManifestAnnotations: map[string]string{
			ocispec.AnnotationCreated: completed,
			annotationStage:           rec.Stage,
			annotationVersion:         rec.Version,
			annotationCompleted:       completed,
		},
	})
	if err != nil {
		return false, fmt.Errorf("failed to push promotion manifest: %w", err)
	}
	// shortcut: a registry has no compare-and-swap on tags, so two clusters publishing the same stage
	// and version at once can race here. Upgrade if a stage is ever shared by several clusters.
	if err := s.repo.Tag(ctx, manifest, tag); err != nil {
		return false, fmt.Errorf("failed to tag promotion record: %w", err)
	}
	return true, nil
}

// Check implements Store. Reading resolves a tag that may be missing; writing pushes the empty
// descriptor every record manifest references anyway, so it leaves nothing behind.
func (s *OCI) Check(ctx context.Context, write bool) error {
	if !write {
		if _, err := s.repo.Resolve(ctx, "kangal-check"); err != nil && !errors.Is(err, errdef.ErrNotFound) {
			return err
		}
		return nil
	}
	if err := s.repo.Push(ctx, ocispec.DescriptorEmptyJSON, bytes.NewReader(ocispec.DescriptorEmptyJSON.Data)); err != nil && !errors.Is(err, errdef.ErrAlreadyExists) {
		return err
	}
	return nil
}

// Lookup implements Store.
func (s *OCI) Lookup(ctx context.Context, stage, version string) (Record, error) {
	_, data, err := oras.FetchBytes(ctx, s.repo, Tag(stage, version), oras.DefaultFetchBytesOptions)
	if errors.Is(err, errdef.ErrNotFound) {
		return Record{}, ErrNotFound
	}
	if err != nil {
		return Record{}, err
	}

	var m ocispec.Manifest
	if err := json.Unmarshal(data, &m); err != nil {
		return Record{}, fmt.Errorf("invalid promotion manifest: %w", err)
	}
	completed, err := time.Parse(time.RFC3339, m.Annotations[annotationCompleted])
	if m.ArtifactType != ArtifactType || m.Annotations[annotationStage] != stage || m.Annotations[annotationVersion] != version || err != nil {
		return Record{}, fmt.Errorf("tag %s is not a promotion record of stage %s version %s", Tag(stage, version), stage, version)
	}
	return Record{Stage: stage, Version: version, CompletedAt: completed}, nil
}
