/*
Copyright 2019 The Kubernetes Authors.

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

// Package quality (aka metrics_quality) - code for VPA quality metrics
package quality

import (
	"math"
	"math/bits"
	"strconv"
	"sync"
	"sync/atomic"

	"github.com/prometheus/client_golang/prometheus"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/klog/v2"

	vpa_types "k8s.io/autoscaler/vertical-pod-autoscaler/pkg/apis/autoscaling.k8s.io/v1"
	"k8s.io/autoscaler/vertical-pod-autoscaler/pkg/utils/metrics"
)

const (
	metricsNamespace = metrics.TopMetricsNamespace + "quality"
)

var (
	// Buckets between 0.01 and 655.36 cores
	cpuBuckets = prometheus.ExponentialBuckets(0.01, 2., 17)
	// Buckets between 1MB and 65.5 GB
	memoryBuckets = prometheus.ExponentialBuckets(1e6, 2., 17)
	// Buckets for relative comparisons, from -100% to x100
	relativeBuckets = []float64{-1., -.75, -.5, -.25, -.1, -.05, -0.025, -.01, -.005, -0.0025, -.001,
		0., .001, .0025, .005, .01, .025, .05, .1, .25, .5, .75, 1., 2.5, 5., 10., 25., 50., 100.}
)

var (
	usageRecommendationRelativeDiff = prometheus.NewHistogramVec(
		prometheus.HistogramOpts{
			Namespace: metricsNamespace,
			Name:      "usage_recommendation_relative_diffs",
			Help:      "Diffs between recommendation and usage, normalized by recommendation value",
			Buckets:   relativeBuckets,
		}, []string{"update_mode", "resource", "is_oom"},
	)
	usageMissingRecommendationCounter = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Namespace: metricsNamespace,
			Name:      "usage_sample_missing_recommendation_count",
			Help:      "Count of usage samples when a recommendation should be present but is missing",
		}, []string{"update_mode", "resource", "is_oom"},
	)
	cpuRecommendationOverUsageDiff = prometheus.NewHistogramVec(
		prometheus.HistogramOpts{
			Namespace: metricsNamespace,
			Name:      "cpu_recommendation_over_usage_diffs_cores",
			Help:      "Absolute diffs between recommendation and usage for CPU when recommendation > usage",
			Buckets:   cpuBuckets,
		}, []string{"update_mode", "recommendation_missing"},
	)
	memoryRecommendationOverUsageDiff = prometheus.NewHistogramVec(
		prometheus.HistogramOpts{
			Namespace: metricsNamespace,
			Name:      "mem_recommendation_over_usage_diffs_bytes",
			Help:      "Absolute diffs between recommendation and usage for memory when recommendation > usage",
			Buckets:   memoryBuckets,
		}, []string{"update_mode", "recommendation_missing", "is_oom"},
	)
	cpuRecommendationLowerOrEqualUsageDiff = prometheus.NewHistogramVec(
		prometheus.HistogramOpts{
			Namespace: metricsNamespace,
			Name:      "cpu_recommendation_lower_equal_usage_diffs_cores",
			Help:      "Absolute diffs between recommendation and usage for CPU when recommendation <= usage",
			Buckets:   cpuBuckets,
		}, []string{"update_mode", "recommendation_missing"},
	)
	memoryRecommendationLowerOrEqualUsageDiff = prometheus.NewHistogramVec(
		prometheus.HistogramOpts{
			Namespace: metricsNamespace,
			Name:      "mem_recommendation_lower_equal_usage_diffs_bytes",
			Help:      "Absolute diffs between recommendation and usage for memory when recommendation <= usage",
			Buckets:   memoryBuckets,
		}, []string{"update_mode", "recommendation_missing", "is_oom"},
	)
	cpuRecommendations = prometheus.NewHistogramVec(
		prometheus.HistogramOpts{
			Namespace: metricsNamespace,
			Name:      "cpu_recommendations_cores",
			Help:      "CPU recommendation values as observed on recorded usage sample",
			Buckets:   cpuBuckets,
		}, []string{"update_mode"},
	)
	memoryRecommendations = prometheus.NewHistogramVec(
		prometheus.HistogramOpts{
			Namespace: metricsNamespace,
			Name:      "mem_recommendations_bytes",
			Help:      "Memory recommendation values as observed on recorded usage sample",
			Buckets:   memoryBuckets,
		}, []string{"update_mode", "is_oom"},
	)
	relativeRecommendationChange = prometheus.NewHistogramVec(
		prometheus.HistogramOpts{
			Namespace: metricsNamespace,
			Name:      "relative_recommendation_changes",
			Help:      "Changes between consecutive recommendation values, normalized by old value",
			Buckets:   relativeBuckets,
		}, []string{"update_mode", "resource", "vpa_size_log2"},
	)
)

// Register initializes all VPA quality metrics
func Register() {
	prometheus.MustRegister(usageRecommendationRelativeDiff)
	prometheus.MustRegister(usageMissingRecommendationCounter)
	prometheus.MustRegister(cpuRecommendationOverUsageDiff)
	prometheus.MustRegister(memoryRecommendationOverUsageDiff)
	prometheus.MustRegister(cpuRecommendationLowerOrEqualUsageDiff)
	prometheus.MustRegister(memoryRecommendationLowerOrEqualUsageDiff)
	prometheus.MustRegister(cpuRecommendations)
	prometheus.MustRegister(memoryRecommendations)
	prometheus.MustRegister(relativeRecommendationChange)
}

const (
	numKnownUpdateModes = 7
	numKnownResources   = 2
)

type cachedObserver struct {
	obs prometheus.Observer
}

type qualitySampleBundle struct {
	rec     prometheus.Observer
	diff    prometheus.Observer
	relDiff prometheus.Observer
}

type qualityMissingBundle struct {
	missingCtr prometheus.Counter
	diff       prometheus.Observer
}

var (
	boolStrings     = [2]string{"false", "true"}
	resourceStrings = [numKnownResources]string{
		string(corev1.ResourceCPU),
		string(corev1.ResourceMemory),
	}
	vpaSizeLog2Strings = [metrics.MaxVpaSizeLog + 1]string{
		"0", "1", "2", "3", "4", "5", "6", "7", "8", "9", "10",
		"11", "12", "13", "14", "15", "16", "17", "18", "19", "20",
	}

	// Strictly lazy per-series atomic caches: slots are populated on first observation
	// so unobserved label combinations are never exposed in Prometheus output.
	qualityCacheMu    sync.Mutex
	sampleObsCache    [numKnownUpdateModes][numKnownResources][2][2]atomic.Pointer[qualitySampleBundle]
	missingObsCache   [numKnownUpdateModes][numKnownResources][2][2]atomic.Pointer[qualityMissingBundle]
	relRecChangeCache [numKnownUpdateModes][numKnownResources][metrics.MaxVpaSizeLog + 1]atomic.Pointer[cachedObserver]
)

func classifyUpdateMode(updateMode *vpa_types.UpdateMode) (int, string) {
	if updateMode == nil {
		return 0, ""
	}
	switch *updateMode {
	case "":
		return 0, ""
	case vpa_types.UpdateModeOff:
		return 1, string(vpa_types.UpdateModeOff)
	case vpa_types.UpdateModeInitial:
		return 2, string(vpa_types.UpdateModeInitial)
	case vpa_types.UpdateModeRecreate:
		return 3, string(vpa_types.UpdateModeRecreate)
	case vpa_types.UpdateMode("Auto"):
		return 4, "Auto"
	case vpa_types.UpdateModeInPlaceOrRecreate:
		return 5, string(vpa_types.UpdateModeInPlaceOrRecreate)
	case vpa_types.UpdateModeInPlace:
		return 6, string(vpa_types.UpdateModeInPlace)
	default:
		return -1, string(*updateMode)
	}
}

func classifyResource(resource corev1.ResourceName) int {
	switch resource {
	case corev1.ResourceCPU:
		return 0
	case corev1.ResourceMemory:
		return 1
	default:
		return -1
	}
}

func boolIndex(b bool) int {
	if b {
		return 1
	}
	return 0
}

func fastVpaSizeLog2(vpaSize int) int {
	if vpaSize == 0 {
		return 0
	}
	if vpaSize < 0 {
		return metrics.GetVpaSizeLog2(vpaSize)
	}
	ret := bits.Len(uint(vpaSize)) - 1
	if ret > metrics.MaxVpaSizeLog {
		return metrics.MaxVpaSizeLog
	}
	return ret
}

func initObserver(slot *atomic.Pointer[cachedObserver], vec *prometheus.HistogramVec, labels ...string) prometheus.Observer {
	qualityCacheMu.Lock()
	defer qualityCacheMu.Unlock()
	if entry := slot.Load(); entry != nil {
		return entry.obs
	}
	entry := &cachedObserver{obs: vec.WithLabelValues(labels...)}
	slot.Store(entry)
	return entry.obs
}

func loadObserver3(slot *atomic.Pointer[cachedObserver], vec *prometheus.HistogramVec, l1, l2, l3 string) prometheus.Observer {
	if entry := slot.Load(); entry != nil {
		return entry.obs
	}
	return initObserver(slot, vec, l1, l2, l3)
}

func initQualitySampleBundle(slot *atomic.Pointer[qualitySampleBundle], resIdx, oomIdx, overIdx int, modeStr string, needRelDiff bool) *qualitySampleBundle {
	qualityCacheMu.Lock()
	defer qualityCacheMu.Unlock()
	existing := slot.Load()
	if existing != nil && (!needRelDiff || existing.relDiff != nil) {
		return existing
	}
	var next qualitySampleBundle
	if existing != nil {
		next = *existing
	} else {
		if resIdx == 0 {
			next.rec = cpuRecommendations.WithLabelValues(modeStr)
			if overIdx == 1 {
				next.diff = cpuRecommendationOverUsageDiff.WithLabelValues(modeStr, boolStrings[0])
			} else {
				next.diff = cpuRecommendationLowerOrEqualUsageDiff.WithLabelValues(modeStr, boolStrings[0])
			}
		} else {
			next.rec = memoryRecommendations.WithLabelValues(modeStr, boolStrings[oomIdx])
			if overIdx == 1 {
				next.diff = memoryRecommendationOverUsageDiff.WithLabelValues(modeStr, boolStrings[0], boolStrings[oomIdx])
			} else {
				next.diff = memoryRecommendationLowerOrEqualUsageDiff.WithLabelValues(modeStr, boolStrings[0], boolStrings[oomIdx])
			}
		}
	}
	if needRelDiff && next.relDiff == nil {
		next.relDiff = usageRecommendationRelativeDiff.WithLabelValues(modeStr, resourceStrings[resIdx], boolStrings[oomIdx])
	}
	entry := &next
	slot.Store(entry)
	return entry
}

func initQualityMissingBundle(slot *atomic.Pointer[qualityMissingBundle], resIdx, oomIdx, overIdx int, modeStr string) *qualityMissingBundle {
	qualityCacheMu.Lock()
	defer qualityCacheMu.Unlock()
	if existing := slot.Load(); existing != nil {
		return existing
	}
	var next qualityMissingBundle
	next.missingCtr = usageMissingRecommendationCounter.WithLabelValues(modeStr, resourceStrings[resIdx], boolStrings[oomIdx])
	if resIdx == 0 {
		if overIdx == 1 {
			next.diff = cpuRecommendationOverUsageDiff.WithLabelValues(modeStr, boolStrings[1])
		} else {
			next.diff = cpuRecommendationLowerOrEqualUsageDiff.WithLabelValues(modeStr, boolStrings[1])
		}
	} else {
		if overIdx == 1 {
			next.diff = memoryRecommendationOverUsageDiff.WithLabelValues(modeStr, boolStrings[1], boolStrings[oomIdx])
		} else {
			next.diff = memoryRecommendationLowerOrEqualUsageDiff.WithLabelValues(modeStr, boolStrings[1], boolStrings[oomIdx])
		}
	}
	entry := &next
	slot.Store(entry)
	return entry
}

// observeUsageRecommendationRelativeDiff records relative diff between usage and
// recommendation if recommendation has a positive value (fallback for unknown modes/resources).
func observeUsageRecommendationRelativeDiff(usage, recommendation float64, oomIdx int, resource corev1.ResourceName, modeStr string) {
	if recommendation > 0 {
		usageRecommendationRelativeDiff.WithLabelValues(modeStr, string(resource), boolStrings[oomIdx]).Observe((usage - recommendation) / recommendation)
	}
}

// observeUsageRecommendationDiff records absolute diff between usage and
// recommendation (fallback for unknown modes/resources).
func observeUsageRecommendationDiff(usage, recommendation float64, missingIdx, oomIdx int, resource corev1.ResourceName, modeStr string) {
	recommendationOverUsage := recommendation > usage
	diff := math.Abs(usage - recommendation)
	switch resource {
	case corev1.ResourceCPU:
		if recommendationOverUsage {
			cpuRecommendationOverUsageDiff.WithLabelValues(modeStr, boolStrings[missingIdx]).Observe(diff)
		} else {
			cpuRecommendationLowerOrEqualUsageDiff.WithLabelValues(modeStr, boolStrings[missingIdx]).Observe(diff)
		}
	case corev1.ResourceMemory:
		if recommendationOverUsage {
			memoryRecommendationOverUsageDiff.WithLabelValues(modeStr, boolStrings[missingIdx], boolStrings[oomIdx]).Observe(diff)
		} else {
			memoryRecommendationLowerOrEqualUsageDiff.WithLabelValues(modeStr, boolStrings[missingIdx], boolStrings[oomIdx]).Observe(diff)
		}
	default:
		klog.V(0).InfoS("Unknown resource", "resource", resource)
	}
}

// observeRecommendation records the value of recommendation (fallback for unknown modes/resources).
func observeRecommendation(recommendation float64, oomIdx int, resource corev1.ResourceName, modeStr string) {
	switch resource {
	case corev1.ResourceCPU:
		cpuRecommendations.WithLabelValues(modeStr).Observe(recommendation)
	case corev1.ResourceMemory:
		memoryRecommendations.WithLabelValues(modeStr, boolStrings[oomIdx]).Observe(recommendation)
	default:
		klog.V(0).InfoS("Unknown resource", "resource", resource)
	}
}

// ObserveQualityMetrics records all quality metrics that we can derive from recommendation and usage.
func ObserveQualityMetrics(usage, recommendation float64, isOOM bool, resource corev1.ResourceName, updateMode *vpa_types.UpdateMode) {
	modeIdx, modeStr := classifyUpdateMode(updateMode)
	resIdx := classifyResource(resource)
	oomIdx := boolIndex(isOOM)
	if modeIdx >= 0 && resIdx >= 0 {
		overIdx := boolIndex(recommendation > usage)
		slot := &sampleObsCache[modeIdx][resIdx][oomIdx][overIdx]
		bundle := slot.Load()
		needRelDiff := recommendation > 0
		if bundle == nil || (needRelDiff && bundle.relDiff == nil) {
			bundle = initQualitySampleBundle(slot, resIdx, oomIdx, overIdx, modeStr, needRelDiff)
		}
		bundle.rec.Observe(recommendation)
		bundle.diff.Observe(math.Abs(usage - recommendation))
		if needRelDiff {
			bundle.relDiff.Observe((usage - recommendation) / recommendation)
		}
		return
	}
	observeRecommendation(recommendation, oomIdx, resource, modeStr)
	observeUsageRecommendationDiff(usage, recommendation, 0, oomIdx, resource, modeStr)
	observeUsageRecommendationRelativeDiff(usage, recommendation, oomIdx, resource, modeStr)
}

// ObserveQualityMetricsRecommendationMissing records all quality metrics that we can derive from usage when recommendation is missing.
func ObserveQualityMetricsRecommendationMissing(usage float64, isOOM bool, resource corev1.ResourceName, updateMode *vpa_types.UpdateMode) {
	modeIdx, modeStr := classifyUpdateMode(updateMode)
	resIdx := classifyResource(resource)
	oomIdx := boolIndex(isOOM)
	if modeIdx >= 0 && resIdx >= 0 {
		overIdx := boolIndex(0 > usage)
		slot := &missingObsCache[modeIdx][resIdx][oomIdx][overIdx]
		bundle := slot.Load()
		if bundle == nil {
			bundle = initQualityMissingBundle(slot, resIdx, oomIdx, overIdx, modeStr)
		}
		bundle.missingCtr.Inc()
		bundle.diff.Observe(math.Abs(usage))
		return
	}
	usageMissingRecommendationCounter.WithLabelValues(modeStr, string(resource), boolStrings[oomIdx]).Inc()
	observeUsageRecommendationDiff(usage, 0, 1, oomIdx, resource, modeStr)
}

// ObserveRecommendationChange records relative_recommendation_changes metric.
func ObserveRecommendationChange(previous, current corev1.ResourceList, updateMode *vpa_types.UpdateMode, vpaSize int) {
	// This will happen if there is no previous recommendation, we don't want to emit anything then.
	if previous == nil {
		return
	}
	// This is not really expected thus a warning.
	if current == nil {
		klog.V(0).InfoS("Current recommendation is nil", "updateMode", updateMode, "size", vpaSize)
		return
	}

	modeIdx, modeStr := classifyUpdateMode(updateMode)
	log2 := fastVpaSizeLog2(vpaSize)
	for resource, amount := range current {
		newValue := quantityAsFloat(resource, amount)
		oldValue := quantityAsFloat(resource, previous[resource])

		if oldValue > 0.0 {
			diff := newValue/oldValue - 1.0 // -1.0 to report decreases as negative values and keep 0.0 neutral
			resIdx := classifyResource(resource)
			if modeIdx >= 0 && resIdx >= 0 && log2 >= 0 && log2 <= metrics.MaxVpaSizeLog {
				loadObserver3(&relRecChangeCache[modeIdx][resIdx][log2], relativeRecommendationChange, modeStr, resourceStrings[resIdx], vpaSizeLog2Strings[log2]).Observe(diff)
			} else {
				relativeRecommendationChange.WithLabelValues(modeStr, string(resource), strconv.Itoa(log2)).Observe(diff)
			}
		} else {
			klog.V(0).InfoS("Cannot compare as old recommendation is 0", "resource", resource, "vpaMode", updateMode, "size", vpaSize)
		}
	}
}

// quantityAsFloat converts resource.Quantity to a float64 value, in some scale (constant per resource but unspecified)
func quantityAsFloat(resource corev1.ResourceName, quantity resource.Quantity) float64 {
	switch resource {
	case corev1.ResourceCPU:
		return float64(quantity.MilliValue())
	case corev1.ResourceMemory:
		return float64(quantity.Value())
	default:
		klog.V(0).InfoS("Unknown resource", "resource", resource)
		return 0.0
	}
}
