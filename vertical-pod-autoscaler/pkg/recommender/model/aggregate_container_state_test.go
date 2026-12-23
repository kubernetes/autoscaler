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
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	featuregatetesting "k8s.io/component-base/featuregate/testing"

	vpa_types "k8s.io/autoscaler/vertical-pod-autoscaler/pkg/apis/autoscaling.k8s.io/v1"
	"k8s.io/autoscaler/vertical-pod-autoscaler/pkg/features"
	"k8s.io/autoscaler/vertical-pod-autoscaler/pkg/recommender/util"
)

var (
	testPodID1  = PodID{"namespace-1", "pod-1"}
	testPodID2  = PodID{"namespace-1", "pod-2"}
	testRequest = Resources{
		ResourceCPU:    CPUAmountFromCores(3.14),
		ResourceMemory: MemoryAmountFromBytes(3.14e9),
	}
)

func addTestCPUSample(cluster ClusterState, container ContainerID, cpuCores float64) error {
	sample := ContainerUsageSampleWithKey{
		Container: container,
		ContainerUsageSample: ContainerUsageSample{
			MeasureStart: testTimestamp,
			Usage:        CPUAmountFromCores(cpuCores),
			Resource:     ResourceCPU,
		},
	}
	return cluster.AddSample(&sample)
}

func addTestMemorySample(cluster ClusterState, container ContainerID, memoryBytes float64) error {
	sample := ContainerUsageSampleWithKey{
		Container: container,
		ContainerUsageSample: ContainerUsageSample{
			MeasureStart: testTimestamp,
			Usage:        MemoryAmountFromBytes(memoryBytes),
			Resource:     ResourceMemory,
		},
	}
	return cluster.AddSample(&sample)
}

// Creates two pods, each having two containers:
//
//	testPodID1: { 'app-A', 'app-B' }
//	testPodID2: { 'app-A', 'app-C' }
//
// Adds a few usage samples to the containers.
// Verifies that AggregateStateByContainerName() properly aggregates
// container CPU and memory peak histograms, grouping the two containers
// with the same name ('app-A') together.
func TestAggregateStateByContainerName(t *testing.T) {
	cluster := NewClusterState(testGcPeriod)
	cluster.AddOrUpdatePod(testPodID1, testLabels, corev1.PodRunning)
	otherLabels := labels.Set{"label-2": "value-2"}
	cluster.AddOrUpdatePod(testPodID2, otherLabels, corev1.PodRunning)

	// Create 4 containers: 2 with the same name and 2 with different names.
	containers := []ContainerID{
		{testPodID1, "app-A"},
		{testPodID1, "app-B"},
		{testPodID2, "app-A"},
		{testPodID2, "app-C"},
	}
	for _, c := range containers {
		assert.NoError(t, cluster.AddOrUpdateContainer(c, testRequest))
	}

	// Add CPU usage samples to all containers.
	assert.NoError(t, addTestCPUSample(cluster, containers[0], 1.0)) // app-A
	assert.NoError(t, addTestCPUSample(cluster, containers[1], 5.0)) // app-B
	assert.NoError(t, addTestCPUSample(cluster, containers[2], 3.0)) // app-A
	assert.NoError(t, addTestCPUSample(cluster, containers[3], 5.0)) // app-C
	// Add Memory usage samples to all containers.
	assert.NoError(t, addTestMemorySample(cluster, containers[0], 2e9))  // app-A
	assert.NoError(t, addTestMemorySample(cluster, containers[1], 10e9)) // app-B
	assert.NoError(t, addTestMemorySample(cluster, containers[2], 4e9))  // app-A
	assert.NoError(t, addTestMemorySample(cluster, containers[3], 10e9)) // app-C

	// Build the AggregateContainerStateMap.
	aggregateResources := AggregateStateByContainerName(cluster.aggregateStateMap)
	assert.Contains(t, aggregateResources, "app-A")
	assert.Contains(t, aggregateResources, "app-B")
	assert.Contains(t, aggregateResources, "app-C")

	// Expect samples from all containers to be grouped by the container name.
	assert.Equal(t, 2, aggregateResources["app-A"].TotalSamplesCount)
	assert.Equal(t, 1, aggregateResources["app-B"].TotalSamplesCount)
	assert.Equal(t, 1, aggregateResources["app-C"].TotalSamplesCount)

	config := GetAggregationsConfig()
	// Compute the expected histograms for the "app-A" containers.
	expectedCPUHistogram := util.NewDecayingHistogram(config.CPUHistogramOptions, config.CPUHistogramDecayHalfLife)
	expectedCPUHistogram.Merge(cluster.findOrCreateAggregateContainerState(containers[0]).AggregateCPUUsage)
	expectedCPUHistogram.Merge(cluster.findOrCreateAggregateContainerState(containers[2]).AggregateCPUUsage)
	actualCPUHistogram := aggregateResources["app-A"].AggregateCPUUsage

	expectedMemoryHistogram := util.NewDecayingHistogram(config.MemoryHistogramOptions, config.MemoryHistogramDecayHalfLife)
	expectedMemoryHistogram.AddSample(2e9, 1.0, cluster.GetContainer(containers[0]).WindowEnd)
	expectedMemoryHistogram.AddSample(4e9, 1.0, cluster.GetContainer(containers[2]).WindowEnd)
	actualMemoryHistogram := aggregateResources["app-A"].AggregateMemoryPeaks

	assert.True(t, expectedCPUHistogram.Equals(actualCPUHistogram), "Expected:\n%s\nActual:\n%s", expectedCPUHistogram, actualCPUHistogram)
	assert.True(t, expectedMemoryHistogram.Equals(actualMemoryHistogram), "Expected:\n%s\nActual:\n%s", expectedMemoryHistogram, actualMemoryHistogram)
}

func TestAggregateContainerStateSaveToCheckpoint(t *testing.T) {
	location, _ := time.LoadLocation("UTC")
	cs := NewAggregateContainerState()
	t1, t2 := time.Date(2018, time.January, 1, 2, 3, 4, 0, location), time.Date(2018, time.February, 1, 2, 3, 4, 0, location)
	cs.FirstSampleStart = t1
	cs.LastSampleStart = t2
	cs.TotalSamplesCount = 10

	cs.AggregateCPUUsage.AddSample(1, 33, t2)
	cs.AggregateMemoryPeaks.AddSample(1, 55, t1)
	cs.AggregateMemoryPeaks.AddSample(10000000, 55, t1)
	checkpoint, err := cs.SaveToCheckpoint()

	assert.NoError(t, err)

	assert.True(t, time.Since(checkpoint.LastUpdateTime.Time) < 10*time.Second)
	assert.Equal(t, t1, checkpoint.FirstSampleStart.Time)
	assert.Equal(t, t2, checkpoint.LastSampleStart.Time)
	assert.Equal(t, 10, checkpoint.TotalSamplesCount)

	assert.Equal(t, SupportedCheckpointVersion, checkpoint.Version)

	// Basic check that serialization of histograms happened.
	// Full tests are part of the Histogram.
	assert.Len(t, checkpoint.CPUHistogram.BucketWeights, 1)
	assert.Len(t, checkpoint.MemoryHistogram.BucketWeights, 2)
}

func TestAggregateContainerStateLoadFromCheckpointFailsForVersionMismatch(t *testing.T) {
	checkpoint := vpa_types.VerticalPodAutoscalerCheckpointStatus{
		Version: "foo",
	}
	cs := NewAggregateContainerState()
	err := cs.LoadFromCheckpoint(&checkpoint)
	assert.Error(t, err)
}

func TestAggregateContainerStateLoadFromCheckpoint(t *testing.T) {
	location, _ := time.LoadLocation("UTC")
	t1, t2 := time.Date(2018, time.January, 1, 2, 3, 4, 0, location), time.Date(2018, time.February, 1, 2, 3, 4, 0, location)

	checkpoint := vpa_types.VerticalPodAutoscalerCheckpointStatus{
		Version:           SupportedCheckpointVersion,
		LastUpdateTime:    metav1.NewTime(time.Now()),
		FirstSampleStart:  metav1.NewTime(t1),
		LastSampleStart:   metav1.NewTime(t2),
		TotalSamplesCount: 20,
		MemoryHistogram: vpa_types.HistogramCheckpoint{
			BucketWeights: map[int]uint32{
				0: 10,
			},
			TotalWeight: 33.0,
		},
		CPUHistogram: vpa_types.HistogramCheckpoint{
			BucketWeights: map[int]uint32{
				0: 10,
			},
			TotalWeight: 44.0,
		},
	}

	cs := NewAggregateContainerState()
	err := cs.LoadFromCheckpoint(&checkpoint)
	assert.NoError(t, err)

	assert.Equal(t, t1, cs.FirstSampleStart)
	assert.Equal(t, t2, cs.LastSampleStart)
	assert.Equal(t, 20, cs.TotalSamplesCount)
	assert.False(t, cs.AggregateCPUUsage.IsEmpty())
	assert.False(t, cs.AggregateMemoryPeaks.IsEmpty())
}

func TestLoadFromCheckpointMemoryOnlyLegacyTimestamps(t *testing.T) {
	lastUpdate := testTimestamp.Add(time.Hour)
	checkpoint := vpa_types.VerticalPodAutoscalerCheckpointStatus{
		Version:        SupportedCheckpointVersion,
		LastUpdateTime: metav1.NewTime(lastUpdate),
		MemoryHistogram: vpa_types.HistogramCheckpoint{
			BucketWeights: map[int]uint32{
				0: 10,
			},
			TotalWeight: 1.0,
		},
	}

	cs := NewAggregateContainerState()
	cs.CreationTime = testTimestamp.Add(-9 * 24 * time.Hour)
	assert.NoError(t, cs.LoadFromCheckpoint(&checkpoint))
	assert.False(t, cs.isEmpty())
	assert.Equal(t, lastUpdate, cs.LastSampleStart)
	assert.Equal(t, lastUpdate, cs.FirstSampleStart)
	assert.False(t, cs.isExpired(lastUpdate.Add(7*24*time.Hour)))
	assert.True(t, cs.isExpired(lastUpdate.Add(8*24*time.Hour)))
}

func TestAggregateContainerStateIsExpired(t *testing.T) {
	cs := NewAggregateContainerState()
	cs.LastSampleStart = testTimestamp
	cs.TotalSamplesCount = 1
	assert.False(t, cs.isExpired(testTimestamp.Add(7*24*time.Hour)))
	assert.True(t, cs.isExpired(testTimestamp.Add(8*24*time.Hour)))

	csEmpty := NewAggregateContainerState()
	csEmpty.TotalSamplesCount = 0
	csEmpty.CreationTime = testTimestamp
	assert.False(t, csEmpty.isExpired(testTimestamp.Add(7*24*time.Hour)))
	assert.True(t, csEmpty.isExpired(testTimestamp.Add(8*24*time.Hour)))
}

func TestAggregateContainerStateIsEmptyMemoryOnly(t *testing.T) {
	cs := NewAggregateContainerState()
	assert.True(t, cs.isEmpty())

	cs.AddSample(&ContainerUsageSample{
		MeasureStart: testTimestamp,
		Usage:        MemoryAmountFromBytes(32 * 1024 * 1024),
		Resource:     ResourceMemory,
	})
	assert.False(t, cs.isEmpty())
	assert.Equal(t, 0, cs.TotalSamplesCount)
	assert.Equal(t, testTimestamp, cs.FirstSampleStart)
	assert.Equal(t, testTimestamp, cs.LastSampleStart)
}

func TestAggregateContainerStateIsExpiredMemoryOnly(t *testing.T) {
	cs := NewAggregateContainerState()
	cs.CreationTime = testTimestamp.Add(-9 * 24 * time.Hour)
	cs.AddSample(&ContainerUsageSample{
		MeasureStart: testTimestamp,
		Usage:        MemoryAmountFromBytes(64 * 1024 * 1024),
		Resource:     ResourceMemory,
	})

	testCases := []struct {
		name    string
		now     time.Time
		expired bool
	}{
		{
			name:    "within the GC period after the last memory sample",
			now:     testTimestamp.Add(7 * 24 * time.Hour),
			expired: false,
		},
		{
			name:    "past the GC period after the last memory sample",
			now:     testTimestamp.Add(8 * 24 * time.Hour),
			expired: true,
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.expired, cs.isExpired(tc.now))
		})
	}
}

func TestAggregateContainerStateSampleTimesPreferCPU(t *testing.T) {
	cpu := func(ts time.Time) *ContainerUsageSample {
		return &ContainerUsageSample{MeasureStart: ts, Usage: CPUAmountFromCores(0.5), Resource: ResourceCPU}
	}
	mem := func(ts time.Time) *ContainerUsageSample {
		return &ContainerUsageSample{MeasureStart: ts, Usage: MemoryAmountFromBytes(64 * 1024 * 1024), Resource: ResourceMemory}
	}
	windowEnd := testTimestamp.Add(24 * time.Hour)

	// CPU first: a later memory peak stamped with the window end must not move the timestamps.
	cs := NewAggregateContainerState()
	cs.AddSample(cpu(testTimestamp))
	cs.AddSample(mem(windowEnd))
	assert.Equal(t, testTimestamp, cs.FirstSampleStart)
	assert.Equal(t, testTimestamp, cs.LastSampleStart)

	// Memory first: the first CPU sample replaces the memory-derived timestamps.
	cs = NewAggregateContainerState()
	cs.AddSample(mem(windowEnd))
	assert.Equal(t, windowEnd, cs.LastSampleStart)
	cs.AddSample(cpu(testTimestamp.Add(time.Hour)))
	cs.AddSample(mem(windowEnd.Add(24 * time.Hour)))
	assert.Equal(t, testTimestamp.Add(time.Hour), cs.FirstSampleStart)
	assert.Equal(t, testTimestamp.Add(time.Hour), cs.LastSampleStart)

	// Memory only: timestamps still follow the memory peaks.
	cs = NewAggregateContainerState()
	cs.AddSample(mem(testTimestamp))
	cs.AddSample(mem(windowEnd))
	assert.Equal(t, testTimestamp, cs.FirstSampleStart)
	assert.Equal(t, windowEnd, cs.LastSampleStart)
}

func TestMergeContainerStateSampleTimesPreferCPU(t *testing.T) {
	cpu := func(ts time.Time) *ContainerUsageSample {
		return &ContainerUsageSample{MeasureStart: ts, Usage: CPUAmountFromCores(0.5), Resource: ResourceCPU}
	}
	mem := func(ts time.Time) *ContainerUsageSample {
		return &ContainerUsageSample{MeasureStart: ts, Usage: MemoryAmountFromBytes(64 * 1024 * 1024), Resource: ResourceMemory}
	}
	windowEnd := testTimestamp.Add(24 * time.Hour)

	withCPU := func() *AggregateContainerState {
		cs := NewAggregateContainerState()
		cs.AddSample(cpu(testTimestamp))
		return cs
	}
	memoryOnly := func() *AggregateContainerState {
		cs := NewAggregateContainerState()
		cs.AddSample(mem(windowEnd))
		return cs
	}

	// CPU history merged with a memory-only aggregate (e.g. a pod that OOMed at startup).
	cs := withCPU()
	cs.MergeContainerState(memoryOnly())
	assert.Equal(t, testTimestamp, cs.FirstSampleStart)
	assert.Equal(t, testTimestamp, cs.LastSampleStart)

	// Memory-only aggregate merged with CPU history.
	cs = memoryOnly()
	cs.MergeContainerState(withCPU())
	assert.Equal(t, testTimestamp, cs.FirstSampleStart)
	assert.Equal(t, testTimestamp, cs.LastSampleStart)

	// Both memory-only: timestamps still follow the memory peaks.
	cs = NewAggregateContainerState()
	cs.AddSample(mem(testTimestamp))
	cs.MergeContainerState(memoryOnly())
	assert.Equal(t, testTimestamp, cs.FirstSampleStart)
	assert.Equal(t, windowEnd, cs.LastSampleStart)
}

func TestUpdateFromPolicyScalingMode(t *testing.T) {
	scalingModeAuto := vpa_types.ContainerScalingModeAuto
	scalingModeOff := vpa_types.ContainerScalingModeOff
	testCases := []struct {
		name     string
		policy   *vpa_types.ContainerResourcePolicy
		expected *vpa_types.ContainerScalingMode
	}{
		{
			name: "Explicit auto scaling mode",
			policy: &vpa_types.ContainerResourcePolicy{
				Mode: &scalingModeAuto,
			},
			expected: &scalingModeAuto,
		}, {
			name: "Off scaling mode",
			policy: &vpa_types.ContainerResourcePolicy{
				Mode: &scalingModeOff,
			},
			expected: &scalingModeOff,
		}, {
			name:     "No mode specified - default to Auto",
			policy:   &vpa_types.ContainerResourcePolicy{},
			expected: &scalingModeAuto,
		}, {
			name:     "Nil policy - default to Auto",
			policy:   nil,
			expected: &scalingModeAuto,
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			cs := NewAggregateContainerState()
			cs.UpdateFromPolicy(tc.policy)
			assert.Equal(t, tc.expected, cs.GetScalingMode())
		})
	}
}

func TestUpdateFromPolicyControlledResources(t *testing.T) {
	testCases := []struct {
		name     string
		policy   *vpa_types.ContainerResourcePolicy
		expected []ResourceName
	}{
		{
			name: "Explicit ControlledResources",
			policy: &vpa_types.ContainerResourcePolicy{
				ControlledResources: &[]corev1.ResourceName{corev1.ResourceCPU, corev1.ResourceMemory},
			},
			expected: []ResourceName{ResourceCPU, ResourceMemory},
		}, {
			name: "Empty ControlledResources",
			policy: &vpa_types.ContainerResourcePolicy{
				ControlledResources: &[]corev1.ResourceName{},
			},
			expected: []ResourceName{},
		}, {
			name: "ControlledResources with one resource",
			policy: &vpa_types.ContainerResourcePolicy{
				ControlledResources: &[]corev1.ResourceName{corev1.ResourceMemory},
			},
			expected: []ResourceName{ResourceMemory},
		}, {
			name:     "No ControlledResources specified - used default",
			policy:   &vpa_types.ContainerResourcePolicy{},
			expected: []ResourceName{ResourceCPU, ResourceMemory},
		}, {
			name:     "Nil policy - use default",
			policy:   nil,
			expected: []ResourceName{ResourceCPU, ResourceMemory},
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			cs := NewAggregateContainerState()
			cs.UpdateFromPolicy(tc.policy)
			assert.Equal(t, tc.expected, cs.GetControlledResources())
		})
	}
}

func TestUpdateFromPolicyMemoryAggregationInterval(t *testing.T) {
	defaultInterval := GetAggregationsConfig().MemoryAggregationIntervalDuration
	customSeconds := int32(3600)
	testCases := []struct {
		name             string
		policy           *vpa_types.ContainerResourcePolicy
		featureEnabled   bool
		expectedInterval time.Duration
	}{
		{
			name: "Custom interval with feature enabled",
			policy: &vpa_types.ContainerResourcePolicy{
				MemoryAggregationIntervalSeconds: &customSeconds,
			},
			featureEnabled:   true,
			expectedInterval: time.Second * time.Duration(customSeconds),
		},
		{
			name: "Custom interval with feature disabled - falls back to default",
			policy: &vpa_types.ContainerResourcePolicy{
				MemoryAggregationIntervalSeconds: &customSeconds,
			},
			featureEnabled:   false,
			expectedInterval: defaultInterval,
		},
		{
			name:             "Nil MemoryAggregationIntervalSeconds - uses default",
			policy:           &vpa_types.ContainerResourcePolicy{},
			featureEnabled:   true,
			expectedInterval: defaultInterval,
		},
		{
			name:             "Nil policy - uses default",
			policy:           nil,
			featureEnabled:   true,
			expectedInterval: defaultInterval,
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			featuregatetesting.SetFeatureGateDuringTest(t, features.MutableFeatureGate, features.PerVPAConfig, tc.featureEnabled)
			cs := NewAggregateContainerState()
			cs.UpdateFromPolicy(tc.policy)
			assert.Equal(t, tc.expectedInterval, cs.GetMemoryAggregationIntervalDuration())
		})
	}
}

func TestUpdateFromPolicyMemoryAggregationIntervalCount(t *testing.T) {
	defaultCount := GetAggregationsConfig().MemoryAggregationIntervalCount
	customCount := int64(4)
	testCases := []struct {
		name           string
		policy         *vpa_types.ContainerResourcePolicy
		featureEnabled bool
		expectedCount  int64
	}{
		{
			name: "Custom count with feature enabled",
			policy: &vpa_types.ContainerResourcePolicy{
				MemoryAggregationIntervalCount: &customCount,
			},
			featureEnabled: true,
			expectedCount:  customCount,
		},
		{
			name: "Custom count with feature disabled - falls back to default",
			policy: &vpa_types.ContainerResourcePolicy{
				MemoryAggregationIntervalCount: &customCount,
			},
			featureEnabled: false,
			expectedCount:  defaultCount,
		},
		{
			name:           "Nil MemoryAggregationIntervalCount - uses default",
			policy:         &vpa_types.ContainerResourcePolicy{},
			featureEnabled: true,
			expectedCount:  defaultCount,
		},
		{
			name:           "Nil policy - uses default",
			policy:         nil,
			featureEnabled: true,
			expectedCount:  defaultCount,
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			featuregatetesting.SetFeatureGateDuringTest(t, features.MutableFeatureGate, features.PerVPAConfig, tc.featureEnabled)
			cs := NewAggregateContainerState()
			cs.UpdateFromPolicy(tc.policy)
			assert.Equal(t, tc.expectedCount, cs.MemoryAggregationIntervalCount)
		})
	}
}

func TestAggregateContainerStateIsExpiredWithCustomIntervalCount(t *testing.T) {
	defaultInterval := GetAggregationsConfig().MemoryAggregationIntervalDuration
	customCount := int64(4)

	// With count=4 and default 24h interval, window = 4*24h = 96h.
	cs := NewAggregateContainerState()
	cs.LastSampleStart = testTimestamp
	cs.TotalSamplesCount = 1
	cs.MemoryAggregationIntervalCount = customCount
	windowLength := defaultInterval * time.Duration(customCount)
	assert.False(t, cs.isExpired(testTimestamp.Add(windowLength-time.Hour)))
	assert.True(t, cs.isExpired(testTimestamp.Add(windowLength)))

	// Empty container with custom count.
	csEmpty := NewAggregateContainerState()
	csEmpty.TotalSamplesCount = 0
	csEmpty.CreationTime = testTimestamp
	csEmpty.MemoryAggregationIntervalCount = customCount
	assert.False(t, csEmpty.isExpired(testTimestamp.Add(windowLength-time.Hour)))
	assert.True(t, csEmpty.isExpired(testTimestamp.Add(windowLength)))
}
