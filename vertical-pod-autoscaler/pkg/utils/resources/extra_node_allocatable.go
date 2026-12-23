/*
Copyright The Kubernetes Authors.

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
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/utils/ptr"
)

// ContainerExtraNodeAllocatableResources returns the CPU and memory that the
// container has on top of its spec according to
// pod.status.extraNodeAllocatableResources [1], or nil if it has no entry.
//
// In the entry of a container:
//   - requests are the extra DRA resources that only this container can use.
//   - limits are all the extra DRA resources it can use, some of which may be
//     shared with other containers.
//   - limits - requests are the shared resources. They are divided
//     proportionally among the containers that share them, similar to how the
//     kubelet does it for the OOM score. Non-restartable init containers are
//     not counted among those containers.
//
// [1] https://github.com/kubernetes/enhancements/tree/master/keps/sig-scheduling/5517-dra-node-allocatable-resources
func ContainerExtraNodeAllocatableResources(containerName string, pod *corev1.Pod) corev1.ResourceList {
	entry := extraNodeAllocatableResourcesFor(containerName, pod)
	if entry == nil {
		return nil
	}
	result := corev1.ResourceList{}
	for _, resourceName := range []corev1.ResourceName{corev1.ResourceCPU, corev1.ResourceMemory} {
		milli := func(list corev1.ResourceList) int64 {
			return list.Name(resourceName, resource.DecimalSI).MilliValue()
		}
		// podShared is what the pod is charged for the shared resources,
		// totalShared the sum of what its containers can use of them.
		var podShared, totalShared int64
		for _, other := range pod.Status.ExtraNodeAllocatableResources {
			if other.ContainerName == "" {
				podShared += milli(other.Requests)
			} else if !isNonRestartableInitContainer(other.ContainerName, pod) {
				podShared -= milli(other.Requests)
				totalShared += max(milli(other.Limits)-milli(other.Requests), 0)
			}
		}
		exclusive := milli(entry.Requests)
		// The API server rejects requests above the limits; max is defensive.
		shared := max(milli(entry.Limits)-exclusive, 0)
		if totalShared > podShared {
			shared = int64(float64(shared) * float64(podShared) / float64(totalShared))
		}
		if amount := exclusive + shared; amount > 0 {
			result[resourceName] = *resource.NewMilliQuantity(amount, resource.DecimalSI)
		}
	}
	return result
}

// containerSpecificExtraCPUInStatus returns the extra CPU that the kubelet has
// added to the CPU request in the status of a container. It is the CPU request
// of the container's entry in pod.status.extraNodeAllocatableResources, which
// is set for devices with per-container overhead. It is zero for a container
// that is not running, because the kubelet then reports the request from the
// spec.
func containerSpecificExtraCPUInStatus(cs *corev1.ContainerStatus, pod *corev1.Pod) *resource.Quantity {
	entry := extraNodeAllocatableResourcesFor(cs.Name, pod)
	if entry == nil || cs.State.Running == nil {
		return &resource.Quantity{}
	}
	return entry.Requests.Cpu()
}

func extraNodeAllocatableResourcesFor(containerName string, pod *corev1.Pod) *corev1.ExtraNodeAllocatableResource {
	for i, extraResources := range pod.Status.ExtraNodeAllocatableResources {
		if extraResources.ContainerName == containerName {
			return &pod.Status.ExtraNodeAllocatableResources[i]
		}
	}
	return nil
}

func isNonRestartableInitContainer(containerName string, pod *corev1.Pod) bool {
	initContainer := findInitContainer(containerName, pod)
	return initContainer != nil && ptr.Deref(initContainer.RestartPolicy, "") != corev1.ContainerRestartPolicyAlways
}
