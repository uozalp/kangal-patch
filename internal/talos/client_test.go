package talos

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"strings"
	"testing"
	"time"

	"github.com/siderolabs/talos/pkg/machinery/api/common"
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

func TestPermissionDenied(t *testing.T) {
	denied := status.Error(codes.PermissionDenied, "not authorized")
	if !PermissionDenied(denied) || !PermissionDenied(fmt.Errorf("upgrade: %w", denied)) {
		t.Error("PermissionDenied should match plain and wrapped errors")
	}
	if PermissionDenied(status.Error(codes.Unavailable, "down")) {
		t.Error("Unavailable is not a permission error")
	}
}

func TestClientCertExpiry(t *testing.T) {
	notAfter := time.Now().Add(48 * time.Hour).Truncate(time.Second)
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.CreateCertificate(rand.Reader, &x509.Certificate{SerialNumber: big.NewInt(1), NotAfter: notAfter}, &x509.Certificate{SerialNumber: big.NewInt(1)}, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	pemData := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})

	for name, in := range map[string]string{"raw": string(pemData), "base64": base64.StdEncoding.EncodeToString(pemData)} {
		got, err := (&Config{ClientCert: in}).ClientCertExpiry()
		if err != nil || !got.Equal(notAfter) {
			t.Errorf("%s: got %v, %v", name, got, err)
		}
	}
}

type fakeMachine struct {
	machineapi.MachineServiceClient
	err error
	req *machineapi.ApplyConfigurationRequest
}

func (f *fakeMachine) ApplyConfiguration(_ context.Context, req *machineapi.ApplyConfigurationRequest, _ ...grpc.CallOption) (*machineapi.ApplyConfigurationResponse, error) {
	f.req = req
	return nil, f.err
}

func TestCheckAdminRole(t *testing.T) {
	for name, tc := range map[string]struct {
		err    error
		denied bool
	}{
		"admin accepts the call":             {nil, false},
		"empty config rejected is fine":      {status.Error(codes.InvalidArgument, "no config"), false},
		"reader or operator is denied":       {status.Error(codes.PermissionDenied, "not authorized"), true},
		"unreachable node is not a role gap": {status.Error(codes.Unavailable, "down"), false},
	} {
		t.Run(name, func(t *testing.T) {
			f := &fakeMachine{err: tc.err}
			c := &Client{client: &client.Client{MachineClient: f}}
			err := c.CheckAdminRole(context.Background(), "10.0.0.1")
			if PermissionDenied(err) != tc.denied || (err != nil) != tc.denied {
				t.Fatalf("err = %v, want denied=%v", err, tc.denied)
			}
			if !f.req.GetDryRun() || len(f.req.GetData()) != 0 {
				t.Fatalf("probe must be an empty dry run, got %+v", f.req)
			}
		})
	}
}

func TestEtcdMemberProblem(t *testing.T) {
	tests := map[string]struct {
		st   *machineapi.EtcdMemberStatus
		want string
	}{
		"healthy":   {&machineapi.EtcdMemberStatus{Leader: 1}, ""},
		"errors":    {&machineapi.EtcdMemberStatus{Leader: 1, Errors: []string{"boom"}}, "reports errors"},
		"learner":   {&machineapi.EtcdMemberStatus{Leader: 1, IsLearner: true}, "learner"},
		"no leader": {&machineapi.EtcdMemberStatus{}, "no leader"},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			got := etcdMemberProblem("cp1", tc.st)
			if (tc.want == "") != (got == "") || !strings.Contains(got, tc.want) {
				t.Fatalf("got %q, want containing %q", got, tc.want)
			}
		})
	}
}

func TestEtcdMembersProblem(t *testing.T) {
	voter := &machineapi.EtcdMember{Hostname: "cp1"}
	learner := &machineapi.EtcdMember{Hostname: "cp2", IsLearner: true}
	tests := map[string]struct {
		members []*machineapi.EtcdMember
		nodes   int
		want    string
	}{
		"healthy":      {[]*machineapi.EtcdMember{voter, voter, voter}, 3, ""},
		"learner":      {[]*machineapi.EtcdMember{voter, learner, voter}, 3, "learner"},
		"missing":      {[]*machineapi.EtcdMember{voter, voter}, 3, "2 voting"},
		"stale member": {[]*machineapi.EtcdMember{voter, voter, voter, voter}, 3, "4 voting"},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			got := etcdMembersProblem(tc.members, tc.nodes)
			if (tc.want == "") != (got == "") || !strings.Contains(got, tc.want) {
				t.Fatalf("got %q, want containing %q", got, tc.want)
			}
		})
	}
}

type fakeSnapshotMachine struct {
	machineapi.MachineServiceClient
	chunks [][]byte
	end    error
}

func (f *fakeSnapshotMachine) EtcdSnapshot(context.Context, *machineapi.EtcdSnapshotRequest, ...grpc.CallOption) (grpc.ServerStreamingClient[common.Data], error) {
	return &fakeSnapshotStream{f: f}, nil
}

type fakeSnapshotStream struct {
	grpc.ClientStream
	f *fakeSnapshotMachine
}

func (s *fakeSnapshotStream) CloseSend() error { return nil }

func (s *fakeSnapshotStream) Recv() (*common.Data, error) {
	if len(s.f.chunks) == 0 {
		return nil, s.f.end
	}
	chunk := s.f.chunks[0]
	s.f.chunks = s.f.chunks[1:]
	return &common.Data{Bytes: chunk}, nil
}

func TestEtcdSnapshot(t *testing.T) {
	for name, tc := range map[string]struct {
		end     error
		wantErr string
	}{
		"complete stream":  {io.EOF, ""},
		"mid-stream error": {status.Error(codes.Unavailable, "etcd went away"), "etcd went away"},
	} {
		t.Run(name, func(t *testing.T) {
			c := &Client{client: &client.Client{MachineClient: &fakeSnapshotMachine{chunks: [][]byte{[]byte("ab"), []byte("cd")}, end: tc.end}}}
			r, err := c.EtcdSnapshot(context.Background(), "10.0.0.1")
			if err != nil {
				t.Fatal(err)
			}
			got, err := io.ReadAll(r)
			if tc.wantErr == "" {
				if err != nil || string(got) != "abcd" {
					t.Fatalf("got %q, %v", got, err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("err = %v, want it to contain %q", err, tc.wantErr)
			}
		})
	}
}
