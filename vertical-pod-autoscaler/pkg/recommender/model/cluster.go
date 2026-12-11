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
	"errors"
	"fmt"
	"maps"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/klog/v2"

	vpa_types "k8s.io/autoscaler/vertical-pod-autoscaler/pkg/apis/autoscaling.k8s.io/v1"
	controllerfetcher "k8s.io/autoscaler/vertical-pod-autoscaler/pkg/target/controller_fetcher"
	vpa_utils "k8s.io/autoscaler/vertical-pod-autoscaler/pkg/utils/vpa"
)

const (
	// RecommendationMissingMaxDuration is maximum time that we accept the recommendation can be missing.
	RecommendationMissingMaxDuration = 30 * time.Minute
)

// ClusterState holds all runtime information about the cluster required for the
// VPA operations, i.e. configuration of resources (pods, containers,
// VPA objects), aggregated utilization of compute resources (CPU, memory) and
// events (container OOMs).
// All input to the VPA Recommender algorithm lives in this structure.
type ClusterState interface {
	StateMapSize() int
	AddOrUpdatePod(podID PodID, newLabels labels.Set, phase corev1.PodPhase)
	SetInitContainers(podID PodID, initContainers []string) error
	GetContainer(containerID ContainerID) *ContainerState
	DeletePod(podID PodID)
	AddOrUpdateContainer(containerID ContainerID, request Resources) error
	AddSample(sample *ContainerUsageSampleWithKey) error
	RecordOOM(containerID ContainerID, timestamp time.Time, requestedMemory ResourceAmount) error
	AddOrUpdateVpa(apiObject *vpa_types.VerticalPodAutoscaler, selector labels.Selector) error
	DeleteVpa(vpaID VpaID) error
	MakeAggregateStateKey(pod *PodState, containerName string) AggregateStateKey
	RateLimitedGarbageCollectAggregateCollectionStates(ctx context.Context, now time.Time, controllerFetcher controllerfetcher.ControllerFetcher)
	RecordRecommendation(vpa *Vpa, now time.Time) error
	GetMatchingPods(vpa *Vpa) []PodID
	GetControllerForPodUnderVPA(ctx context.Context, pod *PodState, controllerFetcher controllerfetcher.ControllerFetcher) *controllerfetcher.ControllerKeyWithAPIVersion
	GetControllingVPA(pod *PodState) *Vpa
	VPAs() map[VpaID]*Vpa
	SetObservedVPAs([]*vpa_types.VerticalPodAutoscaler)
	ObservedVPAs() []*vpa_types.VerticalPodAutoscaler
	Pods() map[PodID]*PodState
}

type clusterState struct {
	// Pods in the cluster.
	pods map[PodID]*PodState
	// VPA objects in the cluster.
	vpas map[VpaID]*Vpa
	// VPA objects in the cluster that have no recommendation mapped to the first
	// time we've noticed the recommendation missing or last time we logged
	// a warning about it.
	emptyVPAs map[VpaID]time.Time
	// Observed VPAs. Used to check if there are updates needed.
	observedVPAs []*vpa_types.VerticalPodAutoscaler

	// All container aggregations where the usage samples are stored, keyed by
	// concrete value-type aggregateStateKey to avoid per-lookup interface boxing.
	aggregateStateMap map[aggregateStateKey]*AggregateContainerState
	// Map with all label sets used by the aggregations. It serves as a cache
	// that allows to quickly access labels.Set corresponding to a labelSetKey.
	labelSetMap labelSetMap

	lastAggregateContainerStateGC time.Time
	gcInterval                    time.Duration

	lastCheckpointHeads int
	lastCheckpointNodes int

	// Mutex to protect concurrent access to maps
	mutex sync.RWMutex
}

// StateMapSize is the number of pods being tracked by the VPA
func (cluster *clusterState) StateMapSize() int {
	return len(cluster.aggregateStateMap)
}

// AggregateStateKey determines the set of containers for which the usage samples
// are kept aggregated in the model.
type AggregateStateKey interface {
	Namespace() string
	ContainerName() string
	Labels() labels.Labels
}

// String representation of the labels.LabelSet. This is the value returned by
// labelSet.String(). As opposed to the LabelSet object, it can be used as a map key.
type labelSetKey string

// Map of label sets keyed by their string representation.
type labelSetMap map[labelSetKey]labels.Set

// AggregateContainerStatesMap is a map from AggregateStateKey to AggregateContainerState.
type aggregateContainerStatesMap map[AggregateStateKey]*AggregateContainerState

// PodState holds runtime information about a single Pod.
type PodState struct {
	// Unique id of the Pod.
	ID PodID
	// Set of labels attached to the Pod.
	labelSetKey labelSetKey
	// Containers that belong to the Pod, keyed by the container name.
	Containers map[string]*ContainerState
	// InitContainers is a list of init containers names which belong to the Pod.
	InitContainers []string
	// PodPhase describing current life cycle phase of the Pod.
	Phase corev1.PodPhase
}

// NewClusterState returns a new clusterState with no pods.
func NewClusterState(gcInterval time.Duration) *clusterState {
	return &clusterState{
		pods:                          make(map[PodID]*PodState),
		vpas:                          make(map[VpaID]*Vpa),
		emptyVPAs:                     make(map[VpaID]time.Time),
		aggregateStateMap:             make(map[aggregateStateKey]*AggregateContainerState),
		labelSetMap:                   make(labelSetMap),
		lastAggregateContainerStateGC: time.Unix(0, 0),
		gcInterval:                    gcInterval,
	}
}

// ContainerUsageSampleWithKey holds a ContainerUsageSample together with the
// ID of the container it belongs to.
type ContainerUsageSampleWithKey struct {
	ContainerUsageSample
	Container ContainerID
}

// AddOrUpdatePod updates the state of the pod with a given PodID, if it is
// present in the cluster object. Otherwise a new pod is created and added to
// the Cluster object.
// If the labels of the pod have changed, it updates the links between the containers
// and the aggregations.
func (cluster *clusterState) AddOrUpdatePod(podID PodID, newLabels labels.Set, phase corev1.PodPhase) {
	pod, podExists := cluster.pods[podID]

	// if new labels and old labels are the same we can exit early since updating does not make a difference.
	if podExists && maps.Equal(newLabels, cluster.labelSetMap[pod.labelSetKey]) {
		pod.Phase = phase
		return
	}

	if !podExists {
		pod = newPod(podID)
		cluster.pods[podID] = pod
	}

	newlabelSetKey := cluster.getLabelSetKey(newLabels)
	if podExists && pod.labelSetKey != newlabelSetKey {
		// This Pod is already counted in the old VPA, remove the link.
		cluster.removePodFromItsVpa(pod)
	}
	if !podExists || pod.labelSetKey != newlabelSetKey {
		pod.labelSetKey = newlabelSetKey
		// Set the links between the containers and aggregations based on the current pod labels.
		for containerName, container := range pod.Containers {
			containerID := ContainerID{PodID: podID, ContainerName: containerName}
			container.aggregator = cluster.findOrCreateAggregateContainerState(containerID)
		}

		cluster.addPodToItsVpa(pod)
	}
	pod.Phase = phase
}

// SetInitContainers sets the names of init containers that belong to the pod.
// Requires the pod to be added to the clusterState first. Otherwise an error is
// returned.
func (cluster *clusterState) SetInitContainers(podID PodID, initContainers []string) error {
	pod, podExists := cluster.pods[podID]
	if !podExists || pod == nil {
		return NewKeyError(podID)
	}
	pod.InitContainers = initContainers
	return nil
}

// addPodToItsVpa increases the count of Pods associated with a VPA object.
func (cluster *clusterState) addPodToItsVpa(pod *PodState) {
	podLabels := cluster.labelSetMap[pod.labelSetKey]
	for _, vpa := range cluster.vpas {
		if vpa_utils.PodLabelsMatchVPA(pod.ID.Namespace, podLabels, vpa.ID.Namespace, vpa.PodSelector) {
			vpa.PodCount++
		}
	}
}

// removePodFromItsVpa decreases the count of Pods associated with a VPA object.
func (cluster *clusterState) removePodFromItsVpa(pod *PodState) {
	podLabels := cluster.labelSetMap[pod.labelSetKey]
	for _, vpa := range cluster.vpas {
		if vpa_utils.PodLabelsMatchVPA(pod.ID.Namespace, podLabels, vpa.ID.Namespace, vpa.PodSelector) {
			vpa.PodCount--
		}
	}
}

// GetContainer returns the ContainerState object for a given ContainerID or
// null if it's not present in the model.
func (cluster *clusterState) GetContainer(containerID ContainerID) *ContainerState {
	pod, podExists := cluster.pods[containerID.PodID]
	if podExists {
		container, containerExists := pod.Containers[containerID.ContainerName]
		if containerExists {
			return container
		}
	}
	return nil
}

// DeletePod removes an existing pod from the cluster.
func (cluster *clusterState) DeletePod(podID PodID) {
	pod, found := cluster.pods[podID]
	if found {
		cluster.removePodFromItsVpa(pod)
	}
	delete(cluster.pods, podID)
}

// AddOrUpdateContainer creates a new container with the given ContainerID and
// adds it to the parent pod in the clusterState object, if not yet present.
// Requires the pod to be added to the clusterState first. Otherwise an error is
// returned.
func (cluster *clusterState) AddOrUpdateContainer(containerID ContainerID, request Resources) error {
	pod, podExists := cluster.pods[containerID.PodID]
	if !podExists {
		return NewKeyError(containerID.PodID)
	}
	if container, containerExists := pod.Containers[containerID.ContainerName]; !containerExists {
		cluster.findOrCreateAggregateContainerState(containerID)
		pod.Containers[containerID.ContainerName] = NewContainerState(request, NewContainerStateAggregatorProxy(cluster, containerID))
	} else {
		container.Request = request
	}
	return nil
}

// AddSample adds a new usage sample to the proper container in the clusterState
// object. Requires the container as well as the parent pod to be added to the
// clusterState first. Otherwise an error is returned.
func (cluster *clusterState) AddSample(sample *ContainerUsageSampleWithKey) error {
	pod, podExists := cluster.pods[sample.Container.PodID]
	if !podExists {
		return NewKeyError(sample.Container.PodID)
	}
	containerState, containerExists := pod.Containers[sample.Container.ContainerName]
	if !containerExists {
		return NewKeyError(sample.Container)
	}
	if !containerState.AddSample(&sample.ContainerUsageSample) {
		return errors.New("sample discarded (invalid or out of order)")
	}
	return nil
}

// RecordOOM adds info regarding OOM event in the model as an artificial memory sample.
func (cluster *clusterState) RecordOOM(containerID ContainerID, timestamp time.Time, requestedMemory ResourceAmount) error {
	pod, podExists := cluster.pods[containerID.PodID]
	if !podExists {
		return NewKeyError(containerID.PodID)
	}
	containerState, containerExists := pod.Containers[containerID.ContainerName]
	if !containerExists {
		return NewKeyError(containerID.ContainerName)
	}
	err := containerState.RecordOOM(timestamp, requestedMemory)
	if err != nil {
		return fmt.Errorf("error while recording OOM for %v, Reason: %v", containerID, err)
	}
	return nil
}

// AddOrUpdateVpa adds a new VPA with a given ID to the clusterState if it
// didn't yet exist. If the VPA already existed but had a different pod
// selector, the pod selector is updated. Updates the links between the VPA and
// all aggregations it matches.
func (cluster *clusterState) AddOrUpdateVpa(apiObject *vpa_types.VerticalPodAutoscaler, selector labels.Selector) error {
	vpaID := VpaID{Namespace: apiObject.Namespace, VpaName: apiObject.Name}
	annotationsMap := apiObject.Annotations

	vpa, vpaExists := cluster.vpas[vpaID]
	if vpaExists && (vpa.PodSelector.String() != selector.String()) {
		if err := cluster.DeleteVpa(vpaID); err != nil {
			return err
		}
		vpaExists = false
	}
	if !vpaExists {
		vpa = NewVpa(vpaID, selector, apiObject.CreationTimestamp.Time)
		cluster.vpas[vpaID] = vpa
		for aggregationKey, aggregation := range cluster.aggregateStateMap {
			vpa.useInternalAggregationIfMatching(aggregationKey, aggregation, cluster.labelSetMap[aggregationKey.labelSetKey])
		}
		vpa.PodCount = len(cluster.GetMatchingPods(vpa))
	}
	vpa.TargetRef = apiObject.Spec.TargetRef
	vpa.Annotations = annotationsMap
	vpa.SetConditionsFromAPI(apiObject.Status.Conditions)
	var currentRecommendation *vpa_types.RecommendedPodResources
	if vpa.ConditionActive(vpa_types.RecommendationProvided) {
		currentRecommendation = apiObject.Status.Recommendation
	}
	vpa.SetRecommendationDirect(currentRecommendation)
	vpa.SetUpdateMode(apiObject.Spec.UpdatePolicy)
	vpa.SetResourcePolicy(apiObject.Spec.ResourcePolicy)
	vpa.SetAPIVersion(apiObject.GetObjectKind().GroupVersionKind().Version)
	vpa.Generation = apiObject.Generation
	return nil
}

// DeleteVpa removes a VPA with the given ID from the clusterState.
func (cluster *clusterState) DeleteVpa(vpaID VpaID) error {
	vpa, vpaExists := cluster.vpas[vpaID]
	if !vpaExists {
		return NewKeyError(vpaID)
	}
	vpa.forEachAggregation(func(_ string, state *AggregateContainerState) {
		state.MarkNotAutoscaled()
	})
	delete(cluster.vpas, vpaID)
	cluster.mutex.Lock()
	defer cluster.mutex.Unlock()
	delete(cluster.emptyVPAs, vpaID)
	return nil
}

func (cluster *clusterState) VPAs() map[VpaID]*Vpa {
	return cluster.vpas
}

func (cluster *clusterState) Pods() map[PodID]*PodState {
	return cluster.pods
}

func (cluster *clusterState) SetObservedVPAs(observedVPAs []*vpa_types.VerticalPodAutoscaler) {
	cluster.observedVPAs = observedVPAs
}

func (cluster *clusterState) ObservedVPAs() []*vpa_types.VerticalPodAutoscaler {
	return cluster.observedVPAs
}

func newPod(id PodID) *PodState {
	return &PodState{
		ID:         id,
		Containers: make(map[string]*ContainerState),
	}
}

// getLabelSetKey puts the given labelSet in the global labelSet map and returns a
// corresponding labelSetKey.
func (cluster *clusterState) getLabelSetKey(labelSet labels.Set) labelSetKey {
	key := labelSetKey(labelSet.String())
	if _, exists := cluster.labelSetMap[key]; !exists {
		cluster.labelSetMap[key] = labelSet
	}
	return key
}

func (cluster *clusterState) makeConcreteAggregateStateKey(pod *PodState, containerName string) aggregateStateKey {
	return aggregateStateKey{
		namespace:     pod.ID.Namespace,
		containerName: containerName,
		labelSetKey:   pod.labelSetKey,
		labelSetMap:   &cluster.labelSetMap,
	}
}

// MakeAggregateStateKey returns the AggregateStateKey that should be used
// to aggregate usage samples from a container with the given name in a given pod.
func (cluster *clusterState) MakeAggregateStateKey(pod *PodState, containerName string) AggregateStateKey {
	return cluster.makeConcreteAggregateStateKey(pod, containerName)
}

// aggregateStateKeyForContainerID returns the AggregateStateKey for the ContainerID.
// The pod with the corresponding PodID must already be present in the clusterState.
func (cluster *clusterState) aggregateStateKeyForContainerID(containerID ContainerID) AggregateStateKey {
	pod, podExists := cluster.pods[containerID.PodID]
	if !podExists {
		panic(fmt.Sprintf("Pod not present in the ClusterState: %s/%s", containerID.Namespace, containerID.PodName))
	}
	return cluster.makeConcreteAggregateStateKey(pod, containerID.ContainerName)
}

// findOrCreateAggregateContainerState returns (possibly newly created) AggregateContainerState
// that should be used to aggregate usage samples from container with a given ID.
// The pod with the corresponding PodID must already be present in the clusterState.
func (cluster *clusterState) findOrCreateAggregateContainerState(containerID ContainerID) *AggregateContainerState {
	pod, podExists := cluster.pods[containerID.PodID]
	if !podExists {
		panic(fmt.Sprintf("Pod not present in the ClusterState: %s/%s", containerID.Namespace, containerID.PodName))
	}
	key := cluster.makeConcreteAggregateStateKey(pod, containerID.ContainerName)
	aggregateContainerState, aggregateStateExists := cluster.aggregateStateMap[key]
	if !aggregateStateExists {
		aggregateContainerState = NewAggregateContainerState()
		cluster.aggregateStateMap[key] = aggregateContainerState
		podLabels := cluster.labelSetMap[pod.labelSetKey]
		for _, vpa := range cluster.vpas {
			vpa.useInternalAggregationIfMatching(key, aggregateContainerState, podLabels)
		}
	}
	return aggregateContainerState
}

// garbageCollectAggregateCollectionStates removes obsolete AggregateCollectionStates from the clusterState.
func (cluster *clusterState) garbageCollectAggregateCollectionStates(ctx context.Context, now time.Time, controllerFetcher controllerfetcher.ControllerFetcher) {
	klog.V(1).InfoS("Garbage collection of AggregateCollectionStates triggered")
	var keysToDelete []aggregateStateKey
	contributiveKeys := cluster.getContributiveAggregateStateKeys(ctx, controllerFetcher)
	referencedLabelSetMaps := make(sets.Set[labelSetKey], len(cluster.labelSetMap))
	for key, aggregateContainerState := range cluster.aggregateStateMap {
		_, isKeyContributive := contributiveKeys[key]
		if !isKeyContributive && aggregateContainerState.isEmpty() {
			keysToDelete = append(keysToDelete, key)
			klog.V(1).InfoS("Removing empty and not contributive AggregateCollectionState", "key", key)
			continue
		}
		if aggregateContainerState.isExpired(now) {
			keysToDelete = append(keysToDelete, key)
			klog.V(1).InfoS("Removing expired AggregateCollectionState", "key", key)
			continue
		}
		referencedLabelSetMaps.Insert(key.labelSetKey)
	}

	for _, key := range keysToDelete {
		delete(cluster.aggregateStateMap, key)
		for _, vpa := range cluster.vpas {
			vpa.deleteInternalAggregation(key)
		}
	}

	for _, pod := range cluster.pods {
		referencedLabelSetMaps.Insert(pod.labelSetKey)
	}

	cluster.garbageCollectLabelSetMaps(referencedLabelSetMaps)
}

// garbageCollectLabelSetMaps removes labelSetMap entries that are no longer
// referenced by any tracked pod or surviving aggregates after GC.
func (cluster *clusterState) garbageCollectLabelSetMaps(referencedLabelSetMaps sets.Set[labelSetKey]) {
	for key := range cluster.labelSetMap {
		if !referencedLabelSetMaps.Has(key) {
			klog.V(1).InfoS("Removing label set map.", "key", key)
			delete(cluster.labelSetMap, key)
		}
	}
}

// RateLimitedGarbageCollectAggregateCollectionStates removes obsolete AggregateCollectionStates from the clusterState.
func (cluster *clusterState) RateLimitedGarbageCollectAggregateCollectionStates(ctx context.Context, now time.Time, controllerFetcher controllerfetcher.ControllerFetcher) {
	if now.Sub(cluster.lastAggregateContainerStateGC) < cluster.gcInterval {
		return
	}
	cluster.garbageCollectAggregateCollectionStates(ctx, now, controllerFetcher)
	cluster.lastAggregateContainerStateGC = now
}

type nsLabelSetKey struct {
	namespace   string
	labelSetKey labelSetKey
}

func (cluster *clusterState) getContributiveAggregateStateKeys(ctx context.Context, controllerFetcher controllerfetcher.ControllerFetcher) map[aggregateStateKey]struct{} {
	contributiveKeys := make(map[aggregateStateKey]struct{}, len(cluster.aggregateStateMap))
	var controllerAliveCache map[nsLabelSetKey]bool
	for _, pod := range cluster.pods {
		podActive := pod.Phase != corev1.PodSucceeded && pod.Phase != corev1.PodFailed
		if !podActive {
			cacheKey := nsLabelSetKey{namespace: pod.ID.Namespace, labelSetKey: pod.labelSetKey}
			alive, cached := controllerAliveCache[cacheKey]
			if !cached {
				alive = cluster.GetControllerForPodUnderVPA(ctx, pod, controllerFetcher) != nil
				if controllerAliveCache == nil {
					controllerAliveCache = make(map[nsLabelSetKey]bool)
				}
				controllerAliveCache[cacheKey] = alive
			}
			podActive = alive
		}
		if podActive {
			for container := range pod.Containers {
				contributiveKeys[cluster.makeConcreteAggregateStateKey(pod, container)] = struct{}{}
			}
		}
	}
	return contributiveKeys
}

type checkpointActiveNode struct {
	container *ContainerState
	next      int32
}

// CheckpointPodIndex is a read-only transient index of containers whose memory
// aggregation window has not ended, built once per StoreCheckpoints pass using
// pointer-keyed flat-slab linked lists.
type CheckpointPodIndex struct {
	labelSetMap *labelSetMap
	heads       map[*AggregateContainerState]int32
	nodes       []checkpointActiveNode
}

// Reset clears pointer references held by idx while retaining map and slice
// capacity for reuse on subsequent StoreCheckpoints passes.
func (idx *CheckpointPodIndex) Reset() {
	if idx == nil {
		return
	}
	if idx.heads != nil {
		clear(idx.heads)
	}
	if len(idx.nodes) > 0 {
		clear(idx.nodes)
		idx.nodes = idx.nodes[:0]
	}
	idx.labelSetMap = nil
}

// CheckpointPodIndexer is an optional interface implemented by *clusterState
// to accelerate checkpoint peak subtraction without modifying ClusterState.
type CheckpointPodIndexer interface {
	BuildCheckpointPodIndex(now time.Time) *CheckpointPodIndex
	ForEachMatchingActiveContainerForVPA(vpa *Vpa, now time.Time, stateMap ContainerNameToAggregateStateMap, fn func(*AggregateContainerState, *ContainerState))
}

// CheckpointPodIndexerInto is an optional interface implemented by *clusterState
// to reuse caller-owned CheckpointPodIndex backing storage across rounds.
type CheckpointPodIndexerInto interface {
	BuildCheckpointPodIndexInto(now time.Time, dst *CheckpointPodIndex) *CheckpointPodIndex
}

// BuildCheckpointPodIndex builds a transient read-only index of active containers
// (now.Before(container.WindowEnd)) keyed by live *AggregateContainerState pointer.
func (cluster *clusterState) BuildCheckpointPodIndex(now time.Time) *CheckpointPodIndex {
	return cluster.BuildCheckpointPodIndexInto(now, nil)
}

// BuildCheckpointPodIndexInto populates dst (if non-nil) or allocates a new
// CheckpointPodIndex, clearing and reusing dst's existing map and slice capacity.
func (cluster *clusterState) BuildCheckpointPodIndexInto(now time.Time, dst *CheckpointPodIndex) *CheckpointPodIndex {
	var heads map[*AggregateContainerState]int32
	var nodes []checkpointActiveNode
	if dst != nil {
		if dst.heads != nil {
			clear(dst.heads)
			heads = dst.heads
		}
		if len(dst.nodes) > 0 {
			clear(dst.nodes)
		}
		nodes = dst.nodes[:0]
	}

	for _, pod := range cluster.pods {
		for containerName, container := range pod.Containers {
			if !now.Before(container.WindowEnd) {
				continue
			}
			liveAgg := cluster.aggregateStateMap[cluster.makeConcreteAggregateStateKey(pod, containerName)]
			if liveAgg == nil {
				continue
			}
			if heads == nil {
				headsHint := cluster.lastCheckpointHeads
				if headsHint <= 0 || headsHint > len(cluster.aggregateStateMap) {
					headsHint = len(cluster.aggregateStateMap)
				}
				heads = make(map[*AggregateContainerState]int32, headsHint)
				if cap(nodes) == 0 {
					nodesHint := cluster.lastCheckpointNodes
					if nodesHint <= 0 {
						nodesHint = len(cluster.pods)
					}
					nodes = make([]checkpointActiveNode, 0, nodesHint)
				}
			}
			head, exists := heads[liveAgg]
			if !exists {
				head = -1
			}
			idx := int32(len(nodes))
			nodes = append(nodes, checkpointActiveNode{container: container, next: head})
			heads[liveAgg] = idx
		}
	}
	cluster.lastCheckpointHeads = len(heads)
	cluster.lastCheckpointNodes = len(nodes)
	if dst == nil {
		return &CheckpointPodIndex{
			labelSetMap: &cluster.labelSetMap,
			heads:       heads,
			nodes:       nodes,
		}
	}
	dst.labelSetMap = &cluster.labelSetMap
	dst.heads = heads
	dst.nodes = nodes
	return dst
}

// ForEachMatchingActiveContainer invokes fn for each indexed active container whose
// aggregation key belongs to vpa and appears in stateMap.
func (idx *CheckpointPodIndex) ForEachMatchingActiveContainer(vpa *Vpa, stateMap ContainerNameToAggregateStateMap, fn func(*AggregateContainerState, *ContainerState)) {
	if idx == nil || len(idx.heads) == 0 || vpa.aggregationCount() == 0 || len(stateMap) == 0 {
		return
	}
	visit := func(containerName string, liveAgg *AggregateContainerState) {
		if liveAgg == nil {
			return
		}
		state, exists := stateMap[containerName]
		if !exists {
			return
		}
		head, found := idx.heads[liveAgg]
		if !found {
			return
		}
		for nodeIdx := head; nodeIdx >= 0; nodeIdx = idx.nodes[nodeIdx].next {
			fn(state, idx.nodes[nodeIdx].container)
		}
	}
	for i := range vpa.internalAggEntries {
		e := &vpa.internalAggEntries[i]
		visit(e.key.containerName, e.state)
	}
	for aggKey, liveAgg := range vpa.aggregateContainerStates {
		k, ok := aggKey.(aggregateStateKey)
		if !ok || k.labelSetMap != idx.labelSetMap {
			continue
		}
		visit(k.containerName, liveAgg)
	}
}

// ForEachMatchingActiveContainerForVPA scans cluster pods once for a single VPA
// without boxing AggregateStateKey values.
func (cluster *clusterState) ForEachMatchingActiveContainerForVPA(vpa *Vpa, now time.Time, stateMap ContainerNameToAggregateStateMap, fn func(*AggregateContainerState, *ContainerState)) {
	aggCount := vpa.aggregationCount()
	if aggCount == 0 || len(stateMap) == 0 {
		return
	}
	expectedAggs := make(map[*AggregateContainerState]*AggregateContainerState, aggCount)
	for i := range vpa.internalAggEntries {
		e := &vpa.internalAggEntries[i]
		if e.state == nil {
			continue
		}
		if state, exists := stateMap[e.key.containerName]; exists {
			expectedAggs[e.state] = state
		}
	}
	for aggKey, liveAgg := range vpa.aggregateContainerStates {
		if liveAgg == nil {
			continue
		}
		k, ok := aggKey.(aggregateStateKey)
		if !ok || k.labelSetMap != &cluster.labelSetMap {
			continue
		}
		if state, exists := stateMap[k.containerName]; exists {
			expectedAggs[liveAgg] = state
		}
	}
	if len(expectedAggs) == 0 {
		return
	}
	for _, pod := range cluster.pods {
		if pod.ID.Namespace != vpa.ID.Namespace {
			continue
		}
		for containerName, container := range pod.Containers {
			if !now.Before(container.WindowEnd) {
				continue
			}
			liveAgg := cluster.aggregateStateMap[cluster.makeConcreteAggregateStateKey(pod, containerName)]
			if state, ok := expectedAggs[liveAgg]; ok {
				fn(state, container)
			}
		}
	}
}

// RecordRecommendation marks the state of recommendation in the cluster. We
// keep track of empty recommendations and log information about them
// periodically.
func (cluster *clusterState) RecordRecommendation(vpa *Vpa, now time.Time) error {
	return cluster.RecordRecommendationForID(vpa.ID, vpa.HasRecommendation(), now)
}

// RecordRecommendationForID updates empty-recommendation tracking for vpaID
// using a pre-computed hasRecommendation flag without re-locking vpa.mutex.
func (cluster *clusterState) RecordRecommendationForID(vpaID VpaID, hasRecommendation bool, now time.Time) error {
	if hasRecommendation {
		cluster.mutex.RLock()
		_, wasEmpty := cluster.emptyVPAs[vpaID]
		cluster.mutex.RUnlock()
		if !wasEmpty {
			return nil
		}
		cluster.mutex.Lock()
		delete(cluster.emptyVPAs, vpaID)
		cluster.mutex.Unlock()
		return nil
	}
	cluster.mutex.Lock()
	defer cluster.mutex.Unlock()
	lastLogged, ok := cluster.emptyVPAs[vpaID]
	if !ok {
		cluster.emptyVPAs[vpaID] = now
	} else if lastLogged.Add(RecommendationMissingMaxDuration).Before(now) {
		cluster.emptyVPAs[vpaID] = now
		return fmt.Errorf("VPA %s/%s is missing recommendation for more than %v", vpaID.Namespace, vpaID.VpaName, RecommendationMissingMaxDuration)
	}
	return nil
}

// GetMatchingPods returns a list of currently active pods that match the
// given VPA. Traverses through all pods in the cluster - use sparingly.
func (cluster *clusterState) GetMatchingPods(vpa *Vpa) []PodID {
	matchingPods := []PodID{}
	for podID, pod := range cluster.pods {
		if vpa_utils.PodLabelsMatchVPA(podID.Namespace, cluster.labelSetMap[pod.labelSetKey],
			vpa.ID.Namespace, vpa.PodSelector) {
			matchingPods = append(matchingPods, podID)
		}
	}
	return matchingPods
}

// GetControllerForPodUnderVPA returns controller associated with given Pod. Returns nil if Pod is not controlled by a VPA object.
func (cluster *clusterState) GetControllerForPodUnderVPA(ctx context.Context, pod *PodState, controllerFetcher controllerfetcher.ControllerFetcher) *controllerfetcher.ControllerKeyWithAPIVersion {
	controllingVPA := cluster.GetControllingVPA(pod)
	if controllingVPA != nil {
		controller := &controllerfetcher.ControllerKeyWithAPIVersion{
			ControllerKey: controllerfetcher.ControllerKey{
				Namespace: controllingVPA.ID.Namespace,
				Kind:      controllingVPA.TargetRef.Kind,
				Name:      controllingVPA.TargetRef.Name,
			},
			ApiVersion: controllingVPA.TargetRef.APIVersion,
		}
		topLevelController, _ := controllerFetcher.FindTopMostWellKnownOrScalable(ctx, controller)
		return topLevelController
	}
	return nil
}

// GetControllingVPA returns a VPA object controlling given Pod.
func (cluster *clusterState) GetControllingVPA(pod *PodState) *Vpa {
	for _, vpa := range cluster.vpas {
		if vpa_utils.PodLabelsMatchVPA(pod.ID.Namespace, cluster.labelSetMap[pod.labelSetKey],
			vpa.ID.Namespace, vpa.PodSelector) {
			return vpa
		}
	}
	return nil
}

// Implementation of the AggregateStateKey interface. It can be used as a map key.
type aggregateStateKey struct {
	namespace     string
	containerName string
	labelSetKey   labelSetKey
	// Pointer to the global map from labelSetKey to labels.Set.
	// Note: a pointer is used so that two copies of the same key are equal.
	labelSetMap *labelSetMap
}

// Namespace returns the namespace for the aggregateStateKey.
func (k aggregateStateKey) Namespace() string {
	return k.namespace
}

// ContainerName returns the name of the container for the aggregateStateKey.
func (k aggregateStateKey) ContainerName() string {
	return k.containerName
}

// Labels returns the set of labels for the aggregateStateKey.
func (k aggregateStateKey) Labels() labels.Labels {
	if k.labelSetMap == nil {
		return labels.Set{}
	}
	return (*k.labelSetMap)[k.labelSetKey]
}
