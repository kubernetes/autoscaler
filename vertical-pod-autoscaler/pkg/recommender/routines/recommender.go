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

package routines

import (
	"context"
	"sync"
	"sync/atomic"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/klog/v2"

	vpaautoscalingv1 "k8s.io/autoscaler/vertical-pod-autoscaler/pkg/apis/autoscaling.k8s.io/v1"
	vpa_api "k8s.io/autoscaler/vertical-pod-autoscaler/pkg/client/clientset/versioned/typed/autoscaling.k8s.io/v1"
	"k8s.io/autoscaler/vertical-pod-autoscaler/pkg/recommender/checkpoint"
	"k8s.io/autoscaler/vertical-pod-autoscaler/pkg/recommender/input"
	"k8s.io/autoscaler/vertical-pod-autoscaler/pkg/recommender/logic"
	"k8s.io/autoscaler/vertical-pod-autoscaler/pkg/recommender/model"
	controllerfetcher "k8s.io/autoscaler/vertical-pod-autoscaler/pkg/target/controller_fetcher"
	metrics_recommender "k8s.io/autoscaler/vertical-pod-autoscaler/pkg/utils/metrics/recommender"
	vpa_utils "k8s.io/autoscaler/vertical-pod-autoscaler/pkg/utils/vpa"
)

// Recommender recommend resources for certain containers, based on utilization periodically got from metrics api.
type Recommender interface {
	// RunOnce performs one iteration of recommender duties followed by update of recommendations in VPA objects.
	RunOnce()
	// GetClusterState returns ClusterState used by Recommender
	GetClusterState() model.ClusterState
	// GetClusterStateFeeder returns ClusterStateFeeder used by Recommender
	GetClusterStateFeeder() input.ClusterStateFeeder
	// UpdateVPAs computes recommendations and sends VPAs status updates to API Server
	UpdateVPAs()
	// MaintainCheckpoints stores current checkpoints in API Server and garbage collect old ones
	// MaintainCheckpoints writes checkpoints for at least `update-worker-count` number of VPAs.
	// Checkpoints are written until ctx permits or all checkpoints are written.
	MaintainCheckpoints(ctx context.Context)
}

type recommender struct {
	clusterState                  model.ClusterState
	clusterStateFeeder            input.ClusterStateFeeder
	checkpointWriter              checkpoint.CheckpointWriter
	checkpointsGCInterval         time.Duration
	checkpointsGCTimeout          time.Duration
	checkpointsWriteTimeout       time.Duration
	controllerFetcher             controllerfetcher.ControllerFetcher
	lastCheckpointGC              time.Time
	vpaClient                     vpa_api.VerticalPodAutoscalersGetter
	podResourceRecommender        logic.PodResourceRecommender
	recommendationFormat          logic.RecommendationFormat
	useCheckpoints                bool
	lastAggregateContainerStateGC time.Time
	recommendationPostProcessor   []RecommendationPostProcessor
	updateWorkerCount             int
	interner                      *logic.ResourceListInterner
}

func (r *recommender) GetClusterState() model.ClusterState {
	return r.clusterState
}

func (r *recommender) GetClusterStateFeeder() input.ClusterStateFeeder {
	return r.clusterStateFeeder
}

const maxRetainedPatchBufCap = 65536

type recommendationStatusRecorder interface {
	RecordRecommendationForID(vpaID model.VpaID, hasRecommendation bool, now time.Time) error
}

func allInPlacePostProcessors(processors []RecommendationPostProcessor) bool {
	for _, p := range processors {
		if _, ok := p.(inPlacePostProcessor); !ok {
			return false
		}
	}
	return true
}

func findFusableCappingPostProcessor(postProcessors []RecommendationPostProcessor, observedVpa *vpaautoscalingv1.VerticalPodAutoscaler) (int, corev1.ResourceList, bool) {
	for i, pp := range postProcessors {
		switch p := pp.(type) {
		case *cappingPostProcessor:
			return i, p.globalMaxAllowed, true
		case cappingPostProcessor:
			return i, p.globalMaxAllowed, true
		case *IntegerCPUPostProcessor:
			if hasIntegerCPUAnnotation(observedVpa) {
				return -1, nil, false
			}
		default:
			return -1, nil, false
		}
	}
	return -1, nil, false
}

func hasActivePostProcessor(postProcessors []RecommendationPostProcessor, observedVpa *vpaautoscalingv1.VerticalPodAutoscaler) bool {
	for _, pp := range postProcessors {
		switch pp.(type) {
		case *IntegerCPUPostProcessor:
			if hasIntegerCPUAnnotation(observedVpa) {
				return true
			}
		default:
			return true
		}
	}
	return false
}

func processVPAUpdate(r *recommender, vpa *model.Vpa, observedVpa *vpaautoscalingv1.VerticalPodAutoscaler) {
	processVPAUpdateWithBuffers(r, vpa, observedVpa, nil, nil, nil)
}

func processVPAUpdateWithBuffers(
	r *recommender,
	vpa *model.Vpa,
	observedVpa *vpaautoscalingv1.VerticalPodAutoscaler,
	scratch *model.AggregateStateScratch,
	patchBuf []byte,
	interner *logic.ResourceListInterner,
) []byte {
	prevRec := vpa.GetRecommendation()
	had := prevRec != nil && len(prevRec.ContainerRecommendations) > 0

	var listOfResourceRecommendation *vpaautoscalingv1.RecommendedPodResources
	handled := false
	if allInPlacePostProcessors(r.recommendationPostProcessor) {
		if sliceFusedRec, ok := r.podResourceRecommender.(logic.SliceFusedPolicyPodResourceRecommender); ok {
			if len(r.recommendationPostProcessor) == 0 {
				aggEntries := getContainerNameToAggregateStateEntriesWithScratch(vpa, scratch)
				listOfResourceRecommendation = sliceFusedRec.GetRecommendedPodResourcesSliceWithPrevAndPolicy(
					aggEntries, r.recommendationFormat, prevRec, nil, nil, interner)
				handled = true
			} else if capIdx, globalMax, canFuse := findFusableCappingPostProcessor(r.recommendationPostProcessor, observedVpa); canFuse {
				aggEntries := getContainerNameToAggregateStateEntriesWithScratch(vpa, scratch)
				listOfResourceRecommendation = sliceFusedRec.GetRecommendedPodResourcesSliceWithPrevAndPolicy(
					aggEntries, r.recommendationFormat, prevRec, observedVpa.Spec.ResourcePolicy, globalMax, interner)
				remaining := r.recommendationPostProcessor[capIdx+1:]
				if hasActivePostProcessor(remaining, observedVpa) {
					if listOfResourceRecommendation == prevRec && prevRec != nil {
						clonedRecs := make([]vpaautoscalingv1.RecommendedContainerResources, len(prevRec.ContainerRecommendations))
						copy(clonedRecs, prevRec.ContainerRecommendations)
						listOfResourceRecommendation = &vpaautoscalingv1.RecommendedPodResources{
							ContainerRecommendations: clonedRecs,
						}
					}
					for _, postProcessor := range remaining {
						listOfResourceRecommendation = postProcessor.(inPlacePostProcessor).processOwned(
							observedVpa, listOfResourceRecommendation, prevRec, r.recommendationFormat.HumanizeMemory)
					}
					listOfResourceRecommendation = vpa_utils.ReuseUnchangedRecommendation(
						listOfResourceRecommendation, prevRec, r.recommendationFormat.HumanizeMemory)
				}
				handled = true
			}
		}
		if !handled {
			aggMap := getContainerNameToAggregateStateMapWithScratch(vpa, scratch)
			if fusedRec, ok := r.podResourceRecommender.(logic.FusedPolicyPodResourceRecommender); ok {
				if len(r.recommendationPostProcessor) == 0 {
					listOfResourceRecommendation = fusedRec.GetRecommendedPodResourcesListWithPrevAndPolicy(
						aggMap, r.recommendationFormat, prevRec, nil, nil, interner)
					handled = true
				} else if capIdx, globalMax, canFuse := findFusableCappingPostProcessor(r.recommendationPostProcessor, observedVpa); canFuse {
					listOfResourceRecommendation = fusedRec.GetRecommendedPodResourcesListWithPrevAndPolicy(
						aggMap, r.recommendationFormat, prevRec, observedVpa.Spec.ResourcePolicy, globalMax, interner)
					remaining := r.recommendationPostProcessor[capIdx+1:]
					if hasActivePostProcessor(remaining, observedVpa) {
						if listOfResourceRecommendation == prevRec && prevRec != nil {
							clonedRecs := make([]vpaautoscalingv1.RecommendedContainerResources, len(prevRec.ContainerRecommendations))
							copy(clonedRecs, prevRec.ContainerRecommendations)
							listOfResourceRecommendation = &vpaautoscalingv1.RecommendedPodResources{
								ContainerRecommendations: clonedRecs,
							}
						}
						for _, postProcessor := range remaining {
							listOfResourceRecommendation = postProcessor.(inPlacePostProcessor).processOwned(
								observedVpa, listOfResourceRecommendation, prevRec, r.recommendationFormat.HumanizeMemory)
						}
						listOfResourceRecommendation = vpa_utils.ReuseUnchangedRecommendation(
							listOfResourceRecommendation, prevRec, r.recommendationFormat.HumanizeMemory)
					}
					handled = true
				}
			}
			if !handled {
				if directRec, ok := r.podResourceRecommender.(logic.DirectPodResourceRecommender); ok {
					listOfResourceRecommendation = directRec.GetRecommendedPodResourcesListWithPrev(aggMap, r.recommendationFormat, prevRec)
					for _, postProcessor := range r.recommendationPostProcessor {
						listOfResourceRecommendation = postProcessor.(inPlacePostProcessor).processOwned(
							observedVpa, listOfResourceRecommendation, prevRec, r.recommendationFormat.HumanizeMemory)
					}
					listOfResourceRecommendation = vpa_utils.ReuseUnchangedRecommendation(
						listOfResourceRecommendation, prevRec, r.recommendationFormat.HumanizeMemory)
					handled = true
				}
			}
		}
	}
	if !handled {
		aggMap := getContainerNameToAggregateStateMapWithScratch(vpa, scratch)
		resources := r.podResourceRecommender.GetRecommendedPodResources(aggMap)
		listOfResourceRecommendation = logic.MapToListOfRecommendedContainerResources(resources, r.recommendationFormat)
		for _, postProcessor := range r.recommendationPostProcessor {
			listOfResourceRecommendation = postProcessor.Process(observedVpa, listOfResourceRecommendation)
		}
	}

	hasMatchingPods := vpa.PodCount > 0
	var status vpaautoscalingv1.VerticalPodAutoscalerStatus
	hasRec := vpa.ApplyRecommendationIntoStatus(listOfResourceRecommendation, hasMatchingPods, &status)
	if hasRec && !had {
		metrics_recommender.ObserveRecommendationLatency(vpa.Created)
	}
	var recordErr error
	if recorder, ok := r.clusterState.(recommendationStatusRecorder); ok {
		recordErr = recorder.RecordRecommendationForID(vpa.ID, hasRec, time.Now())
	} else {
		recordErr = r.clusterState.RecordRecommendation(vpa, time.Now())
	}
	if recordErr != nil {
		klog.V(0).InfoS("", "err", recordErr)
		if klog.V(4).Enabled() {
			pods := r.clusterState.GetMatchingPods(vpa)
			if len(pods) != vpa.PodCount {
				klog.ErrorS(nil, "ClusterState pod count and matching pods disagree for VPA", "vpa", klog.KRef(vpa.ID.Namespace, vpa.ID.VpaName), "podCount", vpa.PodCount, "matchingPods", pods)
			}
			klog.InfoS("VPA dump", "vpa", vpa, "hasMatchingPods", hasMatchingPods, "podCount", vpa.PodCount, "matchingPods", pods)
		}
	}

	_, patchBuf, err := vpa_utils.UpdateVpaStatusIfNeededWithBuf(
		r.vpaClient.VerticalPodAutoscalers(vpa.ID.Namespace), vpa.ID.VpaName, &status, &observedVpa.Status, patchBuf)
	if err != nil {
		klog.ErrorS(err, "Cannot update VPA", "vpa", klog.KRef(vpa.ID.Namespace, vpa.ID.VpaName))
	}
	if cap(patchBuf) > maxRetainedPatchBufCap {
		patchBuf = nil
	}
	return patchBuf
}

// UpdateVPAs update VPA CRD objects' status.
func (r *recommender) UpdateVPAs() {
	cnt := metrics_recommender.NewObjectCounter()
	defer cnt.Observe()

	observedVPAs := r.clusterState.ObservedVPAs()
	if len(observedVPAs) == 0 {
		return
	}
	vpas := r.clusterState.VPAs()

	var interner *logic.ResourceListInterner
	if !r.recommendationFormat.HumanizeMemory && allInPlacePostProcessors(r.recommendationPostProcessor) {
		switch r.podResourceRecommender.(type) {
		case logic.SliceFusedPolicyPodResourceRecommender, logic.FusedPolicyPodResourceRecommender:
			if r.interner == nil {
				r.interner = logic.NewResourceListInterner(len(observedVPAs))
			}
			interner = r.interner
			defer interner.Reset()
		default:
		}
	}

	workers := min(r.updateWorkerCount, len(observedVPAs))
	var nextIdx atomic.Int64
	var wg sync.WaitGroup

	// Start workers
	for range workers {
		wg.Go(func() {
			scratch := model.AcquireAggregateStateScratch()
			defer model.ReleaseAggregateStateScratch(scratch)
			var patchBuf []byte
			for {
				idx := int(nextIdx.Add(1) - 1)
				if idx >= len(observedVPAs) {
					return
				}
				observedVpa := observedVPAs[idx]
				key := model.VpaID{
					Namespace: observedVpa.Namespace,
					VpaName:   observedVpa.Name,
				}

				vpa, found := vpas[key]
				if !found {
					continue
				}
				patchBuf = processVPAUpdateWithBuffers(r, vpa, observedVpa, scratch, patchBuf, interner)
				cnt.Add(vpa)
			}
		})
	}

	// Wait for all workers to finish
	wg.Wait()
}

func (r *recommender) MaintainCheckpoints(ctx context.Context) {
	if r.useCheckpoints {
		writeCtx, cancelWrite := context.WithTimeout(ctx, r.checkpointsWriteTimeout)
		defer cancelWrite()
		r.checkpointWriter.StoreCheckpoints(writeCtx, r.updateWorkerCount)

		if time.Since(r.lastCheckpointGC) > r.checkpointsGCInterval {
			gcCtx, cancelGC := context.WithTimeout(ctx, r.checkpointsGCTimeout)
			defer cancelGC()
			if err := r.clusterStateFeeder.GarbageCollectCheckpoints(gcCtx); err != nil {
				klog.ErrorS(err, "Checkpoint garbage collection failed to complete, will retry next run")
			} else {
				r.lastCheckpointGC = time.Now()
			}
		}
	}
}

func (r *recommender) RunOnce() {
	timer := metrics_recommender.NewExecutionTimer()
	defer timer.ObserveTotal()

	ctx := context.Background()

	klog.V(3).InfoS("Recommender Run")

	r.clusterStateFeeder.LoadVPAs(ctx)
	timer.ObserveStep("LoadVPAs")

	r.clusterStateFeeder.LoadPods()
	timer.ObserveStep("LoadPods")

	r.clusterStateFeeder.LoadRealTimeMetrics(ctx)
	timer.ObserveStep("LoadMetrics")

	r.clusterStateFeeder.DeleteRemovedPods()
	timer.ObserveStep("DeleteRemovedPods")

	if klog.V(3).Enabled() {
		var podCount int
		if pc, ok := r.clusterState.(interface{ PodCount() int }); ok {
			podCount = pc.PodCount()
		} else {
			podCount = len(r.clusterState.Pods())
		}
		klog.V(3).InfoS("ClusterState is tracking", "pods", podCount, "vpas", len(r.clusterState.VPAs()))
	}

	r.UpdateVPAs()
	timer.ObserveStep("UpdateVPAs")

	r.MaintainCheckpoints(ctx)
	timer.ObserveStep("MaintainCheckpoints")

	r.clusterState.RateLimitedGarbageCollectAggregateCollectionStates(ctx, time.Now(), r.controllerFetcher)
	timer.ObserveStep("GarbageCollect")
	klog.V(3).InfoS("ClusterState is tracking", "aggregateContainerStates", r.clusterState.StateMapSize())
}

// RecommenderFactory makes instances of Recommender.
type RecommenderFactory struct {
	ClusterState model.ClusterState

	ClusterStateFeeder     input.ClusterStateFeeder
	ControllerFetcher      controllerfetcher.ControllerFetcher
	CheckpointWriter       checkpoint.CheckpointWriter
	PodResourceRecommender logic.PodResourceRecommender
	RecommendationFormat   logic.RecommendationFormat
	VpaClient              vpa_api.VerticalPodAutoscalersGetter

	RecommendationPostProcessors []RecommendationPostProcessor

	CheckpointsGCInterval   time.Duration
	CheckpointsGCTimeout    time.Duration
	CheckpointsWriteTimeout time.Duration
	UseCheckpoints          bool
	UpdateWorkerCount       int
}

// Make creates a new recommender instance,
// which can be run in order to provide continuous resource recommendations for containers.
func (c RecommenderFactory) Make() Recommender {
	recommender := &recommender{
		clusterState:                  c.ClusterState,
		clusterStateFeeder:            c.ClusterStateFeeder,
		checkpointWriter:              c.CheckpointWriter,
		checkpointsGCInterval:         c.CheckpointsGCInterval,
		checkpointsGCTimeout:          c.CheckpointsGCTimeout,
		checkpointsWriteTimeout:       c.CheckpointsWriteTimeout,
		controllerFetcher:             c.ControllerFetcher,
		useCheckpoints:                c.UseCheckpoints,
		vpaClient:                     c.VpaClient,
		podResourceRecommender:        c.PodResourceRecommender,
		recommendationFormat:          c.RecommendationFormat,
		recommendationPostProcessor:   c.RecommendationPostProcessors,
		lastAggregateContainerStateGC: time.Now(),
		lastCheckpointGC:              time.Now(),
		updateWorkerCount:             c.UpdateWorkerCount,
	}
	klog.V(3).InfoS("New Recommender created", "recommender", recommender)
	return recommender
}
