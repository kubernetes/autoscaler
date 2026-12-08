/*
Copyright 2025 The Kubernetes Authors.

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

package resourcehelpers

import (
	corev1 "k8s.io/api/core/v1"
	"k8s.io/klog/v2"

	vpa_types "k8s.io/autoscaler/vertical-pod-autoscaler/pkg/apis/autoscaling.k8s.io/v1"
	metrics_resources "k8s.io/autoscaler/vertical-pod-autoscaler/pkg/utils/metrics/resources"
)

// ContainerRequestsAndLimits returns a copy of the actual resource requests and
// limits of a given container:
//
//   - If in-place pod updates feature [1] is enabled, the actual resource requests
//     are stored in the container status field.
//   - Otherwise, fallback to the resource requests defined in the pod spec.
//
// [1] https://github.com/kubernetes/enhancements/tree/master/keps/sig-node/1287-in-place-update-pod-resources
func ContainerRequestsAndLimits(containerName string, pod *corev1.Pod) (requests corev1.ResourceList, limits corev1.ResourceList) {
	cs := containerStatusFor(containerName, pod)
	if cs != nil && cs.Resources != nil {
		metrics_resources.RecordGetResourcesCount(metrics_resources.ContainerStatus)
		requests = cs.Resources.Requests.DeepCopy()
		limits = cs.Resources.Limits.DeepCopy()
		// VPA recommends the request in the spec, but the status has the CPU
		// request from the spec plus the container specific extra CPU.
		// Subtract it, or the updater sees a container that is larger than
		// recommended and keeps updating it. The kubelet adds nothing to the
		// memory request.
		extra := containerSpecificExtraCPUInStatus(cs, pod)
		if cpu, hasCPU := requests[corev1.ResourceCPU]; hasCPU && !extra.IsZero() {
			cpu.Sub(*extra)
			requests[corev1.ResourceCPU] = cpu
		}
		return requests, limits
	}

	klog.V(6).InfoS("Container resources not found in containerStatus for container. Falling back to resources defined in the pod spec. This is expected for clusters with in-place pod updates feature disabled.", "container", containerName, "containerStatus", cs)
	container := findContainer(containerName, pod)
	if container != nil {
		metrics_resources.RecordGetResourcesCount(metrics_resources.PodSpecContainer)
		requests = container.Resources.Requests.DeepCopy()
		limits = container.Resources.Limits.DeepCopy()
		return requests, limits
	}

	return requests, limits
}

// InitContainerRequestsAndLimits returns a copy of the actual resource requests
// and limits of a given initContainer:
//
//   - If in-place pod updates feature [1] is enabled, the actual resource requests
//     are stored in the initContainer status field.
//   - Otherwise, fallback to the resource requests defined in the pod spec.
//
// [1] https://github.com/kubernetes/enhancements/tree/master/keps/sig-node/1287-in-place-update-pod-resources
func InitContainerRequestsAndLimits(initContainerName string, pod *corev1.Pod) (requests corev1.ResourceList, limits corev1.ResourceList) {
	cs := initContainerStatusFor(initContainerName, pod)
	if cs != nil && cs.Resources != nil {
		metrics_resources.RecordGetResourcesCount(metrics_resources.InitContainerStatus)
		requests = cs.Resources.Requests.DeepCopy()
		limits = cs.Resources.Limits.DeepCopy()
		return requests, limits
	}

	klog.V(6).InfoS("initContainer resources not found in initContainerStatus for initContainer. Falling back to resources defined in the pod spec. This is expected for clusters with in-place pod updates feature disabled.", "initContainer", initContainerName, "initContainerStatus", cs)
	initContainer := findInitContainer(initContainerName, pod)
	if initContainer != nil {
		metrics_resources.RecordGetResourcesCount(metrics_resources.PodSpecInitContainer)
		requests = initContainer.Resources.Requests.DeepCopy()
		limits = initContainer.Resources.Limits.DeepCopy()
		return requests, limits
	}

	return requests, limits
}

func findContainer(containerName string, pod *corev1.Pod) *corev1.Container {
	for i, container := range pod.Spec.Containers {
		if container.Name == containerName {
			return &pod.Spec.Containers[i]
		}
	}
	return nil
}

func findInitContainer(initContainerName string, pod *corev1.Pod) *corev1.Container {
	for i, initContainer := range pod.Spec.InitContainers {
		if initContainer.Name == initContainerName {
			return &pod.Spec.InitContainers[i]
		}
	}
	return nil
}

func containerStatusFor(containerName string, pod *corev1.Pod) *corev1.ContainerStatus {
	for i, containerStatus := range pod.Status.ContainerStatuses {
		if containerStatus.Name == containerName {
			return &pod.Status.ContainerStatuses[i]
		}
	}
	return nil
}

func initContainerStatusFor(initContainerName string, pod *corev1.Pod) *corev1.ContainerStatus {
	for i, initContainerStatus := range pod.Status.InitContainerStatuses {
		if initContainerStatus.Name == initContainerName {
			return &pod.Status.InitContainerStatuses[i]
		}
	}
	return nil
}

// RecommendationHasLowerResource returns true if recommendation b has at least one
// resource target lower than a for any matching container. This is used for infeasible
// retry logic: we don't know which resource causes infeasibility, so any reduction
// is worth retrying.
func RecommendationHasLowerResource(a, b *vpa_types.RecommendedPodResources) bool {
	if a == nil || b == nil {
		return false
	}
	for _, aRec := range a.ContainerRecommendations {
		for _, bRec := range b.ContainerRecommendations {
			if aRec.ContainerName == bRec.ContainerName {
				if HasLowerResource(aRec.Target, bRec.Target) {
					return true
				}
			}
		}
	}
	return false
}

// HasLowerResource returns true if any resource in b is lower than the
// corresponding resource in a.
func HasLowerResource(a, b corev1.ResourceList) bool {
	for key, aVal := range a {
		if bVal, exists := b[key]; exists && bVal.Cmp(aVal) < 0 {
			return true
		}
	}
	return false
}
