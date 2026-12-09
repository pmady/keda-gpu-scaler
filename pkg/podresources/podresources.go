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

// Package podresources tells which pod is using which GPU on this node. It
// reads the kubelet PodResources API, which reports the device IDs the device
// plugin handed to each container, and matches those IDs to the GPUs the
// collector sees.
package podresources

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"sync/atomic"
	"time"

	"go.uber.org/zap"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"

	"github.com/pmady/keda-gpu-scaler/pkg/gpu"
	podresourcesv1 "github.com/pmady/keda-gpu-scaler/pkg/podresources/v1"
)

// DefaultSocket is where the kubelet serves the PodResources API.
const DefaultSocket = "/var/lib/kubelet/pod-resources/kubelet.sock"

// DefaultTimeout bounds one List call to the kubelet.
const DefaultTimeout = 2 * time.Second

// gpuResourcePrefix covers nvidia.com/gpu, nvidia.com/gpu.shared and the
// nvidia.com/mig-<profile> resources of the MIG "mixed" strategy.
const gpuResourcePrefix = "nvidia.com/"

// Allocation is one container's set of devices for one resource.
type Allocation struct {
	Namespace string
	Pod       string
	Container string
	Resource  string
	DeviceIDs []string
}

// Lister returns the device allocations on this node.
type Lister interface {
	List(ctx context.Context) ([]Allocation, error)
}

// KubeletLister reads allocations from the kubelet PodResources socket.
type KubeletLister struct {
	conn   *grpc.ClientConn
	client podresourcesv1.PodResourcesListerClient
}

// NewKubeletLister connects to the kubelet socket. The connection is lazy, so
// a missing socket shows up as an error from List, not here.
func NewKubeletLister(socket string) (*KubeletLister, error) {
	conn, err := grpc.NewClient("unix://"+socket, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		return nil, fmt.Errorf("pod resources client for %s: %w", socket, err)
	}
	return &KubeletLister{conn: conn, client: podresourcesv1.NewPodResourcesListerClient(conn)}, nil
}

// List returns every container's GPU devices on this node.
func (l *KubeletLister) List(ctx context.Context) ([]Allocation, error) {
	resp, err := l.client.List(ctx, &podresourcesv1.ListPodResourcesRequest{})
	if err != nil {
		return nil, fmt.Errorf("list pod resources: %w", err)
	}
	var out []Allocation
	for _, pod := range resp.GetPodResources() {
		for _, c := range pod.GetContainers() {
			for _, d := range c.GetDevices() {
				if !strings.HasPrefix(d.GetResourceName(), gpuResourcePrefix) || len(d.GetDeviceIds()) == 0 {
					continue
				}
				out = append(out, Allocation{
					Namespace: pod.GetNamespace(),
					Pod:       pod.GetName(),
					Container: c.GetName(),
					Resource:  d.GetResourceName(),
					DeviceIDs: d.GetDeviceIds(),
				})
			}
		}
	}
	return out, nil
}

// Close closes the connection to the kubelet.
func (l *KubeletLister) Close() error { return l.conn.Close() }

// gkeSharedSuffix matches the "/vgpu<N>" GKE adds to time-shared GPUs.
var gkeSharedSuffix = regexp.MustCompile(`/vgpu[0-9]+$`)

// normalizeID strips the sharing suffixes device plugins add, so one physical
// device has one ID:
//   - NVIDIA k8s-device-plugin time-slicing and MPS: "<uuid>::<replica>"
//   - GKE time-sharing: "nvidia<minor>/vgpu<N>"
func normalizeID(id string) string {
	if i := strings.Index(id, "::"); i >= 0 {
		id = id[:i]
	}
	return gkeSharedSuffix.ReplaceAllString(id, "")
}

// deviceKeys returns the IDs a device plugin may use for m:
//   - NVIDIA k8s-device-plugin and GPU Operator: the GPU or MIG UUID
//   - GKE: "nvidia<minor>" for a GPU, "nvidia<minor>/gi<id>" for a MIG instance
func deviceKeys(m gpu.Metrics) []string {
	var keys []string
	if m.UUID != "" {
		keys = append(keys, m.UUID)
	}
	if m.MinorNumber >= 0 {
		if !m.IsMIGInstance {
			keys = append(keys, fmt.Sprintf("nvidia%d", m.MinorNumber))
		} else if m.GPUInstanceID >= 0 {
			keys = append(keys, fmt.Sprintf("nvidia%d/gi%d", m.MinorNumber, m.GPUInstanceID))
		}
	}
	return keys
}

// Attribute sets Pods and PodsAttributed on every device in metrics. A device
// with no matching allocation gets an empty Pods list, which with
// PodsAttributed set means nobody is using it.
func Attribute(metrics []gpu.Metrics, allocs []Allocation) {
	byKey := make(map[string]int, len(metrics)*2)
	ambiguous := make(map[string]bool)
	for i, m := range metrics {
		for _, k := range deviceKeys(m) {
			if j, seen := byKey[k]; seen && j != i {
				ambiguous[k] = true
				continue
			}
			byKey[k] = i
		}
	}
	for k := range ambiguous {
		delete(byKey, k)
	}

	for i := range metrics {
		metrics[i].Pods = nil
		metrics[i].PodsAttributed = true
	}
	for _, a := range allocs {
		ref := gpu.PodRef{Namespace: a.Namespace, Pod: a.Pod, Container: a.Container}
		for _, id := range a.DeviceIDs {
			i, ok := byKey[normalizeID(id)]
			if !ok {
				continue
			}
			if !containsRef(metrics[i].Pods, ref) {
				metrics[i].Pods = append(metrics[i].Pods, ref)
			}
		}
	}
}

func containsRef(refs []gpu.PodRef, r gpu.PodRef) bool {
	for _, x := range refs {
		if x == r {
			return true
		}
	}
	return false
}

// Collector wraps a MetricsCollector and fills in which pods use each GPU.
type Collector struct {
	inner   gpu.MetricsCollector
	lister  Lister
	timeout time.Duration
	logger  *zap.Logger
	failing atomic.Bool
}

var _ gpu.MetricsCollector = (*Collector)(nil)

// Wrap returns a collector that attributes inner's devices to pods.
func Wrap(inner gpu.MetricsCollector, lister Lister, logger *zap.Logger) *Collector {
	return &Collector{inner: inner, lister: lister, timeout: DefaultTimeout, logger: logger}
}

// CollectAll collects every device and attributes it. If the kubelet can't be
// read, the devices come back with PodsAttributed false so callers that need
// attribution can refuse to guess.
func (c *Collector) CollectAll() ([]gpu.Metrics, error) {
	inner, err := c.inner.CollectAll()
	if err != nil {
		return nil, err
	}
	// Work on a copy: some collectors return a slice they keep and reuse.
	all := make([]gpu.Metrics, len(inner))
	copy(all, inner)
	for i := range all {
		all[i].Pods = nil
		all[i].PodsAttributed = false
	}

	ctx, cancel := context.WithTimeout(context.Background(), c.timeout)
	defer cancel()
	allocs, err := c.lister.List(ctx)
	if err != nil {
		// Log once per failure streak, not on every poll.
		if !c.failing.Swap(true) {
			c.logger.Warn("Can't read GPU pod assignments from the kubelet; podSelector won't work until this recovers", zap.Error(err))
		}
		return all, nil
	}
	if c.failing.Swap(false) {
		c.logger.Info("Reading GPU pod assignments from the kubelet again")
	}
	Attribute(all, allocs)
	return all, nil
}

// CollectDevice passes through without attribution; podSelector always goes
// through CollectAll.
func (c *Collector) CollectDevice(index int) (gpu.Metrics, error) {
	return c.inner.CollectDevice(index)
}

// CollectByUUID passes through without attribution.
func (c *Collector) CollectByUUID(uuid string) (gpu.Metrics, error) {
	return c.inner.CollectByUUID(uuid)
}

// DeviceCount passes through.
func (c *Collector) DeviceCount() (int, error) { return c.inner.DeviceCount() }

// DriverVersion passes through.
func (c *Collector) DriverVersion() string { return c.inner.DriverVersion() }

// Close closes the inner collector and the kubelet connection.
func (c *Collector) Close() error {
	err := c.inner.Close()
	if cl, ok := c.lister.(interface{ Close() error }); ok {
		if cerr := cl.Close(); err == nil {
			err = cerr
		}
	}
	return err
}
