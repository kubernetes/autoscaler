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

package api

import (
	"errors"
	"fmt"
	"sync/atomic"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/klog/v2"

	vpa_types "k8s.io/autoscaler/vertical-pod-autoscaler/pkg/apis/autoscaling.k8s.io/v1"
	"k8s.io/autoscaler/vertical-pod-autoscaler/pkg/utils/limitrange"
	resourcehelpers "k8s.io/autoscaler/vertical-pod-autoscaler/pkg/utils/resources"
)

// NewCappingRecommendationProcessor constructs new RecommendationsProcessor that adjusts recommendation
// for given pod to obey VPA resources policy and container limits
func NewCappingRecommendationProcessor(limitsRangeCalculator limitrange.LimitRangeCalculator) RecommendationProcessor {
	return &cappingRecommendationProcessor{limitsRangeCalculator: limitsRangeCalculator}
}

type cappingAction string

var (
	cappedToMinAllowed             cappingAction = "capped to minAllowed"
	cappedToMaxAllowed             cappingAction = "capped to maxAllowed"
	cappedToLimit                  cappingAction = "capped to container limit"
	cappedProportionallyToMaxLimit cappingAction = "capped to fit Max in container LimitRange"
	cappedProportionallyToMinLimit cappingAction = "capped to fit Min in container LimitRange"
)

func toCappingAnnotation(resourceName corev1.ResourceName, action cappingAction) string {
	return fmt.Sprintf("%s %s", resourceName, action)
}

type cappingRecommendationProcessor struct {
	limitsRangeCalculator limitrange.LimitRangeCalculator
}

// Apply returns a recommendation for the given pod, adjusted to obey policy and limits.
func (c *cappingRecommendationProcessor) Apply(
	vpa *vpa_types.VerticalPodAutoscaler,
	pod *corev1.Pod) (*vpa_types.RecommendedPodResources, ContainerToAnnotationsMap, error) {
	// TODO: Annotate if request enforced by maintaining proportion with limit and allowed limit range is in conflict with policy.

	if vpa == nil {
		return nil, nil, errors.New("cannot process nil vpa")
	}
	if pod == nil {
		return nil, nil, errors.New("cannot process nil pod")
	}

	policy := vpa.Spec.ResourcePolicy
	podRecommendation := vpa.Status.Recommendation

	if podRecommendation == nil && policy == nil {
		// If there is no recommendation and no policies have been defined then no recommendation can be computed.
		return nil, nil, nil
	}
	if podRecommendation == nil {
		// Policies have been specified. Create an empty recommendation so that the policies can be applied correctly.
		podRecommendation = new(vpa_types.RecommendedPodResources)
	}
	updatedRecommendations := []vpa_types.RecommendedContainerResources{}
	containerToAnnotationsMap := ContainerToAnnotationsMap{}
	limitAdjustedRecommendation, err := c.capProportionallyToPodLimitRange(podRecommendation.ContainerRecommendations, pod)
	if err != nil {
		return nil, nil, err
	}
	for _, containerRecommendation := range limitAdjustedRecommendation {
		container := getContainer(containerRecommendation.ContainerName, pod)

		if container == nil {
			klog.V(2).InfoS("No matching Container found for recommendation", "containerName", containerRecommendation.ContainerName, "vpa", klog.KObj(vpa))
			continue
		}

		containerLimitRange, err := c.limitsRangeCalculator.GetContainerLimitRangeItem(pod.Namespace)
		if err != nil {
			klog.V(0).InfoS("Failed to fetch LimitRange for namespace", "namespace", pod.Namespace)
		}
		updatedContainerResources, containerAnnotations, err := getCappedRecommendationForContainer(
			pod, *container, &containerRecommendation, policy, containerLimitRange)

		if len(containerAnnotations) != 0 {
			containerToAnnotationsMap[containerRecommendation.ContainerName] = containerAnnotations
		}

		if err != nil {
			return nil, nil, fmt.Errorf("cannot update recommendation for container name %v", container.Name)
		}
		updatedRecommendations = append(updatedRecommendations, *updatedContainerResources)
	}
	return &vpa_types.RecommendedPodResources{ContainerRecommendations: updatedRecommendations}, containerToAnnotationsMap, nil
}

// getCappedRecommendationForContainer returns a recommendation for the given container, adjusted to obey policy and limits.
func getCappedRecommendationForContainer(
	pod *corev1.Pod,
	container corev1.Container,
	containerRecommendation *vpa_types.RecommendedContainerResources,
	policy *vpa_types.PodResourcePolicy, limitRange *corev1.LimitRangeItem) (*vpa_types.RecommendedContainerResources, []string, error) {
	if containerRecommendation == nil {
		return nil, nil, fmt.Errorf("no recommendation available for container name %v", container.Name)
	}
	// containerPolicy can be nil (user does not have to configure it).
	containerPolicy := GetContainerResourcePolicy(container.Name, policy)
	containerControlledValues := GetContainerControlledValues(container.Name, policy)

	cappedRecommendations := containerRecommendation.DeepCopy()

	cappingAnnotations := make([]string, 0)

	process := func(recommendation corev1.ResourceList, genAnnotations bool) {
		containerRequests, containerLimits := resourcehelpers.ContainerRequestsAndLimits(container.Name, pod)
		limitAnnotations := applyContainerLimitRange(recommendation, containerRequests, containerLimits, limitRange)
		annotations := applyVPAPolicy(recommendation, containerPolicy)
		if genAnnotations {
			cappingAnnotations = append(cappingAnnotations, limitAnnotations...)
			cappingAnnotations = append(cappingAnnotations, annotations...)
		}
		// TODO: If limits and policy are conflicting, set some condition on the VPA.
		if containerControlledValues == vpa_types.ContainerControlledValuesRequestsOnly {
			annotations = capRecommendationToContainerLimit(recommendation, containerLimits)
			if genAnnotations {
				cappingAnnotations = append(cappingAnnotations, annotations...)
			}
		}
	}

	process(cappedRecommendations.Target, true)
	process(cappedRecommendations.LowerBound, false)
	process(cappedRecommendations.UpperBound, false)

	return cappedRecommendations, cappingAnnotations, nil
}

// capRecommendationToContainerLimit makes sure recommendation is not above current limit for the container.
// If this function makes adjustments appropriate annotations are returned.
func capRecommendationToContainerLimit(recommendation corev1.ResourceList, containerLimits corev1.ResourceList) []string {
	annotations := make([]string, 0)
	// Iterate over limits set in the container. Unset means Infinite limit.
	for resourceName, limit := range containerLimits {
		recommendedValue, found := recommendation[resourceName]
		if found && recommendedValue.MilliValue() > limit.MilliValue() {
			recommendation[resourceName] = limit
			annotations = append(annotations, toCappingAnnotation(resourceName, cappedToLimit))
		}
	}
	return annotations
}

// applyVPAPolicy updates recommendation if recommended resources are outside of limits defined in VPA resources policy
func applyVPAPolicy(recommendation corev1.ResourceList, policy *vpa_types.ContainerResourcePolicy) []string {
	if policy == nil {
		return nil
	}
	annotations := make([]string, 0)
	for resourceName, recommended := range recommendation {
		cappedToMin, isCapped := maybeCapToPolicyMin(recommended, resourceName, policy)
		recommendation[resourceName] = cappedToMin
		if isCapped {
			annotations = append(annotations, toCappingAnnotation(resourceName, cappedToMinAllowed))
		}
		cappedToMax, isCapped := maybeCapToPolicyMax(cappedToMin, resourceName, policy)
		recommendation[resourceName] = cappedToMax
		if isCapped {
			annotations = append(annotations, toCappingAnnotation(resourceName, cappedToMaxAllowed))
		}
	}
	return annotations
}

func lookupMaxAllowed(resourceName corev1.ResourceName, policyMaxAllowed, globalMaxAllowed corev1.ResourceList) (resource.Quantity, bool) {
	if policyMaxAllowed != nil {
		if q, ok := policyMaxAllowed[resourceName]; ok {
			return q, true
		}
	}
	if globalMaxAllowed != nil {
		if q, ok := globalMaxAllowed[resourceName]; ok {
			return q, true
		}
	}
	return resource.Quantity{}, false
}

func capQuantity(q resource.Quantity, resourceName corev1.ResourceName, minAllowed, policyMaxAllowed, globalMaxAllowed corev1.ResourceList) (resource.Quantity, bool) {
	capped := q
	changed := false
	if len(minAllowed) > 0 {
		if minVal, ok := minAllowed[resourceName]; ok && !minVal.IsZero() && capped.Cmp(minVal) < 0 {
			capped = minVal
			changed = true
		}
	}
	if len(policyMaxAllowed) > 0 || len(globalMaxAllowed) > 0 {
		if maxVal, ok := lookupMaxAllowed(resourceName, policyMaxAllowed, globalMaxAllowed); ok && !maxVal.IsZero() && capped.Cmp(maxVal) > 0 {
			capped = maxVal
			changed = true
		}
	}
	return capped, changed
}

// CapQuantityWithPolicy applies VPA container minAllowed and policy/global maxAllowed
// bounds to a single resource quantity without requiring a corev1.ResourceList map.
func CapQuantityWithPolicy(q resource.Quantity, resourceName corev1.ResourceName, minAllowed, policyMax, globalMax corev1.ResourceList) resource.Quantity {
	if len(minAllowed) > 0 {
		if minResource, found := minAllowed[resourceName]; found && !minResource.IsZero() && q.Cmp(minResource) < 0 {
			q = minResource
		}
	}
	if maxResource, found := lookupMaxAllowed(resourceName, policyMax, globalMax); found && !maxResource.IsZero() && q.Cmp(maxResource) > 0 {
		q = maxResource
	}
	return q
}

const containerPolicyLinearThreshold = 4

// ContainerPolicyIndex provides lookup of ContainerResourcePolicy by container name
// with semantics identical to GetContainerResourcePolicy (first exact match wins;
// otherwise the last wildcard "*" entry wins). For small policies (<= 4 entries) no
// map is allocated.
type ContainerPolicyIndex struct {
	policy        *vpa_types.PodResourcePolicy
	byName        map[string]*vpa_types.ContainerResourcePolicy
	defaultPolicy *vpa_types.ContainerResourcePolicy
}

// NewContainerPolicyIndex builds an index over policy.
func NewContainerPolicyIndex(policy *vpa_types.PodResourcePolicy) ContainerPolicyIndex {
	if policy == nil || len(policy.ContainerPolicies) <= containerPolicyLinearThreshold {
		return ContainerPolicyIndex{policy: policy}
	}
	byName := make(map[string]*vpa_types.ContainerResourcePolicy, len(policy.ContainerPolicies))
	var defaultPolicy *vpa_types.ContainerResourcePolicy
	for i := range policy.ContainerPolicies {
		cp := &policy.ContainerPolicies[i]
		if _, exists := byName[cp.ContainerName]; !exists {
			byName[cp.ContainerName] = cp
		}
		if cp.ContainerName == vpa_types.DefaultContainerResourcePolicy {
			defaultPolicy = cp
		}
	}
	return ContainerPolicyIndex{
		policy:        policy,
		byName:        byName,
		defaultPolicy: defaultPolicy,
	}
}

// Lookup returns the matching ContainerResourcePolicy for containerName, or nil if none applies.
func (idx *ContainerPolicyIndex) Lookup(containerName string) *vpa_types.ContainerResourcePolicy {
	if idx.policy == nil {
		return nil
	}
	if idx.byName == nil {
		return GetContainerResourcePolicy(containerName, idx.policy)
	}
	if cp, ok := idx.byName[containerName]; ok {
		return cp
	}
	return idx.defaultPolicy
}

func quantityMatchesCOW(prev, cur resource.Quantity, exactString bool) bool {
	if prev == cur {
		return true
	}
	if prev.Cmp(cur) != 0 {
		return false
	}
	if exactString {
		return prev.String() == cur.String()
	}
	return true
}

func resourceListMatchesCOW(prev, cur corev1.ResourceList, humanizeMemory bool, preserveNilEmpty bool) bool {
	if len(prev) != len(cur) {
		return false
	}
	if len(cur) == 0 {
		return !preserveNilEmpty || (prev == nil) == (cur == nil)
	}
	for k, curQ := range cur {
		prevQ, ok := prev[k]
		if !ok || !quantityMatchesCOW(prevQ, curQ, humanizeMemory && k == corev1.ResourceMemory) {
			return false
		}
	}
	return true
}

func findPrevContainerRecommendation(prevRec *vpa_types.RecommendedPodResources, name string, hintIdx int) *vpa_types.RecommendedContainerResources {
	if prevRec == nil {
		return nil
	}
	recs := prevRec.ContainerRecommendations
	if hintIdx < len(recs) && recs[hintIdx].ContainerName == name {
		return &recs[hintIdx]
	}
	for i := range recs {
		if recs[i].ContainerName == name {
			return &recs[i]
		}
	}
	return nil
}

// capResourceListCOW applies minAllowed and maxAllowed capping without mutating
// list or prevList. If no resource changes, list is returned as-is. If capping
// changes values and the post-cap result matches prevList, prevList is reused.
func capResourceListCOW(
	list, prevList, minAllowed, policyMaxAllowed, globalMaxAllowed corev1.ResourceList,
	humanizeMemory bool,
) corev1.ResourceList {
	if len(list) == 0 || (len(minAllowed) == 0 && len(policyMaxAllowed) == 0 && len(globalMaxAllowed) == 0) {
		return list
	}
	needsCap := false
	for resourceName, q := range list {
		if _, changed := capQuantity(q, resourceName, minAllowed, policyMaxAllowed, globalMaxAllowed); changed {
			needsCap = true
			break
		}
	}
	if !needsCap {
		return list
	}
	if len(prevList) == len(list) {
		matchesPrev := true
		for resourceName, q := range list {
			capped, _ := capQuantity(q, resourceName, minAllowed, policyMaxAllowed, globalMaxAllowed)
			prevQ, ok := prevList[resourceName]
			if !ok || !quantityMatchesCOW(prevQ, capped, humanizeMemory && resourceName == corev1.ResourceMemory) {
				matchesPrev = false
				break
			}
		}
		if matchesPrev {
			return prevList
		}
	}
	if len(list) <= 2 {
		var hasCPU, hasMem bool
		var cpuQ, memQ resource.Quantity
		known := 0
		for resourceName, q := range list {
			capped, _ := capQuantity(q, resourceName, minAllowed, policyMaxAllowed, globalMaxAllowed)
			switch resourceName {
			case corev1.ResourceCPU:
				hasCPU = true
				cpuQ = capped
				known++
			case corev1.ResourceMemory:
				hasMem = true
				memQ = capped
				known++
			default:
			}
		}
		if known == len(list) {
			return InternResourceListFromQuantities(hasCPU, cpuQ, hasMem, memQ)
		}
	}
	out := make(corev1.ResourceList, len(list))
	for resourceName, q := range list {
		capped, _ := capQuantity(q, resourceName, minAllowed, policyMaxAllowed, globalMaxAllowed)
		out[resourceName] = capped
	}
	return out
}

const resourceListInternBuckets = 2048

type internedResourceListEntry struct {
	hasCPU bool
	hasMem bool
	cpu    resource.Quantity
	mem    resource.Quantity
	list   corev1.ResourceList
}

var (
	emptyReadOnlyResourceList   = corev1.ResourceList{}
	internedResourceListBuckets [resourceListInternBuckets]atomic.Pointer[internedResourceListEntry]
)

func hashResourceQuantities(hasCPU bool, cpu resource.Quantity, hasMem bool, mem resource.Quantity) uint64 {
	var h uint64 = 0x9e3779b97f4a7c15
	if hasCPU {
		h ^= uint64(cpu.MilliValue()) * 0xbf58476d1ce4e5b9
		h = (h << 27) | (h >> 37)
		h ^= uint64(len(cpu.Format)) + 1
	}
	if hasMem {
		h ^= uint64(mem.Value()) * 0x94d049bb133111eb
		h = (h << 31) | (h >> 33)
		h ^= uint64(len(mem.Format)) + 3
	}
	h ^= h >> 30
	h *= 0xbf58476d1ce4e5b9
	h ^= h >> 27
	h *= 0x94d049bb133111eb
	return h ^ (h >> 31)
}

// InternResourceListFromQuantities returns a shared read-only corev1.ResourceList
// for the given optional CPU and memory quantities using a bounded lock-free cache.
// Callers MUST treat the returned map as immutable.
func InternResourceListFromQuantities(hasCPU bool, cpu resource.Quantity, hasMem bool, mem resource.Quantity) corev1.ResourceList {
	n := 0
	if hasCPU {
		n++
	}
	if hasMem {
		n++
	}
	if n == 0 {
		return emptyReadOnlyResourceList
	}
	idx := hashResourceQuantities(hasCPU, cpu, hasMem, mem) & (resourceListInternBuckets - 1)
	if entry := internedResourceListBuckets[idx].Load(); entry != nil {
		if entry.hasCPU == hasCPU && entry.hasMem == hasMem && (!hasCPU || entry.cpu == cpu) && (!hasMem || entry.mem == mem) {
			return entry.list
		}
	}
	rl := make(corev1.ResourceList, n)
	if hasCPU {
		rl[corev1.ResourceCPU] = cpu
	}
	if hasMem {
		rl[corev1.ResourceMemory] = mem
	}
	// Only publish entries whose Quantity structs support exact Go value equality
	// (no heap *inf.Dec pointer), so future lookups hit entry.cpu == cpu.
	var probeCPU, probeMem resource.Quantity
	if (!hasCPU || cpu == probeCPU || cpu.Format == resource.DecimalSI || cpu.Format == resource.BinarySI) &&
		(!hasMem || mem == probeMem || mem.Format == resource.BinarySI || mem.Format == resource.DecimalSI) {
		internedResourceListBuckets[idx].Store(&internedResourceListEntry{
			hasCPU: hasCPU,
			hasMem: hasMem,
			cpu:    cpu,
			mem:    mem,
			list:   rl,
		})
	}
	return rl
}

func applyVPAPolicyForContainer(containerName string,
	containerRecommendation *vpa_types.RecommendedContainerResources,
	policy *vpa_types.PodResourcePolicy,
	globalMaxAllowed corev1.ResourceList) (*vpa_types.RecommendedContainerResources, error) {
	if containerRecommendation == nil {
		return nil, fmt.Errorf("no recommendation available for container name %v", containerName)
	}
	cappedRecommendations := containerRecommendation.DeepCopy()
	containerPolicy := GetContainerResourcePolicy(containerName, policy)

	var minAllowed, policyMaxAllowed corev1.ResourceList
	if containerPolicy != nil {
		minAllowed = containerPolicy.MinAllowed
		policyMaxAllowed = containerPolicy.MaxAllowed
	}
	if len(minAllowed) == 0 && len(policyMaxAllowed) == 0 && len(globalMaxAllowed) == 0 {
		return cappedRecommendations, nil
	}

	process := func(recommendation corev1.ResourceList) {
		for resourceName, q := range recommendation {
			if capped, changed := capQuantity(q, resourceName, minAllowed, policyMaxAllowed, globalMaxAllowed); changed {
				recommendation[resourceName] = capped
			}
		}
	}

	process(cappedRecommendations.Target)
	process(cappedRecommendations.LowerBound)
	process(cappedRecommendations.UpperBound)

	return cappedRecommendations, nil
}

func maybeCapToPolicyMin(recommended resource.Quantity, resourceName corev1.ResourceName,
	containerPolicy *vpa_types.ContainerResourcePolicy) (resource.Quantity, bool) {
	return maybeCapToMin(recommended, resourceName, containerPolicy.MinAllowed)
}

func maybeCapToPolicyMax(recommended resource.Quantity, resourceName corev1.ResourceName,
	containerPolicy *vpa_types.ContainerResourcePolicy) (resource.Quantity, bool) {
	return maybeCapToMax(recommended, resourceName, containerPolicy.MaxAllowed)
}

func maybeCapToMax(recommended resource.Quantity, resourceName corev1.ResourceName,
	maxAllowed corev1.ResourceList) (resource.Quantity, bool) {
	maxResource, found := maxAllowed[resourceName]
	if found && !maxResource.IsZero() && recommended.Cmp(maxResource) > 0 {
		return maxResource, true
	}
	return recommended, false
}

func maybeCapToMin(recommended resource.Quantity, resourceName corev1.ResourceName,
	minAllowed corev1.ResourceList) (resource.Quantity, bool) {
	minResource, found := minAllowed[resourceName]
	if found && !minResource.IsZero() && recommended.Cmp(minResource) < 0 {
		return minResource, true
	}
	return recommended, false
}

// ApplyVPAPolicy returns a recommendation, adjusted to obey policy.
func ApplyVPAPolicy(podRecommendation *vpa_types.RecommendedPodResources,
	policy *vpa_types.PodResourcePolicy, globalMaxAllowed corev1.ResourceList) (*vpa_types.RecommendedPodResources, error) {
	if podRecommendation == nil {
		return nil, nil
	}

	updatedRecommendations := make([]vpa_types.RecommendedContainerResources, 0, len(podRecommendation.ContainerRecommendations))
	for _, containerRecommendation := range podRecommendation.ContainerRecommendations {
		containerName := containerRecommendation.ContainerName
		updatedContainerResources, err := applyVPAPolicyForContainer(containerName,
			&containerRecommendation, policy, globalMaxAllowed)
		if err != nil {
			return nil, fmt.Errorf("cannot apply policy on recommendation for container name %v", containerName)
		}
		updatedRecommendations = append(updatedRecommendations, *updatedContainerResources)
	}
	return &vpa_types.RecommendedPodResources{ContainerRecommendations: updatedRecommendations}, nil
}

// ApplyVPAPolicyInPlaceWithPrev applies VPA policy capping to podRecommendation
// using copy-on-write semantics on all ResourceList maps (never mutating input
// maps or prevRec) and reuses matching ResourceList maps from prevRec when
// post-cap values match.
func ApplyVPAPolicyInPlaceWithPrev(
	podRecommendation *vpa_types.RecommendedPodResources,
	policy *vpa_types.PodResourcePolicy,
	globalMaxAllowed corev1.ResourceList,
	prevRec *vpa_types.RecommendedPodResources,
	humanizeMemory bool,
) (*vpa_types.RecommendedPodResources, error) {
	if podRecommendation == nil {
		return nil, nil
	}
	if policy == nil && len(globalMaxAllowed) == 0 {
		return podRecommendation, nil
	}
	clonedContainerSlice := podRecommendation != prevRec
	out := podRecommendation
	for i := range out.ContainerRecommendations {
		cr := &out.ContainerRecommendations[i]
		containerPolicy := GetContainerResourcePolicy(cr.ContainerName, policy)
		var minAllowed, policyMaxAllowed corev1.ResourceList
		if containerPolicy != nil {
			minAllowed = containerPolicy.MinAllowed
			policyMaxAllowed = containerPolicy.MaxAllowed
		}
		if len(minAllowed) == 0 && len(policyMaxAllowed) == 0 && len(globalMaxAllowed) == 0 {
			continue
		}
		prev := findPrevContainerRecommendation(prevRec, cr.ContainerName, i)
		var prevTarget, prevLower, prevUpper corev1.ResourceList
		if prev != nil {
			prevTarget = prev.Target
			prevLower = prev.LowerBound
			prevUpper = prev.UpperBound
		}
		newTarget := capResourceListCOW(cr.Target, prevTarget, minAllowed, policyMaxAllowed, globalMaxAllowed, humanizeMemory)
		newLower := capResourceListCOW(cr.LowerBound, prevLower, minAllowed, policyMaxAllowed, globalMaxAllowed, humanizeMemory)
		newUpper := capResourceListCOW(cr.UpperBound, prevUpper, minAllowed, policyMaxAllowed, globalMaxAllowed, humanizeMemory)
		if !clonedContainerSlice {
			// Avoid mutating prevRec when caller passed podRecommendation == prevRec.
			if resourceListMatchesCOW(cr.Target, newTarget, humanizeMemory, true) &&
				resourceListMatchesCOW(cr.LowerBound, newLower, humanizeMemory, false) &&
				resourceListMatchesCOW(cr.UpperBound, newUpper, humanizeMemory, false) {
				continue
			}
			copied := make([]vpa_types.RecommendedContainerResources, len(out.ContainerRecommendations))
			copy(copied, out.ContainerRecommendations)
			out = &vpa_types.RecommendedPodResources{ContainerRecommendations: copied}
			cr = &out.ContainerRecommendations[i]
			clonedContainerSlice = true
		}
		cr.Target = newTarget
		cr.LowerBound = newLower
		cr.UpperBound = newUpper
	}
	return out, nil
}

// ApplyVPAPolicyInPlace applies VPA policy capping copy-on-write without a previous recommendation.
func ApplyVPAPolicyInPlace(
	podRecommendation *vpa_types.RecommendedPodResources,
	policy *vpa_types.PodResourcePolicy,
	globalMaxAllowed corev1.ResourceList,
) (*vpa_types.RecommendedPodResources, error) {
	return ApplyVPAPolicyInPlaceWithPrev(podRecommendation, policy, globalMaxAllowed, nil, false)
}

// ReuseUnchangedRecommendation returns prevRec if newRec is equivalent to
// prevRec across all containers and resource lists, allowing callers to retain
// the previous object pointer and hit O(1) pointer fast paths in equality checks.
func ReuseUnchangedRecommendation(newRec, prevRec *vpa_types.RecommendedPodResources, humanizeMemory bool) *vpa_types.RecommendedPodResources {
	if newRec == prevRec || newRec == nil || prevRec == nil {
		return newRec
	}
	if len(newRec.ContainerRecommendations) != len(prevRec.ContainerRecommendations) {
		return newRec
	}
	if len(newRec.ContainerRecommendations) == 0 && (newRec.ContainerRecommendations == nil) != (prevRec.ContainerRecommendations == nil) {
		return newRec
	}
	for i := range newRec.ContainerRecommendations {
		a := &newRec.ContainerRecommendations[i]
		b := &prevRec.ContainerRecommendations[i]
		if a.ContainerName != b.ContainerName {
			return newRec
		}
		if !resourceListMatchesCOW(b.Target, a.Target, humanizeMemory, true) ||
			!resourceListMatchesCOW(b.LowerBound, a.LowerBound, humanizeMemory, false) ||
			!resourceListMatchesCOW(b.UpperBound, a.UpperBound, humanizeMemory, false) ||
			!resourceListMatchesCOW(b.UncappedTarget, a.UncappedTarget, humanizeMemory, false) {
			return newRec
		}
	}
	return prevRec
}

func getRecommendationForContainer(containerName string, resources []vpa_types.RecommendedContainerResources) *vpa_types.RecommendedContainerResources {
	for _, containerRec := range resources {
		if containerRec.ContainerName == containerName {
			return &containerRec
		}
	}
	return nil
}

// GetRecommendationForContainer returns recommendation for given container name
func GetRecommendationForContainer(containerName string, recommendation *vpa_types.RecommendedPodResources) *vpa_types.RecommendedContainerResources {
	if recommendation != nil {
		if recommendationForContainer := getRecommendationForContainer(containerName, recommendation.ContainerRecommendations); recommendationForContainer != nil {
			result := *recommendationForContainer
			return &result
		}
	}
	return nil
}

func getContainer(containerName string, pod *corev1.Pod) *corev1.Container {
	for i, container := range pod.Spec.Containers {
		if container.Name == containerName {
			return &pod.Spec.Containers[i]
		}
	}
	return nil
}

// applyContainerLimitRange updates recommendation if recommended resources are outside of limits defined in VPA resources policy
func applyContainerLimitRange(recommendation corev1.ResourceList,
	containerRequests corev1.ResourceList, containerLimits corev1.ResourceList,
	limitRange *corev1.LimitRangeItem) []string {
	annotations := make([]string, 0)
	if limitRange == nil {
		return annotations
	}
	maxAllowedRecommendation := getMaxAllowedRecommendation(recommendation, containerRequests, containerLimits, limitRange)
	minAllowedRecommendation := getMinAllowedRecommendation(recommendation, containerRequests, containerLimits, limitRange)
	for resourceName, recommended := range recommendation {
		cappedToMin, isCapped := maybeCapToMin(recommended, resourceName, minAllowedRecommendation)
		recommendation[resourceName] = cappedToMin
		if isCapped {
			annotations = append(annotations, toCappingAnnotation(resourceName, cappedProportionallyToMinLimit))
		}
		cappedToMax, isCapped := maybeCapToMax(cappedToMin, resourceName, maxAllowedRecommendation)
		recommendation[resourceName] = cappedToMax
		if isCapped {
			annotations = append(annotations, toCappingAnnotation(resourceName, cappedProportionallyToMaxLimit))
		}
	}
	return annotations
}

func getMaxAllowedRecommendation(recommendation corev1.ResourceList,
	containerRequests corev1.ResourceList, containerLimits corev1.ResourceList,
	podLimitRange *corev1.LimitRangeItem) corev1.ResourceList {
	if podLimitRange == nil {
		return corev1.ResourceList{}
	}
	return getBoundaryRecommendation(recommendation, containerRequests, containerLimits, podLimitRange.Max, podLimitRange.Default)
}

func getMinAllowedRecommendation(recommendation corev1.ResourceList,
	containerRequests corev1.ResourceList, containerLimits corev1.ResourceList,
	podLimitRange *corev1.LimitRangeItem) corev1.ResourceList {
	// Both limit and request must be higher than min set in the limit range:
	// https://github.com/kubernetes/kubernetes/blob/016e9d5c06089774c6286fd825302cbae661a446/plugin/pkg/admission/limitranger/admission.go#L303
	if podLimitRange == nil {
		return corev1.ResourceList{}
	}
	minForLimit := getBoundaryRecommendation(recommendation, containerRequests, containerLimits, podLimitRange.Min, podLimitRange.Default)
	minForRequest := podLimitRange.Min
	if minForRequest == nil {
		return minForLimit
	}
	result := minForLimit
	if minForRequest.Cpu() != nil && minForRequest.Cpu().Cmp(*minForLimit.Cpu()) > 0 {
		result[corev1.ResourceCPU] = *minForRequest.Cpu()
	}
	if minForRequest.Memory() != nil && minForRequest.Memory().Cmp(*minForLimit.Memory()) > 0 {
		result[corev1.ResourceMemory] = *minForRequest.Memory()
	}
	return result
}

func getBoundaryRecommendation(recommendation corev1.ResourceList,
	containerRequests corev1.ResourceList, containerLimits corev1.ResourceList,
	boundaryLimit, defaultLimit corev1.ResourceList) corev1.ResourceList {
	if boundaryLimit == nil {
		return corev1.ResourceList{}
	}
	boundaryCpu := GetBoundaryRequest(corev1.ResourceCPU, containerRequests.Cpu(), containerLimits.Cpu(), boundaryLimit.Cpu(), defaultLimit.Cpu())
	boundaryMem := GetBoundaryRequest(corev1.ResourceMemory, containerRequests.Memory(), containerLimits.Memory(), boundaryLimit.Memory(), defaultLimit.Memory())
	return corev1.ResourceList{
		corev1.ResourceCPU:    *boundaryCpu,
		corev1.ResourceMemory: *boundaryMem,
	}
}

type containerWithRecommendation struct {
	container      *corev1.Container
	recommendation *vpa_types.RecommendedContainerResources
}

func zipContainersWithRecommendations(resources []vpa_types.RecommendedContainerResources, pod *corev1.Pod) []containerWithRecommendation {
	result := make([]containerWithRecommendation, 0)
	for _, container := range pod.Spec.Containers {
		recommendation := getRecommendationForContainer(container.Name, resources)
		result = append(result, containerWithRecommendation{container: &container, recommendation: recommendation})
	}
	return result
}

func applyPodLimitRange(resources []vpa_types.RecommendedContainerResources,
	pod *corev1.Pod, limitRange corev1.LimitRangeItem, resourceName corev1.ResourceName,
	fieldGetter func(vpa_types.RecommendedContainerResources) *corev1.ResourceList) []vpa_types.RecommendedContainerResources {
	minLimit := limitRange.Min[resourceName]
	maxLimit := limitRange.Max[resourceName]
	defaultLimit := limitRange.Default[resourceName]

	containersWithRecommendations := zipContainersWithRecommendations(resources, pod)
	var sumLimit, sumRecommendation resource.Quantity
	for _, containerWithRecommendation := range containersWithRecommendations {
		container := containerWithRecommendation.container
		requests, limits := resourcehelpers.ContainerRequestsAndLimits(container.Name, pod)
		limit := limits[resourceName]
		request := requests[resourceName]
		var recommendation resource.Quantity
		if containerWithRecommendation.recommendation == nil {
			// No recommendation, don't change the container
			recommendation = request
		} else {
			recommendation = (*fieldGetter(*containerWithRecommendation.recommendation))[resourceName]
		}
		containerLimit, _ := getProportionalResourceLimit(resourceName, &limit, &request, &recommendation, &defaultLimit)
		if containerLimit != nil {
			sumLimit.Add(*containerLimit)
		}
		sumRecommendation.Add(recommendation)
	}

	if minLimit.Cmp(sumLimit) <= 0 && minLimit.Cmp(sumRecommendation) <= 0 && (maxLimit.IsZero() || maxLimit.Cmp(sumLimit) >= 0) {
		return resources
	}

	if minLimit.Cmp(sumRecommendation) > 0 && !sumLimit.IsZero() {
		for _, containerWithRecommendation := range containersWithRecommendations {
			if containerWithRecommendation.recommendation == nil {
				continue
			}
			request := (*fieldGetter(*containerWithRecommendation.recommendation))[resourceName]
			var cappedContainerRequest *resource.Quantity
			if resourceName == corev1.ResourceMemory {
				cappedContainerRequest, _ = scaleQuantityProportionallyMem(&request, &sumRecommendation, &minLimit, roundUpToFullUnit)
			} else {
				cappedContainerRequest, _ = scaleQuantityProportionallyCPU(&request, &sumRecommendation, &minLimit, roundUpToFullUnit)
			}
			(*fieldGetter(*containerWithRecommendation.recommendation))[resourceName] = *cappedContainerRequest
		}
		return resources
	}

	if sumLimit.IsZero() {
		return resources
	}

	var targetTotalLimit resource.Quantity
	if minLimit.Cmp(sumLimit) > 0 {
		targetTotalLimit = minLimit
	}
	if !maxLimit.IsZero() && maxLimit.Cmp(sumLimit) < 0 {
		targetTotalLimit = maxLimit
	}
	for _, containerWithRecommendation := range containersWithRecommendations {
		var limit resource.Quantity
		if containerWithRecommendation.recommendation == nil {
			// No recommendation, don't change the container
			_, limits := resourcehelpers.ContainerRequestsAndLimits(containerWithRecommendation.container.Name, pod)
			limit = limits[resourceName]
		} else {
			limit = (*fieldGetter(*containerWithRecommendation.recommendation))[resourceName]
		}

		var cappedContainerRequest *resource.Quantity
		if resourceName == corev1.ResourceMemory {
			cappedContainerRequest, _ = scaleQuantityProportionallyMem(&limit, &sumLimit, &targetTotalLimit, roundDownToFullUnit)
		} else {
			cappedContainerRequest, _ = scaleQuantityProportionallyCPU(&limit, &sumLimit, &targetTotalLimit, roundDownToFullUnit)
		}
		(*fieldGetter(*containerWithRecommendation.recommendation))[resourceName] = *cappedContainerRequest
	}
	return resources
}

func recommendationForContainerExists(containerName string, containerRecommendations []vpa_types.RecommendedContainerResources) bool {
	for _, recommendation := range containerRecommendations {
		if containerName == recommendation.ContainerName {
			return true
		}
	}
	return false
}

func insertRequestsForMissingRecommendations(containerRecommendations []vpa_types.RecommendedContainerResources, pod *corev1.Pod) []vpa_types.RecommendedContainerResources {
	result := make([]vpa_types.RecommendedContainerResources, 0)
	for _, r := range containerRecommendations {
		result = append(result, *r.DeepCopy())
	}
	for _, container := range pod.Spec.Containers {
		if recommendationForContainerExists(container.Name, containerRecommendations) {
			continue
		}
		requests, _ := resourcehelpers.ContainerRequestsAndLimits(container.Name, pod)
		if len(requests) == 0 {
			continue
		}
		result = append(result, vpa_types.RecommendedContainerResources{
			ContainerName: container.Name,
			Target:        requests,
		})
	}
	return result
}

func (c *cappingRecommendationProcessor) capProportionallyToPodLimitRange(
	containerRecommendations []vpa_types.RecommendedContainerResources, pod *corev1.Pod) ([]vpa_types.RecommendedContainerResources, error) {
	podLimitRange, err := c.limitsRangeCalculator.GetPodLimitRangeItem(pod.Namespace)
	if err != nil {
		return nil, fmt.Errorf("error obtaining limit range: %s", err)
	}
	if podLimitRange == nil {
		return containerRecommendations, nil
	}
	getTarget := func(rl vpa_types.RecommendedContainerResources) *corev1.ResourceList { return &rl.Target }
	getUpper := func(rl vpa_types.RecommendedContainerResources) *corev1.ResourceList { return &rl.UpperBound }
	getLower := func(rl vpa_types.RecommendedContainerResources) *corev1.ResourceList { return &rl.LowerBound }

	containerRecommendations = insertRequestsForMissingRecommendations(containerRecommendations, pod)
	containerRecommendations = applyPodLimitRange(containerRecommendations, pod, *podLimitRange, corev1.ResourceCPU, getUpper)
	containerRecommendations = applyPodLimitRange(containerRecommendations, pod, *podLimitRange, corev1.ResourceMemory, getUpper)

	containerRecommendations = applyPodLimitRange(containerRecommendations, pod, *podLimitRange, corev1.ResourceCPU, getTarget)
	containerRecommendations = applyPodLimitRange(containerRecommendations, pod, *podLimitRange, corev1.ResourceMemory, getTarget)

	containerRecommendations = applyPodLimitRange(containerRecommendations, pod, *podLimitRange, corev1.ResourceCPU, getLower)
	containerRecommendations = applyPodLimitRange(containerRecommendations, pod, *podLimitRange, corev1.ResourceMemory, getLower)
	return containerRecommendations, nil
}
