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
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/siderolabs/talos/pkg/machinery/api/common"
	machineapi "github.com/siderolabs/talos/pkg/machinery/api/machine"
	"github.com/siderolabs/talos/pkg/machinery/client"
	"github.com/siderolabs/talos/pkg/machinery/config/configpatcher"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
)

// fakeNode serves one fake Talos API service on a unix socket and returns a Client connected to it.
func fakeNode(t *testing.T, desc *grpc.ServiceDesc, service any) *Client {
	t.Helper()
	// Not t.TempDir: its path can exceed the unix socket length limit.
	dir, err := os.MkdirTemp("", "talos")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	socket := filepath.Join(dir, "apid.sock")
	lis, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	srv := grpc.NewServer()
	srv.RegisterService(desc, service)
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)

	tc, err := client.New(context.Background(), client.WithUnixSocket(socket),
		client.WithGRPCDialOptions(grpc.WithTransportCredentials(insecure.NewCredentials())))
	if err != nil {
		t.Fatal(err)
	}
	c := &Client{client: tc}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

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

// fakeImages streams progress messages, then ends with end (nil for success). With stall it
// blocks after the progress messages until the call is cancelled.
type fakeImages struct {
	machineapi.UnimplementedImageServiceServer
	progress int
	stall    bool
	end      error
}

func (f *fakeImages) Pull(_ *machineapi.ImageServicePullRequest, stream grpc.ServerStreamingServer[machineapi.ImageServicePullResponse]) error {
	for range f.progress {
		time.Sleep(50 * time.Millisecond)
		if err := stream.Send(&machineapi.ImageServicePullResponse{}); err != nil {
			return err
		}
	}
	if f.stall {
		<-stream.Context().Done()
		return stream.Context().Err()
	}
	return f.end
}

func TestPullImage(t *testing.T) {
	tests := []struct {
		name    string
		images  *fakeImages
		wantErr string
		target  error
	}{
		// Progress arrives more often than the stall window, so a long pull keeps going.
		{"progressing pull completes", &fakeImages{progress: 10}, "", nil},
		{"no progress aborts", &fakeImages{progress: 2, stall: true}, "no pull progress for 250ms", nil},
		{"old Talos", &fakeImages{end: status.Error(codes.Unimplemented, "unknown service")}, "", ErrImageAPIUnsupported},
		{"registry error", &fakeImages{end: status.Error(codes.NotFound, "manifest unknown")}, "manifest unknown", nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := fakeNode(t, &machineapi.ImageService_ServiceDesc, tt.images)
			err := c.PullImage(context.Background(), "10.0.0.1", "factory.talos.dev/metal-installer/abc:v1.13.0", 250*time.Millisecond)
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
	machineapi.UnimplementedMachineServiceServer
	err error
	req *machineapi.ApplyConfigurationRequest
}

func (f *fakeMachine) ApplyConfiguration(_ context.Context, req *machineapi.ApplyConfigurationRequest) (*machineapi.ApplyConfigurationResponse, error) {
	f.req = req
	return &machineapi.ApplyConfigurationResponse{}, f.err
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
			c := fakeNode(t, &machineapi.MachineService_ServiceDesc, f)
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
	machineapi.UnimplementedMachineServiceServer
	chunks [][]byte
	end    error
}

func (f *fakeSnapshotMachine) EtcdSnapshot(_ *machineapi.EtcdSnapshotRequest, stream grpc.ServerStreamingServer[common.Data]) error {
	for _, chunk := range f.chunks {
		if err := stream.Send(&common.Data{Bytes: chunk}); err != nil {
			return err
		}
	}
	return f.end
}

func TestEtcdSnapshot(t *testing.T) {
	for name, tc := range map[string]struct {
		end     error
		wantErr string
	}{
		"complete stream":  {nil, ""},
		"mid-stream error": {status.Error(codes.Unavailable, "etcd went away"), "etcd went away"},
	} {
		t.Run(name, func(t *testing.T) {
			c := fakeNode(t, &machineapi.MachineService_ServiceDesc, &fakeSnapshotMachine{chunks: [][]byte{[]byte("ab"), []byte("cd")}, end: tc.end})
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
