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
	"testing"

	"go.uber.org/zap"
)

func TestPCIeSamplerGet(t *testing.T) {
	var nilSampler *pcieSampler
	if _, ok := nilSampler.get("GPU-x"); ok {
		t.Fatal("nil sampler must report no sample")
	}

	s := newPCIeSampler(zap.NewNop(), 0)
	if s.interval != DefaultPCIeSampleInterval {
		t.Fatalf("interval = %v, want default %v", s.interval, DefaultPCIeSampleInterval)
	}
	if _, ok := s.get(""); ok {
		t.Fatal("empty UUID must report no sample")
	}
	if _, ok := s.get("GPU-a"); ok {
		t.Fatal("unknown UUID must report no sample")
	}

	s.samples = map[string]pcieSample{"GPU-a": {txKBps: 10, rxKBps: 20}}
	got, ok := s.get("GPU-a")
	if !ok || got.txKBps != 10 || got.rxKBps != 20 {
		t.Fatalf("get(GPU-a) = %+v, %v; want {10 20}, true", got, ok)
	}
}

func TestPCIeSamplerCloseIdempotent(t *testing.T) {
	s := newPCIeSampler(zap.NewNop(), 0)
	close(s.done) // stand in for a sampling goroutine that has exited
	s.close()
	s.close()
}
