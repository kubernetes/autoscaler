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
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	featuregatetesting "k8s.io/component-base/featuregate/testing"

	"k8s.io/autoscaler/vertical-pod-autoscaler/pkg/features"
	"k8s.io/autoscaler/vertical-pod-autoscaler/pkg/recommender/model"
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

// The container needs 6 * 1.15 = 6.9 cores and GB in total. Its extra node
// allocatable resources are taken out of that, down to the minimum.
func TestExtraNodeAllocatableResourcesTakenOutOfRecommendation(t *testing.T) {
	// The default settings of the recommender.
	config := RecommendationConfig{
		SafetyMarginFraction:       0.15,
		PodMinCPUMillicores:        25,
		PodMinMemoryMb:             250,
		TargetCPUPercentile:        0.9,
		LowerBoundCPUPercentile:    0.5,
		UpperBoundCPUPercentile:    0.95,
		ConfidenceIntervalCPU:      defaultConfidenceInterval,
		TargetMemoryPercentile:     0.9,
		LowerBoundMemoryPercentile: 0.5,
		UpperBoundMemoryPercentile: 0.95,
		ConfidenceIntervalMemory:   defaultConfidenceInterval,
	}
	// A container that used 6 cores and 6 GB every minute of one week.
	s := model.NewAggregateContainerState()
	for minutes := 0; minutes <= 7*24*60; minutes++ {
		timestamp := anyTime.Add(time.Duration(minutes) * time.Minute)
		s.AddSample(&model.ContainerUsageSample{MeasureStart: timestamp, Usage: model.CPUAmountFromCores(6), Resource: model.ResourceCPU})
		s.AddSample(&model.ContainerUsageSample{MeasureStart: timestamp, Usage: model.MemoryAmountFromBytes(6e9), Resource: model.ResourceMemory})
	}
	recommend := func(t *testing.T, gateEnabled bool, extra model.Resources) RecommendedContainerResources {
		featuregatetesting.SetFeatureGateDuringTest(t, features.MutableFeatureGate, features.ExtraNodeAllocatableResources, gateEnabled)
		s.MinExtraNodeAllocatable = extra
		return CreatePodResourceRecommender(config).GetRecommendedPodResources(model.ContainerNameToAggregateStateMap{"container-1": s})["container-1"]
	}
	total := recommend(t, true, nil)
	maxRelativeError := 0.05 // Allow 5% relative error to account for histogram rounding.
	assert.InEpsilon(t, 6.9, model.CoresFromCPUAmount(total.Target[model.ResourceCPU]), maxRelativeError)
	assert.InEpsilon(t, 6.9e9, model.BytesFromMemoryAmount(total.Target[model.ResourceMemory]), maxRelativeError)
	minimum := model.Resources{
		model.ResourceCPU:    model.CPUAmountFromCores(0.025),
		model.ResourceMemory: model.MemoryAmountFromBytes(250 * 1024 * 1024),
	}

	four := model.Resources{model.ResourceCPU: model.CPUAmountFromCores(4), model.ResourceMemory: model.MemoryAmountFromBytes(4e9)}
	ten := model.Resources{model.ResourceCPU: model.CPUAmountFromCores(10), model.ResourceMemory: model.MemoryAmountFromBytes(10e9)}
	minusFour := func(resources model.Resources) model.Resources {
		return model.Resources{
			model.ResourceCPU:    resources[model.ResourceCPU] - four[model.ResourceCPU],
			model.ResourceMemory: resources[model.ResourceMemory] - four[model.ResourceMemory],
		}
	}
	testCases := []struct {
		name        string
		gateEnabled bool
		extra       model.Resources
		want        RecommendedContainerResources
	}{
		{
			name:        "extra resources below the recommendation",
			gateEnabled: true,
			extra:       four,
			want:        RecommendedContainerResources{Target: minusFour(total.Target), LowerBound: minusFour(total.LowerBound), UpperBound: minusFour(total.UpperBound)},
		},
		{
			name:        "extra resources above the recommendation",
			gateEnabled: true,
			extra:       ten,
			want:        RecommendedContainerResources{Target: minimum, LowerBound: minimum, UpperBound: minimum},
		},
		{
			name:  "feature gate disabled",
			extra: four,
			want:  total,
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, recommend(t, tc.gateEnabled, tc.extra))
		})
	}
}
