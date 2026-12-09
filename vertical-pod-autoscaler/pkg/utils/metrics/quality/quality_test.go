/*
Copyright The Kubernetes Authors.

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

package quality

import (
	"sync"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"

	vpa_types "k8s.io/autoscaler/vertical-pod-autoscaler/pkg/apis/autoscaling.k8s.io/v1"
	"k8s.io/autoscaler/vertical-pod-autoscaler/pkg/utils/metrics"
)

func gatherMetricFamilies(t *testing.T) map[string]*dto.MetricFamily {
	t.Helper()
	reg := prometheus.NewRegistry()
	collectors := []prometheus.Collector{
		usageRecommendationRelativeDiff,
		usageMissingRecommendationCounter,
		cpuRecommendationOverUsageDiff,
		memoryRecommendationOverUsageDiff,
		cpuRecommendationLowerOrEqualUsageDiff,
		memoryRecommendationLowerOrEqualUsageDiff,
		cpuRecommendations,
		memoryRecommendations,
		relativeRecommendationChange,
	}
	for _, c := range collectors {
		require.NoError(t, reg.Register(c))
	}
	fams, err := reg.Gather()
	require.NoError(t, err)
	out := make(map[string]*dto.MetricFamily, len(fams))
	for _, f := range fams {
		out[f.GetName()] = f
	}
	return out
}

func hasSeriesWithLabels(f *dto.MetricFamily, want map[string]string) bool {
	if f == nil {
		return false
	}
	for _, m := range f.GetMetric() {
		if len(m.GetLabel()) != len(want) {
			continue
		}
		match := true
		for _, lp := range m.GetLabel() {
			if want[lp.GetName()] != lp.GetValue() {
				match = false
				break
			}
		}
		if match {
			return true
		}
	}
	return false
}

func TestQualityMetricsLazyNonExposureAndModes(t *testing.T) {
	// Before any observation for UpdateModeInPlace, it must NOT be exposed lazily.
	inPlace := vpa_types.UpdateModeInPlace
	before := gatherMetricFamilies(t)
	assert.False(t, hasSeriesWithLabels(before["vpa_quality_cpu_recommendations_cores"], map[string]string{
		"update_mode": string(inPlace),
	}), "unobserved UpdateModeInPlace series must not be eagerly registered")

	// Observe UpdateModeInPlace and verify it now appears.
	ObserveQualityMetrics(0.5, 1.0, false, corev1.ResourceCPU, &inPlace)
	after := gatherMetricFamilies(t)
	assert.True(t, hasSeriesWithLabels(after["vpa_quality_cpu_recommendations_cores"], map[string]string{
		"update_mode": string(inPlace),
	}))
	assert.True(t, hasSeriesWithLabels(after["vpa_quality_cpu_recommendation_over_usage_diffs_cores"], map[string]string{
		"update_mode":            string(inPlace),
		"recommendation_missing": "false",
	}))
	assert.True(t, hasSeriesWithLabels(after["vpa_quality_usage_recommendation_relative_diffs"], map[string]string{
		"update_mode": string(inPlace),
		"resource":    "cpu",
		"is_oom":      "false",
	}))

	// Unobserved UpdateModeInitial must still NOT be present.
	assert.False(t, hasSeriesWithLabels(after["vpa_quality_cpu_recommendations_cores"], map[string]string{
		"update_mode": string(vpa_types.UpdateModeInitial),
	}))

	// Test nil update mode and unknown custom update mode fallback.
	ObserveQualityMetrics(200.0, 100.0, true, corev1.ResourceMemory, nil)
	customMode := vpa_types.UpdateMode("CustomExperimentalMode")
	ObserveQualityMetrics(200.0, 100.0, false, corev1.ResourceMemory, &customMode)
	ObserveQualityMetricsRecommendationMissing(50.0, false, corev1.ResourceCPU, &customMode)

	afterCustom := gatherMetricFamilies(t)
	assert.True(t, hasSeriesWithLabels(afterCustom["vpa_quality_mem_recommendations_bytes"], map[string]string{
		"update_mode": "",
		"is_oom":      "true",
	}))
	assert.True(t, hasSeriesWithLabels(afterCustom["vpa_quality_mem_recommendation_lower_equal_usage_diffs_bytes"], map[string]string{
		"update_mode":            "CustomExperimentalMode",
		"recommendation_missing": "false",
		"is_oom":                 "false",
	}))
	assert.True(t, hasSeriesWithLabels(afterCustom["vpa_quality_usage_sample_missing_recommendation_count"], map[string]string{
		"update_mode": "CustomExperimentalMode",
		"resource":    "cpu",
		"is_oom":      "false",
	}))
}

func TestFastVpaSizeLog2MatchesUpstream(t *testing.T) {
	sizes := []int{0, 1, 2, 3, 4, 5, 7, 8, 9, 15, 16, 100, 1024, (1 << 20) - 1, 1 << 20, (1 << 20) + 1, 1 << 25}
	for _, s := range sizes {
		assert.Equal(t, metrics.GetVpaSizeLog2(s), fastVpaSizeLog2(s), "vpaSize=%d", s)
	}
}

func TestQualityMetricsConcurrentAndZeroAlloc(t *testing.T) {
	modes := []*vpa_types.UpdateMode{
		nil,
		ptrUpdateMode(vpa_types.UpdateModeOff),
		ptrUpdateMode(vpa_types.UpdateModeRecreate),
		ptrUpdateMode(vpa_types.UpdateMode("Auto")),
		ptrUpdateMode(vpa_types.UpdateModeInPlaceOrRecreate),
		ptrUpdateMode(vpa_types.UpdateMode("CustomConcurrent")),
	}
	prev := corev1.ResourceList{
		corev1.ResourceCPU:    resource.MustParse("500m"),
		corev1.ResourceMemory: resource.MustParse("256Mi"),
	}
	curr := corev1.ResourceList{
		corev1.ResourceCPU:    resource.MustParse("750m"),
		corev1.ResourceMemory: resource.MustParse("512Mi"),
	}

	var wg sync.WaitGroup
	for g := range 16 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			mode := modes[id%len(modes)]
			for i := range 100 {
				ObserveQualityMetrics(0.4, 0.8, false, corev1.ResourceCPU, mode)
				ObserveQualityMetrics(1.2, 0.8, false, corev1.ResourceCPU, mode)
				ObserveQualityMetrics(1e8, 2e8, i%2 == 0, corev1.ResourceMemory, mode)
				ObserveQualityMetricsRecommendationMissing(0.5, false, corev1.ResourceCPU, mode)
				ObserveQualityMetricsRecommendationMissing(1e8, true, corev1.ResourceMemory, mode)
				ObserveRecommendationChange(prev, curr, mode, i)
			}
		}(g)
	}
	wg.Wait()

	// Warmed-up hot path must allocate zero heap objects per observation.
	recreate := vpa_types.UpdateModeRecreate
	ObserveQualityMetrics(0.5, 1.0, false, corev1.ResourceCPU, &recreate)
	ObserveQualityMetrics(1e8, 2e8, false, corev1.ResourceMemory, &recreate)
	ObserveQualityMetricsRecommendationMissing(0.5, false, corev1.ResourceCPU, &recreate)
	ObserveRecommendationChange(prev, curr, &recreate, 8)

	assert.Equal(t, 0.0, testing.AllocsPerRun(100, func() {
		ObserveQualityMetrics(0.5, 1.0, false, corev1.ResourceCPU, &recreate)
	}))
	assert.Equal(t, 0.0, testing.AllocsPerRun(100, func() {
		ObserveQualityMetrics(1e8, 2e8, false, corev1.ResourceMemory, &recreate)
	}))
	assert.Equal(t, 0.0, testing.AllocsPerRun(100, func() {
		ObserveQualityMetricsRecommendationMissing(0.5, false, corev1.ResourceCPU, &recreate)
	}))
	assert.Equal(t, 0.0, testing.AllocsPerRun(100, func() {
		ObserveRecommendationChange(prev, curr, &recreate, 8)
	}))
}

func ptrUpdateMode(m vpa_types.UpdateMode) *vpa_types.UpdateMode {
	return &m
}
