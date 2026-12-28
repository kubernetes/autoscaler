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
	"fmt"
	"slices"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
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
}

// containersAggregateMap groups containers that contribute to the same usage
// aggregate, excluding finished pods. Replicas with the same labels and container names share a key.
type containersAggregateMap map[model.AggregateStateKey][]*model.ContainerState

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

func processCheckpointUpdateForVPA(vpa *model.Vpa, writer *checkpointWriter, containers containersAggregateMap) {
	now := time.Now()
	aggregateContainerStateMap := buildAggregateContainerStateMap(vpa, containers, now)
	for container, aggregatedContainerState := range aggregateContainerStateMap {
		containerCheckpoint, err := aggregatedContainerState.SaveToCheckpoint()
		if err != nil {
			klog.ErrorS(err, "Cannot serialize checkpoint", "vpa", klog.KRef(vpa.ID.Namespace, vpa.ID.VpaName), "container", container)
			continue
		}
		checkpointName := fmt.Sprintf("%s-%s", vpa.ID.VpaName, container)
		vpaCheckpoint := vpa_types.VerticalPodAutoscalerCheckpoint{
			ObjectMeta: metav1.ObjectMeta{Name: checkpointName},
			Spec: vpa_types.VerticalPodAutoscalerCheckpointSpec{
				ContainerName: container,
				VPAObjectName: vpa.ID.VpaName,
			},
			Status: *containerCheckpoint,
		}
		err = api_util.CreateOrUpdateVpaCheckpoint(writer.vpaCheckpointClient.VerticalPodAutoscalerCheckpoints(vpa.ID.Namespace), &vpaCheckpoint)
		if err != nil {
			klog.ErrorS(err, "Cannot save checkpoint for VPA", "vpa", klog.KRef(vpa.ID.Namespace, vpaCheckpoint.Spec.VPAObjectName), "container", vpaCheckpoint.Spec.ContainerName)
		} else {
			klog.V(3).InfoS("Saved checkpoint for VPA", "vpa", klog.KRef(vpa.ID.Namespace, vpaCheckpoint.Spec.VPAObjectName), "container", vpaCheckpoint.Spec.ContainerName)
			vpa.CheckpointWritten = now
		}
	}
}

func (writer *checkpointWriter) StoreCheckpoints(ctx context.Context, concurrentWorkers int) {
	vpas := getVpasToCheckpoint(writer.cluster.VPAs())

	// Build this map once per pass.
	var containers containersAggregateMap
	if len(vpas) > 0 {
		containers = groupContainersByAggregate(writer.cluster)
	}

	// Create a channel to send VPA updates to workers
	vpaCheckpointUpdates := make(chan *model.Vpa, len(vpas))

	// Create a wait group to wait for all workers to finish
	var wg sync.WaitGroup
	// Start workers. Each worker processes at least one checkpoint before checking for a cancelled context.
	for range concurrentWorkers {
		wg.Go(func() {
			for vpaToCheckpoint := range vpaCheckpointUpdates {
				processCheckpointUpdateForVPA(vpaToCheckpoint, writer, containers)
				select {
				case <-ctx.Done():
					return
				default:
				}
			}
		})
	}

	// Send VPA Checkpoint updates to the workers
	for _, vpa := range vpas {
		vpaCheckpointUpdates <- vpa
	}

	// Close the channel to signal workers to stop after draining the channel
	close(vpaCheckpointUpdates)

	// Wait for all workers to finish
	wg.Wait()

	if ctx.Err() != nil {
		klog.V(0).InfoS("Failed to store all checkpoints within the configured `checkpoints-timeout`", "err", ctx.Err())
	}
}

func groupContainersByAggregate(cluster model.ClusterState) containersAggregateMap {
	groups := make(containersAggregateMap)
	for _, pod := range cluster.Pods() {
		if pod.Phase == corev1.PodSucceeded || pod.Phase == corev1.PodFailed {
			continue
		}
		for name, container := range pod.Containers {
			key := cluster.MakeAggregateStateKey(pod, name)
			groups[key] = append(groups[key], container)
		}
	}
	return groups
}

// buildAggregateContainerStateMap merges a VPAs usage history for checkpointing,
// excluding current memory peaks of unfinished pods.
func buildAggregateContainerStateMap(vpa *model.Vpa, containers containersAggregateMap, now time.Time) map[string]*model.AggregateContainerState {
	states := vpa.AggregateStateByContainerName()
	// Note: the memory peak from the current (ongoing) aggregation interval is not included in the
	// checkpoint to avoid having multiple peaks in the same interval after the state is restored from
	// the checkpoint. Therefore we are extracting the current peak from containers of unfinished pods.
	// Finished (Succeeded or Failed) pods keep their current peak in the checkpoint: they produce no
	// more usage samples, so after a restart nothing adds that peak back and the checkpoint is the only
	// place it survives.
	// Known exception: pods evicted by the kubelet are Failed, and after a restart the eviction watch
	// replays their Evicted events while those still exist, so RecordOOM adds the same peak again.
	for key := range vpa.AggregationKeys() {
		state, exists := states[key.ContainerName()]
		if !exists {
			continue
		}
		for _, container := range containers[key] {
			subtractCurrentContainerMemoryPeak(state, container, now)
		}
	}
	return states
}

func subtractCurrentContainerMemoryPeak(a *model.AggregateContainerState, container *model.ContainerState, now time.Time) {
	if now.Before(container.WindowEnd) {
		a.AggregateMemoryPeaks.SubtractSample(model.BytesFromMemoryAmount(container.GetMaxMemoryPeak()), 1.0, container.WindowEnd)
	}
}
