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

package spec

import (
	"sync"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/labels"
	listersv1 "k8s.io/client-go/listers/core/v1"

	"k8s.io/autoscaler/vertical-pod-autoscaler/pkg/recommender/model"
	metrics_resources "k8s.io/autoscaler/vertical-pod-autoscaler/pkg/utils/metrics/resources"
	resourcehelpers "k8s.io/autoscaler/vertical-pod-autoscaler/pkg/utils/resources"
)

const maxInternedResourceEntries = 2048

type resourcePairKey struct {
	cpu model.ResourceAmount
	mem model.ResourceAmount
}

// BasicPodSpec contains basic information defining a pod and its containers.
type BasicPodSpec struct {
	// ID identifies a pod within a cluster.
	ID model.PodID
	// Labels of the pod. It is used to match pods with certain VPA opjects.
	PodLabels map[string]string
	// List of containers within this pod.
	Containers []BasicContainerSpec
	// List of init containers within this pod.
	InitContainers []BasicContainerSpec
	// PodPhase describing current life cycle phase of the Pod.
	Phase corev1.PodPhase
}

// BasicContainerSpec contains basic information defining a container.
type BasicContainerSpec struct {
	// ID identifies the container within a cluster.
	ID model.ContainerID
	// Name of the image running within the container.
	Image string
	// Currently requested resources for this container.
	Request model.Resources
}

// SpecClient provides information about pods and containers Specification
type SpecClient interface {
	// Returns BasicPodSpec for each pod in the cluster
	GetPodSpecs() ([]*BasicPodSpec, error)
}

// PodSpecStreamer is an optional interface implemented by SpecClient so
// LoadPods can stream raw *corev1.Pod objects directly into clusterState
// without allocating intermediate BasicPodSpec/BasicContainerSpec structs.
type PodSpecStreamer interface {
	ListPods() ([]*corev1.Pod, error)
	ExtractContainerResources(pod *corev1.Pod, container *corev1.Container, containerIdx int, isInit bool, counts *metrics_resources.SourceCounts) model.Resources
}

type specClient struct {
	podLister         listersv1.PodLister
	internMu          sync.RWMutex
	internedResources map[resourcePairKey]model.Resources
}

// NewSpecClient creates new client which can be used to get basic information about pods specification
// It requires PodLister which is a data source for this client.
func NewSpecClient(podLister listersv1.PodLister) SpecClient {
	return &specClient{
		podLister:         podLister,
		internedResources: make(map[resourcePairKey]model.Resources, 64),
	}
}

func (client *specClient) ListPods() ([]*corev1.Pod, error) {
	return client.podLister.List(labels.Everything())
}

func (client *specClient) internResources(cpuMillicores, memoryBytes int64) model.Resources {
	key := resourcePairKey{
		cpu: model.ResourceAmount(cpuMillicores),
		mem: model.ResourceAmount(memoryBytes),
	}
	client.internMu.RLock()
	if res, ok := client.internedResources[key]; ok {
		client.internMu.RUnlock()
		return res
	}
	client.internMu.RUnlock()

	res := model.Resources{
		model.ResourceCPU:    key.cpu,
		model.ResourceMemory: key.mem,
	}
	client.internMu.Lock()
	if existing, ok := client.internedResources[key]; ok {
		client.internMu.Unlock()
		return existing
	}
	if client.internedResources == nil {
		client.internedResources = make(map[resourcePairKey]model.Resources, 64)
	} else if len(client.internedResources) >= maxInternedResourceEntries {
		clear(client.internedResources)
	}
	client.internedResources[key] = res
	client.internMu.Unlock()
	return res
}

func (client *specClient) ExtractContainerResources(pod *corev1.Pod, container *corev1.Container, containerIdx int, isInit bool, counts *metrics_resources.SourceCounts) model.Resources {
	cpuMillicores, memoryBytes := resourcehelpers.ContainerCPUAndMemoryRequests(pod, container, containerIdx, isInit, counts)
	return client.internResources(cpuMillicores, memoryBytes)
}

func (client *specClient) GetPodSpecs() ([]*BasicPodSpec, error) {
	pods, err := client.podLister.List(labels.Everything())
	if err != nil {
		return nil, err
	}
	if len(pods) == 0 {
		return nil, nil
	}

	totalContainers := 0
	totalInitContainers := 0
	for _, pod := range pods {
		totalContainers += len(pod.Spec.Containers)
		totalInitContainers += len(pod.Spec.InitContainers)
	}

	podSpecs := make([]*BasicPodSpec, len(pods))
	podSpecSlab := make([]BasicPodSpec, len(pods))
	var containerSlab []BasicContainerSpec
	if totalContainers > 0 {
		containerSlab = make([]BasicContainerSpec, totalContainers)
	}
	var initContainerSlab []BasicContainerSpec
	if totalInitContainers > 0 {
		initContainerSlab = make([]BasicContainerSpec, totalInitContainers)
	}

	var counts metrics_resources.SourceCounts
	cOffset := 0
	icOffset := 0
	for i, pod := range pods {
		pID := podID(pod)
		var containerSpecs []BasicContainerSpec
		if n := len(pod.Spec.Containers); n > 0 {
			containerSpecs = containerSlab[cOffset : cOffset+n : cOffset+n]
			cOffset += n
			for j := range pod.Spec.Containers {
				c := &pod.Spec.Containers[j]
				containerSpecs[j] = BasicContainerSpec{
					ID: model.ContainerID{
						PodID:         pID,
						ContainerName: c.Name,
					},
					Image:   c.Image,
					Request: client.ExtractContainerResources(pod, c, j, false, &counts),
				}
			}
		}

		var initContainerSpecs []BasicContainerSpec
		if n := len(pod.Spec.InitContainers); n > 0 {
			initContainerSpecs = initContainerSlab[icOffset : icOffset+n : icOffset+n]
			icOffset += n
			for j := range pod.Spec.InitContainers {
				c := &pod.Spec.InitContainers[j]
				initContainerSpecs[j] = BasicContainerSpec{
					ID: model.ContainerID{
						PodID:         pID,
						ContainerName: c.Name,
					},
					Image:   c.Image,
					Request: client.ExtractContainerResources(pod, c, j, true, &counts),
				}
			}
		}

		podSpecSlab[i] = BasicPodSpec{
			ID:             pID,
			PodLabels:      pod.Labels,
			Containers:     containerSpecs,
			InitContainers: initContainerSpecs,
			Phase:          pod.Status.Phase,
		}
		podSpecs[i] = &podSpecSlab[i]
	}
	counts.Flush()
	return podSpecs, nil
}

func podID(pod *corev1.Pod) model.PodID {
	return model.PodID{
		PodName:   pod.Name,
		Namespace: pod.Namespace,
	}
}
