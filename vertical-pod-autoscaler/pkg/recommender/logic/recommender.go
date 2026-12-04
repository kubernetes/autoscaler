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

package logic

import (
	"reflect"
	"slices"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"

	vpa_types "k8s.io/autoscaler/vertical-pod-autoscaler/pkg/apis/autoscaling.k8s.io/v1"
	"k8s.io/autoscaler/vertical-pod-autoscaler/pkg/recommender/model"
	vpa_utils "k8s.io/autoscaler/vertical-pod-autoscaler/pkg/utils/vpa"
)

// RecommendationConfig groups all inputs used for resource estimation.
type RecommendationConfig struct {
	SafetyMarginFraction       float64
	PodMinCPUMillicores        float64
	PodMinMemoryMb             float64
	TargetCPUPercentile        float64
	LowerBoundCPUPercentile    float64
	UpperBoundCPUPercentile    float64
	ConfidenceIntervalCPU      time.Duration
	TargetMemoryPercentile     float64
	LowerBoundMemoryPercentile float64
	UpperBoundMemoryPercentile float64
	ConfidenceIntervalMemory   time.Duration
}

// RecommendationFormat controls how numeric values are rendered in outputs.
type RecommendationFormat struct {
	HumanizeMemory     bool
	RoundCPUMillicores int
	RoundMemoryBytes   int
}

// PodResourceRecommender computes resource recommendation for a Vpa object.
type PodResourceRecommender interface {
	GetRecommendedPodResources(containerNameToAggregateStateMap model.ContainerNameToAggregateStateMap) RecommendedPodResources
}

// DirectPodResourceRecommender computes the sorted API recommendation directly
// without allocating intermediate model.Resources maps, optionally reusing
// unchanged immutable corev1.ResourceList maps from prevRec.
type DirectPodResourceRecommender interface {
	GetRecommendedPodResourcesListWithPrev(containerNameToAggregateStateMap model.ContainerNameToAggregateStateMap, format RecommendationFormat, prevRec *vpa_types.RecommendedPodResources) *vpa_types.RecommendedPodResources
}

const maxInternedResourceLists = 4096

type resourceListInternKey struct {
	hasCPU bool
	hasMem bool
	cpu    resource.Quantity
	mem    resource.Quantity
}

// ResourceListInterner deduplicates identical immutable corev1.ResourceList maps
// across VPAs within a single UpdateVPAs pass. It is ephemeral (created per tick
// and discarded once workers finish) so it never retains stale entries across ticks.
// Safe for concurrent use by multiple UpdateVPAs workers.
type ResourceListInterner struct {
	mu      sync.RWMutex
	entries map[resourceListInternKey]corev1.ResourceList
}

// NewResourceListInterner creates a bounded ephemeral interner sized from hint.
func NewResourceListInterner(hint int) *ResourceListInterner {
	initCap := min(max(hint, 64), maxInternedResourceLists)
	return &ResourceListInterner{
		entries: make(map[resourceListInternKey]corev1.ResourceList, initCap),
	}
}

func (in *ResourceListInterner) lookup(key resourceListInternKey) (corev1.ResourceList, bool) {
	in.mu.RLock()
	list, ok := in.entries[key]
	in.mu.RUnlock()
	return list, ok
}

func (in *ResourceListInterner) intern(key resourceListInternKey, candidate corev1.ResourceList) corev1.ResourceList {
	if list, ok := in.lookup(key); ok {
		return list
	}
	if candidate == nil {
		candidate = model.BuildResourceListFromQuantities(key.hasCPU, key.cpu, key.hasMem, key.mem)
	}
	in.mu.Lock()
	if existing, ok := in.entries[key]; ok {
		in.mu.Unlock()
		return existing
	}
	if len(in.entries) < maxInternedResourceLists {
		in.entries[key] = candidate
	}
	in.mu.Unlock()
	return candidate
}

// Reset clears the ephemeral interner map after a reconciliation pass so its
// backing buckets do not pin stale ResourceList maps across idle cycles.
func (in *ResourceListInterner) Reset() {
	in.mu.Lock()
	clear(in.entries)
	in.mu.Unlock()
}

// FusedPolicyPodResourceRecommender fuses scalar VPA policy capping with direct
// recommendation generation, post-cap immutable map reuse, optional cross-VPA
// ephemeral interning, and zero-allocation prevRec pointer reuse when unchanged.
type FusedPolicyPodResourceRecommender interface {
	GetRecommendedPodResourcesListWithPrevAndPolicy(
		containerNameToAggregateStateMap model.ContainerNameToAggregateStateMap,
		format RecommendationFormat,
		prevRec *vpa_types.RecommendedPodResources,
		policy *vpa_types.PodResourcePolicy,
		globalMaxAllowed corev1.ResourceList,
		interner *ResourceListInterner,
	) *vpa_types.RecommendedPodResources
}

// SliceFusedPolicyPodResourceRecommender computes the sorted API recommendation
// directly from a slice of container aggregate entries without map materialization.
type SliceFusedPolicyPodResourceRecommender interface {
	GetRecommendedPodResourcesSliceWithPrevAndPolicy(
		entries []model.AggregateStateEntry,
		format RecommendationFormat,
		prevRec *vpa_types.RecommendedPodResources,
		policy *vpa_types.PodResourcePolicy,
		globalMaxAllowed corev1.ResourceList,
		interner *ResourceListInterner,
	) *vpa_types.RecommendedPodResources
}

// RecommendedPodResources is a Map from container name to recommended resources.
type RecommendedPodResources map[string]RecommendedContainerResources

// RecommendedContainerResources is the recommendation of resources for a
// container.
type RecommendedContainerResources struct {
	// Recommended optimal amount of resources.
	Target model.Resources
	// Recommended minimum amount of resources.
	LowerBound model.Resources
	// Recommended maximum amount of resources.
	UpperBound model.Resources
}

type podResourceRecommender struct {
	targetCPU        CPUEstimator
	targetMemory     MemoryEstimator
	lowerBoundCPU    CPUEstimator
	lowerBoundMemory MemoryEstimator
	upperBoundCPU    CPUEstimator
	upperBoundMemory MemoryEstimator
	minCPUMillicores float64
	minMemoryMb      float64
}

func controlledResourceFlags(controlledResources []model.ResourceName) (hasCPU, hasMem bool) {
	for _, res := range controlledResources {
		switch res {
		case model.ResourceCPU:
			hasCPU = true
		case model.ResourceMemory:
			hasMem = true
		default:
		}
	}
	return hasCPU, hasMem
}

func (r *podResourceRecommender) minResourcesPerContainer(containerCount int) (minCPU, minMemory model.ResourceAmount) {
	fraction := 1.0 / float64(containerCount)
	minCPU = model.ScaleResource(model.CPUAmountFromCores(r.minCPUMillicores*0.001), fraction)
	minMemory = model.ScaleResource(model.MemoryAmountFromBytes(r.minMemoryMb*1024*1024), fraction)
	return minCPU, minMemory
}

func (r *podResourceRecommender) GetRecommendedPodResources(containerNameToAggregateStateMap model.ContainerNameToAggregateStateMap) RecommendedPodResources {
	if len(containerNameToAggregateStateMap) == 0 {
		return make(RecommendedPodResources)
	}
	recommendation := make(RecommendedPodResources, len(containerNameToAggregateStateMap))
	minCPU, minMemory := r.minResourcesPerContainer(len(containerNameToAggregateStateMap))

	for containerName, aggregatedContainerState := range containerNameToAggregateStateMap {
		recommendation[containerName] = r.estimateContainerResources(aggregatedContainerState, minCPU, minMemory)
	}
	return recommendation
}

// Takes AggregateContainerState and returns a container recommendation.
func (r *podResourceRecommender) estimateContainerResources(s *model.AggregateContainerState, minCPU, minMemory model.ResourceAmount) RecommendedContainerResources {
	hasCPU, hasMem := controlledResourceFlags(s.GetControlledResources())
	resCount := 0
	if hasCPU {
		resCount++
	}
	if hasMem {
		resCount++
	}
	target := make(model.Resources, resCount)
	lowerBound := make(model.Resources, resCount)
	upperBound := make(model.Resources, resCount)
	if hasCPU {
		target[model.ResourceCPU] = model.ResourceAmountMax(r.targetCPU.GetCPUEstimation(s), minCPU)
		lowerBound[model.ResourceCPU] = model.ResourceAmountMax(r.lowerBoundCPU.GetCPUEstimation(s), minCPU)
		upperBound[model.ResourceCPU] = model.ResourceAmountMax(r.upperBoundCPU.GetCPUEstimation(s), minCPU)
	}
	if hasMem {
		target[model.ResourceMemory] = model.ResourceAmountMax(r.targetMemory.GetMemoryEstimation(s), minMemory)
		lowerBound[model.ResourceMemory] = model.ResourceAmountMax(r.lowerBoundMemory.GetMemoryEstimation(s), minMemory)
		upperBound[model.ResourceMemory] = model.ResourceAmountMax(r.upperBoundMemory.GetMemoryEstimation(s), minMemory)
	}
	return RecommendedContainerResources{
		Target:     target,
		LowerBound: lowerBound,
		UpperBound: upperBound,
	}
}

func findPrevContainerRec(prevRec *vpa_types.RecommendedPodResources, idx int, name string) *vpa_types.RecommendedContainerResources {
	if prevRec == nil {
		return nil
	}
	recs := prevRec.ContainerRecommendations
	if idx < len(recs) && recs[idx].ContainerName == name {
		return &recs[idx]
	}
	for i := range recs {
		if recs[i].ContainerName == name {
			return &recs[i]
		}
	}
	return nil
}

func reusePrevOrBuildResourceList(
	preferred, alt1, alt2, alt3 corev1.ResourceList,
	hasCPU bool, cpuQ resource.Quantity,
	hasMem bool, memQ resource.Quantity,
) corev1.ResourceList {
	if model.ResourceListMatchesQuantities(preferred, hasCPU, cpuQ, hasMem, memQ) {
		return preferred
	}
	if model.ResourceListMatchesQuantities(alt1, hasCPU, cpuQ, hasMem, memQ) {
		return alt1
	}
	if model.ResourceListMatchesQuantities(alt2, hasCPU, cpuQ, hasMem, memQ) {
		return alt2
	}
	if model.ResourceListMatchesQuantities(alt3, hasCPU, cpuQ, hasMem, memQ) {
		return alt3
	}
	return model.BuildResourceListFromQuantities(hasCPU, cpuQ, hasMem, memQ)
}

func sameResourceListPtr(a, b corev1.ResourceList) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return reflect.ValueOf(a).Pointer() == reflect.ValueOf(b).Pointer()
}

func resourceListHasExactQuantities(list corev1.ResourceList, hasCPU bool, cpuQ resource.Quantity, hasMem bool, memQ resource.Quantity) bool {
	if list == nil {
		return false
	}
	expectedLen := 0
	if hasCPU {
		expectedLen++
	}
	if hasMem {
		expectedLen++
	}
	if len(list) != expectedLen {
		return false
	}
	if hasCPU {
		q, ok := list[corev1.ResourceCPU]
		if !ok || q != cpuQ {
			return false
		}
	}
	if hasMem {
		q, ok := list[corev1.ResourceMemory]
		if !ok || q != memQ {
			return false
		}
	}
	return true
}

func quantitiesMatch(hasCPU bool, aCPU, bCPU resource.Quantity, hasMem bool, aMem, bMem resource.Quantity) bool {
	return (!hasCPU || aCPU == bCPU) && (!hasMem || aMem == bMem)
}

func resolveResourceListNoSiblings(
	interner *ResourceListInterner,
	prevPref, prevAlt1, prevAlt2, prevAlt3 corev1.ResourceList,
	hasCPU bool, cpuQ resource.Quantity,
	hasMem bool, memQ resource.Quantity,
) corev1.ResourceList {
	// Check previous recommendation ResourceLists before hitting the interner
	// mutex + map lookup: in steady state most VPAs do not change across ticks.
	var prevMatch corev1.ResourceList
	switch {
	case resourceListHasExactQuantities(prevPref, hasCPU, cpuQ, hasMem, memQ):
		prevMatch = prevPref
	case resourceListHasExactQuantities(prevAlt1, hasCPU, cpuQ, hasMem, memQ):
		prevMatch = prevAlt1
	case resourceListHasExactQuantities(prevAlt2, hasCPU, cpuQ, hasMem, memQ):
		prevMatch = prevAlt2
	case resourceListHasExactQuantities(prevAlt3, hasCPU, cpuQ, hasMem, memQ):
		prevMatch = prevAlt3
	default:
	}
	if prevMatch != nil {
		return prevMatch
	}
	if interner != nil {
		var key resourceListInternKey
		key.hasCPU = hasCPU
		key.hasMem = hasMem
		if hasCPU {
			key.cpu = cpuQ
		}
		if hasMem {
			key.mem = memQ
		}
		if cached, ok := interner.lookup(key); ok {
			return cached
		}
		return interner.intern(key, nil)
	}
	return model.BuildResourceListFromQuantities(hasCPU, cpuQ, hasMem, memQ)
}

// GetRecommendedPodResourcesListWithPrevAndPolicy computes the sorted API
// recommendation directly from aggregated container states with VPA policy
// capping fused at the scalar Quantity level before map materialization.
// UncappedTarget is always built from the uncapped target quantities while
// Target, LowerBound, and UpperBound are capped against policy and globalMaxAllowed.
// When format.HumanizeMemory is false, unchanged immutable ResourceList maps are
// reused from siblings, prevRec, or interner; if every container and map pointer
// matches prevRec, prevRec is returned directly with zero outer allocations.
func (r *podResourceRecommender) GetRecommendedPodResourcesListWithPrevAndPolicy(
	containerNameToAggregateStateMap model.ContainerNameToAggregateStateMap,
	format RecommendationFormat,
	prevRec *vpa_types.RecommendedPodResources,
	policy *vpa_types.PodResourcePolicy,
	globalMaxAllowed corev1.ResourceList,
	interner *ResourceListInterner,
) *vpa_types.RecommendedPodResources {
	n := len(containerNameToAggregateStateMap)
	if n == 0 {
		return emptyRecommendationOrPrev(prevRec)
	}
	var entriesBuf [4]model.AggregateStateEntry
	var entries []model.AggregateStateEntry
	if n <= len(entriesBuf) {
		entries = entriesBuf[:0]
	} else {
		entries = make([]model.AggregateStateEntry, 0, n)
	}
	for containerName, state := range containerNameToAggregateStateMap {
		entries = append(entries, model.AggregateStateEntry{
			ContainerName: containerName,
			State:         state,
		})
	}
	return r.getRecommendedPodResourcesFromEntries(entries, format, prevRec, policy, globalMaxAllowed, interner)
}

// GetRecommendedPodResourcesSliceWithPrevAndPolicy computes the sorted API
// recommendation directly from a flat slice of container aggregate entries,
// avoiding map allocation and iteration overhead. The caller must treat the
// input slice ordering as mutable (it may be sorted in place).
func (r *podResourceRecommender) GetRecommendedPodResourcesSliceWithPrevAndPolicy(
	entries []model.AggregateStateEntry,
	format RecommendationFormat,
	prevRec *vpa_types.RecommendedPodResources,
	policy *vpa_types.PodResourcePolicy,
	globalMaxAllowed corev1.ResourceList,
	interner *ResourceListInterner,
) *vpa_types.RecommendedPodResources {
	if len(entries) == 0 {
		return emptyRecommendationOrPrev(prevRec)
	}
	return r.getRecommendedPodResourcesFromEntries(entries, format, prevRec, policy, globalMaxAllowed, interner)
}

func emptyRecommendationOrPrev(prevRec *vpa_types.RecommendedPodResources) *vpa_types.RecommendedPodResources {
	if prevRec != nil && prevRec.ContainerRecommendations != nil && len(prevRec.ContainerRecommendations) == 0 {
		return prevRec
	}
	return &vpa_types.RecommendedPodResources{
		ContainerRecommendations: []vpa_types.RecommendedContainerResources{},
	}
}

func (r *podResourceRecommender) getRecommendedPodResourcesFromEntries(
	entries []model.AggregateStateEntry,
	format RecommendationFormat,
	prevRec *vpa_types.RecommendedPodResources,
	policy *vpa_types.PodResourcePolicy,
	globalMaxAllowed corev1.ResourceList,
	interner *ResourceListInterner,
) *vpa_types.RecommendedPodResources {
	n := len(entries)
	minCPU, minMemory := r.minResourcesPerContainer(n)

	if n == 2 {
		if entries[0].ContainerName > entries[1].ContainerName {
			entries[0], entries[1] = entries[1], entries[0]
		}
	} else if n > 2 {
		slices.SortFunc(entries, func(a, b model.AggregateStateEntry) int {
			if a.ContainerName < b.ContainerName {
				return -1
			}
			if a.ContainerName > b.ContainerName {
				return 1
			}
			return 0
		})
	}

	var recsBuf [4]vpa_types.RecommendedContainerResources
	var heapRecs []vpa_types.RecommendedContainerResources
	var containerResources []vpa_types.RecommendedContainerResources
	if n <= len(recsBuf) {
		containerResources = recsBuf[:n]
	} else {
		heapRecs = make([]vpa_types.RecommendedContainerResources, n)
		containerResources = heapRecs
	}

	canReuse := !format.HumanizeMemory
	allSameAsPrev := canReuse && prevRec != nil && len(prevRec.ContainerRecommendations) == n
	policyIdx := vpa_utils.NewContainerPolicyIndex(policy)
	hasGlobalMax := len(globalMaxAllowed) > 0

	for i, entry := range entries {
		name := entry.ContainerName
		s := entry.State
		hasCPU, hasMem := controlledResourceFlags(s.GetControlledResources())

		var targetCPU, lowerCPU, upperCPU model.ResourceAmount
		var targetMem, lowerMem, upperMem model.ResourceAmount
		if hasCPU {
			targetCPU = model.ResourceAmountMax(r.targetCPU.GetCPUEstimation(s), minCPU)
			lowerCPU = model.ResourceAmountMax(r.lowerBoundCPU.GetCPUEstimation(s), minCPU)
			upperCPU = model.ResourceAmountMax(r.upperBoundCPU.GetCPUEstimation(s), minCPU)
		}
		if hasMem {
			targetMem = model.ResourceAmountMax(r.targetMemory.GetMemoryEstimation(s), minMemory)
			lowerMem = model.ResourceAmountMax(r.lowerBoundMemory.GetMemoryEstimation(s), minMemory)
			upperMem = model.ResourceAmountMax(r.upperBoundMemory.GetMemoryEstimation(s), minMemory)
		}

		tCPU, tMem := model.ResourceQuantitiesFromAmounts(hasCPU, targetCPU, hasMem, targetMem, format.HumanizeMemory, format.RoundCPUMillicores, format.RoundMemoryBytes)
		lCPU, lMem := model.ResourceQuantitiesFromAmounts(hasCPU, lowerCPU, hasMem, lowerMem, format.HumanizeMemory, format.RoundCPUMillicores, format.RoundMemoryBytes)
		uCPU, uMem := model.ResourceQuantitiesFromAmounts(hasCPU, upperCPU, hasMem, upperMem, format.HumanizeMemory, format.RoundCPUMillicores, format.RoundMemoryBytes)

		ctCPU, ctMem := tCPU, tMem
		clCPU, clMem := lCPU, lMem
		cuCPU, cuMem := uCPU, uMem

		var minAllowed, policyMax corev1.ResourceList
		if containerPolicy := policyIdx.Lookup(name); containerPolicy != nil {
			minAllowed = containerPolicy.MinAllowed
			policyMax = containerPolicy.MaxAllowed
		}
		if len(minAllowed) > 0 || len(policyMax) > 0 || hasGlobalMax {
			if hasCPU {
				ctCPU = vpa_utils.CapQuantityWithPolicy(tCPU, corev1.ResourceCPU, minAllowed, policyMax, globalMaxAllowed)
				clCPU = vpa_utils.CapQuantityWithPolicy(lCPU, corev1.ResourceCPU, minAllowed, policyMax, globalMaxAllowed)
				cuCPU = vpa_utils.CapQuantityWithPolicy(uCPU, corev1.ResourceCPU, minAllowed, policyMax, globalMaxAllowed)
			}
			if hasMem {
				ctMem = vpa_utils.CapQuantityWithPolicy(tMem, corev1.ResourceMemory, minAllowed, policyMax, globalMaxAllowed)
				clMem = vpa_utils.CapQuantityWithPolicy(lMem, corev1.ResourceMemory, minAllowed, policyMax, globalMaxAllowed)
				cuMem = vpa_utils.CapQuantityWithPolicy(uMem, corev1.ResourceMemory, minAllowed, policyMax, globalMaxAllowed)
			}
		}

		var uncappedList, targetList, lowerList, upperList corev1.ResourceList
		if canReuse {
			prev := findPrevContainerRec(prevRec, i, name)
			var pUncapped, pTarget, pLower, pUpper corev1.ResourceList
			if prev != nil {
				pUncapped = prev.UncappedTarget
				pTarget = prev.Target
				pLower = prev.LowerBound
				pUpper = prev.UpperBound
			}
			uncappedList = resolveResourceListNoSiblings(interner, pUncapped, pTarget, pLower, pUpper, hasCPU, tCPU, hasMem, tMem)
			if quantitiesMatch(hasCPU, ctCPU, tCPU, hasMem, ctMem, tMem) {
				targetList = uncappedList
			} else {
				targetList = resolveResourceListNoSiblings(interner, pTarget, pUncapped, pLower, pUpper, hasCPU, ctCPU, hasMem, ctMem)
			}
			if quantitiesMatch(hasCPU, clCPU, ctCPU, hasMem, clMem, ctMem) {
				lowerList = targetList
			} else if quantitiesMatch(hasCPU, clCPU, tCPU, hasMem, clMem, tMem) {
				lowerList = uncappedList
			} else {
				lowerList = resolveResourceListNoSiblings(interner, pLower, pTarget, pUncapped, pUpper, hasCPU, clCPU, hasMem, clMem)
			}
			if quantitiesMatch(hasCPU, cuCPU, ctCPU, hasMem, cuMem, ctMem) {
				upperList = targetList
			} else if quantitiesMatch(hasCPU, cuCPU, tCPU, hasMem, cuMem, tMem) {
				upperList = uncappedList
			} else if quantitiesMatch(hasCPU, cuCPU, clCPU, hasMem, cuMem, clMem) {
				upperList = lowerList
			} else {
				upperList = resolveResourceListNoSiblings(interner, pUpper, pTarget, pUncapped, pLower, hasCPU, cuCPU, hasMem, cuMem)
			}
		} else {
			uncappedList = model.BuildResourceListFromQuantities(hasCPU, tCPU, hasMem, tMem)
			targetList = model.BuildResourceListFromQuantities(hasCPU, ctCPU, hasMem, ctMem)
			lowerList = model.BuildResourceListFromQuantities(hasCPU, clCPU, hasMem, clMem)
			upperList = model.BuildResourceListFromQuantities(hasCPU, cuCPU, hasMem, cuMem)
		}

		if allSameAsPrev {
			p := &prevRec.ContainerRecommendations[i]
			if p.ContainerName != name ||
				!sameResourceListPtr(targetList, p.Target) ||
				!sameResourceListPtr(lowerList, p.LowerBound) ||
				!sameResourceListPtr(upperList, p.UpperBound) ||
				!sameResourceListPtr(uncappedList, p.UncappedTarget) {
				allSameAsPrev = false
			}
		}

		containerResources[i] = vpa_types.RecommendedContainerResources{
			ContainerName:  name,
			Target:         targetList,
			LowerBound:     lowerList,
			UpperBound:     upperList,
			UncappedTarget: uncappedList,
		}
	}

	if allSameAsPrev {
		return prevRec
	}
	if heapRecs == nil {
		if n == 1 {
			type recommendedPod1 struct {
				rec   vpa_types.RecommendedPodResources
				items [1]vpa_types.RecommendedContainerResources
			}
			block := &recommendedPod1{items: [1]vpa_types.RecommendedContainerResources{containerResources[0]}}
			block.rec.ContainerRecommendations = block.items[:]
			return &block.rec
		}
		if n == 2 {
			type recommendedPod2 struct {
				rec   vpa_types.RecommendedPodResources
				items [2]vpa_types.RecommendedContainerResources
			}
			block := &recommendedPod2{items: [2]vpa_types.RecommendedContainerResources{containerResources[0], containerResources[1]}}
			block.rec.ContainerRecommendations = block.items[:]
			return &block.rec
		}
		heapRecs = make([]vpa_types.RecommendedContainerResources, n)
		copy(heapRecs, containerResources)
	}
	return &vpa_types.RecommendedPodResources{
		ContainerRecommendations: heapRecs,
	}
}

// GetRecommendedPodResourcesListWithPrev computes the sorted API recommendation
// directly from aggregated container states. When prevRec is non-nil and
// format.HumanizeMemory is false, any unchanged ResourceList map is reused
// immutably from prevRec (or shared across equal Target/LowerBound/UpperBound/UncappedTarget
// fields), requiring copy-on-write downstream post-processors.
func (r *podResourceRecommender) GetRecommendedPodResourcesListWithPrev(
	containerNameToAggregateStateMap model.ContainerNameToAggregateStateMap,
	format RecommendationFormat,
	prevRec *vpa_types.RecommendedPodResources,
) *vpa_types.RecommendedPodResources {
	n := len(containerNameToAggregateStateMap)
	if n == 0 {
		return &vpa_types.RecommendedPodResources{
			ContainerRecommendations: []vpa_types.RecommendedContainerResources{},
		}
	}

	minCPU, minMemory := r.minResourcesPerContainer(n)

	var namesBuf [4]string
	var containerNames []string
	if n <= len(namesBuf) {
		containerNames = namesBuf[:0]
	} else {
		containerNames = make([]string, 0, n)
	}
	for containerName := range containerNameToAggregateStateMap {
		containerNames = append(containerNames, containerName)
	}
	if n == 2 {
		if containerNames[0] > containerNames[1] {
			containerNames[0], containerNames[1] = containerNames[1], containerNames[0]
		}
	} else if n > 2 {
		slices.Sort(containerNames)
	}

	containerResources := make([]vpa_types.RecommendedContainerResources, n)
	canReuse := !format.HumanizeMemory
	for i, name := range containerNames {
		s := containerNameToAggregateStateMap[name]
		hasCPU, hasMem := controlledResourceFlags(s.GetControlledResources())

		var targetCPU, lowerCPU, upperCPU model.ResourceAmount
		var targetMem, lowerMem, upperMem model.ResourceAmount
		if hasCPU {
			targetCPU = model.ResourceAmountMax(r.targetCPU.GetCPUEstimation(s), minCPU)
			lowerCPU = model.ResourceAmountMax(r.lowerBoundCPU.GetCPUEstimation(s), minCPU)
			upperCPU = model.ResourceAmountMax(r.upperBoundCPU.GetCPUEstimation(s), minCPU)
		}
		if hasMem {
			targetMem = model.ResourceAmountMax(r.targetMemory.GetMemoryEstimation(s), minMemory)
			lowerMem = model.ResourceAmountMax(r.lowerBoundMemory.GetMemoryEstimation(s), minMemory)
			upperMem = model.ResourceAmountMax(r.upperBoundMemory.GetMemoryEstimation(s), minMemory)
		}

		tCPU, tMem := model.ResourceQuantitiesFromAmounts(hasCPU, targetCPU, hasMem, targetMem, format.HumanizeMemory, format.RoundCPUMillicores, format.RoundMemoryBytes)
		lCPU, lMem := model.ResourceQuantitiesFromAmounts(hasCPU, lowerCPU, hasMem, lowerMem, format.HumanizeMemory, format.RoundCPUMillicores, format.RoundMemoryBytes)
		uCPU, uMem := model.ResourceQuantitiesFromAmounts(hasCPU, upperCPU, hasMem, upperMem, format.HumanizeMemory, format.RoundCPUMillicores, format.RoundMemoryBytes)

		var uncappedList, lowerList, upperList corev1.ResourceList
		if canReuse {
			prev := findPrevContainerRec(prevRec, i, name)
			if prev != nil {
				uncappedList = reusePrevOrBuildResourceList(prev.UncappedTarget, prev.Target, prev.LowerBound, prev.UpperBound, hasCPU, tCPU, hasMem, tMem)
				lowerList = reusePrevOrBuildResourceList(prev.LowerBound, uncappedList, prev.Target, prev.UpperBound, hasCPU, lCPU, hasMem, lMem)
				upperList = reusePrevOrBuildResourceList(prev.UpperBound, uncappedList, lowerList, prev.Target, hasCPU, uCPU, hasMem, uMem)
			} else {
				uncappedList = model.BuildResourceListFromQuantities(hasCPU, tCPU, hasMem, tMem)
				lowerList = reusePrevOrBuildResourceList(uncappedList, nil, nil, nil, hasCPU, lCPU, hasMem, lMem)
				upperList = reusePrevOrBuildResourceList(uncappedList, lowerList, nil, nil, hasCPU, uCPU, hasMem, uMem)
			}
		} else {
			uncappedList = model.BuildResourceListFromQuantities(hasCPU, tCPU, hasMem, tMem)
			lowerList = model.BuildResourceListFromQuantities(hasCPU, lCPU, hasMem, lMem)
			upperList = model.BuildResourceListFromQuantities(hasCPU, uCPU, hasMem, uMem)
		}

		containerResources[i] = vpa_types.RecommendedContainerResources{
			ContainerName:  name,
			Target:         uncappedList,
			LowerBound:     lowerList,
			UpperBound:     upperList,
			UncappedTarget: uncappedList,
		}
	}

	return &vpa_types.RecommendedPodResources{
		ContainerRecommendations: containerResources,
	}
}

// FilterControlledResources returns estimations from 'estimation' only for resources present in 'controlledResources'.
func FilterControlledResources(estimation model.Resources, controlledResources []model.ResourceName) model.Resources {
	result := make(model.Resources, len(controlledResources))
	for _, resource := range controlledResources {
		if value, ok := estimation[resource]; ok {
			result[resource] = value
		}
	}
	return result
}

// CreatePodResourceRecommender returns the primary recommender.
func CreatePodResourceRecommender(config RecommendationConfig) PodResourceRecommender {
	targetCPU := NewPercentileCPUEstimator(config.TargetCPUPercentile)
	lowerBoundCPU := NewPercentileCPUEstimator(config.LowerBoundCPUPercentile)
	upperBoundCPU := NewPercentileCPUEstimator(config.UpperBoundCPUPercentile)

	// Create base memory estimators
	targetMemory := NewPercentileMemoryEstimator(config.TargetMemoryPercentile)
	lowerBoundMemory := NewPercentileMemoryEstimator(config.LowerBoundMemoryPercentile)
	upperBoundMemory := NewPercentileMemoryEstimator(config.UpperBoundMemoryPercentile)

	// Apply safety margins
	targetCPU = WithCPUMargin(config.SafetyMarginFraction, targetCPU)
	lowerBoundCPU = WithCPUMargin(config.SafetyMarginFraction, lowerBoundCPU)
	upperBoundCPU = WithCPUMargin(config.SafetyMarginFraction, upperBoundCPU)

	targetMemory = WithMemoryMargin(config.SafetyMarginFraction, targetMemory)
	lowerBoundMemory = WithMemoryMargin(config.SafetyMarginFraction, lowerBoundMemory)
	upperBoundMemory = WithMemoryMargin(config.SafetyMarginFraction, upperBoundMemory)

	// Apply confidence multiplier to the upper bound estimator. This means
	// that the updater will be less eager to evict pods with short history
	// in order to reclaim unused resources.
	// Using the confidence multiplier 1 with exponent +1 means that
	// the upper bound is multiplied by (1 + 1/history-length-in-days).
	// See estimator.go to see how the history length and the confidence
	// multiplier are determined. The formula yields the following multipliers:
	// No history     : *INF  (do not force pod eviction)
	// 12h history    : *3    (force pod eviction if the request is > 3 * upper bound)
	// 24h history    : *2
	// 1 week history : *1.14

	upperBoundCPU = WithCPUConfidenceMultiplier(1.0, 1.0, upperBoundCPU, config.ConfidenceIntervalCPU)
	upperBoundMemory = WithMemoryConfidenceMultiplier(1.0, 1.0, upperBoundMemory, config.ConfidenceIntervalMemory)

	// Apply confidence multiplier to the lower bound estimator. This means
	// that the updater will be less eager to evict pods with short history
	// in order to provision them with more resources.
	// Using the confidence multiplier 0.001 with exponent -2 means that
	// the lower bound is multiplied by the factor (1 + 0.001/history-length-in-days)^-2
	// (which is very rapidly converging to 1.0).
	// See estimator.go to see how the history length and the confidence
	// multiplier are determined. The formula yields the following multipliers:
	// No history   : *0   (do not force pod eviction)
	// 5m history   : *0.6 (force pod eviction if the request is < 0.6 * lower bound)
	// 30m history  : *0.9
	// 60m history  : *0.95
	lowerBoundCPU = WithCPUConfidenceMultiplier(0.001, -2.0, lowerBoundCPU, config.ConfidenceIntervalCPU)
	lowerBoundMemory = WithMemoryConfidenceMultiplier(0.001, -2.0, lowerBoundMemory, config.ConfidenceIntervalMemory)
	return &podResourceRecommender{
		targetCPU,
		targetMemory,
		lowerBoundCPU,
		lowerBoundMemory,
		upperBoundCPU,
		upperBoundMemory,
		config.PodMinCPUMillicores,
		config.PodMinMemoryMb,
	}
}

// MapToListOfRecommendedContainerResources converts the map of RecommendedContainerResources into a stable sorted list
// This can be used to get a stable sequence while ranging on the data
func MapToListOfRecommendedContainerResources(resources RecommendedPodResources, format RecommendationFormat) *vpa_types.RecommendedPodResources {
	n := len(resources)
	containerResources := make([]vpa_types.RecommendedContainerResources, 0, n)
	// Sort the container names from the map. This is because maps are an
	// unordered data structure, and iterating through the map will return
	// a different order on every call.
	var namesBuf [4]string
	var containerNames []string
	if n <= len(namesBuf) {
		containerNames = namesBuf[:0]
	} else {
		containerNames = make([]string, 0, n)
	}
	for containerName := range resources {
		containerNames = append(containerNames, containerName)
	}
	if n == 2 {
		if containerNames[0] > containerNames[1] {
			containerNames[0], containerNames[1] = containerNames[1], containerNames[0]
		}
	} else if n > 2 {
		slices.Sort(containerNames)
	}
	// Create the list of recommendations for each container.
	for _, name := range containerNames {
		containerResources = append(containerResources, vpa_types.RecommendedContainerResources{
			ContainerName:  name,
			Target:         model.ResourcesAsResourceList(resources[name].Target, format.HumanizeMemory, format.RoundCPUMillicores, format.RoundMemoryBytes),
			LowerBound:     model.ResourcesAsResourceList(resources[name].LowerBound, format.HumanizeMemory, format.RoundCPUMillicores, format.RoundMemoryBytes),
			UpperBound:     model.ResourcesAsResourceList(resources[name].UpperBound, format.HumanizeMemory, format.RoundCPUMillicores, format.RoundMemoryBytes),
			UncappedTarget: model.ResourcesAsResourceList(resources[name].Target, format.HumanizeMemory, format.RoundCPUMillicores, format.RoundMemoryBytes),
		})
	}
	recommendation := &vpa_types.RecommendedPodResources{
		ContainerRecommendations: containerResources,
	}
	return recommendation
}
