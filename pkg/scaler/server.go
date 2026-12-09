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
	"fmt"
	"math"
	"net"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"go.uber.org/zap"

	pb "github.com/pmady/keda-gpu-scaler/pkg/externalscaler"
	"github.com/pmady/keda-gpu-scaler/pkg/gpu"
	"github.com/pmady/keda-gpu-scaler/pkg/profiles"
	"github.com/pmady/keda-gpu-scaler/pkg/triton"
	"github.com/pmady/keda-gpu-scaler/pkg/vllm"
)

// GPUExternalScaler implements the KEDA ExternalScaler gRPC interface.
type GPUExternalScaler struct {
	pb.UnimplementedExternalScalerServer
	collector     gpu.MetricsCollector
	vllmClients   map[string]*vllm.Client   // keyed by endpoint URL
	tritonClients map[string]*triton.Client // keyed by endpoint URL
	logger        *zap.Logger

	podLister PodLister // nil unless pod attribution is enabled

	mu        sync.Mutex                     // guards cooldowns
	cooldowns map[cooldownKey]*cooldownState // keyed by ScaledObject + metric config
	now       func() time.Time               // for testing; defaults to time.Now
}

// PodLister resolves a label selector to pod names; see pkg/kube.
type PodLister interface {
	PodNames(ctx context.Context, namespace, selector string) (map[string]bool, error)
}

// SetPodLister turns on the podSelector metadata key.
func (s *GPUExternalScaler) SetPodLister(l PodLister) { s.podLister = l }

// NewGPUExternalScaler creates a new GPU external scaler server.
func NewGPUExternalScaler(collector gpu.MetricsCollector, logger *zap.Logger) *GPUExternalScaler {
	return &GPUExternalScaler{
		collector:     collector,
		vllmClients:   make(map[string]*vllm.Client),
		tritonClients: make(map[string]*triton.Client),
		logger:        logger,
		cooldowns:     make(map[cooldownKey]*cooldownState),
		now:           time.Now,
	}
}

func (s *GPUExternalScaler) IsActive(ctx context.Context, ref *pb.ScaledObjectRef) (*pb.IsActiveResponse, error) {
	cfg, err := parseRef(ref)
	if err != nil {
		return nil, fmt.Errorf("failed to parse scaler metadata: %w", err)
	}

	value, err := s.getMetricValue(cfg)
	if err != nil {
		return nil, fmt.Errorf("failed to get metric value: %w", err)
	}

	active := value > cfg.activationThreshold
	return &pb.IsActiveResponse{Result: active}, nil
}

func (s *GPUExternalScaler) StreamIsActive(ref *pb.ScaledObjectRef, stream pb.ExternalScaler_StreamIsActiveServer) error {
	cfg, err := parseRef(ref)
	if err != nil {
		return fmt.Errorf("failed to parse scaler metadata: %w", err)
	}

	ticker := time.NewTicker(time.Duration(cfg.pollIntervalSeconds) * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-stream.Context().Done():
			return nil
		case <-ticker.C:
			value, err := s.getMetricValue(cfg)
			if err != nil {
				s.logger.Warn("failed to get metric value during stream", zap.Error(err))
				continue
			}

			active := value > cfg.activationThreshold
			if err := stream.Send(&pb.IsActiveResponse{Result: active}); err != nil {
				return err
			}
		}
	}
}

func (s *GPUExternalScaler) GetMetricSpec(ctx context.Context, ref *pb.ScaledObjectRef) (*pb.GetMetricSpecResponse, error) {
	cfg, err := parseRef(ref)
	if err != nil {
		return nil, fmt.Errorf("failed to parse scaler metadata: %w", err)
	}

	return &pb.GetMetricSpecResponse{
		MetricSpecs: []*pb.MetricSpec{
			{
				MetricName:      cfg.metricName,
				TargetSizeFloat: cfg.targetValue,
			},
		},
	}, nil
}

func (s *GPUExternalScaler) GetMetrics(ctx context.Context, req *pb.GetMetricsRequest) (*pb.GetMetricsResponse, error) {
	cfg, err := parseRef(req.ScaledObjectRef)
	if err != nil {
		return nil, fmt.Errorf("failed to parse scaler metadata: %w", err)
	}

	value, err := s.getMetricValue(cfg)
	if err != nil {
		return nil, fmt.Errorf("failed to get metric value: %w", err)
	}

	key := newCooldownKey(req.ScaledObjectRef, cfg)
	value = s.applyCooldown(key, value, time.Duration(cfg.cooldownSeconds)*time.Second)

	return &pb.GetMetricsResponse{
		MetricValues: []*pb.MetricValue{
			{
				MetricName:       cfg.metricName,
				MetricValueFloat: value,
			},
		},
	}, nil
}

// cooldownKey identifies one metric series. A ScaledObject may declare several
// external triggers, each calling GetMetrics with the same Name/Namespace but
// its own metadata, so the key has to include every config field that affects
// the computed value — otherwise unrelated triggers (potentially in different
// units) would share and corrupt a single baseline.
type cooldownKey struct {
	namespace      string
	name           string
	metricName     string
	metricType     profiles.MetricType
	aggregation    string
	gpuIndex       int
	vllmEndpoint   string
	tritonEndpoint string
	podSelector    string
}

func newCooldownKey(ref *pb.ScaledObjectRef, cfg scalerConfig) cooldownKey {
	return cooldownKey{
		namespace:      ref.Namespace,
		name:           ref.Name,
		metricName:     cfg.metricName,
		metricType:     cfg.metricType,
		aggregation:    cfg.aggregation,
		gpuIndex:       cfg.gpuIndex,
		vllmEndpoint:   cfg.vllmEndpoint,
		tritonEndpoint: cfg.tritonEndpoint,
		podSelector:    cfg.podSelector,
	}
}

// String renders the key for logs. metricName defaults to "keda_gpu_metric" for
// every trigger, so the rest of the config is what distinguishes two triggers on
// the same ScaledObject.
func (k cooldownKey) String() string {
	return fmt.Sprintf("%s/%s[%s %s %s gpu=%d pods=%s vllm=%s triton=%s]",
		k.namespace, k.name, k.metricName, k.metricType, k.aggregation,
		k.gpuIndex, k.podSelector, k.vllmEndpoint, k.tritonEndpoint)
}

// cooldownState tracks the most recently reported value for one metric series,
// plus when we last let a scale-down through.
type cooldownState struct {
	lastValue       float64
	lastScaleDownAt time.Time
}

type scalerConfig struct {
	metricName          string
	metricType          profiles.MetricType
	targetValue         float64
	activationThreshold float64
	gpuIndex            int // -1 means aggregate all GPUs
	aggregation         string
	pollIntervalSeconds int
	cooldownSeconds     int    // suppress repeated scale-downs for this many seconds
	vllmEndpoint        string // e.g. "http://vllm-svc:8000/metrics"
	tritonEndpoint      string // e.g. "http://triton-svc:8002/metrics"
	// podSelector limits the GPUs to those used by pods matching this label
	// selector in the ScaledObject's namespace.
	podSelector string
	namespace   string // the ScaledObject's namespace
}

// parseRef parses a ScaledObject's metadata and records its namespace, which
// podSelector is scoped to.
func parseRef(ref *pb.ScaledObjectRef) (scalerConfig, error) {
	cfg, err := parseMetadata(ref.GetScalerMetadata())
	if err != nil {
		return cfg, err
	}
	cfg.namespace = ref.GetNamespace()
	if cfg.podSelector != "" && cfg.namespace == "" {
		return cfg, fmt.Errorf("podSelector needs the ScaledObject's namespace, and KEDA sent none")
	}
	return cfg, nil
}

func parseMetadata(metadata map[string]string) (scalerConfig, error) {
	cfg := scalerConfig{
		metricName:          "keda_gpu_metric",
		metricType:          profiles.MetricGPUUtilization,
		targetValue:         80,
		activationThreshold: 0,
		gpuIndex:            -1,
		aggregation:         "max",
		cooldownSeconds:     60,
		pollIntervalSeconds: 10,
	}

	if profileName, ok := metadata["profile"]; ok {
		profile, found := profiles.Get(profileName)
		if !found {
			return cfg, fmt.Errorf("unknown profile: %s (available: %v)", profileName, profiles.List())
		}
		cfg.metricName = profile.MetricName
		cfg.metricType = profile.MetricType
		cfg.targetValue = profile.TargetValue
		cfg.activationThreshold = profile.ActivationValue
	}

	if v, ok := metadata["metricName"]; ok {
		cfg.metricName = v
	}
	if v, ok := metadata["metricType"]; ok {
		mt := profiles.MetricType(v)
		if !profiles.ValidMetricType(mt) {
			return cfg, fmt.Errorf("invalid metricType %q: must be one of %v", v, profiles.AllMetricTypes())
		}
		cfg.metricType = mt
	}
	if v, ok := metadata["targetValue"]; ok {
		f, err := strconv.ParseFloat(v, 64)
		if err != nil {
			return cfg, fmt.Errorf("invalid targetValue %q: %w", v, err)
		}
		cfg.targetValue = f
	}
	if v, ok := metadata["targetGpuUtilization"]; ok {
		f, err := strconv.ParseFloat(v, 64)
		if err != nil {
			return cfg, fmt.Errorf("invalid targetGpuUtilization %q: %w", v, err)
		}
		cfg.targetValue = f
		cfg.metricType = profiles.MetricGPUUtilization
	}
	if v, ok := metadata["targetMemoryUtilization"]; ok {
		f, err := strconv.ParseFloat(v, 64)
		if err != nil {
			return cfg, fmt.Errorf("invalid targetMemoryUtilization %q: %w", v, err)
		}
		cfg.targetValue = f
		cfg.metricType = profiles.MetricMemoryUsedPercent
	}
	if v, ok := metadata["activationThreshold"]; ok {
		f, err := strconv.ParseFloat(v, 64)
		if err != nil {
			return cfg, fmt.Errorf("invalid activationThreshold %q: %w", v, err)
		}
		cfg.activationThreshold = f
	}
	if v, ok := metadata["gpuIndex"]; ok {
		i, err := strconv.Atoi(v)
		if err != nil {
			return cfg, fmt.Errorf("invalid gpuIndex %q: %w", v, err)
		}
		if i < -1 {
			return cfg, fmt.Errorf("invalid gpuIndex %d: it must be -1 (all GPUs) or >= 0", i)
		}
		cfg.gpuIndex = i
	}
	if v, ok := metadata["aggregation"]; ok {
		switch v {
		case "max", "min", "avg", "sum", "p95", "p99":
			cfg.aggregation = v
		default:
			return cfg, fmt.Errorf("invalid aggregation %q: must be max, min, avg, sum, p95, or p99", v)
		}
	}
	if v, ok := metadata["cooldownSeconds"]; ok {
		i, err := strconv.Atoi(v)
		if err != nil {
			return cfg, fmt.Errorf("invalid cooldownSeconds %q: %w", v, err)
		}
		if i < 0 {
			return cfg, fmt.Errorf("invalid cooldownSeconds %d: it must be >= 0", i)
		}
		cfg.cooldownSeconds = i
	}
	if v, ok := metadata["pollIntervalSeconds"]; ok {
		i, err := strconv.Atoi(v)
		if err != nil {
			return cfg, fmt.Errorf("invalid pollIntervalSeconds %q: %w", v, err)
		}
		cfg.pollIntervalSeconds = i
	}
	if v, ok := metadata["vllmEndpoint"]; ok {
		cfg.vllmEndpoint = v
	}
	if v, ok := metadata["tritonEndpoint"]; ok {
		cfg.tritonEndpoint = v
	}
	if v, ok := metadata["podSelector"]; ok {
		cfg.podSelector = strings.TrimSpace(v)
		if cfg.podSelector == "" {
			return cfg, fmt.Errorf("podSelector is empty: set a label selector such as app=vllm, or remove the key")
		}
	}

	// vLLM metrics require the endpoint to be set.
	if profiles.IsVLLMMetric(cfg.metricType) && cfg.vllmEndpoint == "" {
		return cfg, fmt.Errorf("metricType %q requires vllmEndpoint to be set", cfg.metricType)
	}
	// Triton engine metrics require the endpoint to be set.
	if profiles.IsTritonMetric(cfg.metricType) && cfg.tritonEndpoint == "" {
		return cfg, fmt.Errorf("metricType %q requires tritonEndpoint to be set", cfg.metricType)
	}

	if cfg.podSelector != "" {
		if cfg.gpuIndex >= 0 {
			return cfg, fmt.Errorf("podSelector and gpuIndex can't be used together: podSelector already picks the GPUs")
		}
		if profiles.IsVLLMMetric(cfg.metricType) || profiles.IsTritonMetric(cfg.metricType) {
			return cfg, fmt.Errorf("podSelector applies to GPU metrics, not to metricType %q", cfg.metricType)
		}
	}

	if cfg.vllmEndpoint != "" {
		if err := validateVLLMEndpoint(cfg.vllmEndpoint); err != nil {
			return cfg, fmt.Errorf("invalid vllmEndpoint: %w", err)
		}
	}
	if cfg.tritonEndpoint != "" {
		if err := validateVLLMEndpoint(cfg.tritonEndpoint); err != nil {
			return cfg, fmt.Errorf("invalid tritonEndpoint: %w", err)
		}
	}

	return cfg, nil
}

// applyCooldown returns the value that should be reported to KEDA for this
// metric series. A rising value is always reported immediately. A falling
// value is reported only if no scale-down has been reported within the last
// cooldown window; otherwise the previous, higher value is repeated so the
// HPA sees no reason to shrink.
func (s *GPUExternalScaler) applyCooldown(key cooldownKey, value float64, cooldown time.Duration) float64 {
	if cooldown <= 0 {
		return value
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	st, ok := s.cooldowns[key]
	if !ok {
		// metric series has never been seen before, so no cooldown is active yet
		s.cooldowns[key] = &cooldownState{lastValue: value}
		return value
	}

	if value >= st.lastValue {
		// Metric is rising: report immediately and raise the baseline
		st.lastValue = value
		return value
	}

	now := s.now()
	if !st.lastScaleDownAt.IsZero() && now.Sub(st.lastScaleDownAt) < cooldown {
		s.logger.Info("cooldown active, suppressing scale-down",
			zap.Stringer("metric_series", key),
			zap.Float64("reported_value", st.lastValue),
			zap.Float64("current_value", value),
			zap.Duration("remaining", cooldown-now.Sub(st.lastScaleDownAt)),
		)
		return st.lastValue
	}

	// Cooldown has expired, so allow the scale-down and reset the cooldown timer.
	st.lastValue = value
	st.lastScaleDownAt = now
	return value
}

// getVLLMClient returns a cached vLLM client for the given endpoint, creating
// one on first use.
func (s *GPUExternalScaler) getVLLMClient(endpoint string) *vllm.Client {
	if c, ok := s.vllmClients[endpoint]; ok {
		return c
	}
	c := vllm.NewClient(endpoint)
	s.vllmClients[endpoint] = c
	return c
}

// getTritonClient returns a cached Triton client for the given endpoint,
// creating one on first use. Caching per endpoint (rather than creating a
// throwaway client per Scrape) is required for the triton-queue-wait /
// triton-request-rate metric types to work at all: pkg/triton derives them
// by diffing two consecutive scrapes, so the same *triton.Client must be
// reused across polls of a given ScaledObject.
func (s *GPUExternalScaler) getTritonClient(endpoint string) *triton.Client {
	if c, ok := s.tritonClients[endpoint]; ok {
		return c
	}
	c := triton.NewClient(endpoint)
	s.tritonClients[endpoint] = c
	return c
}

func (s *GPUExternalScaler) getMetricValue(cfg scalerConfig) (float64, error) {
	// vLLM metrics come from the engine HTTP endpoint, not NVML.
	if profiles.IsVLLMMetric(cfg.metricType) {
		return s.getVLLMMetricValue(cfg)
	}
	// Triton engine metrics come from Triton's own HTTP endpoint, not NVML.
	if profiles.IsTritonMetric(cfg.metricType) {
		return s.getTritonMetricValue(cfg)
	}

	if cfg.gpuIndex >= 0 {
		m, err := s.collector.CollectDevice(cfg.gpuIndex)
		if err != nil {
			return 0, err
		}
		value := extractMetric(m, cfg.metricType)
		s.logMetric(m, cfg.metricType, value)
		return value, nil
	}

	allMetrics, err := s.collector.CollectAll()
	if err != nil {
		return 0, err
	}
	if len(allMetrics) == 0 {
		return 0, fmt.Errorf("no GPU devices found")
	}

	if cfg.podSelector != "" {
		allMetrics, err = s.selectPodGPUs(allMetrics, cfg)
		if err != nil {
			return 0, err
		}
		if len(allMetrics) == 0 {
			// None of the selected pods holds a GPU right now, e.g. all
			// replicas are pending or scaled to zero.
			s.logger.Debug("no GPUs in use by the selected pods",
				zap.String("namespace", cfg.namespace), zap.String("podSelector", cfg.podSelector))
			return 0, nil
		}
	}

	values := make([]float64, len(allMetrics))
	for i, m := range allMetrics {
		values[i] = extractMetric(m, cfg.metricType)
		s.logMetric(m, cfg.metricType, values[i])
	}

	return aggregate(values, cfg.aggregation), nil
}

// selectPodGPUs keeps the GPUs assigned to pods in cfg.namespace that match
// cfg.podSelector. It refuses to answer when any GPU's pod assignment is
// unknown, since scaling on a partial view would be wrong without saying so.
func (s *GPUExternalScaler) selectPodGPUs(all []gpu.Metrics, cfg scalerConfig) ([]gpu.Metrics, error) {
	if s.podLister == nil {
		return nil, fmt.Errorf("podSelector needs pod lookups, which are off: enable podAttribution in the Helm chart (--pod-attribution)")
	}
	unknown := 0
	for _, m := range all {
		if !m.PodsAttributed {
			unknown++
		}
	}
	if unknown > 0 {
		return nil, fmt.Errorf("podSelector needs to know which pod uses each GPU, but %d of %d GPUs have no pod data: "+
			"check that pod attribution is enabled and the scaler can read the kubelet pod-resources socket", unknown, len(all))
	}

	names, err := s.podLister.PodNames(context.Background(), cfg.namespace, cfg.podSelector)
	if err != nil {
		return nil, fmt.Errorf("resolve podSelector: %w", err)
	}

	var selected []gpu.Metrics
	for _, m := range all {
		for _, p := range m.Pods {
			if p.Namespace == cfg.namespace && names[p.Pod] {
				selected = append(selected, m)
				break
			}
		}
	}
	return selected, nil
}

// logMetric emits a per-GPU debug log line that includes the GPU name, so that
// on clusters with mixed GPU types (e.g. A100 + H100) operators can tell which
// card a metric value came from rather than only seeing the index.
func (s *GPUExternalScaler) logMetric(m gpu.Metrics, metricType profiles.MetricType, value float64) {
	s.logger.Debug("collected GPU metric",
		zap.Int("gpu_index", m.Index),
		zap.String("gpu_name", m.Name),
		zap.String("metric_type", string(metricType)),
		zap.Float64("value", value),
	)
}

func (s *GPUExternalScaler) getVLLMMetricValue(cfg scalerConfig) (float64, error) {
	c := s.getVLLMClient(cfg.vllmEndpoint)
	m, err := c.Scrape()
	if err != nil {
		return 0, err
	}

	// A metric that is absent from the scrape must not be reported as 0:
	// KEDA would read that as an idle server and scale it down. Return an
	// error instead so KEDA keeps the last known value.
	var value float64
	switch cfg.metricType {
	case profiles.MetricVLLMQueueDepth:
		if !m.HasQueueDepth {
			return 0, fmt.Errorf("vllm endpoint %s did not export %s", cfg.vllmEndpoint, vllm.MetricQueueDepth)
		}
		value = m.QueueDepth
	case profiles.MetricVLLMKVCacheUsage:
		if !m.HasKVCacheUsage {
			return 0, fmt.Errorf("vllm endpoint %s did not export %s (or the older %s)",
				cfg.vllmEndpoint, vllm.MetricKVCacheUsage, vllm.MetricKVCacheUsageOld)
		}
		value = m.KVCacheUsage * 100 // normalize 0-1 → 0-100 for KEDA target comparison
	}

	s.logger.Debug("scraped vLLM metric",
		zap.String("endpoint", cfg.vllmEndpoint),
		zap.String("metric_type", string(cfg.metricType)),
		zap.Float64("value", value),
		zap.Float64("queue_depth", m.QueueDepth),
		zap.Float64("running", m.RunningCount),
		zap.Float64("kv_cache", m.KVCacheUsage),
	)
	return value, nil
}

func (s *GPUExternalScaler) getTritonMetricValue(cfg scalerConfig) (float64, error) {
	c := s.getTritonClient(cfg.tritonEndpoint)
	m, err := c.Scrape()
	if err != nil {
		return 0, err
	}

	var value float64
	switch cfg.metricType {
	case profiles.MetricTritonQueueWaitMs:
		value = m.AvgQueueWaitUs / 1000 // normalize microseconds -> milliseconds
	case profiles.MetricTritonRequestRate:
		value = m.RequestRatePerSec
	}

	s.logger.Debug("scraped Triton metric",
		zap.String("endpoint", cfg.tritonEndpoint),
		zap.String("metric_type", string(cfg.metricType)),
		zap.Float64("value", value),
		zap.Float64("avg_queue_wait_us", m.AvgQueueWaitUs),
		zap.Float64("request_rate_per_sec", m.RequestRatePerSec),
		zap.Float64("inference_count", m.InferenceCount),
	)
	return value, nil
}

func extractMetric(m gpu.Metrics, metricType profiles.MetricType) float64 {
	switch metricType {
	case profiles.MetricGPUUtilization:
		return float64(m.GPUUtilization)
	case profiles.MetricMemoryUtilization:
		return float64(m.MemoryUtilization)
	case profiles.MetricMemoryUsedMiB:
		return float64(m.MemoryUsedMiB)
	case profiles.MetricMemoryUsedPercent:
		if m.MemoryTotalMiB == 0 {
			return 0
		}
		return float64(m.MemoryUsedMiB) / float64(m.MemoryTotalMiB) * 100
	case profiles.MetricTemperature:
		return float64(m.TemperatureCelsius)
	case profiles.MetricPowerDraw:
		return float64(m.PowerDrawWatts)
	case profiles.MetricPCIeTxKBps:
		return float64(m.PCIeTxKBps)
	case profiles.MetricPCIeRxKBps:
		return float64(m.PCIeRxKBps)
	case profiles.MetricNVLinkTxMBps:
		return float64(m.NVLinkTxMBps)
	case profiles.MetricNVLinkRxMBps:
		return float64(m.NVLinkRxMBps)
	default:
		return float64(m.GPUUtilization)
	}
}

func aggregate(values []float64, method string) float64 {
	if len(values) == 0 {
		return 0
	}

	switch method {
	case "max":
		max := values[0]
		for _, v := range values[1:] {
			if v > max {
				max = v
			}
		}
		return max
	case "min":
		min := values[0]
		for _, v := range values[1:] {
			if v < min {
				min = v
			}
		}
		return min
	case "avg":
		sum := 0.0
		for _, v := range values {
			sum += v
		}
		return sum / float64(len(values))
	case "sum":
		sum := 0.0
		for _, v := range values {
			sum += v
		}
		return sum
	case "p95":
		return percentile(values, 0.95)
	case "p99":
		return percentile(values, 0.99)
	default:
		return values[0]
	}
}

// percentile returns the value at the given percentile p (0-1] using the
// nearest-rank method: values are sorted ascending and the element at the
// computed rank is returned. This lets a single hot GPU be treated as an
// outlier instead of dominating the result the way max does.
func percentile(values []float64, p float64) float64 {
	sorted := make([]float64, len(values))
	copy(sorted, values)
	sort.Float64s(sorted)

	idx := int(math.Ceil(p*float64(len(sorted)))) - 1
	if idx < 0 {
		idx = 0
	}
	if idx >= len(sorted) {
		idx = len(sorted) - 1
	}
	return sorted[idx]
}

// validateVLLMEndpoint blocks cloud metadata endpoints that could leak
// credentials. It's also used to validate tritonEndpoint: the check is a
// generic HTTP(S) URL / SSRF guard with nothing vLLM-specific about it.
func validateVLLMEndpoint(endpoint string) error {
	u, err := url.Parse(endpoint)
	if err != nil {
		return fmt.Errorf("invalid URL: %w", err)
	}

	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return fmt.Errorf("unsupported scheme %q, must be http or https", u.Scheme)
	}

	host := u.Hostname()
	if host == "" {
		return fmt.Errorf("missing hostname")
	}

	if ip := net.ParseIP(host); ip != nil {
		if ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() {
			return fmt.Errorf("link-local address not allowed: %s", ip)
		}
		if ip.Equal(net.ParseIP("169.254.169.254")) {
			return fmt.Errorf("cloud metadata address not allowed: %s", ip)
		}
	}

	lower := strings.ToLower(host)
	blockedHosts := []string{
		"metadata.google.internal",
		"metadata.goog",
	}
	for _, blocked := range blockedHosts {
		if lower == blocked {
			return fmt.Errorf("cloud metadata hostname not allowed: %s", host)
		}
	}

	return nil
}
