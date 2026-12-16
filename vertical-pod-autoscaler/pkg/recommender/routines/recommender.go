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
	"fmt"
	"sync"
	"time"

	"k8s.io/klog/v2"

	vpaautoscalingv1 "k8s.io/autoscaler/vertical-pod-autoscaler/pkg/apis/autoscaling.k8s.io/v1"
	vpa_api "k8s.io/autoscaler/vertical-pod-autoscaler/pkg/client/clientset/versioned/typed/autoscaling.k8s.io/v1"
	"k8s.io/autoscaler/vertical-pod-autoscaler/pkg/features"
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
	percentileBounds              PercentileBounds
}

// PercentileBounds holds the recommender's global lower and upper bound
// percentiles, as (0, 1] fractions. Per-VPA target percentiles are checked
// against them.
type PercentileBounds struct {
	LowerBoundCPU    float64
	UpperBoundCPU    float64
	LowerBoundMemory float64
	UpperBoundMemory float64
}

// invalidTargetPercentileMessage returns a message describing the first
// per-container target percentile that falls outside the recommender's lower
// and upper bound percentiles, or "" if there is none.
func invalidTargetPercentileMessage(policy *vpaautoscalingv1.PodResourcePolicy, bounds PercentileBounds) string {
	if policy == nil {
		return ""
	}
	check := func(container, resource string, rp *vpaautoscalingv1.ResourcePercentiles, lower, upper float64) string {
		if rp == nil {
			return ""
		}
		target := float64(rp.TargetPercentile) / 100.0
		if target > upper {
			return fmt.Sprintf("container %q: %s target percentile %d is above the recommender's upper bound percentile of %.4g",
				container, resource, rp.TargetPercentile, upper*100)
		}
		if target < lower {
			return fmt.Sprintf("container %q: %s target percentile %d is below the recommender's lower bound percentile of %.4g",
				container, resource, rp.TargetPercentile, lower*100)
		}
		return ""
	}
	for _, cp := range policy.ContainerPolicies {
		if cp.RecommendationPercentiles == nil {
			continue
		}
		if msg := check(cp.ContainerName, "cpu", cp.RecommendationPercentiles.CPU, bounds.LowerBoundCPU, bounds.UpperBoundCPU); msg != "" {
			return msg
		}
		if msg := check(cp.ContainerName, "memory", cp.RecommendationPercentiles.Memory, bounds.LowerBoundMemory, bounds.UpperBoundMemory); msg != "" {
			return msg
		}
	}
	return ""
}

// updateConfigInvalidCondition sets ConfigInvalid when a per-VPA target
// percentile falls outside the recommender's bound percentiles, and clears it
// otherwise. The updater skips VPAs with this condition, so it never evicts
// pods against bounds that can't contain the target.
func updateConfigInvalidCondition(vpa *model.Vpa, bounds PercentileBounds) {
	if !features.Enabled(features.PerVPAConfig) {
		vpa.DeleteCondition(vpaautoscalingv1.ConfigInvalid)
		return
	}
	if msg := invalidTargetPercentileMessage(vpa.ResourcePolicy, bounds); msg != "" {
		vpa.SetCondition(vpaautoscalingv1.ConfigInvalid, true, "TargetPercentileOutOfBounds", msg)
		return
	}
	vpa.DeleteCondition(vpaautoscalingv1.ConfigInvalid)
}

func (r *recommender) GetClusterState() model.ClusterState {
	return r.clusterState
}

func (r *recommender) GetClusterStateFeeder() input.ClusterStateFeeder {
	return r.clusterStateFeeder
}

// updateInitialDelayCondition sets the InitialDelayActive condition for a VPA
// that sets initialDelaySeconds: True while its initial delay window is
// active, False once it has elapsed or the field is removed. VPAs that never
// set the field are left without the condition. The condition is removed when
// the VPAInitialDelay feature gate is disabled. The window itself is enforced
// by the Updater and Admission Controller; this only reports it.
func updateInitialDelayCondition(vpa *model.Vpa, observedVpa *vpaautoscalingv1.VerticalPodAutoscaler, now time.Time) {
	if !features.Enabled(features.VPAInitialDelay) || observedVpa == nil {
		vpa.DeleteCondition(vpaautoscalingv1.InitialDelayActive)
		return
	}
	expiry, ok := vpa_utils.InitialDelayExpiry(observedVpa)
	if !ok {
		if _, found := vpa.GetConditionsMap()[vpaautoscalingv1.InitialDelayActive]; found {
			vpa.SetCondition(vpaautoscalingv1.InitialDelayActive, false, "DelayWindowExpired",
				"Initial delay window ended")
		}
		return
	}
	if now.Before(expiry) {
		vpa.SetCondition(vpaautoscalingv1.InitialDelayActive, true, "DelayWindowActive",
			fmt.Sprintf("Initial delay window active until %s", expiry.UTC().Format(time.RFC3339)))
		return
	}
	vpa.SetCondition(vpaautoscalingv1.InitialDelayActive, false, "DelayWindowExpired",
		fmt.Sprintf("Initial delay window ended at %s", expiry.UTC().Format(time.RFC3339)))
}

func processVPAUpdate(r *recommender, vpa *model.Vpa, observedVpa *vpaautoscalingv1.VerticalPodAutoscaler) {
	resources := r.podResourceRecommender.GetRecommendedPodResources(GetContainerNameToAggregateStateMap(vpa))
	had := vpa.HasRecommendation()

	listOfResourceRecommendation := logic.MapToListOfRecommendedContainerResources(resources, r.recommendationFormat)

	for _, postProcessor := range r.recommendationPostProcessor {
		listOfResourceRecommendation = postProcessor.Process(observedVpa, listOfResourceRecommendation)
	}

	vpa.UpdateRecommendation(listOfResourceRecommendation)
	if vpa.HasRecommendation() && !had {
		metrics_recommender.ObserveRecommendationLatency(vpa.Created)
	}
	hasMatchingPods := vpa.PodCount > 0
	vpa.UpdateConditions(hasMatchingPods)
	updateInitialDelayCondition(vpa, observedVpa, time.Now())
	updateConfigInvalidCondition(vpa, r.percentileBounds)
	if err := r.clusterState.RecordRecommendation(vpa, time.Now()); err != nil {
		klog.V(0).InfoS("", "err", err)
		if klog.V(4).Enabled() {
			pods := r.clusterState.GetMatchingPods(vpa)
			if len(pods) != vpa.PodCount {
				klog.ErrorS(nil, "ClusterState pod count and matching pods disagree for VPA", "vpa", klog.KRef(vpa.ID.Namespace, vpa.ID.VpaName), "podCount", vpa.PodCount, "matchingPods", pods)
			}
			klog.InfoS("VPA dump", "vpa", vpa, "hasMatchingPods", hasMatchingPods, "podCount", vpa.PodCount, "matchingPods", pods)
		}
	}

	_, err := vpa_utils.UpdateVpaStatusIfNeeded(
		r.vpaClient.VerticalPodAutoscalers(vpa.ID.Namespace), vpa.ID.VpaName, vpa.AsStatus(), &observedVpa.Status)
	if err != nil {
		klog.ErrorS(err, "Cannot update VPA", "vpa", klog.KRef(vpa.ID.Namespace, vpa.ID.VpaName))
	}
}

// UpdateVPAs update VPA CRD objects' status.
func (r *recommender) UpdateVPAs() {
	cnt := metrics_recommender.NewObjectCounter()
	defer cnt.Observe()

	// Create a channel to send VPA updates to workers
	vpaUpdates := make(chan *vpaautoscalingv1.VerticalPodAutoscaler, len(r.clusterState.ObservedVPAs()))

	// Create a wait group to wait for all workers to finish
	var wg sync.WaitGroup

	// Start workers
	for i := 0; i < r.updateWorkerCount; i++ {
		wg.Go(func() {
			for observedVpa := range vpaUpdates {
				key := model.VpaID{
					Namespace: observedVpa.Namespace,
					VpaName:   observedVpa.Name,
				}

				vpa, found := r.clusterState.VPAs()[key]
				if !found {
					return
				}
				processVPAUpdate(r, vpa, observedVpa)
				cnt.Add(vpa)
			}
		})
	}

	// Send VPA updates to the workers
	for _, observedVpa := range r.clusterState.ObservedVPAs() {
		vpaUpdates <- observedVpa
	}

	// Close the channel to signal workers to stop
	close(vpaUpdates)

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

	klog.V(3).InfoS("ClusterState is tracking", "pods", len(r.clusterState.Pods()), "vpas", len(r.clusterState.VPAs()))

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

	PercentileBounds PercentileBounds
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
		percentileBounds:              c.PercentileBounds,
	}
	klog.V(3).InfoS("New Recommender created", "recommender", recommender)
	return recommender
}
