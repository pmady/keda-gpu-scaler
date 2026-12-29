//go:build nvmlbench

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

// Package nvmlbench measures NVML and gRPC latency on real NVIDIA hardware.
// It is build-tagged out of `go test ./...`; run it through
// bench/real-gpu/01-nvml.sh and 02-grpc.sh on a GPU machine.
package nvmlbench

import (
	"context"
	"encoding/csv"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/NVIDIA/go-nvml/pkg/nvml"
	"go.uber.org/zap"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"

	pb "github.com/pmady/keda-gpu-scaler/pkg/externalscaler"
	"github.com/pmady/keda-gpu-scaler/pkg/gpu"
)

type stats struct {
	name                      string
	n                         int
	p50, p90, p99, mean, maxV time.Duration
}

func summarize(name string, d []time.Duration) stats {
	sort.Slice(d, func(i, j int) bool { return d[i] < d[j] })
	var sum time.Duration
	for _, v := range d {
		sum += v
	}
	pct := func(p float64) time.Duration {
		i := int(math.Ceil(p/100*float64(len(d)))) - 1
		if i < 0 {
			i = 0
		}
		return d[i]
	}
	return stats{name, len(d), pct(50), pct(90), pct(99), sum / time.Duration(len(d)), d[len(d)-1]}
}

func envInt(key string, def int) int {
	if v, err := strconv.Atoi(os.Getenv(key)); err == nil && v > 0 {
		return v
	}
	return def
}

func us(d time.Duration) string { return strconv.FormatFloat(float64(d)/1e3, 'f', 2, 64) }

func writeCSV(t *testing.T, file string, rows []stats) {
	t.Helper()
	dir := os.Getenv("BENCH_OUT")
	if dir == "" {
		dir = "."
	}
	f, err := os.Create(filepath.Join(dir, file))
	if err != nil {
		t.Fatalf("create %s: %v", file, err)
	}
	defer f.Close()
	w := csv.NewWriter(f)
	_ = w.Write([]string{"operation", "samples", "p50_us", "p90_us", "p99_us", "mean_us", "max_us"})
	for _, r := range rows {
		_ = w.Write([]string{r.name, strconv.Itoa(r.n), us(r.p50), us(r.p90), us(r.p99), us(r.mean), us(r.maxV)})
		t.Logf("%-40s n=%d p50=%sus p90=%sus p99=%sus mean=%sus max=%sus",
			r.name, r.n, us(r.p50), us(r.p90), us(r.p99), us(r.mean), us(r.maxV))
	}
	w.Flush()
	if err := w.Error(); err != nil {
		t.Fatalf("write %s: %v", file, err)
	}
}

// measure runs fn warmup+n times and returns the timed durations. Calls that
// return an error are counted as failures and abort the operation, so a
// NOT_SUPPORTED call on this GPU shows up in the log instead of as fake speed.
func measure(t *testing.T, name string, n int, fn func() error) (stats, bool) {
	t.Helper()
	warmup := n / 50
	if warmup < 10 {
		warmup = 10
	}
	for i := 0; i < warmup; i++ {
		if err := fn(); err != nil {
			t.Logf("SKIP %s: %v", name, err)
			return stats{}, false
		}
	}
	d := make([]time.Duration, 0, n)
	for i := 0; i < n; i++ {
		start := time.Now()
		if err := fn(); err != nil {
			t.Fatalf("%s failed on iteration %d: %v", name, i, err)
		}
		d = append(d, time.Since(start))
	}
	return summarize(name, d), true
}

func ret(r nvml.Return) error {
	if r != nvml.SUCCESS {
		return fmt.Errorf("%s", nvml.ErrorString(r))
	}
	return nil
}

// TestNVMLLatency times every NVML call the scaler makes per device, then the
// scaler's own Collector paths, on GPU 0.
func TestNVMLLatency(t *testing.T) {
	n := envInt("BENCH_ITERATIONS", 5000)
	if r := nvml.Init(); r != nvml.SUCCESS {
		t.Fatalf("NVML init: %s", nvml.ErrorString(r))
	}
	defer nvml.Shutdown()
	dev, r := nvml.DeviceGetHandleByIndex(0)
	if r != nvml.SUCCESS {
		t.Fatalf("device 0: %s", nvml.ErrorString(r))
	}

	ops := []struct {
		name string
		fn   func() error
	}{
		{"nvmlDeviceGetHandleByIndex", func() error { _, r := nvml.DeviceGetHandleByIndex(0); return ret(r) }},
		{"nvmlDeviceGetUtilizationRates", func() error { _, r := dev.GetUtilizationRates(); return ret(r) }},
		{"nvmlDeviceGetMemoryInfo", func() error { _, r := dev.GetMemoryInfo(); return ret(r) }},
		{"nvmlDeviceGetTemperature", func() error { _, r := dev.GetTemperature(nvml.TEMPERATURE_GPU); return ret(r) }},
		{"nvmlDeviceGetPowerUsage", func() error { _, r := dev.GetPowerUsage(); return ret(r) }},
		{"nvmlDeviceGetPowerManagementLimit", func() error { _, r := dev.GetPowerManagementLimit(); return ret(r) }},
		// NVML documents PCIe throughput as sampled over a 20 ms window, so
		// this call is expected to dominate a full device read.
		{"nvmlDeviceGetPcieThroughput(TX)", func() error { _, r := dev.GetPcieThroughput(nvml.PCIE_UTIL_TX_BYTES); return ret(r) }},
		{"nvmlDeviceGetNvLinkUtilizationCounter(link0)", func() error {
			_, _, r := nvml.DeviceGetNvLinkUtilizationCounter(dev, 0, 0)
			return ret(r)
		}},
	}

	var rows []stats
	for _, op := range ops {
		iters := n
		if op.name == "nvmlDeviceGetPcieThroughput(TX)" {
			iters = envInt("BENCH_SLOW_ITERATIONS", 300)
		}
		if s, ok := measure(t, op.name, iters, op.fn); ok {
			rows = append(rows, s)
		}
	}

	col, err := gpu.NewCollector(zap.NewNop())
	if err != nil {
		t.Fatalf("collector: %v", err)
	}
	defer col.Close()
	slow := envInt("BENCH_SLOW_ITERATIONS", 300)
	if s, ok := measure(t, "Collector.CollectDevice(0)", slow, func() error { _, err := col.CollectDevice(0); return err }); ok {
		rows = append(rows, s)
	}
	if s, ok := measure(t, "Collector.CollectAll()", slow, func() error { _, err := col.CollectAll(); return err }); ok {
		rows = append(rows, s)
	}
	writeCSV(t, "nvml_latency.csv", rows)
}

// TestGRPCLatency calls GetMetrics on a running scaler (BENCH_GRPC_ADDR,
// default 127.0.0.1:6000) the way KEDA does, sequentially and with
// BENCH_CONCURRENCY parallel callers. Each call does a live NVML read.
func TestGRPCLatency(t *testing.T) {
	addr := os.Getenv("BENCH_GRPC_ADDR")
	if addr == "" {
		addr = "127.0.0.1:6000"
	}
	conn, err := grpc.NewClient(addr, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatalf("dial %s: %v", addr, err)
	}
	defer conn.Close()
	client := pb.NewExternalScalerClient(conn)
	ctx := context.Background()

	var rows []stats
	for _, metricType := range []string{"gpu_utilization", "memory_used_percent"} {
		ref := &pb.ScaledObjectRef{
			Name: "bench", Namespace: "bench",
			ScalerMetadata: map[string]string{"metricType": metricType, "targetValue": "50"},
		}
		spec, err := client.GetMetricSpec(ctx, ref)
		if err != nil {
			t.Fatalf("GetMetricSpec: %v", err)
		}
		req := &pb.GetMetricsRequest{ScaledObjectRef: ref, MetricName: spec.MetricSpecs[0].MetricName}
		call := func() error { _, err := client.GetMetrics(ctx, req); return err }

		n := envInt("BENCH_GRPC_ITERATIONS", 1000)
		if s, ok := measure(t, "GetMetrics("+metricType+") sequential", n, call); ok {
			rows = append(rows, s)
		}

		c := envInt("BENCH_CONCURRENCY", 8)
		per := n / c
		var mu sync.Mutex
		var wg sync.WaitGroup
		all := make([]time.Duration, 0, per*c)
		for w := 0; w < c; w++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				local := make([]time.Duration, 0, per)
				for i := 0; i < per; i++ {
					start := time.Now()
					if err := call(); err != nil {
						t.Errorf("GetMetrics: %v", err)
						return
					}
					local = append(local, time.Since(start))
				}
				mu.Lock()
				all = append(all, local...)
				mu.Unlock()
			}()
		}
		wg.Wait()
		if len(all) > 0 {
			rows = append(rows, summarize(fmt.Sprintf("GetMetrics(%s) %d concurrent", metricType, c), all))
		}
	}
	writeCSV(t, "grpc_latency.csv", rows)
}
