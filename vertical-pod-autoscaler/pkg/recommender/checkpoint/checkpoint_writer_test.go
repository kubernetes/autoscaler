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

package checkpoint

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	goruntime "runtime"
	"testing"
	"time"
	"weak"

	"github.com/stretchr/testify/assert"
	autoscalingv1 "k8s.io/api/autoscaling/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	core "k8s.io/client-go/testing"
	"k8s.io/klog/v2"
	klogtest "k8s.io/klog/v2/test"

	vpa_types "k8s.io/autoscaler/vertical-pod-autoscaler/pkg/apis/autoscaling.k8s.io/v1"
	fakeautoscalingv1 "k8s.io/autoscaler/vertical-pod-autoscaler/pkg/client/clientset/versioned/typed/autoscaling.k8s.io/v1/fake"
	"k8s.io/autoscaler/vertical-pod-autoscaler/pkg/recommender/model"
	"k8s.io/autoscaler/vertical-pod-autoscaler/pkg/utils/test"
)

// TODO: Extract these constants to a common test module.
var (
	testPodID1 = model.PodID{
		Namespace: "namespace-1",
		PodName:   "pod-1",
	}
	testContainerID1 = model.ContainerID{
		PodID:         testPodID1,
		ContainerName: "container-1",
	}
	testVpaID1 = model.VpaID{
		Namespace: "namespace-1",
		VpaName:   "vpa-1",
	}
	testLabels      = map[string]string{"label-1": "value-1"}
	testSelectorStr = "label-1 = value-1"
	testRequest     = model.Resources{
		model.ResourceCPU:    model.CPUAmountFromCores(3.14),
		model.ResourceMemory: model.MemoryAmountFromBytes(3.14e9),
	}
)

const testGcPeriod = time.Minute

func addVpa(t *testing.T, cluster model.ClusterState, vpaID model.VpaID, selector string) *model.Vpa {
	var apiObject vpa_types.VerticalPodAutoscaler
	apiObject.Namespace = vpaID.Namespace
	apiObject.Name = vpaID.VpaName
	labelSelector, _ := metav1.ParseToLabelSelector(selector)
	parsedSelector, _ := metav1.LabelSelectorAsSelector(labelSelector)
	err := cluster.AddOrUpdateVpa(&apiObject, parsedSelector)
	if err != nil {
		t.Fatalf("AddOrUpdateVpa() failed: %v", err)
	}
	return cluster.VPAs()[vpaID]
}

func TestMergeContainerStateForCheckpointDropsRecentMemoryPeak(t *testing.T) {
	for _, tc := range []struct {
		name      string
		replicas  int
		unusedKey bool
	}{
		{name: "single container", replicas: 1},
		{name: "replicas sharing an aggregate key", replicas: 2},
		{name: "unused key with the same container name", replicas: 2, unusedKey: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cluster := model.NewClusterState(testGcPeriod)
			interval := model.GetAggregationsConfig().MemoryAggregationIntervalDuration
			firstSampleTime := time.Unix(1700000000, 0)
			recentSampleTime := firstSampleTime.Add(interval)
			oldPeak := model.MemoryAmountFromBytes(1024 * 1024 * 1024)
			recentPeak := model.MemoryAmountFromBytes(2 * 1024 * 1024 * 1024)

			addMemorySample := func(id model.ContainerID, timestamp time.Time, usage model.ResourceAmount) {
				t.Helper()
				if err := cluster.AddSample(&model.ContainerUsageSampleWithKey{
					Container: id,
					ContainerUsageSample: model.ContainerUsageSample{
						MeasureStart: timestamp,
						Usage:        usage,
						Resource:     model.ResourceMemory,
					},
				}); err != nil {
					t.Fatal(err)
				}
			}
			for i := range tc.replicas {
				podID := model.PodID{Namespace: testPodID1.Namespace, PodName: fmt.Sprintf("replica-%d", i)}
				cluster.AddOrUpdatePod(podID, testLabels, corev1.PodRunning)
				id := model.ContainerID{PodID: podID, ContainerName: testContainerID1.ContainerName}
				if err := cluster.AddOrUpdateContainer(id, testRequest); err != nil {
					t.Fatal(err)
				}
				addMemorySample(id, firstSampleTime, oldPeak)
				addMemorySample(id, recentSampleTime, recentPeak)
			}
			if tc.unusedKey {
				podID := model.PodID{Namespace: testPodID1.Namespace, PodName: "unmatched"}
				cluster.AddOrUpdatePod(podID, labels.Set{"label-1": "other-value"}, corev1.PodRunning)
				id := model.ContainerID{PodID: podID, ContainerName: testContainerID1.ContainerName}
				if err := cluster.AddOrUpdateContainer(id, testRequest); err != nil {
					t.Fatal(err)
				}
				// Reuse the historical peaks bucket. Subtracting this unrelated
				// current peak would incorrectly remove the VPAs retained history.
				addMemorySample(id, recentSampleTime, oldPeak)
			}
			vpa := addVpa(t, cluster, testVpaID1, testSelectorStr)

			for _, completed := range []bool{false, true} {
				name := "current peaks excluded"
				now := recentSampleTime
				if completed {
					name = "completed peaks retained"
					now = now.Add(interval)
				}
				t.Run(name, func(t *testing.T) {
					expected := model.NewAggregateContainerState()
					for range tc.replicas {
						// Memory peaks enter the histogram at their windows end.
						expected.AggregateMemoryPeaks.AddSample(model.BytesFromMemoryAmount(oldPeak), 1, recentSampleTime)
						if completed {
							expected.AggregateMemoryPeaks.AddSample(model.BytesFromMemoryAmount(recentPeak), 1, recentSampleTime.Add(interval))
						}
					}
					podIndex := cluster.BuildCheckpointPodIndex(now)
					for _, states := range []map[string]*model.AggregateContainerState{
						buildAggregateContainerStateMap(vpa, cluster, now),
						buildAggregateContainerStateMapWithIndex(vpa, podIndex, now),
					} {
						state, exists := states[testContainerID1.ContainerName]
						if !assert.True(t, exists, "missing container history") || !assert.NotNil(t, state) {
							return
						}
						assert.True(t, expected.AggregateMemoryPeaks.Equals(state.AggregateMemoryPeaks),
							"unexpected checkpoint peaks: got %s, want %s", state.AggregateMemoryPeaks, expected.AggregateMemoryPeaks)
					}
				})
			}
		})
	}
}

func TestIsFetchingHistory(t *testing.T) {
	testCases := []struct {
		vpa               *model.Vpa
		isFetchingHistory bool
	}{
		{
			vpa:               &model.Vpa{},
			isFetchingHistory: false,
		},
		{
			vpa: func() *model.Vpa {
				vpa := model.NewVpa(model.VpaID{}, nil, time.Time{})
				vpa.SetConditionsMap(map[vpa_types.VerticalPodAutoscalerConditionType]vpa_types.VerticalPodAutoscalerCondition{
					vpa_types.FetchingHistory: {
						Type:   vpa_types.FetchingHistory,
						Status: corev1.ConditionFalse,
					},
				})
				return vpa
			}(),
			isFetchingHistory: false,
		},
		{
			vpa: func() *model.Vpa {
				vpa := model.NewVpa(model.VpaID{}, nil, time.Time{})
				vpa.SetConditionsMap(map[vpa_types.VerticalPodAutoscalerConditionType]vpa_types.VerticalPodAutoscalerCondition{
					vpa_types.FetchingHistory: {
						Type:   vpa_types.FetchingHistory,
						Status: corev1.ConditionTrue,
					},
				})
				return vpa
			}(),
			isFetchingHistory: true,
		},
	}

	for _, tc := range testCases {
		assert.Equalf(t, tc.isFetchingHistory, isFetchingHistory(tc.vpa), "%+v should have %v as isFetchingHistoryResult", tc.vpa, tc.isFetchingHistory)
	}
}

func TestGetVpasToCheckpointSorts(t *testing.T) {
	time1 := time.Unix(10000, 0)
	time2 := time.Unix(20000, 0)

	genVpaID := func(index int) model.VpaID {
		return model.VpaID{
			VpaName: fmt.Sprintf("vpa-%d", index),
		}
	}
	vpa0 := &model.Vpa{
		ID: genVpaID(0),
	}
	vpa1 := &model.Vpa{
		ID:                genVpaID(1),
		CheckpointWritten: time1,
	}
	vpa2 := &model.Vpa{
		ID:                genVpaID(2),
		CheckpointWritten: time2,
	}
	vpas := make(map[model.VpaID]*model.Vpa)
	addVpa := func(vpa *model.Vpa) {
		vpas[vpa.ID] = vpa
	}
	addVpa(vpa2)
	addVpa(vpa0)
	addVpa(vpa1)
	result := getVpasToCheckpoint(vpas)
	assert.Equal(t, genVpaID(0), result[0].ID)
	assert.Equal(t, genVpaID(1), result[1].ID)
	assert.Equal(t, genVpaID(2), result[2].ID)
}

func TestStoreCheckpointsMakesProgressEvenForCancelledContext(t *testing.T) {
	klogtest.InitKlog(t)
	tmpLogBuffer := bytes.NewBuffer(nil)
	klog.SetOutput(tmpLogBuffer)

	concurrentWorkers := 2

	// immediately cancel the context to check if at least checkpoints for `concurrentWorkers` number of VPAs get written
	ctx, cancelFunc := context.WithCancel(context.Background())
	cancelFunc()
	clusterState := model.NewClusterState(testGcPeriod)

	// prepare ClusterState with 5 VPAs referencing Pods
	vpaBuilder := test.VerticalPodAutoscaler().WithContainer("container-1").WithContainer("container-2").WithNamespace("test-namespace")

	for i := range 5 {
		targetRef := &autoscalingv1.CrossVersionObjectReference{
			Kind:       "Pod",
			Name:       fmt.Sprintf("pod-%d", i),
			APIVersion: "apps/v1",
		}
		labelSelector, _ := labels.Parse(fmt.Sprintf("app=pod-%d", i))
		vpa := vpaBuilder.WithName(fmt.Sprintf("vpa-%d", i)).WithTargetRef(targetRef).Get()
		err := clusterState.AddOrUpdateVpa(vpa, labelSelector)
		assert.NoError(t, err)
	}

	// prepare ClusterState with 5 pods that have 2 containers each
	for i := range 5 {
		podID := model.PodID{
			Namespace: "test-namespace",
			PodName:   fmt.Sprintf("pod-%d", i),
		}
		podLabels := map[string]string{"app": fmt.Sprintf("pod-%d", i)}
		clusterState.AddOrUpdatePod(podID, podLabels, corev1.PodRunning)
		for j := range 2 {
			containerID := model.ContainerID{
				PodID:         podID,
				ContainerName: fmt.Sprintf("container-%d", j),
			}
			err := clusterState.AddOrUpdateContainer(containerID, testRequest)
			assert.NoError(t, err)
		}
	}

	patchedCheckpoints := []string{}
	checkpointClient := &fakeautoscalingv1.FakeAutoscalingV1{Fake: &core.Fake{}}
	checkpointClient.AddReactor("patch", "verticalpodautoscalercheckpoints", func(action core.Action) (handled bool, ret runtime.Object, err error) {
		patchAction := action.(core.PatchAction)
		name := patchAction.GetName()
		time.Sleep(2 * time.Millisecond) // Simulate some delay in patching, such that we can test the timeout
		patchedCheckpoints = append(patchedCheckpoints, name)

		return true, nil, nil
	})

	writer := NewCheckpointWriter(clusterState, checkpointClient)
	writer.StoreCheckpoints(ctx, concurrentWorkers)

	// Because we have 2 concurrent workers, expect 2 VPAs to get processed. Each worker picks a VPA to process before checking if the context has been cancelled.
	// Each VPA has 2 Containers, therefore we expect 4 Checkpoints to be written
	assert.Equal(t, 4, len(patchedCheckpoints), "Expected 4 checkpoints to be written, but got %d", len(patchedCheckpoints))

	assert.Contains(t, tmpLogBuffer.String(), "context canceled")
}

func TestBuildAggregateContainerStateMapWithScratchPreservesLiveState(t *testing.T) {
	cluster := model.NewClusterState(testGcPeriod)
	cluster.AddOrUpdatePod(testPodID1, testLabels, corev1.PodRunning)
	assert.NoError(t, cluster.AddOrUpdateContainer(testContainerID1, testRequest))
	container := cluster.GetContainer(testContainerID1)

	timeNow := time.Unix(1, 0)
	container.AddSample(&model.ContainerUsageSample{
		MeasureStart: timeNow,
		Usage:        model.MemoryAmountFromBytes(1024 * 1024 * 1024),
		Resource:     model.ResourceMemory,
	})
	vpa := addVpa(t, cluster, testVpaID1, testSelectorStr)

	scratch := model.NewAggregateStateScratch()

	// 1. Direct scratch path excludes active peak without mutating live cluster state.
	got := buildAggregateContainerStateMapWithScratch(vpa, cluster, timeNow, scratch)
	if assert.Contains(t, got, "container-1") {
		assert.True(t, got["container-1"].AggregateMemoryPeaks.IsEmpty(),
			"Current peak was not excluded from scratch aggregation.")
	}
	// Live aggregation must still retain the peak when queried after window expiry.
	later := timeNow.Add(model.GetAggregationsConfig().MemoryAggregationIntervalDuration)
	gotLater := buildAggregateContainerStateMapWithScratch(vpa, cluster, later, scratch)
	if assert.Contains(t, gotLater, "container-1") {
		assert.False(t, gotLater["container-1"].AggregateMemoryPeaks.IsEmpty(),
			"Live memory peak was corrupted by earlier scratch subtraction.")
	}

	// 2. Indexed scratch path parity with active peak exclusion and live state isolation.
	podIndexActive := cluster.BuildCheckpointPodIndex(timeNow)
	gotIdx := buildAggregateContainerStateMapWithIndexAndScratch(vpa, podIndexActive, timeNow, scratch)
	if assert.Contains(t, gotIdx, "container-1") {
		assert.True(t, gotIdx["container-1"].AggregateMemoryPeaks.IsEmpty(),
			"Current peak was not excluded from indexed scratch aggregation.")
	}
	podIndexLater := cluster.BuildCheckpointPodIndex(later)
	gotIdxLater := buildAggregateContainerStateMapWithIndexAndScratch(vpa, podIndexLater, later, scratch)
	if assert.Contains(t, gotIdxLater, "container-1") {
		assert.False(t, gotIdxLater["container-1"].AggregateMemoryPeaks.IsEmpty(),
			"Live memory peak was corrupted by indexed scratch subtraction.")
	}
}

func TestStoreCheckpointsDirectJSONPatchParity(t *testing.T) {
	setupCluster := func() (model.ClusterState, *model.Vpa, *vpa_types.VerticalPodAutoscalerCheckpointStatus) {
		cluster := model.NewClusterState(testGcPeriod)
		cluster.AddOrUpdatePod(testPodID1, testLabels, corev1.PodRunning)
		assert.NoError(t, cluster.AddOrUpdateContainer(testContainerID1, testRequest))
		container := cluster.GetContainer(testContainerID1)

		t1 := time.Date(2026, 4, 1, 10, 0, 0, 0, time.UTC)
		t2 := t1.Add(time.Minute)
		container.AddSample(&model.ContainerUsageSample{
			MeasureStart: t1,
			Usage:        model.CPUAmountFromCores(0.5),
			Resource:     model.ResourceCPU,
		})
		container.AddSample(&model.ContainerUsageSample{
			MeasureStart: t2,
			Usage:        model.CPUAmountFromCores(1.25),
			Resource:     model.ResourceCPU,
		})
		container.AddSample(&model.ContainerUsageSample{
			MeasureStart: t1,
			Usage:        model.MemoryAmountFromBytes(256 * 1024 * 1024),
			Resource:     model.ResourceMemory,
		})
		vpa := addVpa(t, cluster, testVpaID1, testSelectorStr)

		aggMap := buildAggregateContainerStateMap(vpa, cluster, time.Now())
		refStatus, err := aggMap["container-1"].SaveToCheckpoint()
		assert.NoError(t, err)
		return cluster, vpa, refStatus
	}

	t.Run("PatchPayloadMatchesSaveToCheckpoint", func(t *testing.T) {
		cluster, _, refStatus := setupCluster()
		fakeClient := &fakeautoscalingv1.FakeAutoscalingV1{Fake: &core.Fake{}}
		var capturedPatch []byte
		fakeClient.PrependReactor("patch", "verticalpodautoscalercheckpoints", func(action core.Action) (bool, runtime.Object, error) {
			pa := action.(core.PatchAction)
			assert.Equal(t, "vpa-1-container-1", pa.GetName())
			capturedPatch = append([]byte(nil), pa.GetPatch()...)
			return true, &vpa_types.VerticalPodAutoscalerCheckpoint{}, nil
		})

		writer := NewCheckpointWriter(cluster, fakeClient)
		writer.StoreCheckpoints(context.Background(), 1)
		if !assert.NotEmpty(t, capturedPatch) {
			return
		}

		type patchOp struct {
			Op    string                                          `json:"op"`
			Path  string                                          `json:"path"`
			Value vpa_types.VerticalPodAutoscalerCheckpointStatus `json:"value"`
		}
		var ops []patchOp
		assert.NoError(t, json.Unmarshal(capturedPatch, &ops))
		if assert.Len(t, ops, 1) {
			assert.Equal(t, "replace", ops[0].Op)
			assert.Equal(t, "/status", ops[0].Path)
			got := ops[0].Value
			assert.Equal(t, refStatus.Version, got.Version)
			assert.Equal(t, refStatus.TotalSamplesCount, got.TotalSamplesCount)
			assert.True(t, refStatus.FirstSampleStart.Time.Equal(got.FirstSampleStart.Time))
			assert.True(t, refStatus.LastSampleStart.Time.Equal(got.LastSampleStart.Time))
			assert.Equal(t, refStatus.CPUHistogram.BucketWeights, got.CPUHistogram.BucketWeights)
			assert.InDelta(t, refStatus.CPUHistogram.TotalWeight, got.CPUHistogram.TotalWeight, 1e-12)
			assert.True(t, refStatus.CPUHistogram.ReferenceTimestamp.Time.Equal(got.CPUHistogram.ReferenceTimestamp.Time))
			assert.Equal(t, refStatus.MemoryHistogram.BucketWeights, got.MemoryHistogram.BucketWeights)
			assert.InDelta(t, refStatus.MemoryHistogram.TotalWeight, got.MemoryHistogram.TotalWeight, 1e-12)
			assert.True(t, refStatus.MemoryHistogram.ReferenceTimestamp.Time.Equal(got.MemoryHistogram.ReferenceTimestamp.Time))
		}
	})

	t.Run("NotFoundTriggersLazyCreateFallback", func(t *testing.T) {
		cluster, _, refStatus := setupCluster()
		fakeClient := &fakeautoscalingv1.FakeAutoscalingV1{Fake: &core.Fake{}}
		var createdCP *vpa_types.VerticalPodAutoscalerCheckpoint
		fakeClient.PrependReactor("patch", "verticalpodautoscalercheckpoints", func(action core.Action) (bool, runtime.Object, error) {
			pa := action.(core.PatchAction)
			return true, nil, fmt.Errorf("verticalpodautoscalercheckpoints.autoscaling.k8s.io %q not found", pa.GetName())
		})
		fakeClient.PrependReactor("create", "verticalpodautoscalercheckpoints", func(action core.Action) (bool, runtime.Object, error) {
			ca := action.(core.CreateAction)
			createdCP = ca.GetObject().(*vpa_types.VerticalPodAutoscalerCheckpoint).DeepCopy()
			return true, createdCP, nil
		})

		writer := NewCheckpointWriter(cluster, fakeClient)
		writer.StoreCheckpoints(context.Background(), 1)
		if assert.NotNil(t, createdCP) {
			assert.Equal(t, "vpa-1-container-1", createdCP.Name)
			assert.Equal(t, "vpa-1", createdCP.Spec.VPAObjectName)
			assert.Equal(t, "container-1", createdCP.Spec.ContainerName)
			assert.Equal(t, refStatus.Version, createdCP.Status.Version)
			assert.Equal(t, refStatus.TotalSamplesCount, createdCP.Status.TotalSamplesCount)
			assert.Equal(t, refStatus.CPUHistogram.BucketWeights, createdCP.Status.CPUHistogram.BucketWeights)
			assert.Equal(t, refStatus.MemoryHistogram.BucketWeights, createdCP.Status.MemoryHistogram.BucketWeights)
		}
	})
}

func TestStoreCheckpointsReusesPodIndexAndCheckpointNames(t *testing.T) {
	cluster := model.NewClusterState(testGcPeriod)
	cluster.AddOrUpdatePod(testPodID1, testLabels, corev1.PodRunning)
	assert.NoError(t, cluster.AddOrUpdateContainer(testContainerID1, testRequest))
	container := cluster.GetContainer(testContainerID1)
	container.AddSample(&model.ContainerUsageSample{
		MeasureStart: time.Date(2026, 4, 1, 10, 0, 0, 0, time.UTC),
		Usage:        model.CPUAmountFromCores(0.5),
		Resource:     model.ResourceCPU,
	})
	vpa1 := addVpa(t, cluster, testVpaID1, testSelectorStr)
	addVpa(t, cluster, model.VpaID{Namespace: "default", VpaName: "vpa-2"}, testSelectorStr)

	fakeClient := &fakeautoscalingv1.FakeAutoscalingV1{Fake: &core.Fake{}}
	fakeClient.PrependReactor("patch", "verticalpodautoscalercheckpoints", func(action core.Action) (bool, runtime.Object, error) {
		return true, &vpa_types.VerticalPodAutoscalerCheckpoint{}, nil
	})
	writer := NewCheckpointWriter(cluster, fakeClient).(*checkpointWriter)

	writer.StoreCheckpoints(context.Background(), 2)
	firstIndex := writer.podIndex
	if !assert.NotNil(t, firstIndex) {
		return
	}

	writer.StoreCheckpoints(context.Background(), 2)
	assert.Same(t, firstIndex, writer.podIndex, "expected podIndex struct pointer to be reused across StoreCheckpoints calls")

	// CheckpointName is already warmed after StoreCheckpoints; repeated calls must allocate 0 times.
	allocs := testing.AllocsPerRun(50, func() {
		if got := vpa1.CheckpointName("container-1"); got != "vpa-1-container-1" {
			t.Fatalf("unexpected checkpoint name %q", got)
		}
	})
	assert.Zero(t, allocs)
}

func TestStoreCheckpointsResetsPodIndexReferences(t *testing.T) {
	cluster := model.NewClusterState(testGcPeriod)
	addVpa(t, cluster, testVpaID1, "app = web-1")
	addVpa(t, cluster, model.VpaID{Namespace: "namespace-1", VpaName: "vpa-2"}, "app = web-2")

	ephemeralPod := model.PodID{Namespace: "namespace-1", PodName: "ephemeral-pod"}
	ephemeralContainer := model.ContainerID{PodID: ephemeralPod, ContainerName: "c1"}
	now := time.Now()

	var weakContainer weak.Pointer[model.ContainerState]
	func() {
		// Use a 3-container pod so ContainerState is heap-allocated even when
		// 1-2 container pods use inline slab storage.
		cluster.AddOrUpdatePod(ephemeralPod, labels.Set{"app": "unmatched"}, corev1.PodRunning)
		for _, cname := range []string{"c1", "c2", "c3"} {
			cid := model.ContainerID{PodID: ephemeralPod, ContainerName: cname}
			assert.NoError(t, cluster.AddOrUpdateContainer(cid, testRequest))
			assert.True(t, cluster.GetContainer(cid).AddSample(&model.ContainerUsageSample{
				MeasureStart: now,
				Usage:        model.MemoryAmountFromBytes(128 * 1024 * 1024),
				Resource:     model.ResourceMemory,
			}))
		}
		weakContainer = weak.Make(cluster.GetContainer(ephemeralContainer))
	}()

	writer := NewCheckpointWriter(cluster, &fakeautoscalingv1.FakeAutoscalingV1{Fake: &core.Fake{}}).(*checkpointWriter)
	writer.StoreCheckpoints(context.Background(), 2)
	assert.NotNil(t, writer.podIndex, "StoreCheckpoints should allocate reusable podIndex when len(vpas) > 1")

	// Delete the pod and expire/GC its aggregate state without running another
	// StoreCheckpoints pass; writer.podIndex.Reset() must have cleared all
	// *ContainerState and *AggregateContainerState pointers on return.
	cluster.DeletePod(ephemeralPod)
	cluster.RateLimitedGarbageCollectAggregateCollectionStates(context.Background(), now.Add(10*24*time.Hour), nil)

	for range 4 {
		goruntime.GC()
	}
	assert.Nil(t, weakContainer.Value(), "StoreCheckpoints retained deleted ContainerState in writer.podIndex")
}
