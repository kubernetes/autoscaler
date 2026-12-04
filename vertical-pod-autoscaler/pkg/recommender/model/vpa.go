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
	"slices"
	"sync"
	"time"

	autoscalingv1 "k8s.io/api/autoscaling/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"

	vpa_types "k8s.io/autoscaler/vertical-pod-autoscaler/pkg/apis/autoscaling.k8s.io/v1"
	"k8s.io/autoscaler/vertical-pod-autoscaler/pkg/recommender/util"
	metrics_quality "k8s.io/autoscaler/vertical-pod-autoscaler/pkg/utils/metrics/quality"
	vpa_api_util "k8s.io/autoscaler/vertical-pod-autoscaler/pkg/utils/vpa"
)

// emptyVpaConditions is a shared non-nil empty slice returned by AsStatus()
// when a VPA has no conditions, matching vpaConditionsMap.AsList() with zero allocations.
var emptyVpaConditions = []vpa_types.VerticalPodAutoscalerCondition{}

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

func conditionsEqual(a, b vpa_types.VerticalPodAutoscalerCondition) bool {
	return a.Type == b.Type &&
		a.Status == b.Status &&
		a.Reason == b.Reason &&
		a.Message == b.Message &&
		a.ObservedGeneration == b.ObservedGeneration &&
		a.LastTransitionTime.Time.Equal(b.LastTransitionTime.Time)
}

func (vpa *Vpa) findConditionLocked(conditionType vpa_types.VerticalPodAutoscalerConditionType) int {
	for i := range vpa.conditions {
		if vpa.conditions[i].Type == conditionType {
			return i
		}
	}
	return -1
}

func (vpa *Vpa) setConditionLocked(conditionType vpa_types.VerticalPodAutoscalerConditionType, status bool, reason string, message string) {
	condStatus := corev1.ConditionFalse
	if status {
		condStatus = corev1.ConditionTrue
	}
	idx := vpa.findConditionLocked(conditionType)
	if idx >= 0 {
		old := vpa.conditions[idx]
		if old.Status == condStatus && old.Reason == reason && old.Message == message && old.ObservedGeneration == 0 {
			return
		}
		next := make([]vpa_types.VerticalPodAutoscalerCondition, len(vpa.conditions))
		copy(next, vpa.conditions)
		updated := vpa_types.VerticalPodAutoscalerCondition{
			Type:    conditionType,
			Status:  condStatus,
			Reason:  reason,
			Message: message,
		}
		if old.Status == condStatus {
			updated.LastTransitionTime = old.LastTransitionTime
		} else {
			updated.LastTransitionTime = metav1.Now()
		}
		next[idx] = updated
		vpa.conditions = next
		return
	}
	ins := 0
	for ins < len(vpa.conditions) && vpa.conditions[ins].Type < conditionType {
		ins++
	}
	next := make([]vpa_types.VerticalPodAutoscalerCondition, len(vpa.conditions)+1)
	copy(next[:ins], vpa.conditions[:ins])
	next[ins] = vpa_types.VerticalPodAutoscalerCondition{
		Type:               conditionType,
		Status:             condStatus,
		LastTransitionTime: metav1.Now(),
		Reason:             reason,
		Message:            message,
	}
	copy(next[ins+1:], vpa.conditions[ins:])
	vpa.conditions = next
}

func (vpa *Vpa) deleteConditionLocked(conditionType vpa_types.VerticalPodAutoscalerConditionType) {
	idx := vpa.findConditionLocked(conditionType)
	if idx < 0 {
		return
	}
	if len(vpa.conditions) == 1 {
		vpa.conditions = nil
		return
	}
	next := make([]vpa_types.VerticalPodAutoscalerCondition, len(vpa.conditions)-1)
	copy(next[:idx], vpa.conditions[:idx])
	copy(next[idx:], vpa.conditions[idx+1:])
	vpa.conditions = next
}

// ConditionActive returns true if the condition is present and active.
// This method is thread-safe and should be used instead of direct slice access
// from concurrent code paths.
func (vpa *Vpa) ConditionActive(conditionType vpa_types.VerticalPodAutoscalerConditionType) bool {
	vpa.mutex.RLock()
	defer vpa.mutex.RUnlock()
	idx := vpa.findConditionLocked(conditionType)
	return idx >= 0 && vpa.conditions[idx].Status == corev1.ConditionTrue
}

// SetCondition sets a condition in a thread-safe manner.
func (vpa *Vpa) SetCondition(conditionType vpa_types.VerticalPodAutoscalerConditionType, status bool, reason string, message string) {
	vpa.mutex.Lock()
	defer vpa.mutex.Unlock()
	vpa.setConditionLocked(conditionType, status, reason, message)
}

// DeleteCondition deletes a condition in a thread-safe manner.
func (vpa *Vpa) DeleteCondition(conditionType vpa_types.VerticalPodAutoscalerConditionType) {
	vpa.mutex.Lock()
	defer vpa.mutex.Unlock()
	vpa.deleteConditionLocked(conditionType)
}

// SetConditionsMap replaces the entire conditions set in a thread-safe manner.
// Used during VPA initialization/update and tests.
func (vpa *Vpa) SetConditionsMap(conditionsMap vpaConditionsMap) {
	vpa.mutex.Lock()
	defer vpa.mutex.Unlock()
	if len(conditionsMap) == 0 {
		vpa.conditions = nil
		return
	}
	conditions := make([]vpa_types.VerticalPodAutoscalerCondition, 0, len(conditionsMap))
	for k, c := range conditionsMap {
		if c.Type == "" {
			c.Type = k
		}
		conditions = append(conditions, c)
	}
	slices.SortFunc(conditions, func(a, b vpa_types.VerticalPodAutoscalerCondition) int {
		return cmp.Compare(a.Type, b.Type)
	})
	vpa.conditions = conditions
}

func conditionsSliceEqual(a, b []vpa_types.VerticalPodAutoscalerCondition) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if !conditionsEqual(a[i], b[i]) {
			return false
		}
	}
	return true
}

func deduplicateAndSortConditions(dst, src []vpa_types.VerticalPodAutoscalerCondition) int {
	n := 0
	for _, c := range src {
		replaced := false
		for i := 0; i < n; i++ {
			if dst[i].Type == c.Type {
				dst[i] = c
				replaced = true
				break
			}
		}
		if !replaced {
			dst[n] = c
			n++
		}
	}
	for i := 1; i < n; i++ {
		cur := dst[i]
		j := i - 1
		for j >= 0 && dst[j].Type > cur.Type {
			dst[j+1] = dst[j]
			j--
		}
		dst[j+1] = cur
	}
	return n
}

// SetConditionsFromAPI replaces the VPA conditions from an API object's status
// slice in a thread-safe, copy-on-write manner without allocating a map.
func (vpa *Vpa) SetConditionsFromAPI(apiConditions []vpa_types.VerticalPodAutoscalerCondition) {
	vpa.mutex.Lock()
	defer vpa.mutex.Unlock()
	if len(apiConditions) == 0 {
		vpa.conditions = nil
		return
	}
	if conditionsSliceEqual(apiConditions, vpa.conditions) {
		return
	}
	strictlySorted := true
	for i := 1; i < len(apiConditions); i++ {
		if apiConditions[i-1].Type >= apiConditions[i].Type {
			strictlySorted = false
			break
		}
	}
	if strictlySorted {
		next := make([]vpa_types.VerticalPodAutoscalerCondition, len(apiConditions))
		copy(next, apiConditions)
		vpa.conditions = next
		return
	}
	// Preserve last-wins deduplication semantics using a stack buffer when small
	// so unchanged unsorted/duplicate API conditions allocate zero bytes.
	if len(apiConditions) <= 8 {
		var stackBuf [8]vpa_types.VerticalPodAutoscalerCondition
		n := deduplicateAndSortConditions(stackBuf[:], apiConditions)
		if conditionsSliceEqual(stackBuf[:n], vpa.conditions) {
			return
		}
		owned := make([]vpa_types.VerticalPodAutoscalerCondition, n)
		copy(owned, stackBuf[:n])
		vpa.conditions = owned
		return
	}
	heapNext := make([]vpa_types.VerticalPodAutoscalerCondition, len(apiConditions))
	n := deduplicateAndSortConditions(heapNext, apiConditions)
	if conditionsSliceEqual(heapNext[:n], vpa.conditions) {
		return
	}
	vpa.conditions = heapNext[:n]
}

// GetConditionsMap returns a copy of the conditions map in a thread-safe manner.
// Used by tests to inspect VPA state.
func (vpa *Vpa) GetConditionsMap() vpaConditionsMap {
	vpa.mutex.RLock()
	defer vpa.mutex.RUnlock()
	conditionsCopy := make(vpaConditionsMap, len(vpa.conditions))
	for _, c := range vpa.conditions {
		conditionsCopy[c.Type] = c
	}
	return conditionsCopy
}

// Private helpers - assume vpa.mutex is held by caller.
// These methods can safely call each other without deadlock risk.
// Methods with the 'Locked' suffix must only be called when the caller holds vpa.mutex.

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
		vpa.deleteConditionLocked(vpa_types.NoPodsMatched)
	} else {
		reason = "NoPodsMatched"
		msg = "No pods match this VPA object"
		vpa.setConditionLocked(vpa_types.NoPodsMatched, true, reason, msg)
	}

	// Can safely call hasRecommendationLocked() - no deadlock risk
	if vpa.hasRecommendationLocked() {
		vpa.setConditionLocked(vpa_types.RecommendationProvided, true, "", "")
	} else {
		vpa.setConditionLocked(vpa_types.RecommendationProvided, false, reason, msg)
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
	// conditions is a sorted, copy-on-write slice of status conditions (ordered by Type).
	// Access via thread-safe methods: SetCondition, DeleteCondition, ConditionActive, etc.
	conditions []vpa_types.VerticalPodAutoscalerCondition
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
		ContainersInitialAggregateState: make(ContainerNameToAggregateStateMap),
		Created:                         created,
		// APIVersion defaults to the version of the client used to read resources.
		// If a new version is introduced that needs to be differentiated beyond the
		// client conversion, this needs to be done based on the resource content.
		// The K8s client will not return the resource apiVersion as it's converted
		// to the version requested by the client server side.
		APIVersion: vpa_types.SchemeGroupVersion.Version,
		PodCount:   0,
		Generation: 0,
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
		// Most VPAs have 1-2 containers; cap=2 avoids a 1->2 append growth alloc.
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

// useInternalAggregationIfMatching links key/aggregation to this VPA when namespace
// and podLabels match, without boxing an AggregateStateKey interface.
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

// deleteInternalAggregation deletes an unboxed cluster aggregation key from this VPA.
func (vpa *Vpa) deleteInternalAggregation(key aggregateStateKey) {
	if state, found := vpa.deleteInternalAgg(key); found {
		state.MarkNotAutoscaled()
	}
}

// UseAggregationIfMatching checks if the given aggregation matches (contributes to) this VPA
// and adds it to the set of VPA's aggregations if that is the case.
func (vpa *Vpa) UseAggregationIfMatching(aggregationKey AggregateStateKey, aggregation *AggregateContainerState) {
	if vpa.UsesAggregation(aggregationKey) {
		// Already linked, we can return quickly.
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

// AggregateStateEntry pairs a container name with its aggregated state in a flat slice.
type AggregateStateEntry struct {
	ContainerName string
	State         *AggregateContainerState
}

type scratchContainerEntry struct {
	name     string
	ownedCPU bool
	ownedMem bool
	state    AggregateContainerState
	cpu      util.DecayingHistogramStorage
	mem      util.DecayingHistogramStorage
}

// AggregateStateScratch holds reusable per-worker buffers for aggregating
// container states across VPAs during recommendation and checkpoint passes.
// It is not safe for concurrent use across goroutines; each worker owns one.
type AggregateStateScratch struct {
	entries    []*scratchContainerEntry
	used       int
	byName     map[string]*scratchContainerEntry
	result     ContainerNameToAggregateStateMap
	entrySlice []AggregateStateEntry
}

var aggregateStateScratchPool = sync.Pool{
	New: func() any {
		return NewAggregateStateScratch()
	},
}

// NewAggregateStateScratch creates a new reusable per-worker scratch aggregator.
func NewAggregateStateScratch() *AggregateStateScratch {
	return &AggregateStateScratch{
		result: make(ContainerNameToAggregateStateMap, 4),
	}
}

// AcquireAggregateStateScratch gets a cleared per-worker scratch aggregator from the pool.
func AcquireAggregateStateScratch() *AggregateStateScratch {
	return aggregateStateScratchPool.Get().(*AggregateStateScratch)
}

// Release recycles all owned decaying histogram slice storage back to the
// histogram slice pools and clears container references before pooling.
func (s *AggregateStateScratch) Release() {
	if s == nil {
		return
	}
	s.reset(true)
	for _, e := range s.entries {
		e.cpu.Release()
		e.mem.Release()
		e.state = AggregateContainerState{}
	}
}

// ReleaseAggregateStateScratch releases scratch histogram storage and returns s to the pool.
func ReleaseAggregateStateScratch(s *AggregateStateScratch) {
	if s == nil {
		return
	}
	s.Release()
	aggregateStateScratchPool.Put(s)
}

func (s *AggregateStateScratch) reset(clearResult bool) {
	for i := 0; i < s.used; i++ {
		e := s.entries[i]
		e.name = ""
		e.ownedCPU = false
		e.ownedMem = false
		e.state.AggregateCPUUsage = nil
		e.state.AggregateMemoryPeaks = nil
		e.state.ScalingMode = nil
		e.state.ControlledResources = nil
	}
	s.used = 0
	if len(s.byName) > 0 {
		clear(s.byName)
	}
	if clearResult {
		clear(s.result)
	}
	clear(s.entrySlice)
	s.entrySlice = s.entrySlice[:0]
}

func (s *AggregateStateScratch) findEntry(name string) *scratchContainerEntry {
	if len(s.byName) > 0 {
		return s.byName[name]
	}
	for i := 0; i < s.used; i++ {
		if s.entries[i].name == name {
			return s.entries[i]
		}
	}
	return nil
}

func (s *AggregateStateScratch) allocEntry(name string) *scratchContainerEntry {
	var e *scratchContainerEntry
	if s.used < len(s.entries) {
		e = s.entries[s.used]
	} else {
		e = &scratchContainerEntry{}
		s.entries = append(s.entries, e)
	}
	s.used++
	e.name = name
	e.ownedCPU = false
	e.ownedMem = false
	if len(s.byName) > 0 {
		s.byName[name] = e
	} else if s.used > 8 {
		if s.byName == nil {
			s.byName = make(map[string]*scratchContainerEntry, s.used*2)
		}
		for i := 0; i < s.used; i++ {
			s.byName[s.entries[i].name] = s.entries[i]
		}
	}
	return e
}

func (s *AggregateStateScratch) initEntry(containerName string, src *AggregateContainerState, config *AggregationsConfig, policy *vpa_types.ContainerResourcePolicy, applyPolicy, populateResult bool) {
	e := s.allocEntry(containerName)
	e.state.AggregateCPUUsage = src.AggregateCPUUsage
	e.state.AggregateMemoryPeaks = src.AggregateMemoryPeaks
	e.state.FirstSampleStart = src.FirstSampleStart
	if src.LastSampleStart.After(time.Time{}) {
		e.state.LastSampleStart = src.LastSampleStart
	} else {
		e.state.LastSampleStart = time.Time{}
	}
	e.state.TotalSamplesCount = src.TotalSamplesCount
	e.state.OOMBumpUpRatio = config.OOMBumpUpRatio
	e.state.OOMMinBumpUp = config.OOMMinBumpUp
	e.state.MemoryAggregationIntervalDuration = config.MemoryAggregationIntervalDuration
	e.state.MemoryAggregationIntervalCount = config.MemoryAggregationIntervalCount
	if applyPolicy {
		e.state.UpdateFromPolicy(policy)
	}
	if populateResult {
		s.result[containerName] = &e.state
	}
}

func (*AggregateStateScratch) mergeIntoEntry(e *scratchContainerEntry, src *AggregateContainerState, config *AggregationsConfig) {
	if !e.ownedCPU {
		if cloned := e.cpu.CloneFrom(e.state.AggregateCPUUsage); cloned != nil {
			e.state.AggregateCPUUsage = cloned
		} else {
			prev := e.state.AggregateCPUUsage
			e.state.AggregateCPUUsage = e.cpu.ResetReuse(config.CPUHistogramOptions, config.CPUHistogramDecayHalfLife)
			e.state.AggregateCPUUsage.Merge(prev)
		}
		e.ownedCPU = true
	}
	if !e.ownedMem {
		if cloned := e.mem.CloneFrom(e.state.AggregateMemoryPeaks); cloned != nil {
			e.state.AggregateMemoryPeaks = cloned
		} else {
			prev := e.state.AggregateMemoryPeaks
			e.state.AggregateMemoryPeaks = e.mem.ResetReuse(config.MemoryHistogramOptions, config.MemoryHistogramDecayHalfLife)
			e.state.AggregateMemoryPeaks.Merge(prev)
		}
		e.ownedMem = true
	}
	e.state.MergeContainerState(src)
}

// EnsureOwnedMemoryByState ensures that the memory histogram of state (returned
// by this scratch instance) is backed by scratch-owned storage before in-place
// mutation such as subtracting the current memory peak during checkpointing.
func (s *AggregateStateScratch) EnsureOwnedMemoryByState(state *AggregateContainerState) {
	for i := 0; i < s.used; i++ {
		e := s.entries[i]
		if &e.state == state {
			if !e.ownedMem {
				config := GetAggregationsConfig()
				if cloned := e.mem.CloneFrom(e.state.AggregateMemoryPeaks); cloned != nil {
					e.state.AggregateMemoryPeaks = cloned
				} else {
					prev := e.state.AggregateMemoryPeaks
					e.state.AggregateMemoryPeaks = e.mem.ResetReuse(config.MemoryHistogramOptions, config.MemoryHistogramDecayHalfLife)
					e.state.AggregateMemoryPeaks.Merge(prev)
				}
				e.ownedMem = true
			}
			return
		}
	}
}

func (vpa *Vpa) aggregateStateForPolicy(scratch *AggregateStateScratch, populateResult bool) {
	scratch.reset(populateResult)
	config := GetAggregationsConfig()

	vpa.forEachAggregation(func(containerName string, aggregation *AggregateContainerState) {
		if e := scratch.findEntry(containerName); e != nil {
			scratch.mergeIntoEntry(e, aggregation, config)
			return
		}
		policy := vpa_api_util.GetContainerResourcePolicy(containerName, vpa.ResourcePolicy)
		if policy != nil && policy.Mode != nil && *policy.Mode == vpa_types.ContainerScalingModeOff {
			return
		}
		scratch.initEntry(containerName, aggregation, config, policy, true, populateResult)
	})
	for containerName, aggregation := range vpa.ContainersInitialAggregateState {
		if e := scratch.findEntry(containerName); e != nil {
			scratch.mergeIntoEntry(e, aggregation, config)
			continue
		}
		policy := vpa_api_util.GetContainerResourcePolicy(containerName, vpa.ResourcePolicy)
		if policy != nil && policy.Mode != nil && *policy.Mode == vpa_types.ContainerScalingModeOff {
			continue
		}
		scratch.initEntry(containerName, aggregation, config, policy, true, populateResult)
	}
}

// AggregateStateByContainerNameForPolicyWithScratch builds a policy-filtered
// ContainerNameToAggregateStateMap into scratch, filtering ContainerScalingModeOff
// containers before merging and borrowing live histograms when a container has
// a single contributor.
func (vpa *Vpa) AggregateStateByContainerNameForPolicyWithScratch(scratch *AggregateStateScratch) ContainerNameToAggregateStateMap {
	if scratch == nil {
		scratch = NewAggregateStateScratch()
	}
	vpa.aggregateStateForPolicy(scratch, true)
	return scratch.result
}

// AggregateStateEntriesForPolicyWithScratch builds policy-filtered container
// aggregate states into a flat scratch slice without materializing a map.
func (vpa *Vpa) AggregateStateEntriesForPolicyWithScratch(scratch *AggregateStateScratch) []AggregateStateEntry {
	if scratch == nil {
		scratch = NewAggregateStateScratch()
	}
	vpa.aggregateStateForPolicy(scratch, false)
	for i := 0; i < scratch.used; i++ {
		e := scratch.entries[i]
		scratch.entrySlice = append(scratch.entrySlice, AggregateStateEntry{
			ContainerName: e.name,
			State:         &e.state,
		})
	}
	return scratch.entrySlice
}

// AggregateStateByContainerNameForCheckpointWithScratch builds the unfiltered
// ContainerNameToAggregateStateMap for checkpoint serialization into scratch.
// Callers must invoke scratch.EnsureOwnedMemoryByState(state) before mutating
// state.AggregateMemoryPeaks.
func (vpa *Vpa) AggregateStateByContainerNameForCheckpointWithScratch(scratch *AggregateStateScratch) ContainerNameToAggregateStateMap {
	if scratch == nil {
		scratch = NewAggregateStateScratch()
	}
	scratch.reset(true)
	config := GetAggregationsConfig()

	vpa.forEachAggregation(func(containerName string, aggregation *AggregateContainerState) {
		if e := scratch.findEntry(containerName); e != nil {
			scratch.mergeIntoEntry(e, aggregation, config)
			return
		}
		scratch.initEntry(containerName, aggregation, config, nil, false, true)
	})
	for containerName, aggregation := range vpa.ContainersInitialAggregateState {
		if e := scratch.findEntry(containerName); e != nil {
			scratch.mergeIntoEntry(e, aggregation, config)
			continue
		}
		scratch.initEntry(containerName, aggregation, config, nil, false, true)
	}
	return scratch.result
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

// ApplyRecommendationIntoStatus updates the recommendation (when non-nil),
// updates VPA conditions, populates dst with the resulting status snapshot, and
// reports whether the VPA currently has a non-empty recommendation, all under a
// single write lock acquisition.
func (vpa *Vpa) ApplyRecommendationIntoStatus(recommendation *vpa_types.RecommendedPodResources, podsMatched bool, dst *vpa_types.VerticalPodAutoscalerStatus) bool {
	vpa.mutex.Lock()
	if recommendation != nil {
		vpa.updateRecommendationLocked(recommendation)
	}
	vpa.updateConditionsLocked(podsMatched)
	hasRec := vpa.hasRecommendationLocked()
	conditions := vpa.conditions
	if len(conditions) == 0 {
		conditions = emptyVpaConditions
	}
	dst.Conditions = conditions
	dst.Recommendation = vpa.recommendation
	dst.ObservedGeneration = &vpa.Generation
	vpa.mutex.Unlock()
	return hasRec
}

// ApplyRecommendationAndGetStatus updates the recommendation (when non-nil),
// updates VPA conditions, and returns the resulting status snapshot along with
// whether the VPA currently has a non-empty recommendation, all under a single
// write lock acquisition.
func (vpa *Vpa) ApplyRecommendationAndGetStatus(recommendation *vpa_types.RecommendedPodResources, podsMatched bool) (*vpa_types.VerticalPodAutoscalerStatus, bool) {
	var status vpa_types.VerticalPodAutoscalerStatus
	hasRec := vpa.ApplyRecommendationIntoStatus(recommendation, podsMatched, &status)
	return &status, hasRec
}

// AsStatus returns this objects equivalent of VPA Status. UpdateConditions
// should be called first.
func (vpa *Vpa) AsStatus() *vpa_types.VerticalPodAutoscalerStatus {
	vpa.mutex.RLock()
	defer vpa.mutex.RUnlock()
	conds := vpa.conditions
	if len(conds) == 0 {
		conds = emptyVpaConditions
	}
	status := &vpa_types.VerticalPodAutoscalerStatus{
		Conditions: conds,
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
	idx := vpa.findConditionLocked(vpa_types.NoPodsMatched)
	if idx >= 0 && vpa.conditions[idx].Status == corev1.ConditionTrue {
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
