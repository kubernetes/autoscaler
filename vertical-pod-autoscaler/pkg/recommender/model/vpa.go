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
	"cmp"
	"iter"
	"maps"
	"slices"
	"sync"
	"time"

	autoscalingv1 "k8s.io/api/autoscaling/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"

	vpa_types "k8s.io/autoscaler/vertical-pod-autoscaler/pkg/apis/autoscaling.k8s.io/v1"
	metrics_quality "k8s.io/autoscaler/vertical-pod-autoscaler/pkg/utils/metrics/quality"
	vpa_api_util "k8s.io/autoscaler/vertical-pod-autoscaler/pkg/utils/vpa"
)

// Map from VPA annotation key to value.
type vpaAnnotationsMap map[string]string

// Map from VPA condition type to condition.
type vpaConditionsMap map[vpa_types.VerticalPodAutoscalerConditionType]vpa_types.VerticalPodAutoscalerCondition

func (conditionsMap *vpaConditionsMap) Set(
	conditionType vpa_types.VerticalPodAutoscalerConditionType,
	status bool, reason string, message string) *vpaConditionsMap {
	oldCondition, alreadyPresent := (*conditionsMap)[conditionType]
	condition := vpa_types.VerticalPodAutoscalerCondition{
		Type:    conditionType,
		Reason:  reason,
		Message: message,
	}
	if status {
		condition.Status = corev1.ConditionTrue
	} else {
		condition.Status = corev1.ConditionFalse
	}
	if alreadyPresent && oldCondition.Status == condition.Status {
		condition.LastTransitionTime = oldCondition.LastTransitionTime
	} else {
		condition.LastTransitionTime = metav1.Now()
	}
	(*conditionsMap)[conditionType] = condition
	return conditionsMap
}

func (conditionsMap *vpaConditionsMap) AsList() []vpa_types.VerticalPodAutoscalerCondition {
	conditions := make([]vpa_types.VerticalPodAutoscalerCondition, 0, len(*conditionsMap))
	for _, condition := range *conditionsMap {
		conditions = append(conditions, condition)
	}

	// Sort conditions by type to avoid elements floating on the list
	slices.SortFunc(conditions, func(a, b vpa_types.VerticalPodAutoscalerCondition) int {
		return cmp.Compare(a.Type, b.Type)
	})

	return conditions
}

func (conditionsMap *vpaConditionsMap) ConditionActive(conditionType vpa_types.VerticalPodAutoscalerConditionType) bool {
	condition, found := (*conditionsMap)[conditionType]
	return found && condition.Status == corev1.ConditionTrue
}

// ConditionActive returns true if the condition is present and active.
// This method is thread-safe and should be used instead of direct map access
// from concurrent code paths.
func (vpa *Vpa) ConditionActive(conditionType vpa_types.VerticalPodAutoscalerConditionType) bool {
	vpa.mutex.RLock()
	defer vpa.mutex.RUnlock()
	return vpa.conditions.ConditionActive(conditionType)
}

// SetCondition sets a condition in a thread-safe manner.
func (vpa *Vpa) SetCondition(conditionType vpa_types.VerticalPodAutoscalerConditionType, status bool, reason string, message string) {
	vpa.mutex.Lock()
	defer vpa.mutex.Unlock()
	vpa.conditions.Set(conditionType, status, reason, message)
}

// DeleteCondition deletes a condition in a thread-safe manner.
func (vpa *Vpa) DeleteCondition(conditionType vpa_types.VerticalPodAutoscalerConditionType) {
	vpa.mutex.Lock()
	defer vpa.mutex.Unlock()
	delete(vpa.conditions, conditionType)
}

// SetConditionsMap replaces the entire conditions map in a thread-safe manner.
// Used during VPA initialization/update from API objects.
func (vpa *Vpa) SetConditionsMap(conditionsMap vpaConditionsMap) {
	vpa.mutex.Lock()
	defer vpa.mutex.Unlock()
	vpa.conditions = conditionsMap
}

// GetConditionsMap returns a copy of the conditions map in a thread-safe manner.
// Used by tests to inspect VPA state.
func (vpa *Vpa) GetConditionsMap() vpaConditionsMap {
	vpa.mutex.RLock()
	defer vpa.mutex.RUnlock()
	conditionsCopy := make(vpaConditionsMap, len(vpa.conditions))
	maps.Copy(conditionsCopy, vpa.conditions)
	return conditionsCopy
}

// hasRecommendationLocked checks if VPA has a recommendation.
// Caller must hold vpa.mutex (read or write lock).
func (vpa *Vpa) hasRecommendationLocked() bool {
	return (vpa.recommendation != nil) && len(vpa.recommendation.ContainerRecommendations) > 0
}

// updateConditionsLocked updates the conditions based on VPA state.
// Caller must hold vpa.mutex write lock.
func (vpa *Vpa) updateConditionsLocked(podsMatched bool) {
	reason := ""
	msg := ""
	if podsMatched {
		delete(vpa.conditions, vpa_types.NoPodsMatched)
	} else {
		reason = "NoPodsMatched"
		msg = "No pods match this VPA object"
		vpa.conditions.Set(vpa_types.NoPodsMatched, true, reason, msg)
	}

	if vpa.hasRecommendationLocked() {
		vpa.conditions.Set(vpa_types.RecommendationProvided, true, "", "")
	} else {
		vpa.conditions.Set(vpa_types.RecommendationProvided, false, reason, msg)
	}
}

// updateRecommendationLocked updates the recommendation and metrics.
// Caller must hold vpa.mutex write lock.
func (vpa *Vpa) updateRecommendationLocked(recommendation *vpa_types.RecommendedPodResources) {
	for _, containerRecommendation := range recommendation.ContainerRecommendations {
		vpa.forEachAggregation(func(containerName string, state *AggregateContainerState) {
			if containerName == containerRecommendation.ContainerName {
				metrics_quality.ObserveRecommendationChange(state.GetLastRecommendation(), containerRecommendation.UncappedTarget, vpa.UpdateMode, vpa.PodCount)
				// TODO(jkyros): state.SetLastRecommendation takes the AggregateContainerState mutex. Right now we're
				// consistent everywhere (VPA mutex -> AggregateContainerState mutex) but if we're
				// ever not consistent and something grabs AggregateContainerState first, we could deadlock.
				state.SetLastRecommendation(containerRecommendation.UncappedTarget)
			}
		})
	}
	vpa.recommendation = recommendation
}

type internalAggEntry struct {
	key   aggregateStateKey
	state *AggregateContainerState
}

const internalAggIndexThreshold = 16

// Vpa (Vertical Pod Autoscaler) object is responsible for vertical scaling of
// Pods matching a given label selector.
type Vpa struct {
	ID VpaID
	// Labels selector that determines which Pods are controlled by this VPA
	// object. Can be nil, in which case no Pod is matched.
	PodSelector labels.Selector
	// Map of the object annotations (key-value pairs).
	Annotations vpaAnnotationsMap
	// conditions is the map of status conditions (keys are condition types).
	// Access via thread-safe methods: SetCondition, DeleteCondition, ConditionActive, etc.
	conditions vpaConditionsMap
	// recommendation is the most recently computed recommendation. Can be nil.
	// Access via thread-safe methods: UpdateRecommendation, HasRecommendation, GetRecommendation.
	recommendation *vpa_types.RecommendedPodResources
	// All container aggregations that contribute to this VPA.
	// Cluster-owned entries stay unboxed in internalAggEntries (with an optional
	// index map when len > internalAggIndexThreshold); aggregateContainerStates
	// holds any external AggregateStateKey values (e.g. unit test mocks).
	internalAggEntries       []internalAggEntry
	internalAggIndex         map[aggregateStateKey]int
	aggregateContainerStates aggregateContainerStatesMap
	// Pod Resource Policy provided in the VPA API object. Can be nil.
	ResourcePolicy *vpa_types.PodResourcePolicy
	// Initial checkpoints of AggregateContainerStates for containers.
	// The key is container name.
	ContainersInitialAggregateState ContainerNameToAggregateStateMap
	// UpdateMode describes how recommendations will be applied to pods
	UpdateMode *vpa_types.UpdateMode
	// Created denotes timestamp of the original VPA object creation
	Created time.Time
	// CheckpointWritten indicates when last checkpoint for the VPA object was stored.
	CheckpointWritten time.Time
	// APIVersion of the VPA object.
	APIVersion string
	// TargetRef points to the controller managing the set of pods.
	TargetRef *autoscalingv1.CrossVersionObjectReference
	// PodCount contains number of live Pods matching a given VPA object.
	PodCount int

	// mutex protects concurrent access to conditions, recommendation, and checkpointNames fields
	mutex sync.RWMutex

	// checkpointNames caches vpa.ID.VpaName + "-" + container strings across checkpoint writes.
	checkpointNames map[string]string

	// Generation is the generation of the VPA object observed by the recommender.
	Generation int64
}

// NewVpa returns a new Vpa with a given ID and pod selector. Doesn't set the
// links to the matched aggregations.
func NewVpa(id VpaID, selector labels.Selector, created time.Time) *Vpa {
	vpa := &Vpa{
		ID:                              id,
		PodSelector:                     selector,
		aggregateContainerStates:        make(aggregateContainerStatesMap),
		ContainersInitialAggregateState: make(ContainerNameToAggregateStateMap),
		Created:                         created,
		Annotations:                     make(vpaAnnotationsMap),
		conditions:                      make(vpaConditionsMap),
		APIVersion:                      vpa_types.SchemeGroupVersion.Version,
		PodCount:                        0,
		Generation:                      0,
	}
	return vpa
}

// SetAPIVersion to the version of the VPA API object.
// Default API Version is the API version of the VPA client.
// If the provided version is empty, no change is made.
func (vpa *Vpa) SetAPIVersion(to string) {
	if to == "" {
		return
	}
	vpa.APIVersion = to
}

func (vpa *Vpa) findInternalAggIndex(key aggregateStateKey) int {
	if vpa.internalAggIndex != nil {
		if idx, ok := vpa.internalAggIndex[key]; ok {
			return idx
		}
		return -1
	}
	for i := range vpa.internalAggEntries {
		if vpa.internalAggEntries[i].key == key {
			return i
		}
	}
	return -1
}

func (vpa *Vpa) putInternalAgg(key aggregateStateKey, state *AggregateContainerState) {
	if idx := vpa.findInternalAggIndex(key); idx >= 0 {
		vpa.internalAggEntries[idx].state = state
		return
	}
	if vpa.internalAggEntries == nil {
		vpa.internalAggEntries = make([]internalAggEntry, 0, 2)
	}
	idx := len(vpa.internalAggEntries)
	vpa.internalAggEntries = append(vpa.internalAggEntries, internalAggEntry{key: key, state: state})
	if vpa.internalAggIndex != nil {
		vpa.internalAggIndex[key] = idx
	} else if len(vpa.internalAggEntries) > internalAggIndexThreshold {
		index := make(map[aggregateStateKey]int, len(vpa.internalAggEntries))
		for i := range vpa.internalAggEntries {
			index[vpa.internalAggEntries[i].key] = i
		}
		vpa.internalAggIndex = index
	}
}

func (vpa *Vpa) deleteInternalAgg(key aggregateStateKey) (*AggregateContainerState, bool) {
	idx := vpa.findInternalAggIndex(key)
	if idx < 0 {
		return nil, false
	}
	state := vpa.internalAggEntries[idx].state
	last := len(vpa.internalAggEntries) - 1
	if idx != last {
		moved := vpa.internalAggEntries[last]
		vpa.internalAggEntries[idx] = moved
		if vpa.internalAggIndex != nil {
			vpa.internalAggIndex[moved.key] = idx
		}
	}
	vpa.internalAggEntries[last] = internalAggEntry{}
	vpa.internalAggEntries = vpa.internalAggEntries[:last]
	if vpa.internalAggIndex != nil {
		delete(vpa.internalAggIndex, key)
	}
	return state, true
}

func (vpa *Vpa) forEachAggregation(fn func(containerName string, state *AggregateContainerState)) {
	for i := range vpa.internalAggEntries {
		fn(vpa.internalAggEntries[i].key.containerName, vpa.internalAggEntries[i].state)
	}
	for k, s := range vpa.aggregateContainerStates {
		fn(k.ContainerName(), s)
	}
}

func (vpa *Vpa) aggregationCount() int {
	return len(vpa.internalAggEntries) + len(vpa.aggregateContainerStates)
}

func (vpa *Vpa) useInternalAggregationIfMatching(key aggregateStateKey, aggregation *AggregateContainerState, podLabels labels.Set) {
	if vpa.findInternalAggIndex(key) >= 0 {
		return
	}
	if vpa.ID.Namespace != key.namespace || vpa.PodSelector == nil || !vpa.PodSelector.Matches(podLabels) {
		return
	}
	vpa.putInternalAgg(key, aggregation)
	aggregation.IsUnderVPA = true
	aggregation.UpdateMode = vpa.UpdateMode
	aggregation.UpdateFromPolicy(vpa_api_util.GetContainerResourcePolicy(key.containerName, vpa.ResourcePolicy))
}

func (vpa *Vpa) deleteInternalAggregation(key aggregateStateKey) {
	if state, found := vpa.deleteInternalAgg(key); found {
		state.MarkNotAutoscaled()
	}
}

// UseAggregationIfMatching checks if the given aggregation matches (contributes to) this VPA
// and adds it to the set of VPA's aggregations if that is the case.
func (vpa *Vpa) UseAggregationIfMatching(aggregationKey AggregateStateKey, aggregation *AggregateContainerState) {
	if vpa.UsesAggregation(aggregationKey) {
		return
	}
	if vpa.matchesAggregation(aggregationKey) {
		if k, ok := aggregationKey.(aggregateStateKey); ok {
			vpa.putInternalAgg(k, aggregation)
		} else {
			if vpa.aggregateContainerStates == nil {
				vpa.aggregateContainerStates = make(aggregateContainerStatesMap)
			}
			vpa.aggregateContainerStates[aggregationKey] = aggregation
		}
		aggregation.IsUnderVPA = true
		aggregation.UpdateMode = vpa.UpdateMode
		aggregation.UpdateFromPolicy(vpa_api_util.GetContainerResourcePolicy(aggregationKey.ContainerName(), vpa.ResourcePolicy))
	}
}

// UpdateRecommendation updates the recommended resources in the VPA and its
// aggregations with the given recommendation.
func (vpa *Vpa) UpdateRecommendation(recommendation *vpa_types.RecommendedPodResources) {
	vpa.mutex.Lock()
	defer vpa.mutex.Unlock()
	vpa.updateRecommendationLocked(recommendation)
}

// SetRecommendationDirect sets the recommendation without the extra processing
// in UpdateRecommendation. Used during VPA initialization from API objects.
func (vpa *Vpa) SetRecommendationDirect(recommendation *vpa_types.RecommendedPodResources) {
	vpa.mutex.Lock()
	defer vpa.mutex.Unlock()
	vpa.recommendation = recommendation
}

// GetRecommendation returns the current recommendation in a thread-safe manner.
func (vpa *Vpa) GetRecommendation() *vpa_types.RecommendedPodResources {
	vpa.mutex.RLock()
	defer vpa.mutex.RUnlock()
	return vpa.recommendation
}

// UsesAggregation returns true iff an aggregation with the given key contributes to the VPA.
func (vpa *Vpa) UsesAggregation(aggregationKey AggregateStateKey) bool {
	if k, ok := aggregationKey.(aggregateStateKey); ok {
		if vpa.findInternalAggIndex(k) >= 0 {
			return true
		}
	}
	_, exists := vpa.aggregateContainerStates[aggregationKey]
	return exists
}

// DeleteAggregation deletes aggregation used by this container
func (vpa *Vpa) DeleteAggregation(aggregationKey AggregateStateKey) {
	if k, ok := aggregationKey.(aggregateStateKey); ok {
		if state, found := vpa.deleteInternalAgg(k); found {
			state.MarkNotAutoscaled()
			return
		}
	}
	state, ok := vpa.aggregateContainerStates[aggregationKey]
	if !ok {
		return
	}
	state.MarkNotAutoscaled()
	delete(vpa.aggregateContainerStates, aggregationKey)
}

// AggregationKeys returns the keys of all aggregations that contribute to the VPA.
func (vpa *Vpa) AggregationKeys() iter.Seq[AggregateStateKey] {
	return func(yield func(AggregateStateKey) bool) {
		for i := range vpa.internalAggEntries {
			if !yield(vpa.internalAggEntries[i].key) {
				return
			}
		}
		for k := range vpa.aggregateContainerStates {
			if !yield(k) {
				return
			}
		}
	}
}

// MergeCheckpointedState adds checkpointed VPA aggregations to the given aggregateStateMap.
func (vpa *Vpa) MergeCheckpointedState(aggregateContainerStateMap ContainerNameToAggregateStateMap) {
	for containerName, aggregation := range vpa.ContainersInitialAggregateState {
		aggregateContainerState, found := aggregateContainerStateMap[containerName]
		if !found {
			aggregateContainerState = NewAggregateContainerState()
			aggregateContainerStateMap[containerName] = aggregateContainerState
		}
		aggregateContainerState.MergeContainerState(aggregation)
	}
}

// AggregateStateByContainerName returns a map from container name to the aggregated state
// of all containers with that name, belonging to pods matched by the VPA.
func (vpa *Vpa) AggregateStateByContainerName() ContainerNameToAggregateStateMap {
	containerNameToAggregateStateMap := make(ContainerNameToAggregateStateMap)
	vpa.forEachAggregation(func(containerName string, aggregation *AggregateContainerState) {
		aggregateContainerState, isInitialized := containerNameToAggregateStateMap[containerName]
		if !isInitialized {
			aggregateContainerState = NewAggregateContainerState()
			containerNameToAggregateStateMap[containerName] = aggregateContainerState
		}
		aggregateContainerState.MergeContainerState(aggregation)
	})
	vpa.MergeCheckpointedState(containerNameToAggregateStateMap)
	return containerNameToAggregateStateMap
}

// HasRecommendation returns if the VPA object contains any recommendation
func (vpa *Vpa) HasRecommendation() bool {
	vpa.mutex.RLock()
	defer vpa.mutex.RUnlock()
	return vpa.hasRecommendationLocked()
}

// matchesAggregation returns true iff the VPA matches the given aggregation key.
func (vpa *Vpa) matchesAggregation(aggregationKey AggregateStateKey) bool {
	if vpa.ID.Namespace != aggregationKey.Namespace() {
		return false
	}
	return vpa.PodSelector != nil && vpa.PodSelector.Matches(aggregationKey.Labels())
}

// SetResourcePolicy updates the resource policy of the VPA and the scaling
// policies of aggregators under this VPA.
func (vpa *Vpa) SetResourcePolicy(resourcePolicy *vpa_types.PodResourcePolicy) {
	if resourcePolicy == vpa.ResourcePolicy {
		return
	}
	vpa.ResourcePolicy = resourcePolicy
	vpa.forEachAggregation(func(containerName string, state *AggregateContainerState) {
		state.UpdateFromPolicy(vpa_api_util.GetContainerResourcePolicy(containerName, vpa.ResourcePolicy))
	})
}

// SetUpdateMode updates the update mode of the VPA and aggregators under this VPA.
func (vpa *Vpa) SetUpdateMode(updatePolicy *vpa_types.PodUpdatePolicy) {
	var newUpdateMode *vpa_types.UpdateMode
	if updatePolicy != nil {
		newUpdateMode = updatePolicy.UpdateMode
	}
	if newUpdateMode == vpa.UpdateMode {
		return
	}
	vpa.UpdateMode = newUpdateMode
	vpa.forEachAggregation(func(_ string, state *AggregateContainerState) {
		state.UpdateMode = vpa.UpdateMode
	})
}

// UpdateConditions updates the conditions of VPA objects based on it's state.
// PodsMatched is passed to indicate if there are currently active pods in the
// cluster matching this VPA.
func (vpa *Vpa) UpdateConditions(podsMatched bool) {
	vpa.mutex.Lock()
	defer vpa.mutex.Unlock()
	vpa.updateConditionsLocked(podsMatched)
}

// AsStatus returns this objects equivalent of VPA Status. UpdateConditions
// should be called first.
func (vpa *Vpa) AsStatus() *vpa_types.VerticalPodAutoscalerStatus {
	vpa.mutex.RLock()
	defer vpa.mutex.RUnlock()
	status := &vpa_types.VerticalPodAutoscalerStatus{
		Conditions: vpa.conditions.AsList(),
	}
	if vpa.recommendation != nil {
		status.Recommendation = vpa.recommendation
	}
	status.ObservedGeneration = &vpa.Generation
	return status
}

// HasMatchedPods returns true if there are currently active pods in the
// cluster matching this VPA, based on conditions. UpdateConditions should be
// called first.
func (vpa *Vpa) HasMatchedPods() bool {
	vpa.mutex.RLock()
	defer vpa.mutex.RUnlock()
	noPodsMatched, found := vpa.conditions[vpa_types.NoPodsMatched]
	if found && noPodsMatched.Status == corev1.ConditionTrue {
		return false
	}
	return true
}

// CheckpointName returns "<vpaName>-<container>" memoized per container name on Vpa.
func (vpa *Vpa) CheckpointName(container string) string {
	vpa.mutex.RLock()
	if name, ok := vpa.checkpointNames[container]; ok {
		vpa.mutex.RUnlock()
		return name
	}
	vpa.mutex.RUnlock()

	vpa.mutex.Lock()
	defer vpa.mutex.Unlock()
	if name, ok := vpa.checkpointNames[container]; ok {
		return name
	}
	if vpa.checkpointNames == nil {
		vpa.checkpointNames = make(map[string]string, 2)
	}
	name := vpa.ID.VpaName + "-" + container
	vpa.checkpointNames[container] = name
	return name
}
