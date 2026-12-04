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

package model

import (
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"

	vpa_types "k8s.io/autoscaler/vertical-pod-autoscaler/pkg/apis/autoscaling.k8s.io/v1"
	"k8s.io/autoscaler/vertical-pod-autoscaler/pkg/utils/test"
)

var (
	anyTime = time.Unix(0, 0)
)

func TestMergeAggregateContainerState(t *testing.T) {
	containersInitialAggregateState := ContainerNameToAggregateStateMap{}
	containersInitialAggregateState["test"] = NewAggregateContainerState()
	vpa := NewVpa(VpaID{}, nil, anyTime)
	vpa.ContainersInitialAggregateState = containersInitialAggregateState

	containerNameToAggregateStateMap := ContainerNameToAggregateStateMap{}
	vpa.MergeCheckpointedState(containerNameToAggregateStateMap)

	assert.Contains(t, containerNameToAggregateStateMap, "test")
}

func TestUpdateConditions(t *testing.T) {
	cases := []struct {
		name               string
		podsMatched        bool
		hasRecommendation  bool
		expectedConditions []vpa_types.VerticalPodAutoscalerCondition
		expectedAbsent     []vpa_types.VerticalPodAutoscalerConditionType
	}{
		{
			name:              "Has recommendation",
			podsMatched:       true,
			hasRecommendation: true,
			expectedConditions: []vpa_types.VerticalPodAutoscalerCondition{
				{
					Type:    vpa_types.RecommendationProvided,
					Status:  corev1.ConditionTrue,
					Reason:  "",
					Message: "",
				},
			},
			expectedAbsent: []vpa_types.VerticalPodAutoscalerConditionType{vpa_types.NoPodsMatched},
		}, {
			name:              "Has recommendation but no pods matched",
			podsMatched:       false,
			hasRecommendation: true,
			expectedConditions: []vpa_types.VerticalPodAutoscalerCondition{
				{
					Type:    vpa_types.RecommendationProvided,
					Status:  corev1.ConditionTrue,
					Reason:  "",
					Message: "",
				}, {
					Type:    vpa_types.NoPodsMatched,
					Status:  corev1.ConditionTrue,
					Reason:  "NoPodsMatched",
					Message: "No pods match this VPA object",
				},
			},
		}, {
			name:              "No recommendation but pods matched",
			podsMatched:       true,
			hasRecommendation: false,
			expectedConditions: []vpa_types.VerticalPodAutoscalerCondition{
				{
					Type:    vpa_types.RecommendationProvided,
					Status:  corev1.ConditionFalse,
					Reason:  "",
					Message: "",
				},
			},
			expectedAbsent: []vpa_types.VerticalPodAutoscalerConditionType{vpa_types.NoPodsMatched},
		}, {
			name:              "No recommendation no pods matched",
			podsMatched:       false,
			hasRecommendation: false,
			expectedConditions: []vpa_types.VerticalPodAutoscalerCondition{
				{
					Type:    vpa_types.RecommendationProvided,
					Status:  corev1.ConditionFalse,
					Reason:  "NoPodsMatched",
					Message: "No pods match this VPA object",
				}, {
					Type:    vpa_types.NoPodsMatched,
					Status:  corev1.ConditionTrue,
					Reason:  "NoPodsMatched",
					Message: "No pods match this VPA object",
				},
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			containerName := "container"
			vpa := NewVpa(VpaID{Namespace: "test-namespace", VpaName: "my-favourite-vpa"}, labels.Nothing(), time.Unix(0, 0))
			if tc.hasRecommendation {
				vpa.SetRecommendationDirect(test.Recommendation().WithContainer(containerName).WithTarget("5", "200").Get())
			}
			vpa.UpdateConditions(tc.podsMatched)
			conditions := vpa.GetConditionsMap()
			for _, condition := range tc.expectedConditions {
				assert.Contains(t, conditions, condition.Type)
				actualCondition := conditions[condition.Type]
				assert.Equal(t, condition.Status, actualCondition.Status, "Condition: %v", condition.Type)
				assert.Equal(t, condition.Reason, actualCondition.Reason, "Condition: %v", condition.Type)
				assert.Equal(t, condition.Message, actualCondition.Message, "Condition: %v", condition.Type)
				if condition.Status == corev1.ConditionTrue {
					assert.True(t, vpa.ConditionActive(condition.Type))
				} else {
					assert.False(t, vpa.ConditionActive(condition.Type))
				}
			}
			for _, condition := range tc.expectedAbsent {
				assert.NotContains(t, conditions, condition)
				assert.False(t, vpa.ConditionActive(condition))
			}
		})
	}
}

func TestUpdateRecommendation(t *testing.T) {
	type simpleRec struct {
		cpu, mem string
	}
	cases := []struct {
		name           string
		containers     map[string]*simpleRec
		recommendation *vpa_types.RecommendedPodResources
		expectedLast   map[string]corev1.ResourceList
	}{
		{
			name:       "New recommendation",
			containers: map[string]*simpleRec{"test-container": nil, "second-container": nil},
			recommendation: &vpa_types.RecommendedPodResources{
				ContainerRecommendations: []vpa_types.RecommendedContainerResources{
					test.Recommendation().WithContainer("test-container").WithTarget("5", "200").GetContainerResources(),
					test.Recommendation().WithContainer("second-container").WithTarget("200m", "3000").GetContainerResources(),
				}},
			expectedLast: map[string]corev1.ResourceList{
				"test-container":   test.Resources("5", "200"),
				"second-container": test.Resources("200m", "3000"),
			},
		}, {
			name:       "One recommendation updated",
			containers: map[string]*simpleRec{"test-container": {"5", "200"}, "second-container": {"200m", "3000"}},
			recommendation: &vpa_types.RecommendedPodResources{
				ContainerRecommendations: []vpa_types.RecommendedContainerResources{
					test.Recommendation().WithContainer("test-container").WithTarget("10", "200").GetContainerResources(),
				}},
			expectedLast: map[string]corev1.ResourceList{
				"test-container":   test.Resources("10", "200"),
				"second-container": test.Resources("200m", "3000"),
			},
		}, {
			name:           "Recommendation for container missing",
			containers:     map[string]*simpleRec{"test-container": nil, "second-container": nil},
			recommendation: test.Recommendation().WithContainer("test-container").WithTarget("5", "200").Get(),
			expectedLast: map[string]corev1.ResourceList{
				"test-container": test.Resources("5", "200"),
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			namespace := "test-namespace"
			vpa := NewVpa(VpaID{Namespace: namespace, VpaName: "my-favourite-vpa"}, labels.Nothing(), anyTime)
			for container, rec := range tc.containers {
				state := &AggregateContainerState{}
				if rec != nil {
					state.lastRecommendation = corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse(rec.cpu),
						corev1.ResourceMemory: resource.MustParse(rec.mem),
					}
				}

				vpa.putInternalAgg(aggregateStateKey{
					namespace:     namespace,
					containerName: container,
				}, state)
			}
			vpa.UpdateRecommendation(tc.recommendation)
			assert.Equal(t, vpa.GetRecommendation(), tc.recommendation)
			vpa.forEachAggregation(func(containerName string, state *AggregateContainerState) {
				expected, ok := tc.expectedLast[containerName]
				if !ok {
					assert.Nil(t, state.lastRecommendation)
				} else {
					assert.Equal(t, expected, state.lastRecommendation)
				}
			})
		})
	}
}

func TestUseAggregationIfMatching(t *testing.T) {
	modeOff := vpa_types.UpdateModeOff
	modeRecreate := vpa_types.UpdateModeRecreate
	scalingModeAuto := vpa_types.ContainerScalingModeAuto
	scalingModeOff := vpa_types.ContainerScalingModeOff
	cases := []struct {
		name                        string
		aggregations                []string
		vpaSelector                 string
		resourcePolicy              *vpa_types.PodResourcePolicy
		updateMode                  *vpa_types.UpdateMode
		container                   string
		containerLabels             map[string]string
		expectedUpdateMode          *vpa_types.UpdateMode
		expectedNeedsRecommendation map[string]bool
	}{
		{
			name:                        "First matching aggregation",
			aggregations:                []string{},
			vpaSelector:                 testSelectorStr,
			updateMode:                  &modeOff,
			container:                   "test-container",
			containerLabels:             testLabels,
			expectedNeedsRecommendation: map[string]bool{"test-container": true},
			expectedUpdateMode:          &modeOff,
		}, {
			name:                        "New matching aggregation",
			aggregations:                []string{"test-container"},
			vpaSelector:                 testSelectorStr,
			updateMode:                  &modeRecreate,
			container:                   "second-container",
			containerLabels:             testLabels,
			expectedNeedsRecommendation: map[string]bool{"test-container": true, "second-container": true},
			expectedUpdateMode:          &modeRecreate,
		}, {
			name:                        "Existing matching aggregation",
			aggregations:                []string{"test-container"},
			vpaSelector:                 testSelectorStr,
			updateMode:                  &modeOff,
			container:                   "test-container",
			containerLabels:             testLabels,
			expectedNeedsRecommendation: map[string]bool{"test-container": true},
			expectedUpdateMode:          &modeOff,
		}, {
			name:                        "Aggregation not matching",
			aggregations:                []string{"test-container"},
			vpaSelector:                 testSelectorStr,
			updateMode:                  &modeRecreate,
			container:                   "second-container",
			containerLabels:             map[string]string{"different": "labels"},
			expectedNeedsRecommendation: map[string]bool{"test-container": true},
			expectedUpdateMode:          nil,
		}, {
			name:         "New matching aggregation with scaling mode Off",
			aggregations: []string{"test-container"},
			vpaSelector:  testSelectorStr,
			resourcePolicy: &vpa_types.PodResourcePolicy{
				ContainerPolicies: []vpa_types.ContainerResourcePolicy{
					{
						ContainerName: "second-container",
						Mode:          &scalingModeOff,
					},
				},
			},
			updateMode:                  &modeRecreate,
			container:                   "second-container",
			containerLabels:             testLabels,
			expectedNeedsRecommendation: map[string]bool{"second-container": false, "test-container": true},
			expectedUpdateMode:          &modeRecreate,
		}, {
			name:         "New matching aggregation with default scaling mode Off",
			aggregations: []string{"test-container"},
			vpaSelector:  testSelectorStr,
			resourcePolicy: &vpa_types.PodResourcePolicy{
				ContainerPolicies: []vpa_types.ContainerResourcePolicy{
					{
						ContainerName: "*",
						Mode:          &scalingModeOff,
					},
				},
			},
			updateMode:                  &modeRecreate,
			container:                   "second-container",
			containerLabels:             testLabels,
			expectedNeedsRecommendation: map[string]bool{"second-container": false, "test-container": false},
			expectedUpdateMode:          &modeRecreate,
		}, {
			name:         "New matching aggregation with scaling mode Off with default Auto",
			aggregations: []string{"test-container"},
			vpaSelector:  testSelectorStr,
			resourcePolicy: &vpa_types.PodResourcePolicy{
				ContainerPolicies: []vpa_types.ContainerResourcePolicy{
					{
						ContainerName: "*",
						Mode:          &scalingModeAuto,
					},
					{
						ContainerName: "second-container",
						Mode:          &scalingModeOff,
					},
				},
			},
			updateMode:                  &modeRecreate,
			container:                   "second-container",
			containerLabels:             testLabels,
			expectedNeedsRecommendation: map[string]bool{"second-container": false, "test-container": true},
			expectedUpdateMode:          &modeRecreate,
		}, {
			name:         "New matching aggregation with scaling mode Auto with default Off",
			aggregations: []string{"test-container"},
			vpaSelector:  testSelectorStr,
			resourcePolicy: &vpa_types.PodResourcePolicy{
				ContainerPolicies: []vpa_types.ContainerResourcePolicy{
					{
						ContainerName: "*",
						Mode:          &scalingModeOff,
					},
					{
						ContainerName: "second-container",
						Mode:          &scalingModeAuto,
					},
				},
			},
			updateMode:                  &modeRecreate,
			container:                   "second-container",
			containerLabels:             testLabels,
			expectedNeedsRecommendation: map[string]bool{"second-container": true, "test-container": false},
			expectedUpdateMode:          &modeRecreate,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			namespace := "test-namespace"
			selector, err := labels.Parse(tc.vpaSelector)
			if !assert.NoError(t, err) {
				t.FailNow()
			}
			vpa := NewVpa(VpaID{Namespace: namespace, VpaName: "my-favourite-vpa"}, selector, anyTime)
			vpa.UpdateMode = tc.updateMode
			key := mockAggregateStateKey{
				namespace:     namespace,
				containerName: tc.container,
				labels:        labels.Set(tc.containerLabels).String(),
			}
			aggregationUnderTest := &AggregateContainerState{}
			for _, container := range tc.aggregations {
				containerKey, aggregation := testAggregation(vpa, container, labels.Set(testLabels).String())
				if vpa.aggregateContainerStates == nil {
					vpa.aggregateContainerStates = make(aggregateContainerStatesMap)
				}
				vpa.aggregateContainerStates[containerKey] = aggregation
				if container == tc.container {
					aggregationUnderTest = aggregation
				}
			}
			vpa.SetResourcePolicy(tc.resourcePolicy)

			vpa.UseAggregationIfMatching(key, aggregationUnderTest)
			assert.Equal(t, len(tc.expectedNeedsRecommendation), vpa.aggregationCount(), "AggregateContainerStates has unexpected size")
			for container, expectedNeedsRecommendation := range tc.expectedNeedsRecommendation {
				found := false
				vpa.forEachAggregation(func(containerName string, state *AggregateContainerState) {
					if containerName == container {
						found = true
						assert.Equal(t, expectedNeedsRecommendation, state.NeedsRecommendation(),
							"Unexpected NeedsRecommendation result for container %s", container)
					}
				})
				assert.True(t, found, "Container %s not found in aggregateContainerStates", container)
			}
			assert.Equal(t, tc.expectedUpdateMode, aggregationUnderTest.GetUpdateMode())
		})
	}
}

func TestDeleteAggregation(t *testing.T) {
	cases := []struct {
		name                     string
		aggregateContainerStates aggregateContainerStatesMap
		delet                    AggregateStateKey
	}{
		{
			name: "delet dis",
			aggregateContainerStates: aggregateContainerStatesMap{
				aggregateStateKey{
					namespace:     "ns",
					containerName: "container",
					labelSetKey:   "labelSetKey",
					labelSetMap:   nil,
				}: &AggregateContainerState{},
			},
			delet: aggregateStateKey{
				namespace:     "ns",
				containerName: "container",
				labelSetKey:   "labelSetKey",
				labelSetMap:   nil,
			},
		},
		{
			name: "no delet",
			delet: aggregateStateKey{
				namespace:     "ns",
				containerName: "container",
				labelSetKey:   "labelSetKey",
				labelSetMap:   nil,
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var vpa Vpa
			for k, agg := range tc.aggregateContainerStates {
				ak := k.(aggregateStateKey)
				vpa.putInternalAgg(ak, agg)
			}
			vpa.DeleteAggregation(tc.delet)
			assert.Equal(t, 0, vpa.aggregationCount())
		})
	}
}

func TestAggregationKeys(t *testing.T) {
	key1 := mockAggregateStateKey{namespace: "ns", containerName: "container", labels: "app=one"}
	key2 := mockAggregateStateKey{namespace: "ns", containerName: "container", labels: "app=two"}
	cases := []struct {
		name                     string
		aggregateContainerStates aggregateContainerStatesMap
		expectedKeys             []AggregateStateKey
	}{
		{name: "nil map"},
		{
			name:                     "empty map",
			aggregateContainerStates: aggregateContainerStatesMap{},
		},
		{
			name: "single aggregation",
			aggregateContainerStates: aggregateContainerStatesMap{
				key1: NewAggregateContainerState(),
			},
			expectedKeys: []AggregateStateKey{key1},
		},
		{
			name: "distinct keys with the same container name",
			aggregateContainerStates: aggregateContainerStatesMap{
				key1: NewAggregateContainerState(),
				key2: NewAggregateContainerState(),
			},
			expectedKeys: []AggregateStateKey{key1, key2},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			vpa := Vpa{aggregateContainerStates: tc.aggregateContainerStates}
			assert.ElementsMatch(t, tc.expectedKeys, slices.Collect(vpa.AggregationKeys()))
		})
	}
}

func TestSetResourcePolicy(t *testing.T) {
	scalingModeAuto := vpa_types.ContainerScalingModeAuto
	scalingModeOff := vpa_types.ContainerScalingModeOff
	cases := []struct {
		name                        string
		containers                  []string
		resourcePolicy              *vpa_types.PodResourcePolicy
		expectedScalingMode         map[string]*vpa_types.ContainerScalingMode
		expectedNeedsRecommendation map[string]bool
	}{
		{
			name:           "Nil policy",
			containers:     []string{"container1"},
			resourcePolicy: nil,
			expectedScalingMode: map[string]*vpa_types.ContainerScalingMode{
				"container1": &scalingModeAuto,
			},
			expectedNeedsRecommendation: map[string]bool{"container1": true},
		}, {
			name:       "Default policy with no scaling mode",
			containers: []string{"container1", "container2"},
			resourcePolicy: &vpa_types.PodResourcePolicy{
				ContainerPolicies: []vpa_types.ContainerResourcePolicy{
					{
						ContainerName: "*",
					},
				},
			},
			expectedScalingMode: map[string]*vpa_types.ContainerScalingMode{
				"container1": &scalingModeAuto, "container2": &scalingModeAuto,
			},
			expectedNeedsRecommendation: map[string]bool{
				"container1": true, "container2": true},
		}, {
			name:       "Default policy with scaling mode auto",
			containers: []string{"container1", "container2"},
			resourcePolicy: &vpa_types.PodResourcePolicy{
				ContainerPolicies: []vpa_types.ContainerResourcePolicy{
					{
						ContainerName: "*",
						Mode:          &scalingModeAuto,
					},
				},
			},
			expectedScalingMode: map[string]*vpa_types.ContainerScalingMode{
				"container1": &scalingModeAuto, "container2": &scalingModeAuto,
			},
			expectedNeedsRecommendation: map[string]bool{
				"container1": true, "container2": true},
		}, {
			name:       "Default policy with scaling mode off",
			containers: []string{"container1", "container2"},
			resourcePolicy: &vpa_types.PodResourcePolicy{
				ContainerPolicies: []vpa_types.ContainerResourcePolicy{
					{
						ContainerName: "*",
						Mode:          &scalingModeOff,
					},
				},
			},
			expectedScalingMode: map[string]*vpa_types.ContainerScalingMode{
				"container1": &scalingModeOff, "container2": &scalingModeOff,
			},
			expectedNeedsRecommendation: map[string]bool{
				"container1": false, "container2": false},
		}, {
			name:       "One container has scaling mode Off",
			containers: []string{"container1", "container2"},
			resourcePolicy: &vpa_types.PodResourcePolicy{
				ContainerPolicies: []vpa_types.ContainerResourcePolicy{
					{
						ContainerName: "container2",
						Mode:          &scalingModeOff,
					},
				},
			},
			expectedScalingMode: map[string]*vpa_types.ContainerScalingMode{
				"container1": &scalingModeAuto, "container2": &scalingModeOff,
			},
			expectedNeedsRecommendation: map[string]bool{
				"container1": true, "container2": false},
		}, {
			name:       "One container has scaling mode Auto with default off",
			containers: []string{"container1", "container2"},
			resourcePolicy: &vpa_types.PodResourcePolicy{
				ContainerPolicies: []vpa_types.ContainerResourcePolicy{
					{
						ContainerName: "*",
						Mode:          &scalingModeOff,
					}, {
						ContainerName: "container2",
						Mode:          &scalingModeAuto,
					},
				},
			},
			expectedScalingMode: map[string]*vpa_types.ContainerScalingMode{
				"container1": &scalingModeOff, "container2": &scalingModeAuto,
			},
			expectedNeedsRecommendation: map[string]bool{
				"container1": false, "container2": true},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			selector, err := labels.Parse(testSelectorStr)
			if !assert.NoError(t, err) {
				t.FailNow()
			}
			vpa := NewVpa(VpaID{Namespace: "test-namespace", VpaName: "my-favourite-vpa"}, selector, anyTime)
			for _, container := range tc.containers {
				containerKey, aggregation := testAggregation(vpa, container, labels.Set(testLabels).String())
				if vpa.aggregateContainerStates == nil {
					vpa.aggregateContainerStates = make(aggregateContainerStatesMap)
				}
				vpa.aggregateContainerStates[containerKey] = aggregation
			}
			vpa.SetResourcePolicy(tc.resourcePolicy)
			assert.Equal(t, tc.resourcePolicy, vpa.ResourcePolicy)
			vpa.forEachAggregation(func(containerName string, state *AggregateContainerState) {
				assert.Equal(t, tc.expectedScalingMode[containerName], state.GetScalingMode(), "Unexpected scaling mode for container %s", containerName)
				assert.Equal(t, tc.expectedNeedsRecommendation[containerName], state.NeedsRecommendation(), "Unexpected needs recommendation for container %s", containerName)
			})
		})
	}
}

func testAggregation(vpa *Vpa, containerName, labels string) (mockAggregateStateKey, *AggregateContainerState) {
	scalingModeAuto := vpa_types.ContainerScalingModeAuto
	containerKey := mockAggregateStateKey{
		namespace:     vpa.ID.Namespace,
		containerName: containerName,
		labels:        labels,
	}
	aggregation := &AggregateContainerState{}
	aggregation.UpdateMode = vpa.UpdateMode
	aggregation.IsUnderVPA = true
	aggregation.ScalingMode = &scalingModeAuto
	return containerKey, aggregation
}

type mockAggregateStateKey struct {
	namespace     string
	containerName string
	labels        string
}

func (k mockAggregateStateKey) Namespace() string {
	return k.namespace
}

func (k mockAggregateStateKey) ContainerName() string {
	return k.containerName
}

func (k mockAggregateStateKey) Labels() labels.Labels {
	// Should return empty on error
	labels, _ := labels.ConvertSelectorToLabelsMap(k.labels)
	return labels
}

func TestAggregateStateScratchParityAndCOW(t *testing.T) {
	selector, err := labels.Parse(testSelectorStr)
	assert.NoError(t, err)

	vpa := NewVpa(VpaID{Namespace: "ns", VpaName: "vpa-scratch"}, selector, anyTime)
	scalingModeOff := vpa_types.ContainerScalingModeOff
	scalingModeAuto := vpa_types.ContainerScalingModeAuto
	vpa.ResourcePolicy = &vpa_types.PodResourcePolicy{
		ContainerPolicies: []vpa_types.ContainerResourcePolicy{
			{ContainerName: "off-container", Mode: &scalingModeOff},
			{ContainerName: "single", Mode: &scalingModeAuto},
		},
	}

	now := time.Unix(1000, 0)
	addSamples := func(agg *AggregateContainerState, cpuCores float64, memBytes float64, ts time.Time) {
		agg.AddSample(&ContainerUsageSample{
			MeasureStart: ts,
			Usage:        CPUAmountFromCores(cpuCores),
			Resource:     ResourceCPU,
		})
		agg.AddSample(&ContainerUsageSample{
			MeasureStart: ts,
			Usage:        MemoryAmountFromBytes(memBytes),
			Resource:     ResourceMemory,
		})
	}

	vpa.aggregateContainerStates = aggregateContainerStatesMap{}

	// Single-contributor container (borrows live histogram until COW).
	singleAgg := NewAggregateContainerState()
	addSamples(singleAgg, 1.5, 256*1024*1024, now)
	vpa.aggregateContainerStates[mockAggregateStateKey{namespace: "ns", containerName: "single", labels: "a=1"}] = singleAgg

	// Multi-contributor container (2 live aggregations + 1 initial checkpoint aggregation).
	multiAgg1 := NewAggregateContainerState()
	addSamples(multiAgg1, 0.5, 128*1024*1024, now)
	multiAgg2 := NewAggregateContainerState()
	addSamples(multiAgg2, 2.0, 512*1024*1024, now.Add(time.Minute))
	multiInit := NewAggregateContainerState()
	addSamples(multiInit, 1.0, 300*1024*1024, now.Add(-time.Minute))
	vpa.aggregateContainerStates[mockAggregateStateKey{namespace: "ns", containerName: "multi", labels: "a=1"}] = multiAgg1
	vpa.aggregateContainerStates[mockAggregateStateKey{namespace: "ns", containerName: "multi", labels: "a=2"}] = multiAgg2
	vpa.ContainersInitialAggregateState["multi"] = multiInit

	// Off-mode container must be skipped by PolicyWithScratch, included by CheckpointWithScratch.
	offAgg := NewAggregateContainerState()
	addSamples(offAgg, 3.0, 64*1024*1024, now)
	vpa.aggregateContainerStates[mockAggregateStateKey{namespace: "ns", containerName: "off-container", labels: "a=1"}] = offAgg

	scratch := NewAggregateStateScratch()

	// 1. Policy-filtered aggregation parity across repeated scratch reuse.
	refAll := vpa.AggregateStateByContainerName()
	for iter := range 3 {
		gotPolicy := vpa.AggregateStateByContainerNameForPolicyWithScratch(scratch)
		assert.NotContains(t, gotPolicy, "off-container")
		assert.Contains(t, gotPolicy, "single")
		assert.Contains(t, gotPolicy, "multi")
		assert.Nil(t, singleAgg.ScalingMode, "live singleAgg ScalingMode must not be mutated")
		assert.NotNil(t, gotPolicy["single"].ScalingMode)
		assert.Equal(t, scalingModeAuto, *gotPolicy["single"].ScalingMode)

		for _, name := range []string{"single", "multi"} {
			assert.True(t, gotPolicy[name].AggregateCPUUsage.Equals(refAll[name].AggregateCPUUsage), "iter %d cpu %s", iter, name)
			assert.True(t, gotPolicy[name].AggregateMemoryPeaks.Equals(refAll[name].AggregateMemoryPeaks), "iter %d mem %s", iter, name)
			assert.Equal(t, refAll[name].TotalSamplesCount, gotPolicy[name].TotalSamplesCount)
			assert.True(t, gotPolicy[name].FirstSampleStart.Equal(refAll[name].FirstSampleStart))
			assert.True(t, gotPolicy[name].LastSampleStart.Equal(refAll[name].LastSampleStart))
		}
	}

	// Verify slice-based AggregateStateEntriesForPolicyWithScratch parity.
	gotEntries := vpa.AggregateStateEntriesForPolicyWithScratch(scratch)
	assert.Len(t, gotEntries, 2)
	for _, entry := range gotEntries {
		assert.Contains(t, []string{"single", "multi"}, entry.ContainerName)
		assert.True(t, entry.State.AggregateCPUUsage.Equals(refAll[entry.ContainerName].AggregateCPUUsage))
		assert.True(t, entry.State.AggregateMemoryPeaks.Equals(refAll[entry.ContainerName].AggregateMemoryPeaks))
	}

	// 2. Checkpoint aggregation includes off-container and COW protects live memory histograms.
	singleMemBefore := singleAgg.AggregateMemoryPeaks.Percentile(0.9)
	gotCheckpoint := vpa.AggregateStateByContainerNameForCheckpointWithScratch(scratch)
	assert.Contains(t, gotCheckpoint, "off-container")
	assert.Contains(t, gotCheckpoint, "single")
	assert.Contains(t, gotCheckpoint, "multi")

	scratch.EnsureOwnedMemoryByState(gotCheckpoint["single"])
	gotCheckpoint["single"].SubtractSample(&ContainerUsageSample{
		MeasureStart: now,
		Usage:        MemoryAmountFromBytes(256 * 1024 * 1024),
		Resource:     ResourceMemory,
	})
	assert.True(t, gotCheckpoint["single"].AggregateMemoryPeaks.IsEmpty(), "scratch memory should have sample subtracted")
	assert.False(t, singleAgg.AggregateMemoryPeaks.IsEmpty(), "live singleAgg memory must remain intact after COW")
	assert.Equal(t, singleMemBefore, singleAgg.AggregateMemoryPeaks.Percentile(0.9))
}

func TestVpaSliceConditionsParityAndCOW(t *testing.T) {
	vpa := NewVpa(VpaID{Namespace: "ns", VpaName: "vpa-conds"}, labels.Nothing(), anyTime)

	// Empty conditions returns non-nil empty slice matching legacy AsList().
	st0 := vpa.AsStatus()
	assert.NotNil(t, st0.Conditions)
	assert.Empty(t, st0.Conditions)
	assert.True(t, vpa.HasMatchedPods())

	// SetCondition preserves sorted order and LastTransitionTime when status is unchanged.
	vpa.SetCondition(vpa_types.RecommendationProvided, true, "", "")
	vpa.SetCondition(vpa_types.FetchingHistory, true, "Fetching", "loading")
	st1 := vpa.AsStatus()
	assert.Len(t, st1.Conditions, 2)
	assert.Equal(t, vpa_types.FetchingHistory, st1.Conditions[0].Type)
	assert.Equal(t, vpa_types.RecommendationProvided, st1.Conditions[1].Type)
	origTransition := st1.Conditions[1].LastTransitionTime

	// Re-setting same status with different reason preserves LastTransitionTime and COW-isolates st1.
	vpa.SetCondition(vpa_types.RecommendationProvided, true, "Updated", "msg")
	st2 := vpa.AsStatus()
	assert.Equal(t, "", st1.Conditions[1].Reason, "prior AsStatus snapshot must not be mutated")
	assert.Equal(t, "Updated", st2.Conditions[1].Reason)
	assert.True(t, origTransition.Time.Equal(st2.Conditions[1].LastTransitionTime.Time))

	// SetConditionsFromAPI handles unsorted input and last-wins deduplication.
	t1 := metav1.NewTime(time.Unix(100, 0).UTC())
	t2 := metav1.NewTime(time.Unix(200, 0).UTC())
	vpa.SetConditionsFromAPI([]vpa_types.VerticalPodAutoscalerCondition{
		{Type: vpa_types.RecommendationProvided, Status: corev1.ConditionFalse, Reason: "first", LastTransitionTime: t1},
		{Type: vpa_types.NoPodsMatched, Status: corev1.ConditionTrue, Reason: "NoPodsMatched", LastTransitionTime: t1},
		{Type: vpa_types.RecommendationProvided, Status: corev1.ConditionTrue, Reason: "second", LastTransitionTime: t2},
	})
	st3 := vpa.AsStatus()
	assert.Len(t, st3.Conditions, 2)
	assert.Equal(t, vpa_types.NoPodsMatched, st3.Conditions[0].Type)
	assert.Equal(t, vpa_types.RecommendationProvided, st3.Conditions[1].Type)
	assert.Equal(t, corev1.ConditionTrue, st3.Conditions[1].Status)
	assert.Equal(t, "second", st3.Conditions[1].Reason)
	assert.False(t, vpa.HasMatchedPods())

	// Repeating the same unsorted/duplicate API conditions allocates 0 times.
	unsortedDup := []vpa_types.VerticalPodAutoscalerCondition{
		{Type: vpa_types.RecommendationProvided, Status: corev1.ConditionFalse, Reason: "first", LastTransitionTime: t1},
		{Type: vpa_types.NoPodsMatched, Status: corev1.ConditionTrue, Reason: "NoPodsMatched", LastTransitionTime: t1},
		{Type: vpa_types.RecommendationProvided, Status: corev1.ConditionTrue, Reason: "second", LastTransitionTime: t2},
	}
	allocs := testing.AllocsPerRun(20, func() {
		vpa.SetConditionsFromAPI(unsortedDup)
	})
	assert.Equal(t, 0.0, allocs, "unchanged unsorted/duplicate conditions must allocate 0 times")

	// SetConditionsMap backfills missing Type field from map key.
	vpaMap := NewVpa(VpaID{Namespace: "ns", VpaName: "vpa-map"}, labels.Nothing(), anyTime)
	vpaMap.SetConditionsMap(vpaConditionsMap{
		vpa_types.NoPodsMatched: {Status: corev1.ConditionTrue, Reason: "NoPodsMatched"},
	})
	assert.True(t, vpaMap.ConditionActive(vpa_types.NoPodsMatched))
	assert.False(t, vpaMap.HasMatchedPods())

	// DeleteCondition removes NoPodsMatched without mutating st3.
	vpa.DeleteCondition(vpa_types.NoPodsMatched)
	assert.Len(t, st3.Conditions, 2)
	assert.True(t, vpa.HasMatchedPods())
	assert.Len(t, vpa.AsStatus().Conditions, 1)

	// Concurrent UpdateConditions and AsStatus reads must be race-free under -race.
	var wg sync.WaitGroup
	for g := range 8 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := range 200 {
				vpa.UpdateConditions((id+i)%2 == 0)
				st := vpa.AsStatus()
				for _, c := range st.Conditions {
					_ = c.Type
					_ = c.Status
				}
			}
		}(g)
	}
	wg.Wait()
}
