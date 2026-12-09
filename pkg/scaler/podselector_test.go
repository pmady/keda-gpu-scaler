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

package scaler

import (
	"context"
	"errors"
	"strings"
	"testing"

	"go.uber.org/zap"

	pb "github.com/pmady/keda-gpu-scaler/pkg/externalscaler"
	"github.com/pmady/keda-gpu-scaler/pkg/gpu"
)

type fakePodLister struct {
	names     map[string]map[string]bool // selector -> pod names
	err       error
	namespace string // last namespace asked for
}

func (f *fakePodLister) PodNames(_ context.Context, namespace, selector string) (map[string]bool, error) {
	f.namespace = namespace
	if f.err != nil {
		return nil, f.err
	}
	return f.names[selector], nil
}

// sharedNode is one node running two GPU workloads plus an idle GPU:
//   - GPU 0 at 90%: ml/vllm-0
//   - GPU 1 at 10%: ml/trainer-0
//   - GPU 2 at 70%: other/vllm-0 (same pod name, different namespace)
//   - GPU 3 at 0%: unassigned
func sharedNode() []gpu.Metrics {
	devices := gpu.NewMockDevices(4, 0)
	util := []uint32{90, 10, 70, 0}
	pods := [][]gpu.PodRef{
		{{Namespace: "ml", Pod: "vllm-0", Container: "server"}},
		{{Namespace: "ml", Pod: "trainer-0", Container: "train"}},
		{{Namespace: "other", Pod: "vllm-0", Container: "server"}},
		nil,
	}
	for i := range devices {
		devices[i].GPUUtilization = util[i]
		devices[i].Pods = pods[i]
		devices[i].PodsAttributed = true
	}
	return devices
}

func newPodScaler(devices []gpu.Metrics, lister PodLister) *GPUExternalScaler {
	s := NewGPUExternalScaler(gpu.NewMockCollector(devices), zap.NewNop())
	if lister != nil {
		s.SetPodLister(lister)
	}
	return s
}

func metricsFor(t *testing.T, s *GPUExternalScaler, namespace string, metadata map[string]string) (float64, error) {
	t.Helper()
	resp, err := s.GetMetrics(context.Background(), &pb.GetMetricsRequest{
		ScaledObjectRef: &pb.ScaledObjectRef{Name: "vllm", Namespace: namespace, ScalerMetadata: metadata},
	})
	if err != nil {
		return 0, err
	}
	return resp.GetMetricValues()[0].GetMetricValueFloat(), nil
}

func TestPodSelectorScalesOnOwnGPUsOnly(t *testing.T) {
	lister := &fakePodLister{names: map[string]map[string]bool{
		"app=vllm":    {"vllm-0": true},
		"app=trainer": {"trainer-0": true},
	}}
	s := newPodScaler(sharedNode(), lister)

	// Without podSelector the busiest GPU on the node wins.
	got, err := metricsFor(t, s, "ml", map[string]string{"cooldownSeconds": "0"})
	if err != nil || got != 90 {
		t.Fatalf("no podSelector: got %v, %v; want 90", got, err)
	}

	got, err = metricsFor(t, s, "ml", map[string]string{"podSelector": "app=trainer", "cooldownSeconds": "0"})
	if err != nil || got != 10 {
		t.Errorf("app=trainer: got %v, %v; want 10 (its own GPU, not the 90%% vLLM GPU)", got, err)
	}
	if lister.namespace != "ml" {
		t.Errorf("pods looked up in namespace %q, want the ScaledObject's namespace ml", lister.namespace)
	}

	// ml/vllm-0 holds GPU 0; other/vllm-0 on GPU 2 must not count.
	got, err = metricsFor(t, s, "ml", map[string]string{"podSelector": "app=vllm", "aggregation": "sum", "cooldownSeconds": "0"})
	if err != nil || got != 90 {
		t.Errorf("app=vllm in ml: got %v, %v; want 90 (same pod name in another namespace ignored)", got, err)
	}
}

func TestPodSelectorNoMatchingPodsIsZero(t *testing.T) {
	lister := &fakePodLister{names: map[string]map[string]bool{"app=vllm": {}}}
	s := newPodScaler(sharedNode(), lister)

	got, err := metricsFor(t, s, "ml", map[string]string{"podSelector": "app=vllm", "cooldownSeconds": "0"})
	if err != nil || got != 0 {
		t.Errorf("got %v, %v; want 0 when no selected pod holds a GPU", got, err)
	}

	active, err := s.IsActive(context.Background(), &pb.ScaledObjectRef{
		Namespace: "ml", ScalerMetadata: map[string]string{"podSelector": "app=vllm"},
	})
	if err != nil || active.GetResult() {
		t.Errorf("IsActive = %v, %v; want inactive", active.GetResult(), err)
	}
}

func TestPodSelectorRefusesToGuess(t *testing.T) {
	md := map[string]string{"podSelector": "app=vllm", "cooldownSeconds": "0"}
	lister := &fakePodLister{names: map[string]map[string]bool{"app=vllm": {"vllm-0": true}}}

	t.Run("pod lookups disabled", func(t *testing.T) {
		_, err := metricsFor(t, newPodScaler(sharedNode(), nil), "ml", md)
		if err == nil || !strings.Contains(err.Error(), "podAttribution") {
			t.Errorf("err = %v, want a hint to enable podAttribution", err)
		}
	})

	t.Run("a GPU without pod data", func(t *testing.T) {
		devices := sharedNode()
		devices[3].PodsAttributed = false
		_, err := metricsFor(t, newPodScaler(devices, lister), "ml", md)
		if err == nil || !strings.Contains(err.Error(), "1 of 4 GPUs") {
			t.Errorf("err = %v, want it to refuse with a count of unknown GPUs", err)
		}
	})

	t.Run("API server error", func(t *testing.T) {
		broken := &fakePodLister{err: errors.New("403 forbidden")}
		_, err := metricsFor(t, newPodScaler(sharedNode(), broken), "ml", md)
		if err == nil || !strings.Contains(err.Error(), "403") {
			t.Errorf("err = %v, want the API error passed through", err)
		}
	})
}

func TestParseMetadataPodSelector(t *testing.T) {
	tests := []struct {
		name     string
		metadata map[string]string
		wantErr  string
	}{
		{name: "valid", metadata: map[string]string{"podSelector": " app=vllm "}},
		{name: "empty", metadata: map[string]string{"podSelector": "  "}, wantErr: "empty"},
		{name: "with gpuIndex", metadata: map[string]string{"podSelector": "app=vllm", "gpuIndex": "0"}, wantErr: "gpuIndex"},
		{
			name:     "with a vLLM metric",
			metadata: map[string]string{"podSelector": "app=vllm", "metricType": "vllm_queue_depth", "vllmEndpoint": "http://vllm:8000/metrics"},
			wantErr:  "GPU metrics",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg, err := parseMetadata(tt.metadata)
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("parseMetadata: %v", err)
				}
				if cfg.podSelector != "app=vllm" {
					t.Errorf("podSelector = %q, want trimmed app=vllm", cfg.podSelector)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Errorf("err = %v, want it to mention %q", err, tt.wantErr)
			}
		})
	}

	if _, err := parseRef(&pb.ScaledObjectRef{ScalerMetadata: map[string]string{"podSelector": "app=vllm"}}); err == nil {
		t.Error("parseRef without a namespace: expected an error")
	}
}

// Two triggers on one ScaledObject that differ only by podSelector must not
// share cooldown state.
func TestCooldownKeyIncludesPodSelector(t *testing.T) {
	ref := &pb.ScaledObjectRef{Name: "so", Namespace: "ml"}
	a := newCooldownKey(ref, scalerConfig{podSelector: "app=a"})
	b := newCooldownKey(ref, scalerConfig{podSelector: "app=b"})
	if a == b {
		t.Error("cooldown keys for different podSelectors are equal")
	}
}
