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
		return requests, limits
	}

	if klog.V(6).Enabled() {
		klog.V(6).InfoS("Container resources not found in containerStatus for container. Falling back to resources defined in the pod spec. This is expected for clusters with in-place pod updates feature disabled.", "container", containerName, "containerStatus", cs)
	}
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

	if klog.V(6).Enabled() {
		klog.V(6).InfoS("initContainer resources not found in initContainerStatus for initContainer. Falling back to resources defined in the pod spec. This is expected for clusters with in-place pod updates feature disabled.", "initContainer", initContainerName, "initContainerStatus", cs)
	}
	initContainer := findInitContainer(initContainerName, pod)
	if initContainer != nil {
		metrics_resources.RecordGetResourcesCount(metrics_resources.PodSpecInitContainer)
		requests = initContainer.Resources.Requests.DeepCopy()
		limits = initContainer.Resources.Limits.DeepCopy()
		return requests, limits
	}

	return requests, limits
}

// ContainerCPUAndMemoryRequests extracts CPU (millicores) and memory (bytes)
// requests for a known container spec pointer without deep-copying ResourceList
// maps. If counts is non-nil, the resource source increment is batched into it;
// otherwise it is recorded directly.
func ContainerCPUAndMemoryRequests(pod *corev1.Pod, container *corev1.Container, containerIdx int, isInit bool, counts *metrics_resources.SourceCounts) (cpuMillicores int64, memoryBytes int64) {
	if pod == nil || container == nil {
		return 0, 0
	}
	var requests corev1.ResourceList
	if isInit {
		cs := initContainerStatusAt(container.Name, containerIdx, pod)
		if cs != nil && cs.Resources != nil {
			if counts != nil {
				counts.Record(metrics_resources.InitContainerStatus)
			} else {
				metrics_resources.RecordGetResourcesCount(metrics_resources.InitContainerStatus)
			}
			requests = cs.Resources.Requests
		} else {
			if klog.V(6).Enabled() {
				klog.V(6).InfoS("initContainer resources not found in initContainerStatus for initContainer. Falling back to resources defined in the pod spec. This is expected for clusters with in-place pod updates feature disabled.", "initContainer", container.Name, "initContainerStatus", cs)
			}
			if counts != nil {
				counts.Record(metrics_resources.PodSpecInitContainer)
			} else {
				metrics_resources.RecordGetResourcesCount(metrics_resources.PodSpecInitContainer)
			}
			requests = container.Resources.Requests
		}
	} else {
		cs := containerStatusAt(container.Name, containerIdx, pod)
		if cs != nil && cs.Resources != nil {
			if counts != nil {
				counts.Record(metrics_resources.ContainerStatus)
			} else {
				metrics_resources.RecordGetResourcesCount(metrics_resources.ContainerStatus)
			}
			requests = cs.Resources.Requests
		} else {
			if klog.V(6).Enabled() {
				klog.V(6).InfoS("Container resources not found in containerStatus for container. Falling back to resources defined in the pod spec. This is expected for clusters with in-place pod updates feature disabled.", "container", container.Name, "containerStatus", cs)
			}
			if counts != nil {
				counts.Record(metrics_resources.PodSpecContainer)
			} else {
				metrics_resources.RecordGetResourcesCount(metrics_resources.PodSpecContainer)
			}
			requests = container.Resources.Requests
		}
	}
	if len(requests) > 0 {
		if cpuQty, ok := requests[corev1.ResourceCPU]; ok {
			cpuMillicores = cpuQty.MilliValue()
		}
		if memQty, ok := requests[corev1.ResourceMemory]; ok {
			memoryBytes = memQty.Value()
		}
	}
	return cpuMillicores, memoryBytes
}

// RecordInitContainerResourceSource records the resource source metric for an
// init container without allocating or parsing resource quantities.
func RecordInitContainerResourceSource(pod *corev1.Pod, initContainer *corev1.Container, containerIdx int, counts *metrics_resources.SourceCounts) {
	if pod == nil || initContainer == nil {
		return
	}
	cs := initContainerStatusAt(initContainer.Name, containerIdx, pod)
	if cs != nil && cs.Resources != nil {
		if counts != nil {
			counts.Record(metrics_resources.InitContainerStatus)
		} else {
			metrics_resources.RecordGetResourcesCount(metrics_resources.InitContainerStatus)
		}
		return
	}
	if klog.V(6).Enabled() {
		klog.V(6).InfoS("initContainer resources not found in initContainerStatus for initContainer. Falling back to resources defined in the pod spec. This is expected for clusters with in-place pod updates feature disabled.", "initContainer", initContainer.Name, "initContainerStatus", cs)
	}
	if counts != nil {
		counts.Record(metrics_resources.PodSpecInitContainer)
	} else {
		metrics_resources.RecordGetResourcesCount(metrics_resources.PodSpecInitContainer)
	}
}

func findContainer(containerName string, pod *corev1.Pod) *corev1.Container {
	for i := range pod.Spec.Containers {
		if pod.Spec.Containers[i].Name == containerName {
			return &pod.Spec.Containers[i]
		}
	}
	return nil
}

func findInitContainer(initContainerName string, pod *corev1.Pod) *corev1.Container {
	for i := range pod.Spec.InitContainers {
		if pod.Spec.InitContainers[i].Name == initContainerName {
			return &pod.Spec.InitContainers[i]
		}
	}
	return nil
}

func containerStatusAt(containerName string, idx int, pod *corev1.Pod) *corev1.ContainerStatus {
	statuses := pod.Status.ContainerStatuses
	if idx >= 0 && idx < len(statuses) && statuses[idx].Name == containerName {
		return &statuses[idx]
	}
	for i := range statuses {
		if statuses[i].Name == containerName {
			return &statuses[i]
		}
	}
	return nil
}

func initContainerStatusAt(initContainerName string, idx int, pod *corev1.Pod) *corev1.ContainerStatus {
	statuses := pod.Status.InitContainerStatuses
	if idx >= 0 && idx < len(statuses) && statuses[idx].Name == initContainerName {
		return &statuses[idx]
	}
	for i := range statuses {
		if statuses[i].Name == initContainerName {
			return &statuses[i]
		}
	}
	return nil
}

func containerStatusFor(containerName string, pod *corev1.Pod) *corev1.ContainerStatus {
	for i := range pod.Status.ContainerStatuses {
		if pod.Status.ContainerStatuses[i].Name == containerName {
			return &pod.Status.ContainerStatuses[i]
		}
	}
	return nil
}

func initContainerStatusFor(initContainerName string, pod *corev1.Pod) *corev1.ContainerStatus {
	for i := range pod.Status.InitContainerStatuses {
		if pod.Status.InitContainerStatuses[i].Name == initContainerName {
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
