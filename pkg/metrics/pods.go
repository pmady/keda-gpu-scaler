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
	"strconv"
	"sync"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/pmady/keda-gpu-scaler/pkg/gpu"
)

var podLabels = []string{"namespace", "pod", "container", "gpu_index", "gpu_uuid"}

var (
	podGPUUtilizationDesc = prometheus.NewDesc(
		prometheus.BuildFQName(namespace, "", "pod_gpu_utilization_percent"),
		"GPU compute utilization of a GPU assigned to this pod. A GPU shared by several pods reports the whole GPU's value for each.",
		podLabels, nil)
	podGPUMemoryUsedDesc = prometheus.NewDesc(
		prometheus.BuildFQName(namespace, "", "pod_gpu_memory_used_bytes"),
		"GPU memory in use on a GPU assigned to this pod. A GPU shared by several pods reports the whole GPU's value for each.",
		podLabels, nil)
)

// PodGPU exports per-pod GPU readings from the latest full collection. The
// namespace and pod labels are what prometheus-adapter uses to map a metric
// to a pod, so a plain HorizontalPodAutoscaler can scale on these without
// KEDA. Series for pods that are gone disappear on the next collection.
var PodGPU = &podGPUCollector{}

type podSample struct {
	labels      []string
	utilization float64
	memoryUsed  float64
}

type podGPUCollector struct {
	mu      sync.Mutex
	samples []podSample
}

var _ prometheus.Collector = (*podGPUCollector)(nil)

func (c *podGPUCollector) Describe(ch chan<- *prometheus.Desc) {
	ch <- podGPUUtilizationDesc
	ch <- podGPUMemoryUsedDesc
}

func (c *podGPUCollector) Collect(ch chan<- prometheus.Metric) {
	c.mu.Lock()
	samples := c.samples
	c.mu.Unlock()
	for _, s := range samples {
		ch <- prometheus.MustNewConstMetric(podGPUUtilizationDesc, prometheus.GaugeValue, s.utilization, s.labels...)
		ch <- prometheus.MustNewConstMetric(podGPUMemoryUsedDesc, prometheus.GaugeValue, s.memoryUsed, s.labels...)
	}
}

// update replaces the samples with the pod assignments in all. Devices
// without pod data are skipped, so with attribution off nothing is exported.
func (c *podGPUCollector) update(all []gpu.Metrics) {
	var samples []podSample
	for _, m := range all {
		if !m.PodsAttributed {
			continue
		}
		for _, p := range m.Pods {
			samples = append(samples, podSample{
				labels:      []string{p.Namespace, p.Pod, p.Container, strconv.Itoa(m.Index), m.UUID},
				utilization: float64(m.GPUUtilization),
				memoryUsed:  float64(m.MemoryUsedMiB) * 1024 * 1024,
			})
		}
	}
	c.mu.Lock()
	c.samples = samples
	c.mu.Unlock()
}
