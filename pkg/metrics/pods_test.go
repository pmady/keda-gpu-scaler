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

package metrics

import (
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/pmady/keda-gpu-scaler/pkg/gpu"
)

func attributedDevices() []gpu.Metrics {
	devices := make([]gpu.Metrics, len(testDevices))
	copy(devices, testDevices)
	devices[0].PodsAttributed = true
	devices[0].Pods = []gpu.PodRef{
		{Namespace: "ml", Pod: "vllm-0", Container: "server"},
		{Namespace: "ml", Pod: "vllm-1", Container: "server"}, // time-shared GPU
	}
	devices[1].PodsAttributed = true // idle GPU, no series
	return devices
}

func TestPodGPUMetrics(t *testing.T) {
	reg := prometheus.NewRegistry()
	Register(reg)

	ic := Wrap(gpu.NewMockCollector(attributedDevices()))
	if _, err := ic.CollectAll(); err != nil {
		t.Fatal(err)
	}

	want := `
# HELP keda_gpu_scaler_pod_gpu_utilization_percent GPU compute utilization of a GPU assigned to this pod. A GPU shared by several pods reports the whole GPU's value for each.
# TYPE keda_gpu_scaler_pod_gpu_utilization_percent gauge
keda_gpu_scaler_pod_gpu_utilization_percent{container="server",gpu_index="0",gpu_uuid="GPU-aaaa-1111",namespace="ml",pod="vllm-0"} 85
keda_gpu_scaler_pod_gpu_utilization_percent{container="server",gpu_index="0",gpu_uuid="GPU-aaaa-1111",namespace="ml",pod="vllm-1"} 85
`
	if err := testutil.GatherAndCompare(reg, strings.NewReader(want), "keda_gpu_scaler_pod_gpu_utilization_percent"); err != nil {
		t.Error(err)
	}
	if n := testutil.CollectAndCount(PodGPU, "keda_gpu_scaler_pod_gpu_memory_used_bytes"); n != 2 {
		t.Errorf("memory series = %d, want 2", n)
	}

	// The pods go away: their series must go with them.
	if _, err := Wrap(gpu.NewMockCollector(testDevices)).CollectAll(); err != nil {
		t.Fatal(err)
	}
	if n := testutil.CollectAndCount(PodGPU); n != 0 {
		t.Errorf("series after pods left = %d, want 0", n)
	}
}
