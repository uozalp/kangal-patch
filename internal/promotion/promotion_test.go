package promotion

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/go-containerregistry/pkg/registry"
)

func newStore(t *testing.T, handler http.Handler) *OCI {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	store, err := NewOCI(Config{Repository: strings.TrimPrefix(srv.URL, "http://") + "/acme/promotions", PlainHTTP: true})
	if err != nil {
		t.Fatal(err)
	}
	return store
}

func TestOCI_publishAndLookup(t *testing.T) {
	ctx := context.Background()
	store := newStore(t, registry.New())
	done := time.Date(2026, 12, 18, 10, 0, 0, 0, time.UTC)
	rec := Record{Stage: "test", Version: "v1.14.8", CompletedAt: done, Nodes: 3, PlanName: "p"}

	if _, err := store.Lookup(ctx, "test", "v1.14.8"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing tag: got %v, want ErrNotFound", err)
	}

	if created, err := store.Publish(ctx, rec); err != nil || !created {
		t.Fatalf("first publish: created=%v err=%v", created, err)
	}
	got, err := store.Lookup(ctx, "test", "v1.14.8")
	if err != nil || !got.CompletedAt.Equal(done) || got.Stage != "test" || got.Version != "v1.14.8" {
		t.Fatalf("lookup: %+v, %v", got, err)
	}

	// A second publish must not move completedAt.
	rec.CompletedAt = done.Add(24 * time.Hour)
	if created, err := store.Publish(ctx, rec); err != nil || created {
		t.Fatalf("second publish: created=%v err=%v", created, err)
	}
	if got, _ := store.Lookup(ctx, "test", "v1.14.8"); !got.CompletedAt.Equal(done) {
		t.Fatalf("completedAt moved to %s", got.CompletedAt)
	}

	if _, err := store.Lookup(ctx, "test", "v1.14.9"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("other version: got %v, want ErrNotFound", err)
	}
}

func TestOCI_authFailure(t *testing.T) {
	store := newStore(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, `{"errors":[{"code":"DENIED","message":"denied"}]}`, http.StatusForbidden)
	}))
	ctx := context.Background()

	if _, err := store.Lookup(ctx, "test", "v1.14.8"); err == nil || errors.Is(err, ErrNotFound) {
		t.Fatalf("lookup: got %v, want a non-NotFound error", err)
	}
	if _, err := store.Publish(ctx, Record{Stage: "test", Version: "v1.14.8"}); err == nil {
		t.Fatal("publish: want an error")
	}
	if store.Check(ctx, false) == nil || store.Check(ctx, true) == nil {
		t.Fatal("check: want an error for both read and write")
	}
}

func TestOCI_check(t *testing.T) {
	store := newStore(t, registry.New())
	for _, write := range []bool{false, true, true} {
		if err := store.Check(context.Background(), write); err != nil {
			t.Fatalf("check(write=%t): %v", write, err)
		}
	}
}

func TestOCI_usesDockerConfigCredentials(t *testing.T) {
	reg := registry.New()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if user, pass, ok := r.BasicAuth(); !ok || user != "bot" || pass != "s3cret" {
			w.Header().Set("WWW-Authenticate", `Basic realm="test"`)
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		reg.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	host := strings.TrimPrefix(srv.URL, "http://")
	cfg := Config{Repository: host + "/acme/promotions", PlainHTTP: true}

	anonymous, _ := NewOCI(cfg)
	if err := anonymous.Check(context.Background(), true); err == nil {
		t.Fatal("anonymous check succeeded against a registry that requires credentials")
	}

	cfg.DockerConfig = []byte(`{"auths":{"` + host + `":{"username":"bot","password":"s3cret"}}}`)
	store, err := NewOCI(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Check(context.Background(), true); err != nil {
		t.Fatalf("check with credentials: %v", err)
	}
}

func TestNewOCI_invalid(t *testing.T) {
	if _, err := NewOCI(Config{Repository: "not a repo"}); err == nil {
		t.Error("want an error for an invalid repository")
	}
	if _, err := NewOCI(Config{Repository: "ghcr.io/a/b", DockerConfig: []byte("{")}); err == nil {
		t.Error("want an error for an invalid dockerconfigjson")
	}
}
