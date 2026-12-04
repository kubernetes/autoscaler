/*
Copyright 2022 The Kubernetes Authors.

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
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"

	vpa_types "k8s.io/autoscaler/vertical-pod-autoscaler/pkg/apis/autoscaling.k8s.io/v1"
	vpa_api_util "k8s.io/autoscaler/vertical-pod-autoscaler/pkg/utils/vpa"
)

// IntegerCPUPostProcessor ensures that the recommendation delivers an integer value for CPU
// This is need for users who want to use CPU Management with static policy: https://kubernetes.io/docs/tasks/administer-cluster/cpu-management-policies/#static-policy
type IntegerCPUPostProcessor struct{}

const (
	// The user interface for that post processor is an annotation on the VPA object with the following format:
	// vpa-post-processor.kubernetes.io/{containerName}_integerCPU=true
	vpaPostProcessorPrefix           = "vpa-post-processor.kubernetes.io/"
	vpaPostProcessorIntegerCPUSuffix = "_integerCPU"
	vpaPostProcessorIntegerCPUValue  = "true"
)

var (
	_ RecommendationPostProcessor = &IntegerCPUPostProcessor{}
	_ inPlacePostProcessor        = &IntegerCPUPostProcessor{}
)

func hasIntegerCPUAnnotation(vpa *vpa_types.VerticalPodAutoscaler) bool {
	if vpa == nil || len(vpa.Annotations) == 0 {
		return false
	}
	for key, value := range vpa.Annotations {
		if value == vpaPostProcessorIntegerCPUValue && extractContainerName(key, vpaPostProcessorPrefix, vpaPostProcessorIntegerCPUSuffix) != "" {
			return true
		}
	}
	return false
}

// Process apply the capping post-processing to the recommendation.
// For this post processor the CPU value is rounded up to an integer
func (*IntegerCPUPostProcessor) Process(vpa *vpa_types.VerticalPodAutoscaler, recommendation *vpa_types.RecommendedPodResources) *vpa_types.RecommendedPodResources {
	amendedRecommendation := recommendation.DeepCopy()
	if amendedRecommendation == nil || !hasIntegerCPUAnnotation(vpa) {
		return amendedRecommendation
	}

	for key, value := range vpa.Annotations {
		if value != vpaPostProcessorIntegerCPUValue {
			continue
		}
		containerName := extractContainerName(key, vpaPostProcessorPrefix, vpaPostProcessorIntegerCPUSuffix)
		if containerName == "" {
			continue
		}

		for _, r := range amendedRecommendation.ContainerRecommendations {
			if r.ContainerName != containerName {
				continue
			}
			setIntegerCPURecommendation(r.Target)
			setIntegerCPURecommendation(r.LowerBound)
			setIntegerCPURecommendation(r.UpperBound)
			setIntegerCPURecommendation(r.UncappedTarget)
		}
	}
	return amendedRecommendation
}

func (*IntegerCPUPostProcessor) processOwned(
	vpa *vpa_types.VerticalPodAutoscaler,
	recommendation *vpa_types.RecommendedPodResources,
	prevRec *vpa_types.RecommendedPodResources,
	humanizeMemory bool,
) *vpa_types.RecommendedPodResources {
	if recommendation == nil || !hasIntegerCPUAnnotation(vpa) {
		return recommendation
	}

	out := recommendation
	clonedSlice := out != prevRec
	for key, value := range vpa.Annotations {
		if value != vpaPostProcessorIntegerCPUValue {
			continue
		}
		containerName := extractContainerName(key, vpaPostProcessorPrefix, vpaPostProcessorIntegerCPUSuffix)
		if containerName == "" {
			continue
		}

		for i := range out.ContainerRecommendations {
			if out.ContainerRecommendations[i].ContainerName != containerName {
				continue
			}
			var prevTarget, prevLower, prevUpper, prevUncapped corev1.ResourceList
			if prevRec != nil {
				for j := range prevRec.ContainerRecommendations {
					if prevRec.ContainerRecommendations[j].ContainerName == containerName {
						prevTarget = prevRec.ContainerRecommendations[j].Target
						prevLower = prevRec.ContainerRecommendations[j].LowerBound
						prevUpper = prevRec.ContainerRecommendations[j].UpperBound
						prevUncapped = prevRec.ContainerRecommendations[j].UncappedTarget
						break
					}
				}
			}
			r := &out.ContainerRecommendations[i]
			newTarget, tChanged := roundUpIntegerCPUCOW(r.Target, prevTarget, humanizeMemory)
			newLower, lChanged := roundUpIntegerCPUCOW(r.LowerBound, prevLower, humanizeMemory)
			newUpper, uChanged := roundUpIntegerCPUCOW(r.UpperBound, prevUpper, humanizeMemory)
			newUncapped, unChanged := roundUpIntegerCPUCOW(r.UncappedTarget, prevUncapped, humanizeMemory)
			if !tChanged && !lChanged && !uChanged && !unChanged {
				continue
			}
			if !clonedSlice {
				copied := make([]vpa_types.RecommendedContainerResources, len(out.ContainerRecommendations))
				copy(copied, out.ContainerRecommendations)
				out = &vpa_types.RecommendedPodResources{ContainerRecommendations: copied}
				r = &out.ContainerRecommendations[i]
				clonedSlice = true
			}
			r.Target = newTarget
			r.LowerBound = newLower
			r.UpperBound = newUpper
			r.UncappedTarget = newUncapped
		}
	}
	return out
}

func roundUpIntegerCPUCOW(list, prevList corev1.ResourceList, humanizeMemory bool) (corev1.ResourceList, bool) {
	cpu, ok := list[corev1.ResourceCPU]
	if !ok {
		return list, false
	}
	rounded := cpu
	rounded.RoundUp(resource.Scale(0))
	if rounded == cpu {
		return list, false
	}
	if len(prevList) == len(list) {
		matchesPrev := true
		for k, v := range list {
			want := v
			if k == corev1.ResourceCPU {
				want = rounded
			}
			prevV, exists := prevList[k]
			if !exists {
				matchesPrev = false
				break
			}
			exactString := k == corev1.ResourceCPU || (humanizeMemory && k == corev1.ResourceMemory)
			if prevV != want && (prevV.Cmp(want) != 0 || (exactString && prevV.String() != want.String())) {
				matchesPrev = false
				break
			}
		}
		if matchesPrev {
			return prevList, true
		}
	}
	if len(list) <= 2 {
		mem, hasMem := list[corev1.ResourceMemory]
		if len(list) == 1 || (len(list) == 2 && hasMem) {
			return vpa_api_util.InternResourceListFromQuantities(true, rounded, hasMem, mem), true
		}
	}
	out := make(corev1.ResourceList, len(list))
	for k, v := range list {
		if k == corev1.ResourceCPU {
			out[k] = rounded
		} else {
			out[k] = v
		}
	}
	return out, true
}

func setIntegerCPURecommendation(recommendation corev1.ResourceList) {
	if recommended, ok := recommendation[corev1.ResourceCPU]; ok {
		recommended.RoundUp(resource.Scale(0))
		recommendation[corev1.ResourceCPU] = recommended
	}
}

// extractContainerName return the container name for the feature based on annotation key
// if the returned value is empty that means that the key does not match
func extractContainerName(key, prefix, suffix string) string {
	if !strings.HasPrefix(key, prefix) {
		return ""
	}
	if !strings.HasSuffix(key, suffix) {
		return ""
	}

	return key[len(prefix) : len(key)-len(suffix)]
}
