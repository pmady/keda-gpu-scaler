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

package gpu

// MetricsCollector is the interface for collecting GPU metrics.
// The real implementation uses NVML; tests can inject a mock.
type MetricsCollector interface {
	CollectAll() ([]Metrics, error)
	CollectDevice(index int) (Metrics, error)
	// CollectByUUID collects metrics for a device by UUID (standard or MIG).
	CollectByUUID(uuid string) (Metrics, error)
	DeviceCount() (int, error)
	DriverVersion() string
	Close() error
}

// PodRef identifies a container the kubelet assigned a GPU to.
type PodRef struct {
	Namespace string
	Pod       string
	Container string
}
