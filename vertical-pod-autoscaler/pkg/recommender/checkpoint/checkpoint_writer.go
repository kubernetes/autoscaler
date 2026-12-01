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
	"slices"
	"sync"
	"sync/atomic"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/klog/v2"

	vpa_types "k8s.io/autoscaler/vertical-pod-autoscaler/pkg/apis/autoscaling.k8s.io/v1"
	vpa_api "k8s.io/autoscaler/vertical-pod-autoscaler/pkg/client/clientset/versioned/typed/autoscaling.k8s.io/v1"
	"k8s.io/autoscaler/vertical-pod-autoscaler/pkg/recommender/model"
	api_util "k8s.io/autoscaler/vertical-pod-autoscaler/pkg/utils/vpa"
)

const maxReusableCheckpointBufCap = 64 * 1024

// CheckpointWriter persistently stores aggregated historical usage of containers
// controlled by VPA objects. This state can be restored to initialize the model after restart.
type CheckpointWriter interface {
	// StoreCheckpoints writes checkpoints for at least `concurrentWorkers` number of VPAs.
	// Checkpoints are written until ctx permits or all checkpoints are written.
	StoreCheckpoints(ctx context.Context, concurrentWorkers int)
}

type checkpointWriter struct {
	vpaCheckpointClient vpa_api.VerticalPodAutoscalerCheckpointsGetter
	cluster             model.ClusterState
	podIndexMu          sync.Mutex
	podIndex            *model.CheckpointPodIndex
}

// NewCheckpointWriter returns new instance of a CheckpointWriter
func NewCheckpointWriter(cluster model.ClusterState, vpaCheckpointClient vpa_api.VerticalPodAutoscalerCheckpointsGetter) CheckpointWriter {
	return &checkpointWriter{
		vpaCheckpointClient: vpaCheckpointClient,
		cluster:             cluster,
	}
}

func isFetchingHistory(vpa *model.Vpa) bool {
	return vpa.ConditionActive(vpa_types.FetchingHistory)
}

func getVpasToCheckpoint(clusterVpas map[model.VpaID]*model.Vpa) []*model.Vpa {
	vpas := make([]*model.Vpa, 0, len(clusterVpas))
	for _, vpa := range clusterVpas {
		if isFetchingHistory(vpa) {
			klog.V(3).InfoS("VPA is loading history, skipping checkpoints", "vpa", klog.KRef(vpa.ID.Namespace, vpa.ID.VpaName))
			continue
		}
		vpas = append(vpas, vpa)
	}
	slices.SortFunc(vpas, func(a, b *model.Vpa) int {
		return a.CheckpointWritten.Compare(b.CheckpointWritten)
	})
	return vpas
}

func processCheckpointUpdateForVPAWithBuf(vpa *model.Vpa, writer *checkpointWriter, podIndex *model.CheckpointPodIndex, scratch *model.AggregateStateScratch, jsonBuf []byte) []byte {
	now := time.Now()
	var aggregateContainerStateMap map[string]*model.AggregateContainerState
	if podIndex != nil {
		aggregateContainerStateMap = buildAggregateContainerStateMapWithIndexAndScratch(vpa, podIndex, now, scratch)
	} else {
		aggregateContainerStateMap = buildAggregateContainerStateMapWithScratch(vpa, writer.cluster, now, scratch)
	}
	if len(aggregateContainerStateMap) == 0 {
		return jsonBuf
	}
	checkpointClient := writer.vpaCheckpointClient.VerticalPodAutoscalerCheckpoints(vpa.ID.Namespace)
	_, recordsActions := checkpointClient.(interface{ Actions() []k8stesting.Action })
	for container, aggregatedContainerState := range aggregateContainerStateMap {
		if cap(jsonBuf) > maxReusableCheckpointBufCap {
			jsonBuf = nil
		}
		var err error
		jsonBuf, err = aggregatedContainerState.AppendCheckpointPatchJSON(jsonBuf[:0], now)
		if err != nil {
			klog.ErrorS(err, "Cannot serialize checkpoint", "vpa", klog.KRef(vpa.ID.Namespace, vpa.ID.VpaName), "container", container)
			continue
		}
		checkpointName := vpa.CheckpointName(container)
		patchBytes := jsonBuf
		if recordsActions {
			// client-go testing.Fake retains PatchAction slices across calls; clone only for fake clients.
			patchBytes = bytes.Clone(jsonBuf)
		}
		err = api_util.PatchOrCreateVpaCheckpointRaw(
			checkpointClient,
			vpa.ID.Namespace,
			checkpointName,
			container,
			patchBytes,
			func() (*vpa_types.VerticalPodAutoscalerCheckpoint, error) {
				containerCheckpoint, saveErr := aggregatedContainerState.SaveToCheckpoint()
				if saveErr != nil {
					return nil, saveErr
				}
				containerCheckpoint.LastUpdateTime = metav1.NewTime(now)
				return &vpa_types.VerticalPodAutoscalerCheckpoint{
					ObjectMeta: metav1.ObjectMeta{Name: checkpointName},
					Spec: vpa_types.VerticalPodAutoscalerCheckpointSpec{
						ContainerName: container,
						VPAObjectName: vpa.ID.VpaName,
					},
					Status: *containerCheckpoint,
				}, nil
			},
		)
		if err != nil {
			klog.ErrorS(err, "Cannot save checkpoint for VPA", "vpa", klog.KRef(vpa.ID.Namespace, vpa.ID.VpaName), "container", container)
		} else {
			if klog.V(3).Enabled() {
				klog.V(3).InfoS("Saved checkpoint for VPA", "vpa", klog.KRef(vpa.ID.Namespace, vpa.ID.VpaName), "container", container)
			}
			vpa.CheckpointWritten = now
		}
	}
	return jsonBuf
}

func (writer *checkpointWriter) StoreCheckpoints(ctx context.Context, concurrentWorkers int) {
	vpas := getVpasToCheckpoint(writer.cluster.VPAs())

	var podIndex *model.CheckpointPodIndex
	if len(vpas) > 1 {
		if indexerInto, ok := writer.cluster.(model.CheckpointPodIndexerInto); ok {
			writer.podIndexMu.Lock()
			writer.podIndex = indexerInto.BuildCheckpointPodIndexInto(time.Now(), writer.podIndex)
			podIndex = writer.podIndex
			defer func() {
				writer.podIndex.Reset()
				writer.podIndexMu.Unlock()
			}()
		} else if indexer, ok := writer.cluster.(model.CheckpointPodIndexer); ok {
			podIndex = indexer.BuildCheckpointPodIndex(time.Now())
		}
	}

	workers := min(concurrentWorkers, len(vpas))
	var nextIdx atomic.Int64
	var wg sync.WaitGroup
	// Start workers. Each worker processes at least one checkpoint before checking for a cancelled context.
	for range workers {
		wg.Go(func() {
			scratch := model.AcquireAggregateStateScratch()
			defer model.ReleaseAggregateStateScratch(scratch)
			jsonBuf := make([]byte, 0, 4096)
			for {
				idx := int(nextIdx.Add(1) - 1)
				if idx >= len(vpas) {
					return
				}
				jsonBuf = processCheckpointUpdateForVPAWithBuf(vpas[idx], writer, podIndex, scratch, jsonBuf)
				select {
				case <-ctx.Done():
					return
				default:
				}
			}
		})
	}

	// Wait for all workers to finish
	wg.Wait()

	if ctx.Err() != nil {
		klog.V(0).InfoS("Failed to store all checkpoints within the configured `checkpoints-timeout`", "err", ctx.Err())
	}
}

func buildAggregateContainerStateMapWithIndexAndScratch(vpa *model.Vpa, podIndex *model.CheckpointPodIndex, now time.Time, scratch *model.AggregateStateScratch) map[string]*model.AggregateContainerState {
	if scratch == nil {
		return buildAggregateContainerStateMapWithIndex(vpa, podIndex, now)
	}
	aggregateContainerStateMap := vpa.AggregateStateByContainerNameForCheckpointWithScratch(scratch)
	if len(aggregateContainerStateMap) == 0 {
		return aggregateContainerStateMap
	}
	podIndex.ForEachMatchingActiveContainer(vpa, aggregateContainerStateMap, func(aggregateContainerState *model.AggregateContainerState, container *model.ContainerState) {
		if container.IsBeforeWindowEnd(now) {
			scratch.EnsureOwnedMemoryByState(aggregateContainerState)
			subtractCurrentContainerMemoryPeak(aggregateContainerState, container, now)
		}
	})
	return aggregateContainerStateMap
}

func buildAggregateContainerStateMapWithIndex(vpa *model.Vpa, podIndex *model.CheckpointPodIndex, now time.Time) map[string]*model.AggregateContainerState {
	aggregateContainerStateMap := vpa.AggregateStateByContainerName()
	if len(aggregateContainerStateMap) == 0 {
		return aggregateContainerStateMap
	}
	podIndex.ForEachMatchingActiveContainer(vpa, aggregateContainerStateMap, func(aggregateContainerState *model.AggregateContainerState, container *model.ContainerState) {
		subtractCurrentContainerMemoryPeak(aggregateContainerState, container, now)
	})
	return aggregateContainerStateMap
}

func buildAggregateContainerStateMapWithScratch(vpa *model.Vpa, cluster model.ClusterState, now time.Time, scratch *model.AggregateStateScratch) map[string]*model.AggregateContainerState {
	if scratch == nil {
		return buildAggregateContainerStateMap(vpa, cluster, now)
	}
	aggregateContainerStateMap := vpa.AggregateStateByContainerNameForCheckpointWithScratch(scratch)
	if len(aggregateContainerStateMap) == 0 {
		return aggregateContainerStateMap
	}
	if indexer, ok := cluster.(model.CheckpointPodIndexer); ok {
		indexer.ForEachMatchingActiveContainerForVPA(vpa, now, aggregateContainerStateMap, func(aggregateContainerState *model.AggregateContainerState, container *model.ContainerState) {
			if container.IsBeforeWindowEnd(now) {
				scratch.EnsureOwnedMemoryByState(aggregateContainerState)
				subtractCurrentContainerMemoryPeak(aggregateContainerState, container, now)
			}
		})
		return aggregateContainerStateMap
	}
	for _, pod := range cluster.Pods() {
		for containerName, container := range pod.Containers {
			if !container.IsBeforeWindowEnd(now) {
				continue
			}
			aggregateContainerState, exists := aggregateContainerStateMap[containerName]
			if !exists {
				continue
			}
			aggregateKey := cluster.MakeAggregateStateKey(pod, containerName)
			if vpa.UsesAggregation(aggregateKey) {
				scratch.EnsureOwnedMemoryByState(aggregateContainerState)
				subtractCurrentContainerMemoryPeak(aggregateContainerState, container, now)
			}
		}
	}
	return aggregateContainerStateMap
}

// Build the AggregateContainerState for the purpose of the checkpoint. This is an aggregation of state of all
// containers that belong to pods matched by the VPA.
// Note however that we exclude the most recent memory peak for each container (see below).
func buildAggregateContainerStateMap(vpa *model.Vpa, cluster model.ClusterState, now time.Time) map[string]*model.AggregateContainerState {
	aggregateContainerStateMap := vpa.AggregateStateByContainerName()
	if len(aggregateContainerStateMap) == 0 {
		return aggregateContainerStateMap
	}
	// Note: the memory peak from the current (ongoing) aggregation interval is not included in the
	// checkpoint to avoid having multiple peaks in the same interval after the state is restored from
	// the checkpoint. Therefore we are extracting the current peak from all containers.
	if indexer, ok := cluster.(model.CheckpointPodIndexer); ok {
		indexer.ForEachMatchingActiveContainerForVPA(vpa, now, aggregateContainerStateMap, func(aggregateContainerState *model.AggregateContainerState, container *model.ContainerState) {
			subtractCurrentContainerMemoryPeak(aggregateContainerState, container, now)
		})
		return aggregateContainerStateMap
	}
	for _, pod := range cluster.Pods() {
		for containerName, container := range pod.Containers {
			if !container.IsBeforeWindowEnd(now) {
				continue
			}
			aggregateContainerState, exists := aggregateContainerStateMap[containerName]
			if !exists {
				continue
			}
			aggregateKey := cluster.MakeAggregateStateKey(pod, containerName)
			if vpa.UsesAggregation(aggregateKey) {
				subtractCurrentContainerMemoryPeak(aggregateContainerState, container, now)
			}
		}
	}
	return aggregateContainerStateMap
}

func subtractCurrentContainerMemoryPeak(a *model.AggregateContainerState, container *model.ContainerState, now time.Time) {
	if container.IsBeforeWindowEnd(now) {
		a.AggregateMemoryPeaks.SubtractSample(model.BytesFromMemoryAmount(container.GetMaxMemoryPeak()), 1.0, container.WindowEnd())
	}
}
