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
	"context"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/klog/v2"

	vpa_types "k8s.io/autoscaler/vertical-pod-autoscaler/pkg/apis/autoscaling.k8s.io/v1"
	vpa_api "k8s.io/autoscaler/vertical-pod-autoscaler/pkg/client/clientset/versioned/typed/autoscaling.k8s.io/v1"
	"k8s.io/autoscaler/vertical-pod-autoscaler/pkg/recommender/model"
	api_util "k8s.io/autoscaler/vertical-pod-autoscaler/pkg/utils/vpa"
)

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

func processCheckpointUpdateForVPA(vpa *model.Vpa, writer *checkpointWriter, podIndex *model.CheckpointPodIndex) {
	now := time.Now()
	var aggregateContainerStateMap map[string]*model.AggregateContainerState
	if podIndex != nil {
		aggregateContainerStateMap = buildAggregateContainerStateMapWithIndex(vpa, podIndex, now)
	} else {
		aggregateContainerStateMap = buildAggregateContainerStateMap(vpa, writer.cluster, now)
	}
	if len(aggregateContainerStateMap) == 0 {
		return
	}
	checkpointClient := writer.vpaCheckpointClient.VerticalPodAutoscalerCheckpoints(vpa.ID.Namespace)
	for container, aggregatedContainerState := range aggregateContainerStateMap {
		containerCheckpoint, err := aggregatedContainerState.SaveToCheckpoint()
		if err != nil {
			klog.ErrorS(err, "Cannot serialize checkpoint", "vpa", klog.KRef(vpa.ID.Namespace, vpa.ID.VpaName), "container", container)
			continue
		}
		checkpointName := vpa.CheckpointName(container)
		vpaCheckpoint := vpa_types.VerticalPodAutoscalerCheckpoint{
			ObjectMeta: metav1.ObjectMeta{Name: checkpointName},
			Spec: vpa_types.VerticalPodAutoscalerCheckpointSpec{
				ContainerName: container,
				VPAObjectName: vpa.ID.VpaName,
			},
			Status: *containerCheckpoint,
		}
		err = api_util.CreateOrUpdateVpaCheckpoint(checkpointClient, &vpaCheckpoint)
		if err != nil {
			klog.ErrorS(err, "Cannot save checkpoint for VPA", "vpa", klog.KRef(vpa.ID.Namespace, vpaCheckpoint.Spec.VPAObjectName), "container", vpaCheckpoint.Spec.ContainerName)
		} else {
			if klog.V(3).Enabled() {
				klog.V(3).InfoS("Saved checkpoint for VPA", "vpa", klog.KRef(vpa.ID.Namespace, vpaCheckpoint.Spec.VPAObjectName), "container", vpaCheckpoint.Spec.ContainerName)
			}
			vpa.CheckpointWritten = now
		}
	}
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
			for {
				idx := int(nextIdx.Add(1) - 1)
				if idx >= len(vpas) {
					return
				}
				processCheckpointUpdateForVPA(vpas[idx], writer, podIndex)
				select {
				case <-ctx.Done():
					return
				default:
				}
			}
		})
	}

	wg.Wait()

	if ctx.Err() != nil {
		klog.V(0).InfoS("Failed to store all checkpoints within the configured `checkpoints-timeout`", "err", ctx.Err())
	}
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

// buildAggregateContainerStateMap merges a VPA's usage history for checkpointing,
// excluding current memory peaks.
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
			if !now.Before(container.WindowEnd) {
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
	if now.Before(container.WindowEnd) {
		a.AggregateMemoryPeaks.SubtractSample(model.BytesFromMemoryAmount(container.GetMaxMemoryPeak()), 1.0, container.WindowEnd)
	}
}
