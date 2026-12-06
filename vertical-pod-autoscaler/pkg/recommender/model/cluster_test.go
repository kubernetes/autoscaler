/*
Copyright 2017 The Kubernetes Authors.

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
	"context"
	"fmt"
	"maps"
	"testing"
	"time"
	"unsafe"

	"github.com/stretchr/testify/assert"
	autoscalingv1 "k8s.io/api/autoscaling/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/klog/v2"

	vpa_types "k8s.io/autoscaler/vertical-pod-autoscaler/pkg/apis/autoscaling.k8s.io/v1"
	controllerfetcher "k8s.io/autoscaler/vertical-pod-autoscaler/pkg/target/controller_fetcher"
	"k8s.io/autoscaler/vertical-pod-autoscaler/pkg/utils/test"
)

var (
	testPodID       = PodID{"namespace-1", "pod-1"}
	testPodID3      = PodID{"namespace-1", "pod-3"}
	testPodID4      = PodID{"namespace-1", "pod-4"}
	testContainerID = ContainerID{testPodID, "container-1"}
	testVpaID       = VpaID{"namespace-1", "vpa-1"}
	testAnnotations = vpaAnnotationsMap{"key-1": "value-1"}
	testLabels      = map[string]string{"label-1": "value-1"}
	emptyLabels     = map[string]string{}
	testSelectorStr = "label-1 = value-1"
	testTargetRef   = &autoscalingv1.CrossVersionObjectReference{
		Kind:       "kind-1",
		Name:       "name-1",
		APIVersion: "apiVersion-1",
	}
	testControllerKey = &controllerfetcher.ControllerKeyWithAPIVersion{
		ControllerKey: controllerfetcher.ControllerKey{
			Kind:      "kind-1",
			Name:      "name-1",
			Namespace: "namespace-1",
		},
		ApiVersion: "apiVersion-1",
	}
	testControllerFetcher = &fakeControllerFetcher{
		key: testControllerKey,
		err: nil,
	}
)

type fakeControllerFetcher struct {
	key *controllerfetcher.ControllerKeyWithAPIVersion
	err error
}

func (f *fakeControllerFetcher) FindTopMostWellKnownOrScalable(_ context.Context, _ *controllerfetcher.ControllerKeyWithAPIVersion) (*controllerfetcher.ControllerKeyWithAPIVersion, error) {
	return f.key, f.err
}

const testGcPeriod = time.Minute

func makeTestUsageSample() *ContainerUsageSampleWithKey {
	return &ContainerUsageSampleWithKey{ContainerUsageSample{
		MeasureStart: testTimestamp,
		Usage:        1.0,
		Resource:     ResourceCPU},
		testContainerID}
}

func TestClusterAddSample(t *testing.T) {
	// Create a pod with a single container.
	cluster := NewClusterState(testGcPeriod)
	cluster.AddOrUpdatePod(testPodID, testLabels, corev1.PodRunning)
	assert.NoError(t, cluster.AddOrUpdateContainer(testContainerID, testRequest))

	// Add a usage sample to the container.
	assert.NoError(t, cluster.AddSample(makeTestUsageSample()))

	// Verify that the sample was aggregated into the container stats.
	containerStats := cluster.pods[testPodID].Containers["container-1"]
	assert.Equal(t, testTimestamp, containerStats.LastCPUSampleStart())
}

func TestClusterGCAggregateContainerStateDeletesOld(t *testing.T) {
	ctx := context.Background()

	// Create a pod with a single container.
	cluster := NewClusterState(testGcPeriod)
	vpa := addTestVpa(cluster)
	addTestPod(cluster)

	assert.NoError(t, cluster.AddOrUpdateContainer(testContainerID, testRequest))
	usageSample := makeTestUsageSample()

	// Add a usage sample to the container.
	assert.NoError(t, cluster.AddSample(usageSample))

	assert.NotEmpty(t, cluster.aggregateStateMap)
	assert.NotZero(t, vpa.aggregationCount())

	// AggregateContainerState are valid for 8 days since last sample
	cluster.garbageCollectAggregateCollectionStates(ctx, usageSample.MeasureStart.Add(9*24*time.Hour), testControllerFetcher)

	// AggregateContainerState should be deleted from both cluster and vpa
	assert.Empty(t, cluster.aggregateStateMap)
	assert.Zero(t, vpa.aggregationCount())
}

func TestClusterGCAggregateContainerStateDeletesOldEmpty(t *testing.T) {
	ctx := context.Background()

	// Create a pod with a single container.
	cluster := NewClusterState(testGcPeriod)
	vpa := addTestVpa(cluster)
	addTestPod(cluster)

	assert.NoError(t, cluster.AddOrUpdateContainer(testContainerID, testRequest))
	// No usage samples added.

	assert.NotEmpty(t, cluster.aggregateStateMap)
	assert.NotZero(t, vpa.aggregationCount())

	assert.Len(t, cluster.aggregateStateMap, 1)
	var creationTime time.Time
	for _, aggregateState := range cluster.aggregateStateMap {
		creationTime = aggregateState.CreationTime
	}

	// Verify empty aggregate states are not removed right away.
	cluster.garbageCollectAggregateCollectionStates(ctx, creationTime.Add(1*time.Minute), testControllerFetcher) // AggregateContainerState should be deleted from both cluster and vpa
	assert.NotEmpty(t, cluster.aggregateStateMap)
	assert.NotZero(t, vpa.aggregationCount())

	// AggregateContainerState are valid for 8 days since creation
	cluster.garbageCollectAggregateCollectionStates(ctx, creationTime.Add(9*24*time.Hour), testControllerFetcher)

	// AggregateContainerState should be deleted from both cluster and vpa
	assert.Empty(t, cluster.aggregateStateMap)
	assert.Zero(t, vpa.aggregationCount())
}

func TestClusterGCAggregateContainerStateDeletesEmptyInactiveWithoutController(t *testing.T) {
	ctx := context.Background()

	// Create a pod with a single container.
	cluster := NewClusterState(testGcPeriod)
	vpa := addTestVpa(cluster)
	pod := addTestPod(cluster)
	// Controller Fetcher returns nil, meaning that there is no corresponding controller alive.
	controller := &fakeControllerFetcher{
		key: nil,
		err: nil,
	}

	assert.NoError(t, cluster.AddOrUpdateContainer(testContainerID, testRequest))
	// No usage samples added.

	assert.NotEmpty(t, cluster.aggregateStateMap)
	assert.NotZero(t, vpa.aggregationCount())

	cluster.garbageCollectAggregateCollectionStates(ctx, testTimestamp, controller)

	// AggregateContainerState should not be deleted as the pod is still active.
	assert.NotEmpty(t, cluster.aggregateStateMap)
	assert.NotZero(t, vpa.aggregationCount())

	cluster.pods[pod.ID].setPhase(corev1.PodSucceeded)
	cluster.garbageCollectAggregateCollectionStates(ctx, testTimestamp, controller)

	// AggregateContainerState should be empty as the pod is no longer active, controller is not alive
	// and there are no usage samples.
	assert.Empty(t, cluster.aggregateStateMap)
	assert.Zero(t, vpa.aggregationCount())
}

func TestClusterGCAggregateContainerStateLeavesEmptyInactiveWithController(t *testing.T) {
	ctx := context.Background()

	// Create a pod with a single container.
	cluster := NewClusterState(testGcPeriod)
	vpa := addTestVpa(cluster)
	pod := addTestPod(cluster)
	// Controller Fetcher returns existing controller, meaning that there is a corresponding controller alive.
	controller := testControllerFetcher

	assert.NoError(t, cluster.AddOrUpdateContainer(testContainerID, testRequest))
	// No usage samples added.

	assert.NotEmpty(t, cluster.aggregateStateMap)
	assert.NotZero(t, vpa.aggregationCount())

	cluster.garbageCollectAggregateCollectionStates(ctx, testTimestamp, controller)

	// AggregateContainerState should not be deleted as the pod is still active.
	assert.NotEmpty(t, cluster.aggregateStateMap)
	assert.NotZero(t, vpa.aggregationCount())

	cluster.pods[pod.ID].setPhase(corev1.PodSucceeded)
	cluster.garbageCollectAggregateCollectionStates(ctx, testTimestamp, controller)

	// AggregateContainerState should not be deleted as the controller is still alive.
	assert.NotEmpty(t, cluster.aggregateStateMap)
	assert.NotZero(t, vpa.aggregationCount())
}

func TestClusterGCAggregateContainerStateLeavesValid(t *testing.T) {
	ctx := context.Background()

	// Create a pod with a single container.
	cluster := NewClusterState(testGcPeriod)
	vpa := addTestVpa(cluster)
	addTestPod(cluster)

	assert.NoError(t, cluster.AddOrUpdateContainer(testContainerID, testRequest))
	usageSample := makeTestUsageSample()

	// Add a usage sample to the container.
	assert.NoError(t, cluster.AddSample(usageSample))

	assert.NotEmpty(t, cluster.aggregateStateMap)
	assert.NotZero(t, vpa.aggregationCount())

	// AggregateContainerState are valid for 8 days since last sample
	cluster.garbageCollectAggregateCollectionStates(ctx, usageSample.MeasureStart.Add(7*24*time.Hour), testControllerFetcher)

	assert.NotEmpty(t, cluster.aggregateStateMap)
	assert.NotZero(t, vpa.aggregationCount())
}

func TestAddSampleAfterAggregateContainerStateGCed(t *testing.T) {
	ctx := context.Background()

	// Create a pod with a single container.
	cluster := NewClusterState(testGcPeriod)
	vpa := addTestVpa(cluster)
	pod := addTestPod(cluster)
	addTestContainer(t, cluster)

	assert.NoError(t, cluster.AddOrUpdateContainer(testContainerID, testRequest))
	usageSample := makeTestUsageSample()

	// Add a usage sample to the container.
	assert.NoError(t, cluster.AddSample(usageSample))

	assert.NotEmpty(t, cluster.aggregateStateMap)
	assert.NotZero(t, vpa.aggregationCount())

	aggregateStateKey := cluster.aggregateStateKeyForContainerID(testContainerID)
	assert.True(t, vpa.UsesAggregation(aggregateStateKey))

	// AggregateContainerState are invalid after 8 days since last sample
	gcTimestamp := usageSample.MeasureStart.Add(10 * 24 * time.Hour)
	cluster.garbageCollectAggregateCollectionStates(ctx, gcTimestamp, testControllerFetcher)

	assert.Empty(t, cluster.aggregateStateMap)
	assert.Zero(t, vpa.aggregationCount())
	assert.Contains(t, pod.Containers, testContainerID.ContainerName)

	newUsageSample := &ContainerUsageSampleWithKey{ContainerUsageSample{
		MeasureStart: gcTimestamp.Add(1 * time.Hour),
		Usage:        usageSample.Usage,
		Resource:     usageSample.Resource},
		testContainerID}
	// Add usage sample to the container again.
	assert.NoError(t, cluster.AddSample(newUsageSample))

	assert.True(t, vpa.UsesAggregation(aggregateStateKey))
}

func TestClusterGCRateLimiting(t *testing.T) {
	ctx := context.Background()

	// Create a pod with a single container.
	cluster := NewClusterState(testGcPeriod)
	usageSample := makeTestUsageSample()
	sampleExpireTime := usageSample.MeasureStart.Add(9 * 24 * time.Hour)
	// AggregateContainerState are valid for 8 days since last sample but this run
	// doesn't remove the sample, because we didn't add it yet.
	cluster.RateLimitedGarbageCollectAggregateCollectionStates(ctx, sampleExpireTime, testControllerFetcher)
	vpa := addTestVpa(cluster)
	addTestPod(cluster)
	assert.NoError(t, cluster.AddOrUpdateContainer(testContainerID, testRequest))

	// Add a usage sample to the container.
	assert.NoError(t, cluster.AddSample(usageSample))
	assert.NotEmpty(t, cluster.aggregateStateMap)
	assert.NotZero(t, vpa.aggregationCount())

	// Sample is expired but this run doesn't remove it yet, because less than testGcPeriod
	// elapsed since the previous run.
	cluster.RateLimitedGarbageCollectAggregateCollectionStates(ctx, sampleExpireTime.Add(testGcPeriod/2), testControllerFetcher)
	assert.NotEmpty(t, cluster.aggregateStateMap)
	assert.NotZero(t, vpa.aggregationCount())

	// AggregateContainerState should be deleted from both cluster and vpa
	cluster.RateLimitedGarbageCollectAggregateCollectionStates(ctx, sampleExpireTime.Add(2*testGcPeriod), testControllerFetcher)
	assert.Empty(t, cluster.aggregateStateMap)
	assert.Zero(t, vpa.aggregationCount())
}

func TestClusterRecordOOM(t *testing.T) {
	// Create a pod with a single container.
	cluster := NewClusterState(testGcPeriod)
	cluster.AddOrUpdatePod(testPodID, testLabels, corev1.PodRunning)
	assert.NoError(t, cluster.AddOrUpdateContainer(testContainerID, testRequest))

	// RecordOOM
	assert.NoError(t, cluster.RecordOOM(testContainerID, time.Unix(0, 0), ResourceAmount(10)))

	// Verify that OOM was aggregated into the aggregated stats.
	aggregation := cluster.findOrCreateAggregateContainerState(testContainerID)
	assert.NotEmpty(t, aggregation.AggregateMemoryPeaks)
}

// Verifies that AddSample and AddOrUpdateContainer methods return a proper
// KeyError when referring to a non-existent pod.
func TestMissingKeys(t *testing.T) {
	cluster := NewClusterState(testGcPeriod)
	err := cluster.AddSample(makeTestUsageSample())
	assert.EqualError(t, err, "KeyError: {namespace-1 pod-1}")

	err = cluster.RecordOOM(testContainerID, time.Unix(0, 0), ResourceAmount(10))
	assert.EqualError(t, err, "KeyError: {namespace-1 pod-1}")

	err = cluster.AddOrUpdateContainer(testContainerID, testRequest)
	assert.EqualError(t, err, "KeyError: {namespace-1 pod-1}")

	err = cluster.SetInitContainers(testPodID, []string{"init-container-1"})
	assert.EqualError(t, err, "KeyError: {namespace-1 pod-1}")

	cluster.pods[testPodID] = nil
	err = cluster.SetInitContainers(testPodID, []string{"init-container-1"})
	assert.EqualError(t, err, "KeyError: {namespace-1 pod-1}")
}

func TestSetInitContainers(t *testing.T) {
	cluster := NewClusterState(testGcPeriod)
	cluster.AddOrUpdatePod(testPodID, testLabels, corev1.PodRunning)

	initContainers := []string{"init-container-1", "init-container-2"}
	assert.NoError(t, cluster.SetInitContainers(testPodID, initContainers))
	assert.Equal(t, []string{"init-container-1", "init-container-2"}, cluster.GetInitContainers(testPodID))

	assert.NoError(t, cluster.SetInitContainers(testPodID, []string{"init-container-3"}))
	assert.Equal(t, []string{"init-container-3"}, cluster.GetInitContainers(testPodID))
}

func addVpa(cluster ClusterState, id VpaID, annotations vpaAnnotationsMap, selector string, targetRef *autoscalingv1.CrossVersionObjectReference) *Vpa {
	apiObject := test.VerticalPodAutoscaler().WithNamespace(id.Namespace).
		WithName(id.VpaName).WithContainer(testContainerID.ContainerName).WithAnnotations(annotations).WithTargetRef(targetRef).Get()
	return addVpaObject(cluster, id, apiObject, selector)
}

func addVpaObject(cluster ClusterState, id VpaID, vpa *vpa_types.VerticalPodAutoscaler, selector string) *Vpa {
	labelSelector, _ := metav1.ParseToLabelSelector(selector)
	parsedSelector, _ := metav1.LabelSelectorAsSelector(labelSelector)
	err := cluster.AddOrUpdateVpa(vpa, parsedSelector)
	if err != nil {
		klog.ErrorS(err, "AddOrUpdateVpa() failed")
		klog.FlushAndExit(klog.ExitFlushTimeout, 1)
	}
	return cluster.VPAs()[id]
}

func addTestVpa(cluster ClusterState) *Vpa {
	return addVpa(cluster, testVpaID, testAnnotations, testSelectorStr, testTargetRef)
}

func addTestPod(cluster ClusterState) *PodState {
	cluster.AddOrUpdatePod(testPodID, testLabels, corev1.PodRunning)
	return cluster.Pods()[testPodID]
}

func addTestContainer(t *testing.T, cluster ClusterState) *ContainerState {
	err := cluster.AddOrUpdateContainer(testContainerID, testRequest)
	assert.NoError(t, err)
	return cluster.GetContainer(testContainerID)
}

// Creates a VPA followed by a matching pod. Verifies that the links between
// VPA, the container and the aggregation are set correctly.
func TestAddVpaThenAddPod(t *testing.T) {
	cluster := NewClusterState(testGcPeriod)
	vpa := addTestVpa(cluster)
	assert.Zero(t, vpa.aggregationCount())
	addTestPod(cluster)
	addTestContainer(t, cluster)
	aggregateStateKey := cluster.aggregateStateKeyForContainerID(testContainerID)
	assert.True(t, vpa.UsesAggregation(aggregateStateKey))
}

// Creates a pod followed by a matching VPA. Verifies that the links between
// VPA, the container and the aggregation are set correctly.
func TestAddPodThenAddVpa(t *testing.T) {
	cluster := NewClusterState(testGcPeriod)
	addTestPod(cluster)
	addTestContainer(t, cluster)
	vpa := addTestVpa(cluster)
	aggregateStateKey := cluster.aggregateStateKeyForContainerID(testContainerID)
	assert.True(t, vpa.UsesAggregation(aggregateStateKey))
}

// Creates a VPA and a matching pod, then change the pod labels such that it is
// no longer matched by the VPA. Verifies that the links between the pod and the
// VPA are removed.
func TestChangePodLabels(t *testing.T) {
	cluster := NewClusterState(testGcPeriod)
	vpa := addTestVpa(cluster)
	addTestPod(cluster)
	addTestContainer(t, cluster)
	aggregateStateKey := cluster.aggregateStateKeyForContainerID(testContainerID)
	assert.True(t, vpa.UsesAggregation(aggregateStateKey))
	// Update Pod labels to no longer match the VPA.
	cluster.AddOrUpdatePod(testPodID, emptyLabels, corev1.PodRunning)
	aggregateStateKey = cluster.aggregateStateKeyForContainerID(testContainerID)
	assert.False(t, vpa.UsesAggregation(aggregateStateKey))
}

// Creates a VPA and verifies that annotation updates work properly.
func TestUpdateAnnotations(t *testing.T) {
	cluster := NewClusterState(testGcPeriod)
	vpa := addTestVpa(cluster)
	// Verify that the annotations match the test annotations.
	assert.Equal(t, vpa.Annotations, testAnnotations)
	// Update the annotations (non-empty).
	annotations := vpaAnnotationsMap{"key-2": "value-2"}
	vpa = addVpa(cluster, testVpaID, annotations, testSelectorStr, testTargetRef)
	assert.Equal(t, vpa.Annotations, annotations)
	// Update the annotations (empty).
	annotations = vpaAnnotationsMap{}
	vpa = addVpa(cluster, testVpaID, annotations, testSelectorStr, testTargetRef)
	assert.Equal(t, vpa.Annotations, annotations)
}

// Creates a VPA and a matching pod, then change the VPA pod selector 3 times:
// first such that it still matches the pod, then such that it no longer matches
// the pod, finally such that it matches the pod again. Verifies that the links
// between the pod and the VPA are updated correctly each time.
func TestUpdatePodSelector(t *testing.T) {
	cluster := NewClusterState(testGcPeriod)
	addTestPod(cluster)
	addTestContainer(t, cluster)

	// Update the VPA selector such that it still matches the Pod.
	vpa := addVpa(cluster, testVpaID, testAnnotations, "label-1 in (value-1,value-2)", testTargetRef)
	assert.True(t, vpa.UsesAggregation(cluster.aggregateStateKeyForContainerID(testContainerID)))

	// Update the VPA selector to no longer match the Pod.
	vpa = addVpa(cluster, testVpaID, testAnnotations, "label-1 = value-2", testTargetRef)
	assert.False(t, vpa.UsesAggregation(cluster.aggregateStateKeyForContainerID(testContainerID)))

	// Update the VPA selector to match the Pod again.
	vpa = addVpa(cluster, testVpaID, testAnnotations, "label-1 = value-1", testTargetRef)
	assert.True(t, vpa.UsesAggregation(cluster.aggregateStateKeyForContainerID(testContainerID)))
}

// Test setting ResourcePolicy and UpdatePolicy on adding or updating VPA object
func TestAddOrUpdateVPAPolicies(t *testing.T) {
	testVpaBuilder := test.VerticalPodAutoscaler().WithName(testVpaID.VpaName).
		WithNamespace(testVpaID.Namespace).WithContainer(testContainerID.ContainerName)
	updateModeRecreate := vpa_types.UpdateModeRecreate
	updateModeOff := vpa_types.UpdateModeOff
	scalingModeAuto := vpa_types.ContainerScalingModeAuto
	scalingModeOff := vpa_types.ContainerScalingModeOff
	cases := []struct {
		name                string
		oldVpa              *vpa_types.VerticalPodAutoscaler
		newVpa              *vpa_types.VerticalPodAutoscaler
		resourcePolicy      *vpa_types.PodResourcePolicy
		expectedScalingMode *vpa_types.ContainerScalingMode
		expectedUpdateMode  *vpa_types.UpdateMode
		expectedAPIVersion  string
	}{
		{
			name:   "Defaults to auto",
			oldVpa: nil,
			newVpa: testVpaBuilder.WithUpdateMode(vpa_types.UpdateModeOff).Get(),
			// Container scaling mode is a separate concept from update mode in the VPA object,
			// hence the UpdateModeOff does not influence container scaling mode here.
			expectedScalingMode: &scalingModeAuto,
			expectedUpdateMode:  &updateModeOff,
			expectedAPIVersion:  "v1",
		}, {
			name:   "Default scaling mode set to Off",
			oldVpa: nil,
			newVpa: testVpaBuilder.WithUpdateMode(vpa_types.UpdateModeRecreate).Get(),
			resourcePolicy: &vpa_types.PodResourcePolicy{
				ContainerPolicies: []vpa_types.ContainerResourcePolicy{
					{
						ContainerName: "*",
						Mode:          &scalingModeOff,
					},
				},
			},
			expectedScalingMode: &scalingModeOff,
			expectedUpdateMode:  &updateModeRecreate,
			expectedAPIVersion:  "v1",
		}, {
			name:   "Explicit scaling mode set to Off",
			oldVpa: nil,
			newVpa: testVpaBuilder.WithUpdateMode(vpa_types.UpdateModeRecreate).Get(),
			resourcePolicy: &vpa_types.PodResourcePolicy{
				ContainerPolicies: []vpa_types.ContainerResourcePolicy{
					{
						ContainerName: testContainerID.ContainerName,
						Mode:          &scalingModeOff,
					},
				},
			},
			expectedScalingMode: &scalingModeOff,
			expectedUpdateMode:  &updateModeRecreate,
			expectedAPIVersion:  "v1",
		}, {
			name:   "Other container has explicit scaling mode Off",
			oldVpa: nil,
			newVpa: testVpaBuilder.WithUpdateMode(vpa_types.UpdateModeRecreate).Get(),
			resourcePolicy: &vpa_types.PodResourcePolicy{
				ContainerPolicies: []vpa_types.ContainerResourcePolicy{
					{
						ContainerName: "other-container",
						Mode:          &scalingModeOff,
					},
				},
			},
			expectedScalingMode: &scalingModeAuto,
			expectedUpdateMode:  &updateModeRecreate,
			expectedAPIVersion:  "v1",
		}, {
			name:   "Scaling mode to default Off",
			oldVpa: testVpaBuilder.WithUpdateMode(vpa_types.UpdateModeRecreate).Get(),
			newVpa: testVpaBuilder.WithUpdateMode(vpa_types.UpdateModeRecreate).Get(),
			resourcePolicy: &vpa_types.PodResourcePolicy{
				ContainerPolicies: []vpa_types.ContainerResourcePolicy{
					{
						ContainerName: "*",
						Mode:          &scalingModeOff,
					},
				},
			},
			expectedScalingMode: &scalingModeOff,
			expectedUpdateMode:  &updateModeRecreate,
			expectedAPIVersion:  "v1",
		}, {
			name:   "Scaling mode to explicit Off",
			oldVpa: testVpaBuilder.WithUpdateMode(vpa_types.UpdateModeRecreate).Get(),
			newVpa: testVpaBuilder.WithUpdateMode(vpa_types.UpdateModeRecreate).Get(),
			resourcePolicy: &vpa_types.PodResourcePolicy{
				ContainerPolicies: []vpa_types.ContainerResourcePolicy{
					{
						ContainerName: testContainerID.ContainerName,
						Mode:          &scalingModeOff,
					},
				},
			},
			expectedScalingMode: &scalingModeOff,
			expectedUpdateMode:  &updateModeRecreate,
			expectedAPIVersion:  "v1",
		},
		// Tests checking changes to UpdateMode.
		{
			name:                "UpdateMode from Off to Recreate",
			oldVpa:              testVpaBuilder.WithUpdateMode(vpa_types.UpdateModeOff).Get(),
			newVpa:              testVpaBuilder.WithUpdateMode(vpa_types.UpdateModeRecreate).Get(),
			expectedScalingMode: &scalingModeAuto,
			expectedUpdateMode:  &updateModeRecreate,
			expectedAPIVersion:  "v1",
		}, {
			name:                "UpdateMode from Recreate to Off",
			oldVpa:              testVpaBuilder.WithUpdateMode(vpa_types.UpdateModeRecreate).Get(),
			newVpa:              testVpaBuilder.WithUpdateMode(vpa_types.UpdateModeOff).Get(),
			expectedScalingMode: &scalingModeAuto,
			expectedUpdateMode:  &updateModeOff,
			expectedAPIVersion:  "v1",
		},
		// Test different API versions being recorded.
		// Note that this path for testing the apiVersions is not actively exercised
		// in a running recommender. The GroupVersion is cleared before it reaches
		// the recommenders code. These tests only test the propagation of version
		// changes. When introducing new api versions that need to be differentiated
		// in logic and/or metrics a dedicated detection mechanism is needed for
		// those new versions. We can not get this information from the api request:
		// https://github.com/kubernetes/kubernetes/pull/59264#issuecomment-362579495
		{
			name:                "Record APIVersion v1",
			oldVpa:              nil,
			newVpa:              testVpaBuilder.WithGroupVersion(metav1.GroupVersion(vpa_types.SchemeGroupVersion)).Get(),
			expectedScalingMode: &scalingModeAuto,
			expectedAPIVersion:  "v1",
		},
		{
			name:   "Record APIVersion v1beta2",
			oldVpa: nil,
			newVpa: testVpaBuilder.WithGroupVersion(metav1.GroupVersion{
				Group:   vpa_types.SchemeGroupVersion.Group,
				Version: "v1beta2",
			}).Get(),
			expectedScalingMode: &scalingModeAuto,
			expectedAPIVersion:  "v1beta2",
		},
		{
			name:   "Record APIVersion v1beta1",
			oldVpa: nil,
			newVpa: testVpaBuilder.WithGroupVersion(metav1.GroupVersion{
				Group:   vpa_types.SchemeGroupVersion.Group,
				Version: "v1beta1",
			}).Get(),
			expectedScalingMode: &scalingModeAuto,
			expectedAPIVersion:  "v1beta1",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cluster := NewClusterState(testGcPeriod)
			addTestPod(cluster)
			addTestContainer(t, cluster)
			if tc.oldVpa != nil {
				oldVpa := addVpaObject(cluster, testVpaID, tc.oldVpa, testSelectorStr)
				if !assert.Contains(t, cluster.vpas, testVpaID) {
					t.FailNow()
				}
				assert.Equal(t, 1, oldVpa.aggregationCount(), "Expected one container aggregation in VPA %v", testVpaID)
				oldVpa.forEachAggregation(func(containerName string, aggregation *AggregateContainerState) {
					assert.Equal(t, &scalingModeAuto, aggregation.GetScalingMode(), "Unexpected scaling mode for container %s", containerName)
				})
			}
			tc.newVpa.Spec.ResourcePolicy = tc.resourcePolicy
			addVpaObject(cluster, testVpaID, tc.newVpa, testSelectorStr)
			vpa, found := cluster.vpas[testVpaID]
			if !assert.True(t, found, "VPA %+v not found in cluster state.", testVpaID) {
				t.FailNow()
			}
			assert.Equal(t, tc.expectedUpdateMode, vpa.UpdateMode)
			assert.Equal(t, 1, vpa.aggregationCount(), "Expected one container aggregation in VPA %v", testVpaID)
			vpa.forEachAggregation(func(containerName string, aggregation *AggregateContainerState) {
				assert.Equal(t, tc.expectedUpdateMode, aggregation.UpdateMode, "Unexpected update mode for container %s", containerName)
				assert.Equal(t, tc.expectedScalingMode, aggregation.GetScalingMode(), "Unexpected scaling mode for container %s", containerName)
			})
			assert.Equal(t, tc.expectedAPIVersion, vpa.APIVersion)
		})
	}
}

// Verify that two copies of the same AggregateStateKey are equal.
func TestEqualAggregateStateKey(t *testing.T) {
	cluster := NewClusterState(testGcPeriod)
	pod := addTestPod(cluster)
	key1 := cluster.MakeAggregateStateKey(pod, "container-1")
	key2 := cluster.MakeAggregateStateKey(pod, "container-1")
	assert.True(t, key1 == key2)
}

// Verify that two containers with the same name, living in two pods with the same namespace and labels
// (although different pod names) are aggregated together.
func TestTwoPodsWithSameLabels(t *testing.T) {
	podID1 := PodID{"namespace-1", "pod-1"}
	podID2 := PodID{"namespace-1", "pod-2"}
	containerID1 := ContainerID{podID1, "foo-container"}
	containerID2 := ContainerID{podID2, "foo-container"}

	cluster := NewClusterState(testGcPeriod)
	cluster.AddOrUpdatePod(podID1, testLabels, corev1.PodRunning)
	cluster.AddOrUpdatePod(podID2, testLabels, corev1.PodRunning)
	err := cluster.AddOrUpdateContainer(containerID1, testRequest)
	assert.NoError(t, err)
	err = cluster.AddOrUpdateContainer(containerID2, testRequest)
	assert.NoError(t, err)

	// Expect only one aggregation to be created.
	assert.Equal(t, 1, len(cluster.aggregateStateMap))
}

// Verify that two identical containers in different namespaces are not aggregated together.
func TestTwoPodsWithDifferentNamespaces(t *testing.T) {
	podID1 := PodID{"namespace-1", "foo-pod"}
	podID2 := PodID{"namespace-2", "foo-pod"}
	containerID1 := ContainerID{podID1, "foo-container"}
	containerID2 := ContainerID{podID2, "foo-container"}

	cluster := NewClusterState(testGcPeriod)
	cluster.AddOrUpdatePod(podID1, testLabels, corev1.PodRunning)
	cluster.AddOrUpdatePod(podID2, testLabels, corev1.PodRunning)
	err := cluster.AddOrUpdateContainer(containerID1, testRequest)
	assert.NoError(t, err)
	err = cluster.AddOrUpdateContainer(containerID2, testRequest)
	assert.NoError(t, err)

	// Expect two separate aggregations to be created.
	assert.Equal(t, 2, len(cluster.aggregateStateMap))
	// Expect only one entry to be present in the labels set map.
	assert.Equal(t, 1, len(cluster.labelSetMap))
}

// Verifies that a VPA with an empty selector (matching all pods) matches a pod
// with labels as well as a pod with no labels.
func TestEmptySelector(t *testing.T) {
	cluster := NewClusterState(testGcPeriod)
	// Create a VPA with an empty selector (matching all pods).
	vpa := addVpa(cluster, testVpaID, testAnnotations, "", testTargetRef)
	// Create a pod with labels. Add a container.
	cluster.AddOrUpdatePod(testPodID, testLabels, corev1.PodRunning)
	containerID1 := ContainerID{testPodID, "foo"}
	assert.NoError(t, cluster.AddOrUpdateContainer(containerID1, testRequest))

	// Create a pod without labels. Add a container.
	anotherPodID := PodID{"namespace-1", "pod-2"}
	cluster.AddOrUpdatePod(anotherPodID, emptyLabels, corev1.PodRunning)
	containerID2 := ContainerID{anotherPodID, "foo"}
	assert.NoError(t, cluster.AddOrUpdateContainer(containerID2, testRequest))

	// Both pods should be matched by the VPA.
	assert.True(t, vpa.UsesAggregation(cluster.aggregateStateKeyForContainerID(containerID1)))
	assert.True(t, vpa.UsesAggregation(cluster.aggregateStateKeyForContainerID(containerID2)))
}

func TestRecordRecommendation(t *testing.T) {
	cases := []struct {
		name               string
		recommendation     *vpa_types.RecommendedPodResources
		lastLogged         time.Time
		now                time.Time
		expectedEmpty      bool
		expectedLastLogged time.Time
		expectedError      error
	}{
		{
			name:           "VPA has recommendation",
			recommendation: test.Recommendation().WithContainer("test").WithTarget("100m", "200G").Get(),
			now:            testTimestamp,
			expectedEmpty:  false,
			expectedError:  nil,
		}, {
			name:           "VPA recommendation appears",
			recommendation: test.Recommendation().WithContainer("test").WithTarget("100m", "200G").Get(),
			lastLogged:     testTimestamp.Add(-10 * time.Minute),
			now:            testTimestamp,
			expectedEmpty:  false,
			expectedError:  nil,
		}, {
			name:               "VPA recommendation missing",
			recommendation:     &vpa_types.RecommendedPodResources{},
			lastLogged:         testTimestamp.Add(-10 * time.Minute),
			now:                testTimestamp,
			expectedEmpty:      true,
			expectedLastLogged: testTimestamp.Add(-10 * time.Minute),
			expectedError:      nil,
		}, {
			name:               "VPA recommendation missing and needs logging",
			recommendation:     &vpa_types.RecommendedPodResources{},
			lastLogged:         testTimestamp.Add(-40 * time.Minute),
			now:                testTimestamp,
			expectedEmpty:      true,
			expectedLastLogged: testTimestamp,
			expectedError:      fmt.Errorf("VPA namespace-1/vpa-1 is missing recommendation for more than %v", RecommendationMissingMaxDuration),
		}, {
			name:               "VPA recommendation disappears",
			recommendation:     &vpa_types.RecommendedPodResources{},
			now:                testTimestamp,
			expectedEmpty:      true,
			expectedLastLogged: testTimestamp,
			expectedError:      nil,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cluster := NewClusterState(testGcPeriod)
			vpa := addVpa(cluster, testVpaID, testAnnotations, testSelectorStr, testTargetRef)
			cluster.vpas[testVpaID].SetRecommendationDirect(tc.recommendation)
			if !tc.lastLogged.IsZero() {
				cluster.emptyVPAs[testVpaID] = tc.lastLogged
			}

			err := cluster.RecordRecommendation(vpa, tc.now)
			if tc.expectedError != nil {
				assert.Equal(t, tc.expectedError, err)
			} else {
				assert.NoError(t, err)
				if tc.expectedEmpty {
					assert.Contains(t, cluster.emptyVPAs, testVpaID)
					assert.Equal(t, cluster.emptyVPAs[testVpaID], tc.expectedLastLogged)
				} else {
					assert.NotContains(t, cluster.emptyVPAs, testVpaID)
				}
			}
		})
	}
}

type podDesc struct {
	id     PodID
	labels labels.Set
	phase  corev1.PodPhase
}

func TestGetActiveMatchingPods(t *testing.T) {
	cases := []struct {
		name         string
		vpaSelector  string
		pods         []podDesc
		expectedPods []PodID
	}{
		{
			name:         "No pods",
			vpaSelector:  testSelectorStr,
			pods:         []podDesc{},
			expectedPods: []PodID{},
		}, {
			name:        "Matching pod",
			vpaSelector: testSelectorStr,
			pods: []podDesc{
				{
					id:     testPodID,
					labels: testLabels,
					phase:  corev1.PodRunning,
				},
			},
			expectedPods: []PodID{testPodID},
		}, {
			name:        "Matching pod is inactive",
			vpaSelector: testSelectorStr,
			pods: []podDesc{
				{
					id:     testPodID,
					labels: testLabels,
					phase:  corev1.PodFailed,
				},
			},
			expectedPods: []PodID{testPodID},
		}, {
			name:        "No matching pods",
			vpaSelector: testSelectorStr,
			pods: []podDesc{
				{
					id:     testPodID,
					labels: emptyLabels,
					phase:  corev1.PodRunning,
				}, {
					id:     PodID{Namespace: "different-than-vpa", PodName: "pod-1"},
					labels: testLabels,
					phase:  corev1.PodRunning,
				},
			},
			expectedPods: []PodID{},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cluster := NewClusterState(testGcPeriod)
			vpa := addVpa(cluster, testVpaID, testAnnotations, tc.vpaSelector, testTargetRef)
			for _, pod := range tc.pods {
				cluster.AddOrUpdatePod(pod.id, pod.labels, pod.phase)
			}
			pods := cluster.GetMatchingPods(vpa)
			assert.ElementsMatch(t, tc.expectedPods, pods)
		})
	}
}

func TestVPAWithMatchingPods(t *testing.T) {
	cases := []struct {
		name          string
		vpaSelector   string
		pods          []podDesc
		expectedMatch int
	}{
		{
			name:          "No pods",
			vpaSelector:   testSelectorStr,
			pods:          []podDesc{},
			expectedMatch: 0,
		},
		{
			name:        "VPA with matching pod",
			vpaSelector: testSelectorStr,
			pods: []podDesc{
				{
					testPodID,
					testLabels,
					corev1.PodRunning,
				},
			},
			expectedMatch: 1,
		},
		{
			name:        "No matching pod",
			vpaSelector: testSelectorStr,
			pods: []podDesc{
				{
					testPodID,
					emptyLabels,
					corev1.PodRunning,
				},
			},
			expectedMatch: 0,
		},
		{
			name:        "VPA with 2 matching pods, 1 not matching",
			vpaSelector: testSelectorStr,
			pods: []podDesc{
				{
					testPodID,
					emptyLabels, // does not match VPA
					corev1.PodRunning,
				},
				{
					testPodID3,
					testLabels,
					corev1.PodRunning,
				},
				{
					testPodID4,
					testLabels,
					corev1.PodRunning,
				},
			},
			expectedMatch: 2,
		},
	}
	// Run with adding VPA first
	for _, tc := range cases {
		t.Run(tc.name+", VPA first", func(t *testing.T) {
			cluster := NewClusterState(testGcPeriod)
			vpa := addVpa(cluster, testVpaID, testAnnotations, tc.vpaSelector, testTargetRef)
			for _, podDesc := range tc.pods {
				cluster.AddOrUpdatePod(podDesc.id, podDesc.labels, podDesc.phase)
				containerID := ContainerID{testPodID, "foo"}
				assert.NoError(t, cluster.AddOrUpdateContainer(containerID, testRequest))
			}
			assert.Equal(t, tc.expectedMatch, cluster.vpas[vpa.ID].PodCount)
		})
	}
	// Run with adding Pods first
	for _, tc := range cases {
		t.Run(tc.name+", Pods first", func(t *testing.T) {
			cluster := NewClusterState(testGcPeriod)
			for _, podDesc := range tc.pods {
				cluster.AddOrUpdatePod(podDesc.id, podDesc.labels, podDesc.phase)
				containerID := ContainerID{testPodID, "foo"}
				assert.NoError(t, cluster.AddOrUpdateContainer(containerID, testRequest))
			}
			vpa := addVpa(cluster, testVpaID, testAnnotations, tc.vpaSelector, testTargetRef)
			assert.Equal(t, tc.expectedMatch, cluster.vpas[vpa.ID].PodCount)
		})
	}
}

func TestLabelSetGCLifecycle(t *testing.T) {
	tests := []struct {
		name           string
		containers     []string
		sampled        string
		deletePod      bool
		gcAfter        time.Duration
		wantAggregates int
		wantLabels     bool
	}{
		{
			name:       "keeps labels for a live pod after its aggregate expires",
			containers: []string{"container-1"},
			gcAfter:    9 * 24 * time.Hour,
			wantLabels: true,
		},
		{
			name:           "keeps labels for a surviving aggregate",
			containers:     []string{"empty-container", "sampled-container"},
			sampled:        "sampled-container",
			deletePod:      true,
			wantAggregates: 1,
			wantLabels:     true,
		},
		{
			name:      "removes orphaned labels that never had an aggregate",
			deletePod: true,
		},
		{
			name:       "removes orphaned labels when an empty aggregate is collected",
			containers: []string{"empty-container"},
			deletePod:  true,
		},
		{
			name:       "removes orphaned labels when a sampled aggregate expires",
			containers: []string{"sampled-container"},
			sampled:    "sampled-container",
			deletePod:  true,
			gcAfter:    9 * 24 * time.Hour,
		},
	}

	podID := PodID{Namespace: "namespace-1", PodName: "pod-1"}
	podLabels := labels.Set{"label-key": "label-value"}
	labelKey := labelSetKey(podLabels.String())

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cluster := NewClusterState(time.Hour)
			cluster.AddOrUpdatePod(podID, podLabels, corev1.PodRunning)
			assert.Contains(t, cluster.labelSetMap, labelKey)

			for _, name := range tc.containers {
				containerID := ContainerID{PodID: podID, ContainerName: name}
				if err := cluster.AddOrUpdateContainer(containerID, nil); err != nil {
					t.Fatalf("%v", err)
				}
			}

			now := time.Now()
			var sampledKey AggregateStateKey
			if tc.sampled != "" {
				containerID := ContainerID{PodID: podID, ContainerName: tc.sampled}
				sampledKey = cluster.aggregateStateKeyForContainerID(containerID)
				if err := cluster.AddSample(&ContainerUsageSampleWithKey{
					ContainerUsageSample: ContainerUsageSample{MeasureStart: now, Usage: 100, Resource: ResourceCPU},
					Container:            containerID,
				}); err != nil {
					t.Fatalf("%v", err)
				}
			}
			if tc.deletePod {
				cluster.DeletePod(podID)
			}

			cluster.garbageCollectAggregateCollectionStates(context.Background(), now.Add(tc.gcAfter), nil)

			assert.Len(t, cluster.aggregateStateMap, tc.wantAggregates)
			if sampledKey != nil {
				if tc.wantAggregates > 0 {
					assert.Contains(t, cluster.aggregateStateMap, sampledKey)
				} else {
					assert.NotContains(t, cluster.aggregateStateMap, sampledKey)
				}
			}
			if tc.wantLabels {
				assert.Equal(t, podLabels, cluster.labelSetMap[labelKey])
			} else {
				assert.NotContains(t, cluster.labelSetMap, labelKey)
			}
		})
	}
}

func TestLabelSetGCAfterPodLabelChange(t *testing.T) {
	cluster := NewClusterState(time.Hour)
	podID := PodID{Namespace: "namespace-1", PodName: "pod-1"}
	oldLabels := labels.Set{"label": "v1"}
	newLabels := labels.Set{"label": "v2"}
	oldKey := labelSetKey(oldLabels.String())
	newKey := labelSetKey(newLabels.String())

	cluster.AddOrUpdatePod(podID, oldLabels, corev1.PodRunning)
	cluster.AddOrUpdatePod(podID, newLabels, corev1.PodRunning)
	assert.Contains(t, cluster.labelSetMap, oldKey)

	cluster.garbageCollectAggregateCollectionStates(context.Background(), time.Now(), nil)

	assert.NotContains(t, cluster.labelSetMap, oldKey)
	assert.Equal(t, newLabels, cluster.labelSetMap[newKey])
}

func TestCompactModelStructSizes(t *testing.T) {
	assert.LessOrEqual(t, unsafe.Sizeof(ContainerState{}), uintptr(80), "ContainerState should fit in 80 B size class")
	assert.LessOrEqual(t, unsafe.Sizeof(PodState{}), uintptr(96), "PodState should fit in 96 B size class")
	assert.LessOrEqual(t, unsafe.Sizeof(podBlock1{}), uintptr(192), "podBlock1 should fit in 192 B size class")
	assert.LessOrEqual(t, unsafe.Sizeof(podBlock2{}), uintptr(288), "podBlock2 should fit in 288 B size class")
	assert.Equal(t, uintptr(0), unsafe.Offsetof(podBlock1{}.pod), "podBlock1.pod must be at offset 0")
	assert.Equal(t, uintptr(0), unsafe.Offsetof(podBlock2{}.pod), "podBlock2.pod must be at offset 0")
	assert.LessOrEqual(t, unsafe.Sizeof(AggregateContainerState{}), uintptr(192), "AggregateContainerState should fit in 192 B size class")
	assert.LessOrEqual(t, unsafe.Sizeof(aggregateContainerStateBlock{}), uintptr(352), "aggregateContainerStateBlock should fit in 352 B size class")
}

func TestPodBlockLazyMaterializationAndGCRecovery(t *testing.T) {
	ctx := context.Background()
	cluster := NewClusterState(testGcPeriod)
	vpa1 := addVpa(cluster, testVpaID, testAnnotations, "app = web", testTargetRef)
	vpa2 := addVpa(cluster, VpaID{Namespace: "namespace-1", VpaName: "vpa-2"}, testAnnotations, "app = api", testTargetRef)

	podObj := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Namespace:       "namespace-1",
			Name:            "stream-pod",
			UID:             types.UID("uid-1"),
			ResourceVersion: "10",
			Labels:          map[string]string{"app": "web"},
		},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{{Name: "c1"}, {Name: "c2"}},
		},
		Status: corev1.PodStatus{Phase: corev1.PodRunning},
	}

	cluster.EnsurePodCapacity(16)
	syncGen := cluster.BeginPodSync()
	ps, exists, unchanged, _ := cluster.SyncPodStart(syncGen, podObj)
	assert.False(t, exists)
	assert.False(t, unchanged)
	ps = cluster.SyncPodUpsert(syncGen, ps, podObj)
	cluster.SyncPodContainer(ps, "c1", testRequest)
	cluster.SyncPodContainer(ps, "c2", testRequest)
	cluster.SyncPodFinish(ps, podObj, [4]uint32{2, 0, 0, 0})

	// Remains lazy until Pods() or >2 containers; PodCount() does not materialize.
	assert.True(t, ps.isContainersLazy())
	assert.Nil(t, ps.Containers)
	assert.Equal(t, 1, cluster.PodCount())
	assert.True(t, ps.isContainersLazy())
	assert.Equal(t, 1, vpa1.PodCount)
	assert.Equal(t, 0, vpa2.PodCount)

	// Unchanged fast path works on lazy pods.
	syncGen2 := cluster.BeginPodSync()
	_, exists, unchanged, counts := cluster.SyncPodStart(syncGen2, podObj)
	assert.True(t, exists)
	assert.True(t, unchanged)
	assert.Equal(t, [4]uint16{2, 0, 0, 0}, counts)

	// Record metrics + time.Unix(0,0) OOM directly against inline ContainerStates.
	c1 := cluster.GetContainer(ContainerID{PodID: ps.ID, ContainerName: "c1"})
	c2 := cluster.GetContainer(ContainerID{PodID: ps.ID, ContainerName: "c2"})
	assert.NotNil(t, c1)
	assert.NotNil(t, c2)
	assert.Nil(t, c1.aggregator)
	assert.NoError(t, cluster.RecordOOM(ContainerID{PodID: ps.ID, ContainerName: "c2"}, time.Unix(0, 0), ResourceAmount(10)))
	assert.True(t, c2.hasLastMemorySample())
	assert.Equal(t, time.Unix(0, 0).UTC(), c2.lastMemorySampleStart())

	_, added, dropped := cluster.AddContainerMetrics(ContainerID{PodID: ps.ID, ContainerName: "c1"}, testTimestamp, Resources{
		ResourceCPU:    CPUAmountFromCores(0.5),
		ResourceMemory: MemoryAmountFromBytes(128 * 1024 * 1024),
	}, false, nil)
	assert.Equal(t, 2, added)
	assert.Equal(t, 0, dropped)
	assert.True(t, ps.isContainersLazy())

	// Expire and GC c1's aggregate state; subsequent sample on lazy inline container must recover.
	gcTime := testTimestamp.Add(10 * 24 * time.Hour)
	cluster.garbageCollectAggregateCollectionStates(ctx, gcTime, testControllerFetcher)
	assert.NotContains(t, cluster.aggregateStateMap, cluster.makeConcreteAggregateStateKey(ps, "c1"))
	assert.False(t, vpa1.UsesAggregation(cluster.MakeAggregateStateKey(ps, "c1")))

	_, added, dropped = cluster.AddContainerMetrics(ContainerID{PodID: ps.ID, ContainerName: "c1"}, gcTime.Add(time.Hour), Resources{
		ResourceCPU: CPUAmountFromCores(0.75),
	}, false, ps)
	assert.Equal(t, 1, added)
	assert.Equal(t, 0, dropped)
	assert.True(t, vpa1.UsesAggregation(cluster.MakeAggregateStateKey(ps, "c1")))

	// Label change on lazy pod updates VPA links and embedded cachedAgg.
	podObjRelabeled := podObj.DeepCopy()
	podObjRelabeled.ResourceVersion = "11"
	podObjRelabeled.Labels = map[string]string{"app": "api"}
	syncGen3 := cluster.BeginPodSync()
	ps = cluster.SyncPodUpsert(syncGen3, ps, podObjRelabeled)
	assert.Equal(t, 0, vpa1.PodCount)
	assert.Equal(t, 1, vpa2.PodCount)
	assert.True(t, vpa2.UsesAggregation(cluster.MakeAggregateStateKey(ps, "c1")))
	assert.True(t, ps.isContainersLazy())

	// 3rd container spills to Containers map without relocating c1/c2 pointers.
	cluster.SyncPodContainer(ps, "c3", testRequest)
	assert.False(t, ps.isContainersLazy())
	assert.Same(t, c1, ps.Containers["c1"])
	assert.Same(t, c2, ps.Containers["c2"])
	assert.NotNil(t, ps.Containers["c3"])

	// A second lazy pod is materialized when cluster.Pods() is called.
	pod2Obj := podObj.DeepCopy()
	pod2Obj.Name = "stream-pod-2"
	pod2Obj.UID = types.UID("uid-2")
	ps2 := cluster.SyncPodUpsert(syncGen3, nil, pod2Obj)
	cluster.SyncPodContainer(ps2, "c1", testRequest)
	assert.True(t, ps2.isContainersLazy())
	allPods := cluster.Pods()
	assert.False(t, ps2.isContainersLazy())
	assert.Contains(t, allPods[ps2.ID].Containers, "c1")

	// Deleted pod panics with the same message as ContainerStateAggregatorProxy on stale access.
	cluster.DeletePod(ps2.ID)
	staleC1 := ps2.Containers["c1"]
	assert.PanicsWithValue(t, "Pod not present in the ClusterState: namespace-1/stream-pod-2", func() {
		staleC1.AddSample(&makeTestUsageSample().ContainerUsageSample)
	})
}

func TestClusterLabelSetMapOrphanGCAndVpasByNamespace(t *testing.T) {
	ctx := context.Background()
	cluster := NewClusterState(testGcPeriod)

	vpaNS1 := addVpa(cluster, VpaID{Namespace: "ns-1", VpaName: "vpa-1"}, testAnnotations, "app = alpha", testTargetRef)
	vpaNS2 := addVpa(cluster, VpaID{Namespace: "ns-2", VpaName: "vpa-2"}, testAnnotations, "app = beta", testTargetRef)
	assert.True(t, cluster.MatchesVPALabels("ns-1", labels.Set{"app": "alpha"}))
	assert.False(t, cluster.MatchesVPALabels("ns-1", labels.Set{"app": "beta"}))
	assert.True(t, cluster.MatchesVPALabels("ns-2", labels.Set{"app": "beta"}))

	pod1 := PodID{Namespace: "ns-1", PodName: "p1"}
	pod2 := PodID{Namespace: "ns-1", PodName: "p2"}
	cluster.AddOrUpdatePod(pod1, labels.Set{"app": "alpha"}, corev1.PodRunning)
	cluster.AddOrUpdatePod(pod2, labels.Set{"app": "ephemeral"}, corev1.PodRunning)
	assert.NoError(t, cluster.AddOrUpdateContainer(ContainerID{PodID: pod1, ContainerName: "c1"}, testRequest))
	assert.NoError(t, cluster.AddOrUpdateContainer(ContainerID{PodID: pod2, ContainerName: "c1"}, testRequest))
	assert.Len(t, cluster.labelSetMap, 2)
	assert.Equal(t, 1, vpaNS1.PodCount)
	assert.Equal(t, 0, vpaNS2.PodCount)

	// Delete pod2 and run GC: its empty unreferenced aggregate state and labelSetMap entry should be swept.
	cluster.DeletePod(pod2)
	cluster.garbageCollectAggregateCollectionStates(ctx, time.Now(), &fakeControllerFetcher{key: nil})
	assert.Len(t, cluster.aggregateStateMap, 1)
	assert.Len(t, cluster.labelSetMap, 1)

	// DeleteVpa updates vpasByNamespace and vpaSelectorStrs cleanly.
	assert.NoError(t, cluster.DeleteVpa(vpaNS2.ID))
	assert.False(t, cluster.MatchesVPALabels("ns-2", labels.Set{"app": "beta"}))
	assert.Equal(t, len(cluster.vpas), cluster.vpasIndexedCount)
}

func TestPointerKeyedCheckpointPodIndexParity(t *testing.T) {
	cluster := NewClusterState(testGcPeriod)
	vpaA := addVpa(cluster, VpaID{Namespace: "ns-1", VpaName: "vpa-a"}, testAnnotations, "app = a", testTargetRef)
	vpaB := addVpa(cluster, VpaID{Namespace: "ns-2", VpaName: "vpa-b"}, testAnnotations, "app = b", testTargetRef)

	now := testTimestamp.Add(time.Hour)
	// Add 2 streaming (lazy) pods under vpaA and 1 eager pod under vpaB.
	syncGen := cluster.BeginPodSync()
	for _, name := range []string{"pod-a1", "pod-a2"} {
		podObj := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Namespace:       "ns-1",
				Name:            name,
				UID:             types.UID("uid-" + name),
				ResourceVersion: "1",
				Labels:          map[string]string{"app": "a"},
			},
			Spec:   corev1.PodSpec{Containers: []corev1.Container{{Name: "c1"}, {Name: "c2"}}},
			Status: corev1.PodStatus{Phase: corev1.PodRunning},
		}
		ps := cluster.SyncPodUpsert(syncGen, nil, podObj)
		cluster.SyncPodContainer(ps, "c1", testRequest)
		cluster.SyncPodContainer(ps, "c2", testRequest)
		// c1 is active (WindowEnd = testTimestamp + 24h > now); c2 stays empty (WindowEnd zero).
		assert.NoError(t, cluster.AddSample(&ContainerUsageSampleWithKey{
			Container:            ContainerID{PodID: ps.ID, ContainerName: "c1"},
			ContainerUsageSample: ContainerUsageSample{MeasureStart: testTimestamp, Usage: 100 * 1024 * 1024, Resource: ResourceMemory},
		}))
	}
	podB := PodID{Namespace: "ns-2", PodName: "pod-b1"}
	cluster.AddOrUpdatePod(podB, labels.Set{"app": "b"}, corev1.PodRunning)
	assert.NoError(t, cluster.AddOrUpdateContainer(ContainerID{PodID: podB, ContainerName: "worker"}, testRequest))
	assert.NoError(t, cluster.AddSample(&ContainerUsageSampleWithKey{
		Container:            ContainerID{PodID: podB, ContainerName: "worker"},
		ContainerUsageSample: ContainerUsageSample{MeasureStart: testTimestamp, Usage: 200 * 1024 * 1024, Resource: ResourceMemory},
	}))

	idx := cluster.BuildCheckpointPodIndex(now)
	for _, vpa := range []*Vpa{vpaA, vpaB} {
		stateMap := vpa.AggregateStateByContainerName()
		gotIndexed := make(map[*ContainerState]*AggregateContainerState)
		idx.ForEachMatchingActiveContainer(vpa, stateMap, func(agg *AggregateContainerState, c *ContainerState) {
			gotIndexed[c] = agg
		})

		gotSingle := make(map[*ContainerState]*AggregateContainerState)
		cluster.ForEachMatchingActiveContainerForVPA(vpa, now, stateMap, func(agg *AggregateContainerState, c *ContainerState) {
			gotSingle[c] = agg
		})

		wantRef := make(map[*ContainerState]*AggregateContainerState)
		for _, pod := range cluster.Pods() {
			for containerName, container := range pod.Containers {
				if !container.IsBeforeWindowEnd(now) {
					continue
				}
				state, exists := stateMap[containerName]
				if !exists {
					continue
				}
				if vpa.UsesAggregation(cluster.MakeAggregateStateKey(pod, containerName)) {
					wantRef[container] = state
				}
			}
		}

		assert.NotEmpty(t, wantRef)
		assert.Equal(t, wantRef, gotIndexed)
		assert.Equal(t, wantRef, gotSingle)
	}
}

func TestPodBlock1SpillPreservesPointerIdentity(t *testing.T) {
	cluster := NewClusterState(testGcPeriod)
	podObj := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Namespace:       "ns-1",
			Name:            "single-ctr-pod",
			UID:             types.UID("uid-single"),
			ResourceVersion: "1",
			Labels:          map[string]string{"app": "single"},
		},
		Spec:   corev1.PodSpec{Containers: []corev1.Container{{Name: "c1"}}},
		Status: corev1.PodStatus{Phase: corev1.PodRunning},
	}

	syncGen := cluster.BeginPodSync()
	ps := cluster.SyncPodUpsert(syncGen, nil, podObj)
	assert.Equal(t, 1, ps.inlineCap())
	cluster.SyncPodContainer(ps, "c1", testRequest)
	assert.True(t, ps.isContainersLazy())

	c1 := cluster.GetContainer(ContainerID{PodID: ps.ID, ContainerName: "c1"})
	assert.NotNil(t, c1)

	// Adding a 2nd container spills from podBlock1 to Containers map without relocating c1.
	cluster.SyncPodContainer(ps, "c2", testRequest)
	assert.False(t, ps.isContainersLazy())
	assert.Same(t, c1, ps.Containers["c1"])
	assert.NotNil(t, ps.Containers["c2"])
	name, ok := ps.containerNameOf(c1)
	assert.True(t, ok)
	assert.Equal(t, "c1", name)
}

func TestGetLabelSetKeyParityInterningAndZeroAlloc(t *testing.T) {
	cluster := NewClusterState(testGcPeriod)
	cases := []labels.Set{
		{},
		{"app": "web"},
		{"a": "1", "a-b": "2", "a_b": "3", "a.b": "4", "a=b": "5", "aa": "6"},
		{"k01": "v01", "k02": "v02", "k03": "v03", "k04": "v04", "k05": "v05", "k06": "v06",
			"k07": "v07", "k08": "v08", "k09": "v09", "k10": "v10", "k11": "v11", "k12": "v12",
			"k13": "v13", "k14": "v14", "k15": "v15", "k16": "v16", "k17": "v17", "k18": "v18"},
		{"long-key-1": "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
			"long-key-2": "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"},
	}

	for _, ls := range cases {
		k1 := cluster.getLabelSetKey(ls)
		assert.Equal(t, ls.String(), string(k1))
		// Second call with a fresh map copy must return the exact same backing string pointer.
		lsCopy := make(labels.Set, len(ls))
		maps.Copy(lsCopy, ls)
		k2 := cluster.getLabelSetKey(lsCopy)
		assert.Equal(t, k1, k2)
		if len(k1) > 0 {
			assert.Equal(t, unsafe.StringData(string(k1)), unsafe.StringData(string(k2)))
		}
	}

	// Steady-state cache hit for typical <=16-label, <=256 B sets must allocate 0 bytes.
	hotLabels := labels.Set{"app": "web", "tier": "frontend", "a": "1", "a-b": "2"}
	_ = cluster.getLabelSetKey(hotLabels)
	allocs := testing.AllocsPerRun(50, func() {
		_ = cluster.getLabelSetKey(hotLabels)
	})
	assert.Equal(t, float64(0), allocs)
}

func TestContainerLastMemorySampleExtremeTimestamps(t *testing.T) {
	c := &ContainerState{}
	assert.False(t, c.hasLastMemorySample())
	assert.True(t, c.lastMemorySampleStart().IsZero())

	timestamps := []time.Time{
		time.Unix(0, 0).UTC(),
		time.Date(1600, 1, 2, 3, 4, 5, 987654321, time.UTC),
		time.Date(2300, 12, 31, 23, 59, 59, 123456789, time.UTC),
	}
	for _, ts := range timestamps {
		c.setLastMemorySampleStart(ts)
		assert.True(t, c.hasLastMemorySample())
		assert.Equal(t, ts, c.lastMemorySampleStart())
		assert.True(t, c.isBeforeLastMemorySample(ts.Add(-time.Nanosecond)))
		assert.False(t, c.isBeforeLastMemorySample(ts))
		assert.False(t, c.isBeforeLastMemorySample(ts.Add(time.Nanosecond)))
	}
	c.setLastMemorySampleStart(time.Time{})
	assert.False(t, c.hasLastMemorySample())
	assert.True(t, c.lastMemorySampleStart().IsZero())
}
