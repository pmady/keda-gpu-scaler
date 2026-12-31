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

import (
	"sync"
	"time"

	"github.com/NVIDIA/go-nvml/pkg/nvml"
	"go.uber.org/zap"
)

// DefaultPCIeSampleInterval is how often the background sampler refreshes PCIe
// throughput for every GPU.
//
// nvmlDeviceGetPcieThroughput blocks while the driver samples the bus (about
// 20 ms per direction), so reading TX and RX inline made every metrics request
// cost ~42 ms even when the caller only wanted utilization, which itself takes
// under a microsecond. Sampling in the background keeps that cost off the
// request path; PCIe values are at most one interval old.
const DefaultPCIeSampleInterval = 2 * time.Second

type pcieSample struct {
	txKBps, rxKBps uint32
}

// pcieSampler keeps the latest PCIe throughput per physical GPU, keyed by UUID.
type pcieSampler struct {
	logger   *zap.Logger
	interval time.Duration

	mu      sync.RWMutex
	samples map[string]pcieSample

	stop chan struct{}
	done chan struct{}
}

func newPCIeSampler(logger *zap.Logger, interval time.Duration) *pcieSampler {
	if interval <= 0 {
		interval = DefaultPCIeSampleInterval
	}
	return &pcieSampler{
		logger:   logger,
		interval: interval,
		samples:  map[string]pcieSample{},
		stop:     make(chan struct{}),
		done:     make(chan struct{}),
	}
}

// start takes one sample synchronously, so the first metrics request already
// has PCIe values, then keeps sampling until close is called.
func (s *pcieSampler) start() {
	s.sampleAll()
	go func() {
		defer close(s.done)
		t := time.NewTicker(s.interval)
		defer t.Stop()
		for {
			select {
			case <-s.stop:
				return
			case <-t.C:
				s.sampleAll()
			}
		}
	}()
}

func (s *pcieSampler) close() {
	select {
	case <-s.stop:
		return // already closed
	default:
	}
	close(s.stop)
	<-s.done
}

func (s *pcieSampler) sampleAll() {
	count, ret := nvml.DeviceGetCount()
	if ret != nvml.SUCCESS {
		s.logger.Debug("pcie sampler: device count failed", zap.String("nvml_error", nvml.ErrorString(ret)))
		return
	}
	next := make(map[string]pcieSample, count)
	for i := 0; i < count; i++ {
		device, ret := nvml.DeviceGetHandleByIndex(i)
		if ret != nvml.SUCCESS {
			continue
		}
		uuid, ret := device.GetUUID()
		if ret != nvml.SUCCESS {
			continue
		}
		var smp pcieSample
		if tx, ret := device.GetPcieThroughput(nvml.PCIE_UTIL_TX_BYTES); ret == nvml.SUCCESS {
			smp.txKBps = tx
		}
		if rx, ret := device.GetPcieThroughput(nvml.PCIE_UTIL_RX_BYTES); ret == nvml.SUCCESS {
			smp.rxKBps = rx
		}
		next[uuid] = smp
	}
	s.mu.Lock()
	s.samples = next
	s.mu.Unlock()
}

// get returns the latest sample for a physical GPU UUID.
func (s *pcieSampler) get(uuid string) (pcieSample, bool) {
	if s == nil || uuid == "" {
		return pcieSample{}, false
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	smp, ok := s.samples[uuid]
	return smp, ok
}

// fillPCIe copies the cached PCIe throughput for device into m.
func (c *Collector) fillPCIe(device nvml.Device, m *Metrics) {
	uuid, ret := device.GetUUID()
	if ret != nvml.SUCCESS {
		return
	}
	if smp, ok := c.pcie.get(uuid); ok {
		m.PCIeTxKBps = smp.txKBps
		m.PCIeRxKBps = smp.rxKBps
	}
}
