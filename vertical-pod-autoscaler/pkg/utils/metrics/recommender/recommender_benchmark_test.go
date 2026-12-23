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

package recommender

import (
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"

	vpa_types "k8s.io/autoscaler/vertical-pod-autoscaler/pkg/apis/autoscaling.k8s.io/v1"
	"k8s.io/autoscaler/vertical-pod-autoscaler/pkg/recommender/model"
)

// BenchmarkObjectCounterAddAndObserve measures counting and publishing VPA
// object gauge series across 360 VPAs in a single UpdateVPAs pass.
func BenchmarkObjectCounterAddAndObserve(b *testing.B) {
	modes := []vpa_types.UpdateMode{
		vpa_types.UpdateModeOff,
		vpa_types.UpdateModeInitial,
		vpa_types.UpdateModeRecreate,
		vpa_types.UpdateModeInPlaceOrRecreate,
	}
	rec := &vpa_types.RecommendedPodResources{
		ContainerRecommendations: []vpa_types.RecommendedContainerResources{{
			ContainerName: "app",
			Target: corev1.ResourceList{
				corev1.ResourceCPU:    resource.MustParse("250m"),
				corev1.ResourceMemory: resource.MustParse("256Mi"),
			},
		}},
	}
	vpas := make([]*model.Vpa, 360)
	for i := range vpas {
		m := modes[i%len(modes)]
		v := model.NewVpa(model.VpaID{Namespace: "default", VpaName: "vpa"}, nil, time.Time{})
		v.APIVersion = "v1"
		v.UpdateMode = &m
		v.PodCount = i % 5
		if i%3 != 0 {
			v.SetRecommendationDirect(rec)
		}
		vpas[i] = v
	}

	b.ReportAllocs()
	for b.Loop() {
		cnt := NewObjectCounter()
		for _, v := range vpas {
			cnt.Add(v)
		}
		cnt.Observe()
	}
}
