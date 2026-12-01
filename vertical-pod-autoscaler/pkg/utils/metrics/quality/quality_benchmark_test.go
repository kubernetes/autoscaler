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
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"

	vpa_types "k8s.io/autoscaler/vertical-pod-autoscaler/pkg/apis/autoscaling.k8s.io/v1"
)

// BenchmarkQualityMetricsObserve measures per-sample and per-recommendation
// Prometheus quality metric observations across CPU and memory series.
func BenchmarkQualityMetricsObserve(b *testing.B) {
	mode := vpa_types.UpdateModeInPlaceOrRecreate
	prev := corev1.ResourceList{
		corev1.ResourceCPU:    resource.MustParse("500m"),
		corev1.ResourceMemory: resource.MustParse("256Mi"),
	}
	curr := corev1.ResourceList{
		corev1.ResourceCPU:    resource.MustParse("600m"),
		corev1.ResourceMemory: resource.MustParse("384Mi"),
	}

	b.ReportAllocs()
	for b.Loop() {
		for range 64 {
			ObserveQualityMetrics(0.42, 0.50, false, corev1.ResourceCPU, &mode)
			ObserveQualityMetrics(268435456, 402653184, false, corev1.ResourceMemory, &mode)
		}
		ObserveRecommendationChange(prev, curr, &mode, 8)
	}
}
