/*
Copyright 2026 The keda-gpu-scaler Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package podresources

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"go.uber.org/zap"
	"google.golang.org/grpc"

	"github.com/pmady/keda-gpu-scaler/pkg/gpu"
	podresourcesv1 "github.com/pmady/keda-gpu-scaler/pkg/podresources/v1"
)

func physical(index, minor int, uuid string) gpu.Metrics {
	return gpu.Metrics{Index: index, UUID: uuid, MinorNumber: minor, GPUInstanceID: -1, ParentIndex: -1}
}

func mig(parentMinor, gi int, uuid string) gpu.Metrics {
	return gpu.Metrics{UUID: uuid, IsMIGInstance: true, MinorNumber: parentMinor, GPUInstanceID: gi}
}

func ref(ns, pod, c string) gpu.PodRef { return gpu.PodRef{Namespace: ns, Pod: pod, Container: c} }

func TestAttribute(t *testing.T) {
	tests := []struct {
		name    string
		devices []gpu.Metrics
		allocs  []Allocation
		want    [][]gpu.PodRef // per device
	}{
		{
			name:    "NVIDIA device plugin, whole GPUs by UUID",
			devices: []gpu.Metrics{physical(0, 0, "GPU-aaa"), physical(1, 1, "GPU-bbb")},
			allocs: []Allocation{
				{Namespace: "ml", Pod: "vllm-0", Container: "server", Resource: "nvidia.com/gpu", DeviceIDs: []string{"GPU-bbb"}},
			},
			want: [][]gpu.PodRef{nil, {ref("ml", "vllm-0", "server")}},
		},
		{
			name:    "NVIDIA time-slicing replicas map to one GPU",
			devices: []gpu.Metrics{physical(0, 0, "GPU-aaa")},
			allocs: []Allocation{
				{Namespace: "ml", Pod: "a", Container: "c", DeviceIDs: []string{"GPU-aaa::0"}},
				{Namespace: "ml", Pod: "b", Container: "c", DeviceIDs: []string{"GPU-aaa::3"}},
			},
			want: [][]gpu.PodRef{{ref("ml", "a", "c"), ref("ml", "b", "c")}},
		},
		{
			name:    "NVIDIA MIG instances by MIG UUID",
			devices: []gpu.Metrics{mig(0, 1, "MIG-111"), mig(0, 2, "MIG-222")},
			allocs: []Allocation{
				{Namespace: "ml", Pod: "small", Container: "c", Resource: "nvidia.com/mig-1g.10gb", DeviceIDs: []string{"MIG-222"}},
			},
			want: [][]gpu.PodRef{nil, {ref("ml", "small", "c")}},
		},
		{
			name: "GKE names GPUs by minor number, not index",
			// Index 0 has minor 3, so "nvidia3" is the first device.
			devices: []gpu.Metrics{physical(0, 3, "GPU-aaa"), physical(1, 0, "GPU-bbb")},
			allocs: []Allocation{
				{Namespace: "ml", Pod: "p", Container: "c", DeviceIDs: []string{"nvidia3"}},
			},
			want: [][]gpu.PodRef{{ref("ml", "p", "c")}, nil},
		},
		{
			name:    "GKE time-sharing",
			devices: []gpu.Metrics{physical(0, 0, "GPU-aaa")},
			allocs: []Allocation{
				{Namespace: "ml", Pod: "a", Container: "c", DeviceIDs: []string{"nvidia0/vgpu0"}},
				{Namespace: "ml", Pod: "b", Container: "c", DeviceIDs: []string{"nvidia0/vgpu1"}},
			},
			want: [][]gpu.PodRef{{ref("ml", "a", "c"), ref("ml", "b", "c")}},
		},
		{
			name:    "GKE MIG partition",
			devices: []gpu.Metrics{mig(2, 1, "MIG-111"), mig(2, 5, "MIG-555")},
			allocs: []Allocation{
				{Namespace: "ml", Pod: "p", Container: "c", DeviceIDs: []string{"nvidia2/gi5"}},
			},
			want: [][]gpu.PodRef{nil, {ref("ml", "p", "c")}},
		},
		{
			name:    "one container with two GPUs, listed once per GPU",
			devices: []gpu.Metrics{physical(0, 0, "GPU-aaa"), physical(1, 1, "GPU-bbb")},
			allocs: []Allocation{
				{Namespace: "ml", Pod: "p", Container: "c", DeviceIDs: []string{"GPU-aaa", "GPU-bbb", "GPU-aaa::1"}},
			},
			want: [][]gpu.PodRef{{ref("ml", "p", "c")}, {ref("ml", "p", "c")}},
		},
		{
			name: "duplicate keys are ignored instead of guessed",
			// Two devices claim minor 0, so "nvidia0" can't be trusted.
			devices: []gpu.Metrics{physical(0, 0, "GPU-aaa"), physical(1, 0, "GPU-bbb")},
			allocs: []Allocation{
				{Namespace: "ml", Pod: "p", Container: "c", DeviceIDs: []string{"nvidia0"}},
			},
			want: [][]gpu.PodRef{nil, nil},
		},
		{
			name:    "unknown device IDs are skipped",
			devices: []gpu.Metrics{physical(0, 0, "GPU-aaa")},
			allocs: []Allocation{
				{Namespace: "ml", Pod: "p", Container: "c", DeviceIDs: []string{"GPU-zzz"}},
			},
			want: [][]gpu.PodRef{nil},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			Attribute(tt.devices, tt.allocs)
			for i, d := range tt.devices {
				if !d.PodsAttributed {
					t.Errorf("device %d: PodsAttributed = false", i)
				}
				if !reflect.DeepEqual(d.Pods, tt.want[i]) {
					t.Errorf("device %d: Pods = %v, want %v", i, d.Pods, tt.want[i])
				}
			}
		})
	}
}

func TestNormalizeID(t *testing.T) {
	for in, want := range map[string]string{
		"GPU-aaa":             "GPU-aaa",
		"GPU-aaa::7":          "GPU-aaa",
		"MIG-111::0":          "MIG-111",
		"nvidia0":             "nvidia0",
		"nvidia0/vgpu12":      "nvidia0",
		"nvidia2/gi5":         "nvidia2/gi5",
		"nvidia2/vgpu0suffix": "nvidia2/vgpu0suffix",
	} {
		if got := normalizeID(in); got != want {
			t.Errorf("normalizeID(%q) = %q, want %q", in, got, want)
		}
	}
}

// fakeKubelet serves the PodResources API on a unix socket.
type fakeKubelet struct {
	podresourcesv1.UnimplementedPodResourcesListerServer
	resp *podresourcesv1.ListPodResourcesResponse
}

func (f *fakeKubelet) List(context.Context, *podresourcesv1.ListPodResourcesRequest) (*podresourcesv1.ListPodResourcesResponse, error) {
	return f.resp, nil
}

func startFakeKubelet(t *testing.T, resp *podresourcesv1.ListPodResourcesResponse) string {
	t.Helper()
	// Unix socket paths are limited to ~100 bytes, so avoid t.TempDir's long path.
	dir, err := os.MkdirTemp("", "podres")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	socket := filepath.Join(dir, "kubelet.sock")

	lis, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	srv := grpc.NewServer()
	podresourcesv1.RegisterPodResourcesListerServer(srv, &fakeKubelet{resp: resp})
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)
	return socket
}

func TestKubeletLister(t *testing.T) {
	socket := startFakeKubelet(t, &podresourcesv1.ListPodResourcesResponse{
		PodResources: []*podresourcesv1.PodResources{
			{
				Name: "vllm-0", Namespace: "ml",
				Containers: []*podresourcesv1.ContainerResources{
					{Name: "server", Devices: []*podresourcesv1.ContainerDevices{
						{ResourceName: "nvidia.com/gpu", DeviceIds: []string{"GPU-aaa"}},
						// Not a GPU, must be skipped.
						{ResourceName: "example.com/nic", DeviceIds: []string{"eth1"}},
					}},
					{Name: "sidecar"},
				},
			},
			{Name: "cpu-only", Namespace: "default"},
		},
	})

	l, err := NewKubeletLister(socket)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Close() }()

	got, err := l.List(context.Background())
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	want := []Allocation{{Namespace: "ml", Pod: "vllm-0", Container: "server", Resource: "nvidia.com/gpu", DeviceIDs: []string{"GPU-aaa"}}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("List = %+v, want %+v", got, want)
	}
}

type fakeLister struct {
	allocs []Allocation
	err    error
}

func (f *fakeLister) List(context.Context) ([]Allocation, error) { return f.allocs, f.err }

func TestCollector(t *testing.T) {
	devices := gpu.NewMockDevices(2, 50)
	lister := &fakeLister{allocs: []Allocation{
		{Namespace: "ml", Pod: "p", Container: "c", DeviceIDs: []string{devices[1].UUID}},
	}}
	c := Wrap(gpu.NewMockCollector(devices), lister, zap.NewNop())

	got, err := c.CollectAll()
	if err != nil {
		t.Fatal(err)
	}
	if !got[1].PodsAttributed || len(got[1].Pods) != 1 || got[1].Pods[0].Pod != "p" {
		t.Errorf("device 1 = %+v, want attributed to ml/p", got[1])
	}

	// A kubelet failure must not fail the collection, but must not look like
	// "no pods" either.
	lister.err = errors.New("socket gone")
	got, err = c.CollectAll()
	if err != nil {
		t.Fatalf("CollectAll with kubelet down: %v", err)
	}
	for i, d := range got {
		if d.PodsAttributed {
			t.Errorf("device %d: PodsAttributed = true while the kubelet is unreadable", i)
		}
	}
}

func TestKubeletListerMissingSocket(t *testing.T) {
	l, err := NewKubeletLister(filepath.Join(os.TempDir(), "does-not-exist.sock"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Close() }()
	ctx, cancel := context.WithTimeout(context.Background(), DefaultTimeout)
	defer cancel()
	if _, err := l.List(ctx); err == nil {
		t.Error("List on a missing socket: expected an error")
	}
}
