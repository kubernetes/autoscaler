/*
Copyright 2022 The Kubernetes Authors.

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

package routines

import (
	"reflect"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	vpa_types "k8s.io/autoscaler/vertical-pod-autoscaler/pkg/apis/autoscaling.k8s.io/v1"
	"k8s.io/autoscaler/vertical-pod-autoscaler/pkg/utils/test"
)

func TestExtractContainerName(t *testing.T) {
	tests := []struct {
		name   string
		key    string
		prefix string
		suffix string
		want   string
	}{
		{
			name:   "empty",
			key:    "",
			prefix: "",
			suffix: "",
			want:   "",
		},
		{
			name:   "no match",
			key:    "abc",
			prefix: "z",
			suffix: "x",
			want:   "",
		},
		{
			name:   "match",
			key:    "abc",
			prefix: "a",
			suffix: "c",
			want:   "b",
		},
		{
			name:   "real",
			key:    vpaPostProcessorPrefix + "kafka" + vpaPostProcessorIntegerCPUSuffix,
			prefix: vpaPostProcessorPrefix,
			suffix: vpaPostProcessorIntegerCPUSuffix,
			want:   "kafka",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equalf(t, tt.want, extractContainerName(tt.key, tt.prefix, tt.suffix), "extractContainerName(%v, %v, %v)", tt.key, tt.prefix, tt.suffix)
		})
	}
}

func TestIntegerCPUPostProcessor_Process(t *testing.T) {
	tests := []struct {
		name           string
		vpa            *vpa_types.VerticalPodAutoscaler
		recommendation *vpa_types.RecommendedPodResources
		want           *vpa_types.RecommendedPodResources
	}{
		{
			name: "No containers match",
			vpa: &vpa_types.VerticalPodAutoscaler{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						vpaPostProcessorPrefix + "container-other" + vpaPostProcessorIntegerCPUSuffix: vpaPostProcessorIntegerCPUValue,
					}}},
			recommendation: &vpa_types.RecommendedPodResources{
				ContainerRecommendations: []vpa_types.RecommendedContainerResources{
					test.Recommendation().WithContainer("container1").WithTarget("8.6", "200Mi").GetContainerResources(),
					test.Recommendation().WithContainer("container2").WithTarget("8.2", "300Mi").GetContainerResources(),
				},
			},
			want: &vpa_types.RecommendedPodResources{
				ContainerRecommendations: []vpa_types.RecommendedContainerResources{
					test.Recommendation().WithContainer("container1").WithTarget("8.6", "200Mi").GetContainerResources(),
					test.Recommendation().WithContainer("container2").WithTarget("8.2", "300Mi").GetContainerResources(),
				},
			},
		},
		{
			name: "2 containers, 1 matching only",
			vpa: &vpa_types.VerticalPodAutoscaler{
				ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{
					vpaPostProcessorPrefix + "container1" + vpaPostProcessorIntegerCPUSuffix: vpaPostProcessorIntegerCPUValue,
				}}},
			recommendation: &vpa_types.RecommendedPodResources{
				ContainerRecommendations: []vpa_types.RecommendedContainerResources{
					test.Recommendation().WithContainer("container1").WithTarget("8.6", "200Mi").GetContainerResources(),
					test.Recommendation().WithContainer("container2").WithTarget("8.2", "300Mi").GetContainerResources(),
				},
			},
			want: &vpa_types.RecommendedPodResources{
				ContainerRecommendations: []vpa_types.RecommendedContainerResources{
					test.Recommendation().WithContainer("container1").WithTarget("9", "200Mi").GetContainerResources(),
					test.Recommendation().WithContainer("container2").WithTarget("8.2", "300Mi").GetContainerResources(),
				},
			},
		},
		{
			name: "2 containers, 2 matching",
			vpa: &vpa_types.VerticalPodAutoscaler{
				ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{
					vpaPostProcessorPrefix + "container1" + vpaPostProcessorIntegerCPUSuffix: vpaPostProcessorIntegerCPUValue,
					vpaPostProcessorPrefix + "container2" + vpaPostProcessorIntegerCPUSuffix: vpaPostProcessorIntegerCPUValue,
				}}},
			recommendation: &vpa_types.RecommendedPodResources{
				ContainerRecommendations: []vpa_types.RecommendedContainerResources{
					test.Recommendation().WithContainer("container1").WithTarget("8.6", "200Mi").GetContainerResources(),
					test.Recommendation().WithContainer("container2").WithTarget("5.2", "300Mi").GetContainerResources(),
				},
			},
			want: &vpa_types.RecommendedPodResources{
				ContainerRecommendations: []vpa_types.RecommendedContainerResources{
					test.Recommendation().WithContainer("container1").WithTarget("9", "200Mi").GetContainerResources(),
					test.Recommendation().WithContainer("container2").WithTarget("6", "300Mi").GetContainerResources(),
				},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := IntegerCPUPostProcessor{}
			got := c.Process(tt.vpa, tt.recommendation)
			assert.True(t, equalRecommendedPodResources(tt.want, got), "Process(%v, %v, nil)", tt.vpa, tt.recommendation)
		})
	}
}

func equalRecommendedPodResources(a, b *vpa_types.RecommendedPodResources) bool {
	if len(a.ContainerRecommendations) != len(b.ContainerRecommendations) {
		return false
	}

	for i := range a.ContainerRecommendations {
		if !equalResourceList(a.ContainerRecommendations[i].LowerBound, b.ContainerRecommendations[i].LowerBound) {
			return false
		}
		if !equalResourceList(a.ContainerRecommendations[i].Target, b.ContainerRecommendations[i].Target) {
			return false
		}
		if !equalResourceList(a.ContainerRecommendations[i].UncappedTarget, b.ContainerRecommendations[i].UncappedTarget) {
			return false
		}
		if !equalResourceList(a.ContainerRecommendations[i].UpperBound, b.ContainerRecommendations[i].UpperBound) {
			return false
		}
	}
	return true
}

func equalResourceList(rla, rlb corev1.ResourceList) bool {
	if len(rla) != len(rlb) {
		return false
	}
	for k := range rla {
		q := rla[k]
		if q.Cmp(rlb[k]) != 0 {
			return false
		}
	}
	for k := range rlb {
		q := rlb[k]
		if q.Cmp(rla[k]) != 0 {
			return false
		}
	}
	return true
}

func TestSetIntegerCPURecommendation(t *testing.T) {
	tests := []struct {
		name                   string
		recommendation         corev1.ResourceList
		expectedRecommendation corev1.ResourceList
	}{
		{
			name: "unchanged",
			recommendation: map[corev1.ResourceName]resource.Quantity{
				corev1.ResourceCPU:    resource.MustParse("8"),
				corev1.ResourceMemory: resource.MustParse("6Gi"),
			},
			expectedRecommendation: map[corev1.ResourceName]resource.Quantity{
				corev1.ResourceCPU:    resource.MustParse("8"),
				corev1.ResourceMemory: resource.MustParse("6Gi"),
			},
		},
		{
			name: "round up from 0.1",
			recommendation: map[corev1.ResourceName]resource.Quantity{
				corev1.ResourceCPU:    resource.MustParse("8.1"),
				corev1.ResourceMemory: resource.MustParse("6Gi"),
			},
			expectedRecommendation: map[corev1.ResourceName]resource.Quantity{
				corev1.ResourceCPU:    resource.MustParse("9"),
				corev1.ResourceMemory: resource.MustParse("6Gi"),
			},
		},
		{
			name: "round up from 0.9",
			recommendation: map[corev1.ResourceName]resource.Quantity{
				corev1.ResourceCPU:    resource.MustParse("8.9"),
				corev1.ResourceMemory: resource.MustParse("6Gi"),
			},
			expectedRecommendation: map[corev1.ResourceName]resource.Quantity{
				corev1.ResourceCPU:    resource.MustParse("9"),
				corev1.ResourceMemory: resource.MustParse("6Gi"),
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			setIntegerCPURecommendation(tt.recommendation)
			assert.True(t, equalResourceList(tt.recommendation, tt.expectedRecommendation))
		})
	}
}

func TestIntegerCPUPostProcessor_ProcessOwnedHumanizeMemory(t *testing.T) {
	vpa := &vpa_types.VerticalPodAutoscaler{
		ObjectMeta: metav1.ObjectMeta{
			Annotations: map[string]string{
				vpaPostProcessorPrefix + "container1" + vpaPostProcessorIntegerCPUSuffix: vpaPostProcessorIntegerCPUValue,
			},
		},
	}
	makeRec := func(cpuStr, memStr string) *vpa_types.RecommendedPodResources {
		rl := corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse(cpuStr),
			corev1.ResourceMemory: resource.MustParse(memStr),
		}
		return &vpa_types.RecommendedPodResources{
			ContainerRecommendations: []vpa_types.RecommendedContainerResources{
				{
					ContainerName:  "container1",
					Target:         rl.DeepCopy(),
					LowerBound:     rl.DeepCopy(),
					UpperBound:     rl.DeepCopy(),
					UncappedTarget: rl.DeepCopy(),
				},
			},
		}
	}

	proc := &IntegerCPUPostProcessor{}

	t.Run("humanizeMemory=true preserves humanized memory format instead of reusing raw prevRec", func(t *testing.T) {
		// 1073741824 bytes == 1Gi numerically (Cmp == 0), but .String() differs.
		prevRec := makeRec("9", "1073741824")
		input := makeRec("8.6", "1Gi")

		got := proc.processOwned(vpa, input, prevRec, true)
		require.Len(t, got.ContainerRecommendations, 1)
		c := got.ContainerRecommendations[0]
		for name, rl := range map[string]corev1.ResourceList{
			"Target":         c.Target,
			"LowerBound":     c.LowerBound,
			"UpperBound":     c.UpperBound,
			"UncappedTarget": c.UncappedTarget,
		} {
			assert.Equal(t, "9", rl.Cpu().String(), "%s CPU", name)
			assert.Equal(t, "1Gi", rl.Memory().String(), "%s Memory format must stay humanized", name)
		}
		assert.NotEqual(t,
			reflect.ValueOf(prevRec.ContainerRecommendations[0].Target).Pointer(),
			reflect.ValueOf(c.Target).Pointer(),
			"must not reuse prevRec ResourceList when humanized memory string differs",
		)
		// Verify prevRec was not mutated.
		assert.Equal(t, "1073741824", prevRec.ContainerRecommendations[0].Target.Memory().String())
		assert.Equal(t, "9", prevRec.ContainerRecommendations[0].Target.Cpu().String())
	})

	t.Run("humanizeMemory=true reuses prevRec when both CPU and humanized memory strings match", func(t *testing.T) {
		prevRec := makeRec("9", "1Gi")
		input := makeRec("8.6", "1Gi")

		got := proc.processOwned(vpa, input, prevRec, true)
		require.Len(t, got.ContainerRecommendations, 1)
		c := got.ContainerRecommendations[0]
		assert.Equal(t, "9", c.Target.Cpu().String())
		assert.Equal(t, "1Gi", c.Target.Memory().String())
		assert.Equal(t,
			reflect.ValueOf(prevRec.ContainerRecommendations[0].Target).Pointer(),
			reflect.ValueOf(c.Target).Pointer(),
			"should reuse prevRec ResourceList when formatted quantities match exactly",
		)
	})

	t.Run("humanizeMemory=false reuses prevRec when memory matches numerically", func(t *testing.T) {
		prevRec := makeRec("9", "1073741824")
		input := makeRec("8.6", "1Gi")

		got := proc.processOwned(vpa, input, prevRec, false)
		require.Len(t, got.ContainerRecommendations, 1)
		c := got.ContainerRecommendations[0]
		assert.Equal(t, "9", c.Target.Cpu().String())
		assert.Equal(t,
			reflect.ValueOf(prevRec.ContainerRecommendations[0].Target).Pointer(),
			reflect.ValueOf(c.Target).Pointer(),
			"should reuse prevRec ResourceList when humanizeMemory is disabled",
		)
	})
}
