package talos

import (
	"context"
	"encoding/base64"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	machineapi "github.com/siderolabs/talos/pkg/machinery/api/machine"
	"github.com/siderolabs/talos/pkg/machinery/client"
	"github.com/siderolabs/talos/pkg/machinery/config/configpatcher"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestDecodePEM(t *testing.T) {
	const pem = "-----BEGIN CERTIFICATE-----\nabc\n-----END CERTIFICATE-----\n"

	for name, in := range map[string]string{
		"raw":    pem,
		"base64": base64.StdEncoding.EncodeToString([]byte(pem)),
	} {
		got, err := decodePEM(in)
		if err != nil || string(got) != pem {
			t.Errorf("%s: got %q, %v", name, got, err)
		}
	}

	if _, err := decodePEM("not base64!"); err == nil {
		t.Error("expected error for invalid input")
	}
}

const sampleConfig = `version: v1alpha1
machine:
  type: worker
  kubelet:
    image: ghcr.io/siderolabs/kubelet:v1.32.0
cluster:
  apiServer:
    image: registry.k8s.io/kube-apiserver:v1.32.0
  controllerManager:
    image: registry.k8s.io/kube-controller-manager:v1.32.0
  scheduler:
    image: registry.k8s.io/kube-scheduler:v1.32.0
`

const multiDocConfig = sampleConfig + `---
apiVersion: v1alpha1
kind: HostnameConfig
auto: stable
`

func TestKubernetesPatchesApplyToMachineConfig(t *testing.T) {
	for name, tc := range map[string]struct {
		config string
		patch  string
		want   []string
	}{
		"kubelet":                 {sampleConfig, kubeletPatch("ghcr.io/siderolabs/kubelet:v1.33.0"), []string{"kubelet:v1.33.0"}},
		"control plane":           {sampleConfig, controlPlanePatch("a:v1.33.0", "cm:v1.33.0", "s:v1.33.0"), []string{"a:v1.33.0", "cm:v1.33.0", "s:v1.33.0"}},
		"kubelet multi-doc":       {multiDocConfig, kubeletPatch("ghcr.io/siderolabs/kubelet:v1.33.0"), []string{"kubelet:v1.33.0", "HostnameConfig"}},
		"control plane multi-doc": {multiDocConfig, controlPlanePatch("a:v1.33.0", "cm:v1.33.0", "s:v1.33.0"), []string{"a:v1.33.0", "cm:v1.33.0", "s:v1.33.0", "HostnameConfig"}},
	} {
		t.Run(name, func(t *testing.T) {
			patches, err := configpatcher.LoadPatches([]string{tc.patch})
			if err != nil {
				t.Fatal(err)
			}
			out, err := configpatcher.Apply(configpatcher.WithBytes([]byte(tc.config)), patches)
			if err != nil {
				t.Fatal(err)
			}
			b, err := out.Bytes()
			if err != nil {
				t.Fatal(err)
			}
			for _, w := range tc.want {
				if !strings.Contains(string(b), w) {
					t.Errorf("patched config lacks %q:\n%s", w, b)
				}
			}
		})
	}
}

// fakeImages streams progress messages, then ends with end (io.EOF for success). With stall it
// blocks after the progress messages until the call is cancelled.
type fakeImages struct {
	machineapi.ImageServiceClient
	progress int
	stall    bool
	end      error
}

func (f *fakeImages) Pull(ctx context.Context, _ *machineapi.ImageServicePullRequest, _ ...grpc.CallOption) (grpc.ServerStreamingClient[machineapi.ImageServicePullResponse], error) {
	return &fakePullStream{ctx: ctx, f: f}, nil
}

type fakePullStream struct {
	grpc.ClientStream
	ctx context.Context
	f   *fakeImages
}

func (s *fakePullStream) Recv() (*machineapi.ImageServicePullResponse, error) {
	if s.f.progress > 0 {
		s.f.progress--
		time.Sleep(5 * time.Millisecond)
		return &machineapi.ImageServicePullResponse{}, nil
	}
	if s.f.stall {
		<-s.ctx.Done()
		return nil, status.FromContextError(s.ctx.Err()).Err()
	}
	return nil, s.f.end
}

func TestPullImage(t *testing.T) {
	tests := []struct {
		name    string
		images  *fakeImages
		wantErr string
		target  error
	}{
		// Progress arrives more often than the stall window, so a long pull keeps going.
		{"progressing pull completes", &fakeImages{progress: 10, end: io.EOF}, "", nil},
		{"no progress aborts", &fakeImages{progress: 2, stall: true}, "no pull progress for 20ms", nil},
		{"old Talos", &fakeImages{end: status.Error(codes.Unimplemented, "unknown service")}, "", ErrImageAPIUnsupported},
		{"registry error", &fakeImages{end: status.Error(codes.NotFound, "manifest unknown")}, "manifest unknown", nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := &Client{client: &client.Client{ImageClient: tt.images}}
			err := c.PullImage(context.Background(), "10.0.0.1", "ghcr.io/siderolabs/installer:v1.13.0", 20*time.Millisecond)
			switch {
			case tt.target != nil:
				if !errors.Is(err, tt.target) {
					t.Fatalf("err = %v, want %v", err, tt.target)
				}
			case tt.wantErr == "":
				if err != nil {
					t.Fatalf("err = %v, want nil", err)
				}
			case err == nil || !strings.Contains(err.Error(), tt.wantErr):
				t.Fatalf("err = %v, want it to contain %q", err, tt.wantErr)
			}
		})
	}
}
