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

// Package resources contains metrics for the VPA resource helper functions.
package resources

import (
	"sync"

	"github.com/prometheus/client_golang/prometheus"

	"k8s.io/autoscaler/vertical-pod-autoscaler/pkg/utils/metrics"
)

const (
	metricsNamespace = metrics.TopMetricsNamespace + "resources"
)

type resourcesSource string

const (
	// ContainerStatus indicates that resources were fetched from the
	// containerStatuses pod field.
	ContainerStatus resourcesSource = "Pod.Status.ContainerStatuses"
	// InitContainerStatus indicates that resources were fetched from the
	// initContainerStatuses pod field.
	InitContainerStatus resourcesSource = "Pod.Status.InitContainerStatuses"
	// PodSpecContainer indicates that resources were fetched from the
	// containers field in the pod spec.
	PodSpecContainer resourcesSource = "Pod.Spec.Containers"
	// PodSpecInitContainer indicates that resources were fetched from the
	// initContainers field in the pod spec.
	PodSpecInitContainer resourcesSource = "Pod.Spec.InitContainers"
)

const (
	sourceContainerStatus = iota
	sourceInitContainerStatus
	sourcePodSpecContainer
	sourcePodSpecInitContainer
	numResourceSources
)

// SourceCounts batches per-source resource lookup counts so callers can update
// Prometheus counters once per batch instead of hashing labels per container.
type SourceCounts [numResourceSources]uint32

// Record increments the batch counter for the given resource source.
func (c *SourceCounts) Record(source resourcesSource) {
	switch source {
	case ContainerStatus:
		c[sourceContainerStatus]++
	case InitContainerStatus:
		c[sourceInitContainerStatus]++
	case PodSpecContainer:
		c[sourcePodSpecContainer]++
	case PodSpecInitContainer:
		c[sourcePodSpecInitContainer]++
	default:
	}
}

// Add merges another SourceCounts batch into c.
func (c *SourceCounts) Add(other SourceCounts) {
	for i := range c {
		c[i] += other[i]
	}
}

// Flush adds all non-zero batched counts into the Prometheus counters.
func (c SourceCounts) Flush() {
	if c[sourceContainerStatus] > 0 {
		RecordGetResourcesCountN(ContainerStatus, int(c[sourceContainerStatus]))
	}
	if c[sourceInitContainerStatus] > 0 {
		RecordGetResourcesCountN(InitContainerStatus, int(c[sourceInitContainerStatus]))
	}
	if c[sourcePodSpecContainer] > 0 {
		RecordGetResourcesCountN(PodSpecContainer, int(c[sourcePodSpecContainer]))
	}
	if c[sourcePodSpecInitContainer] > 0 {
		RecordGetResourcesCountN(PodSpecInitContainer, int(c[sourcePodSpecInitContainer]))
	}
}

var (
	getResourcesCount = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Namespace: metricsNamespace,
			Name:      "get_resources_count",
			Help:      "Count of calls to get the resources of a pod or container.",
		}, []string{"source"},
	)

	containerStatusCounterOnce      sync.Once
	containerStatusCounter          prometheus.Counter
	initContainerStatusCounterOnce  sync.Once
	initContainerStatusCounter      prometheus.Counter
	podSpecContainerCounterOnce     sync.Once
	podSpecContainerCounter         prometheus.Counter
	podSpecInitContainerCounterOnce sync.Once
	podSpecInitContainerCounter     prometheus.Counter
)

func counterFor(source resourcesSource) prometheus.Counter {
	switch source {
	case ContainerStatus:
		containerStatusCounterOnce.Do(func() {
			containerStatusCounter = getResourcesCount.WithLabelValues(string(ContainerStatus))
		})
		return containerStatusCounter
	case InitContainerStatus:
		initContainerStatusCounterOnce.Do(func() {
			initContainerStatusCounter = getResourcesCount.WithLabelValues(string(InitContainerStatus))
		})
		return initContainerStatusCounter
	case PodSpecContainer:
		podSpecContainerCounterOnce.Do(func() {
			podSpecContainerCounter = getResourcesCount.WithLabelValues(string(PodSpecContainer))
		})
		return podSpecContainerCounter
	case PodSpecInitContainer:
		podSpecInitContainerCounterOnce.Do(func() {
			podSpecInitContainerCounter = getResourcesCount.WithLabelValues(string(PodSpecInitContainer))
		})
		return podSpecInitContainerCounter
	default:
		return getResourcesCount.WithLabelValues(string(source))
	}
}

// Register initializes all metrics for VPA resources
func Register() {
	prometheus.MustRegister(getResourcesCount)
}

// RecordGetResourcesCount records how many times VPA requested the resources (
// CPU/memory requests and limits) of a pod or container by the data source.
func RecordGetResourcesCount(source resourcesSource) {
	counterFor(source).Inc()
}

// RecordGetResourcesCountN adds n to the resource request counter for source.
func RecordGetResourcesCountN(source resourcesSource, n int) {
	if n <= 0 {
		return
	}
	counterFor(source).Add(float64(n))
}
