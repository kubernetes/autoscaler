/*
Copyright 2018 The Kubernetes Authors.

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

package logic

import (
	"reflect"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"

	vpa_types "k8s.io/autoscaler/vertical-pod-autoscaler/pkg/apis/autoscaling.k8s.io/v1"
	"k8s.io/autoscaler/vertical-pod-autoscaler/pkg/recommender/model"
	vpa_utils "k8s.io/autoscaler/vertical-pod-autoscaler/pkg/utils/vpa"
)

func TestMinResourcesApplied(t *testing.T) {
	minCPUMillicores := 25.
	minMemoryMb := 250.
	constCPUEstimator := NewConstCPUEstimator(model.CPUAmountFromCores(0.001))
	constMemoryEstimator := NewConstMemoryEstimator(model.MemoryAmountFromBytes(1e6))

	recommender := podResourceRecommender{
		targetCPU:        constCPUEstimator,
		targetMemory:     constMemoryEstimator,
		lowerBoundCPU:    constCPUEstimator,
		lowerBoundMemory: constMemoryEstimator,
		upperBoundCPU:    constCPUEstimator,
		upperBoundMemory: constMemoryEstimator,
		minCPUMillicores: minCPUMillicores,
		minMemoryMb:      minMemoryMb,
	}

	containerNameToAggregateStateMap := model.ContainerNameToAggregateStateMap{
		"container-1": &model.AggregateContainerState{},
	}

	recommendedResources := recommender.GetRecommendedPodResources(containerNameToAggregateStateMap)
	assert.Equal(t, model.CPUAmountFromCores(minCPUMillicores/1000), recommendedResources["container-1"].Target[model.ResourceCPU])
	assert.Equal(t, model.MemoryAmountFromBytes(minMemoryMb*1024*1024), recommendedResources["container-1"].Target[model.ResourceMemory])
}

func TestMinResourcesSplitAcrossContainers(t *testing.T) {
	minCPUMillicores := 25.
	minMemoryMb := 250.
	constCPUEstimator := NewConstCPUEstimator(model.CPUAmountFromCores(0.001))
	constMemoryEstimator := NewConstMemoryEstimator(model.MemoryAmountFromBytes(1e6))

	recommender := podResourceRecommender{
		targetCPU:        constCPUEstimator,
		targetMemory:     constMemoryEstimator,
		lowerBoundCPU:    constCPUEstimator,
		lowerBoundMemory: constMemoryEstimator,
		upperBoundCPU:    constCPUEstimator,
		upperBoundMemory: constMemoryEstimator,
		minCPUMillicores: minCPUMillicores,
		minMemoryMb:      minMemoryMb,
	}

	containerNameToAggregateStateMap := model.ContainerNameToAggregateStateMap{
		"container-1": &model.AggregateContainerState{},
		"container-2": &model.AggregateContainerState{},
	}

	recommendedResources := recommender.GetRecommendedPodResources(containerNameToAggregateStateMap)
	assert.Equal(t, model.CPUAmountFromCores((minCPUMillicores/1000)/2), recommendedResources["container-1"].Target[model.ResourceCPU])
	assert.Equal(t, model.CPUAmountFromCores((minCPUMillicores/1000)/2), recommendedResources["container-2"].Target[model.ResourceCPU])
	assert.Equal(t, model.MemoryAmountFromBytes((minMemoryMb*1024*1024)/2), recommendedResources["container-1"].Target[model.ResourceMemory])
	assert.Equal(t, model.MemoryAmountFromBytes((minMemoryMb*1024*1024)/2), recommendedResources["container-2"].Target[model.ResourceMemory])
}

func TestControlledResourcesFiltered(t *testing.T) {
	constCPUEstimator := NewConstCPUEstimator(model.CPUAmountFromCores(0.001))
	constMemoryEstimator := NewConstMemoryEstimator(model.MemoryAmountFromBytes(1e6))

	recommender := podResourceRecommender{
		targetCPU:        constCPUEstimator,
		targetMemory:     constMemoryEstimator,
		lowerBoundCPU:    constCPUEstimator,
		lowerBoundMemory: constMemoryEstimator,
		upperBoundCPU:    constCPUEstimator,
		upperBoundMemory: constMemoryEstimator,
	}

	containerName := "container-1"
	containerNameToAggregateStateMap := model.ContainerNameToAggregateStateMap{
		containerName: &model.AggregateContainerState{
			ControlledResources: &[]model.ResourceName{model.ResourceMemory},
		},
	}

	recommendedResources := recommender.GetRecommendedPodResources(containerNameToAggregateStateMap)
	assert.Contains(t, recommendedResources[containerName].Target, model.ResourceMemory)
	assert.Contains(t, recommendedResources[containerName].LowerBound, model.ResourceMemory)
	assert.Contains(t, recommendedResources[containerName].UpperBound, model.ResourceMemory)
	assert.NotContains(t, recommendedResources[containerName].Target, model.ResourceCPU)
	assert.NotContains(t, recommendedResources[containerName].LowerBound, model.ResourceCPU)
	assert.NotContains(t, recommendedResources[containerName].UpperBound, model.ResourceCPU)
}

func TestControlledResourcesFilteredDefault(t *testing.T) {
	constCPUEstimator := NewConstCPUEstimator(model.CPUAmountFromCores(0.001))
	constMemoryEstimator := NewConstMemoryEstimator(model.MemoryAmountFromBytes(1e6))

	recommender := podResourceRecommender{
		targetCPU:        constCPUEstimator,
		targetMemory:     constMemoryEstimator,
		lowerBoundCPU:    constCPUEstimator,
		lowerBoundMemory: constMemoryEstimator,
		upperBoundCPU:    constCPUEstimator,
		upperBoundMemory: constMemoryEstimator,
	}

	containerName := "container-1"
	containerNameToAggregateStateMap := model.ContainerNameToAggregateStateMap{
		containerName: &model.AggregateContainerState{
			ControlledResources: &[]model.ResourceName{model.ResourceMemory, model.ResourceCPU},
		},
	}

	recommendedResources := recommender.GetRecommendedPodResources(containerNameToAggregateStateMap)
	assert.Contains(t, recommendedResources[containerName].Target, model.ResourceMemory)
	assert.Contains(t, recommendedResources[containerName].LowerBound, model.ResourceMemory)
	assert.Contains(t, recommendedResources[containerName].UpperBound, model.ResourceMemory)
	assert.Contains(t, recommendedResources[containerName].Target, model.ResourceCPU)
	assert.Contains(t, recommendedResources[containerName].LowerBound, model.ResourceCPU)
	assert.Contains(t, recommendedResources[containerName].UpperBound, model.ResourceCPU)
}

func TestMapToListOfRecommendedContainerResources(t *testing.T) {
	cases := []struct {
		name         string
		resources    RecommendedPodResources
		expectedLast []string
	}{
		{
			name: "All recommendations sorted",
			resources: RecommendedPodResources{
				"a-container": RecommendedContainerResources{Target: model.Resources{model.ResourceCPU: model.CPUAmountFromCores(1), model.ResourceMemory: model.MemoryAmountFromBytes(1e6)}},
				"b-container": RecommendedContainerResources{Target: model.Resources{model.ResourceCPU: model.CPUAmountFromCores(2), model.ResourceMemory: model.MemoryAmountFromBytes(2e6)}},
				"c-container": RecommendedContainerResources{Target: model.Resources{model.ResourceCPU: model.CPUAmountFromCores(3), model.ResourceMemory: model.MemoryAmountFromBytes(3e6)}},
				"d-container": RecommendedContainerResources{Target: model.Resources{model.ResourceCPU: model.CPUAmountFromCores(4), model.ResourceMemory: model.MemoryAmountFromBytes(4e6)}},
			},
			expectedLast: []string{
				"a-container",
				"b-container",
				"c-container",
				"d-container",
			},
		},
		{
			name: "All recommendations unsorted",
			resources: RecommendedPodResources{
				"b-container": RecommendedContainerResources{Target: model.Resources{model.ResourceCPU: model.CPUAmountFromCores(1), model.ResourceMemory: model.MemoryAmountFromBytes(1e6)}},
				"a-container": RecommendedContainerResources{Target: model.Resources{model.ResourceCPU: model.CPUAmountFromCores(2), model.ResourceMemory: model.MemoryAmountFromBytes(2e6)}},
				"d-container": RecommendedContainerResources{Target: model.Resources{model.ResourceCPU: model.CPUAmountFromCores(3), model.ResourceMemory: model.MemoryAmountFromBytes(3e6)}},
				"c-container": RecommendedContainerResources{Target: model.Resources{model.ResourceCPU: model.CPUAmountFromCores(4), model.ResourceMemory: model.MemoryAmountFromBytes(4e6)}},
			},
			expectedLast: []string{
				"a-container",
				"b-container",
				"c-container",
				"d-container",
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			outRecommendations := MapToListOfRecommendedContainerResources(tc.resources, RecommendationFormat{RoundCPUMillicores: 1, RoundMemoryBytes: 1})
			for i, outRecommendation := range outRecommendations.ContainerRecommendations {
				containerName := tc.expectedLast[i]
				assert.Equal(t, containerName, outRecommendation.ContainerName)
				// also check that the recommendation is not changed
				assert.Equal(t, int64(tc.resources[containerName].Target[model.ResourceCPU]), outRecommendation.Target.Cpu().MilliValue())
				assert.Equal(t, int64(tc.resources[containerName].Target[model.ResourceMemory]), outRecommendation.Target.Memory().Value())
			}
		})
	}
}

func TestGetRecommendedPodResourcesListParity(t *testing.T) {
	recommender := &podResourceRecommender{
		targetCPU:        NewConstCPUEstimator(model.CPUAmountFromCores(0.5)),
		targetMemory:     NewConstMemoryEstimator(model.MemoryAmountFromBytes(1503238554)), // humanizes to 1.40Gi
		lowerBoundCPU:    NewConstCPUEstimator(model.CPUAmountFromCores(0.25)),
		lowerBoundMemory: NewConstMemoryEstimator(model.MemoryAmountFromBytes(1073741823)), // humanizes to 1024.00Mi
		upperBoundCPU:    NewConstCPUEstimator(model.CPUAmountFromCores(1.25)),
		upperBoundMemory: NewConstMemoryEstimator(model.MemoryAmountFromBytes(1503238554)),
		minCPUMillicores: 100,
		minMemoryMb:      128,
	}

	cpuOnly := []model.ResourceName{model.ResourceCPU}
	memOnly := []model.ResourceName{model.ResourceMemory}
	none := []model.ResourceName{}
	aggMap := model.ContainerNameToAggregateStateMap{
		"z-container": {},
		"a-container": {ControlledResources: &cpuOnly},
		"m-container": {ControlledResources: &memOnly},
		"e-container": {ControlledResources: &none},
	}

	formats := []RecommendationFormat{
		{HumanizeMemory: false, RoundCPUMillicores: 1, RoundMemoryBytes: 1},
		{HumanizeMemory: false, RoundCPUMillicores: 0, RoundMemoryBytes: 0},
		{HumanizeMemory: false, RoundCPUMillicores: 10, RoundMemoryBytes: 1048576},
		{HumanizeMemory: true, RoundCPUMillicores: 1, RoundMemoryBytes: 1},
	}

	for _, format := range formats {
		expected := MapToListOfRecommendedContainerResources(recommender.GetRecommendedPodResources(aggMap), format)
		gotFresh := recommender.GetRecommendedPodResourcesListWithPrev(aggMap, format, nil)
		assert.Equal(t, expected, gotFresh)

		// Passing prevRec must produce identical values and leave prevRec completely unmutated.
		prevSnap := gotFresh.DeepCopy()
		gotReused := recommender.GetRecommendedPodResourcesListWithPrev(aggMap, format, gotFresh)
		assert.Equal(t, expected, gotReused)
		assert.Equal(t, prevSnap, gotFresh)

		// Even when prevRec has stale/humanized strings, HumanizeMemory=true must not reuse stale strings.
		if format.HumanizeMemory {
			stalePrev := &vpa_types.RecommendedPodResources{
				ContainerRecommendations: []vpa_types.RecommendedContainerResources{
					{
						ContainerName: "z-container",
						Target: corev1.ResourceList{
							corev1.ResourceCPU:    *resource.NewScaledQuantity(500, -3),
							corev1.ResourceMemory: *resource.NewQuantity(1503238554, resource.BinarySI),
						},
					},
				},
			}
			gotHumanized := recommender.GetRecommendedPodResourcesListWithPrev(aggMap, format, stalePrev)
			assert.Equal(t, expected, gotHumanized)
			expTargetMem := expected.ContainerRecommendations[3].Target[corev1.ResourceMemory]
			expLowerMem := expected.ContainerRecommendations[3].LowerBound[corev1.ResourceMemory]
			targetMem := gotHumanized.ContainerRecommendations[3].Target[corev1.ResourceMemory]
			lowerMem := gotHumanized.ContainerRecommendations[3].LowerBound[corev1.ResourceMemory]
			assert.Equal(t, expTargetMem.String(), targetMem.String())
			assert.Equal(t, expLowerMem.String(), lowerMem.String())
		}
	}

	// Empty map returns non-nil empty ContainerRecommendations slice.
	empty := recommender.GetRecommendedPodResourcesListWithPrev(model.ContainerNameToAggregateStateMap{}, formats[0], nil)
	assert.NotNil(t, empty)
	assert.NotNil(t, empty.ContainerRecommendations)
	assert.Empty(t, empty.ContainerRecommendations)
}

func TestGetRecommendedPodResourcesListWithPrevAndPolicyParityAndInterning(t *testing.T) {
	recommender := &podResourceRecommender{
		targetCPU:        NewConstCPUEstimator(model.CPUAmountFromCores(0.5)),
		targetMemory:     NewConstMemoryEstimator(model.MemoryAmountFromBytes(512 * 1024 * 1024)),
		lowerBoundCPU:    NewConstCPUEstimator(model.CPUAmountFromCores(0.1)),
		lowerBoundMemory: NewConstMemoryEstimator(model.MemoryAmountFromBytes(64 * 1024 * 1024)),
		upperBoundCPU:    NewConstCPUEstimator(model.CPUAmountFromCores(2.5)),
		upperBoundMemory: NewConstMemoryEstimator(model.MemoryAmountFromBytes(2 * 1024 * 1024 * 1024)),
		minCPUMillicores: 25,
		minMemoryMb:      64,
	}

	cpuOnly := []model.ResourceName{model.ResourceCPU}
	memOnly := []model.ResourceName{model.ResourceMemory}
	aggMap := model.ContainerNameToAggregateStateMap{
		"app":     {},
		"sidecar": {ControlledResources: &cpuOnly},
		"cache":   {ControlledResources: &memOnly},
	}
	policy := &vpa_types.PodResourcePolicy{
		ContainerPolicies: []vpa_types.ContainerResourcePolicy{
			{
				ContainerName: "app",
				MinAllowed: corev1.ResourceList{
					corev1.ResourceCPU:    resource.MustParse("200m"),
					corev1.ResourceMemory: resource.MustParse("128Mi"),
				},
				MaxAllowed: corev1.ResourceList{
					corev1.ResourceCPU:    resource.MustParse("1"),
					corev1.ResourceMemory: resource.MustParse("0"), // explicit zero disables globalMax
				},
			},
			{
				ContainerName: "*",
				MinAllowed: corev1.ResourceList{
					corev1.ResourceCPU: resource.MustParse("150m"),
				},
			},
		},
	}
	globalMax := corev1.ResourceList{
		corev1.ResourceCPU:    resource.MustParse("4"),
		corev1.ResourceMemory: resource.MustParse("1Gi"),
	}

	formats := []RecommendationFormat{
		{HumanizeMemory: false, RoundCPUMillicores: 1, RoundMemoryBytes: 1},
		{HumanizeMemory: false, RoundCPUMillicores: 10, RoundMemoryBytes: 1048576},
		{HumanizeMemory: true, RoundCPUMillicores: 1, RoundMemoryBytes: 1},
	}

	for _, format := range formats {
		raw := MapToListOfRecommendedContainerResources(recommender.GetRecommendedPodResources(aggMap), format)
		expected, err := vpa_utils.ApplyVPAPolicy(raw, policy, globalMax)
		assert.NoError(t, err)

		interner := NewResourceListInterner(16)
		got1 := recommender.GetRecommendedPodResourcesListWithPrevAndPolicy(aggMap, format, nil, policy, globalMax, interner)
		assert.Equal(t, expected, got1)

		// UncappedTarget must remain uncapped while Target/Lower/Upper are capped.
		assert.Equal(t, expected.ContainerRecommendations[0].UncappedTarget, got1.ContainerRecommendations[0].UncappedTarget)

		// Second VPA with identical quantities shares exact map pointers via interner when !HumanizeMemory.
		got2 := recommender.GetRecommendedPodResourcesListWithPrevAndPolicy(aggMap, format, nil, policy, globalMax, interner)
		assert.Equal(t, expected, got2)
		if !format.HumanizeMemory {
			for i := range got1.ContainerRecommendations {
				assert.Equal(t, reflect.ValueOf(got1.ContainerRecommendations[i].Target).Pointer(), reflect.ValueOf(got2.ContainerRecommendations[i].Target).Pointer())
				assert.Equal(t, reflect.ValueOf(got1.ContainerRecommendations[i].UncappedTarget).Pointer(), reflect.ValueOf(got2.ContainerRecommendations[i].UncappedTarget).Pointer())
				assert.Equal(t, reflect.ValueOf(got1.ContainerRecommendations[i].LowerBound).Pointer(), reflect.ValueOf(got2.ContainerRecommendations[i].LowerBound).Pointer())
				assert.Equal(t, reflect.ValueOf(got1.ContainerRecommendations[i].UpperBound).Pointer(), reflect.ValueOf(got2.ContainerRecommendations[i].UpperBound).Pointer())
			}

			// Steady-state tick reusing prevRec must return prevRec pointer directly with 0 allocs.
			reused := recommender.GetRecommendedPodResourcesListWithPrevAndPolicy(aggMap, format, got1, policy, globalMax, interner)
			assert.Same(t, got1, reused)
		}
	}

	// Verify 0 allocations in steady-state tick with interner and prevRec.
	fmt0 := formats[0]
	interner := NewResourceListInterner(16)
	steady := recommender.GetRecommendedPodResourcesListWithPrevAndPolicy(aggMap, fmt0, nil, policy, globalMax, interner)
	allocs := testing.AllocsPerRun(100, func() {
		out := recommender.GetRecommendedPodResourcesListWithPrevAndPolicy(aggMap, fmt0, steady, policy, globalMax, interner)
		if out != steady {
			t.Fatalf("expected steady prevRec pointer reuse")
		}
	})
	assert.Zero(t, allocs, "steady-state fused recommendation must perform 0 allocations")

	// Concurrent interner access under -race.
	concInterner := NewResourceListInterner(8)
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			var prev *vpa_types.RecommendedPodResources
			for range 50 {
				prev = recommender.GetRecommendedPodResourcesListWithPrevAndPolicy(aggMap, fmt0, prev, policy, globalMax, concInterner)
			}
		})
	}
	wg.Wait()

	// Verify SliceFusedPolicyPodResourceRecommender parity and 0 steady-state allocs.
	var sliceRec SliceFusedPolicyPodResourceRecommender = recommender
	entries := make([]model.AggregateStateEntry, 0, len(aggMap))
	for name, state := range aggMap {
		entries = append(entries, model.AggregateStateEntry{ContainerName: name, State: state})
	}
	sliceSteady := sliceRec.GetRecommendedPodResourcesSliceWithPrevAndPolicy(entries, fmt0, nil, policy, globalMax, interner)
	assert.Equal(t, steady, sliceSteady)
	sliceAllocs := testing.AllocsPerRun(100, func() {
		out := sliceRec.GetRecommendedPodResourcesSliceWithPrevAndPolicy(entries, fmt0, sliceSteady, policy, globalMax, interner)
		if out != sliceSteady {
			t.Fatalf("expected steady prevRec pointer reuse in slice path")
		}
	})
	assert.Zero(t, sliceAllocs, "steady-state slice fused recommendation must perform 0 allocations")
}

func TestResolveResourceListPrevFirstSkipsInterner(t *testing.T) {
	interner := NewResourceListInterner(16)
	prevMap := corev1.ResourceList{
		corev1.ResourceCPU:    *resource.NewMilliQuantity(250, resource.DecimalSI),
		corev1.ResourceMemory: *resource.NewQuantity(128*1024*1024, resource.BinarySI),
	}
	cpuQ := prevMap[corev1.ResourceCPU]
	memQ := prevMap[corev1.ResourceMemory]

	var got corev1.ResourceList
	allocs := testing.AllocsPerRun(50, func() {
		got = resolveResourceListNoSiblings(interner, prevMap, nil, nil, nil, true, cpuQ, true, memQ)
	})
	assert.Zero(t, allocs, "prev match should allocate 0 bytes and bypass interner")
	assert.Equal(t, reflect.ValueOf(prevMap).Pointer(), reflect.ValueOf(got).Pointer())
}
