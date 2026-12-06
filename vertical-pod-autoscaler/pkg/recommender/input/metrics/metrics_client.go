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

package metrics

import (
	"context"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/klog/v2"
	"k8s.io/metrics/pkg/apis/metrics/v1beta1"

	"k8s.io/autoscaler/vertical-pod-autoscaler/pkg/recommender/model"
	recommender_metrics "k8s.io/autoscaler/vertical-pod-autoscaler/pkg/utils/metrics/recommender"
)

// ContainerMetricsSnapshot contains information about usage of certain container within defined time window.
type ContainerMetricsSnapshot struct {
	// ID identifies a specific container those metrics are coming from.
	ID model.ContainerID
	// End time of the measurement interval.
	SnapshotTime time.Time
	// Duration of the measurement interval, which is [SnapshotTime - SnapshotWindow, SnapshotTime].
	SnapshotWindow time.Duration
	// Actual usage of the resources over the measurement interval.
	Usage model.Resources
}

// MetricsClient provides simple metrics on resources usage on container level.
type MetricsClient interface {
	// GetContainersMetrics returns an array of ContainerMetricsSnapshots,
	// representing resource usage for every running container in the cluster
	GetContainersMetrics(ctx context.Context) ([]*ContainerMetricsSnapshot, error)
}

// MetricsStreamer is an optional extension of MetricsClient that streams
// per-container CPU and memory usage directly to visit without allocating
// ContainerMetricsSnapshot slices or model.Resources maps.
type MetricsStreamer interface {
	StreamContainersMetrics(ctx context.Context, visit func(id model.ContainerID, snapshotTime time.Time, cpuUsage, memUsage model.ResourceAmount)) (int, error)
}

type metricsClient struct {
	source     PodMetricsLister
	namespace  string
	clientName string
}

// NewMetricsClient creates new instance of MetricsClient, which is used by recommender.
// namespace limits queries to particular namespace, use corev1.NamespaceAll to select all namespaces.
func NewMetricsClient(source PodMetricsLister, namespace, clientName string) MetricsClient {
	return &metricsClient{
		source:     source,
		namespace:  namespace,
		clientName: clientName,
	}
}

func (c *metricsClient) StreamContainersMetrics(
	ctx context.Context,
	visit func(id model.ContainerID, snapshotTime time.Time, cpuUsage, memUsage model.ResourceAmount),
) (int, error) {
	podMetricsList, err := c.source.List(ctx, c.namespace, metav1.ListOptions{})
	recommender_metrics.RecordMetricsServerResponse(err, c.clientName)
	if err != nil {
		return 0, err
	}
	if klog.V(3).Enabled() {
		if c.namespace == corev1.NamespaceAll {
			klog.V(3).InfoS("podMetrics retrieved for all namespaces", "podMetrics", len(podMetricsList.Items))
		} else {
			klog.V(3).InfoS("podMetrics retrieved", "namespace", c.namespace, "podMetrics", len(podMetricsList.Items))
		}
	}

	containerCount := 0
	for i := range podMetricsList.Items {
		podMetrics := &podMetricsList.Items[i]
		podID := model.PodID{
			Namespace: podMetrics.Namespace,
			PodName:   podMetrics.Name,
		}
		ts := podMetrics.Timestamp.Time
		for j := range podMetrics.Containers {
			containerMetrics := &podMetrics.Containers[j]
			cpuQuantity := containerMetrics.Usage[corev1.ResourceCPU]
			memoryQuantity := containerMetrics.Usage[corev1.ResourceMemory]
			visit(
				model.ContainerID{
					PodID:         podID,
					ContainerName: containerMetrics.Name,
				},
				ts,
				model.ResourceAmount(cpuQuantity.MilliValue()),
				model.ResourceAmount(memoryQuantity.Value()),
			)
			containerCount++
		}
	}
	return containerCount, nil
}

func (c *metricsClient) GetContainersMetrics(ctx context.Context) ([]*ContainerMetricsSnapshot, error) {
	podMetricsList, err := c.source.List(ctx, c.namespace, metav1.ListOptions{})
	recommender_metrics.RecordMetricsServerResponse(err, c.clientName)
	if err != nil {
		return nil, err
	}
	if klog.V(3).Enabled() {
		if c.namespace == corev1.NamespaceAll {
			klog.V(3).InfoS("podMetrics retrieved for all namespaces", "podMetrics", len(podMetricsList.Items))
		} else {
			klog.V(3).InfoS("podMetrics retrieved", "namespace", c.namespace, "podMetrics", len(podMetricsList.Items))
		}
	}

	totalContainers := 0
	for i := range podMetricsList.Items {
		totalContainers += len(podMetricsList.Items[i].Containers)
	}
	if totalContainers == 0 {
		return nil, nil
	}
	metricsSnapshots := make([]*ContainerMetricsSnapshot, 0, totalContainers)
	for i := range podMetricsList.Items {
		podMetrics := &podMetricsList.Items[i]
		for j := range podMetrics.Containers {
			metricsSnapshots = append(metricsSnapshots, newContainerMetricsSnapshot(&podMetrics.Containers[j], podMetrics))
		}
	}
	return metricsSnapshots, nil
}

func newContainerMetricsSnapshot(containerMetrics *v1beta1.ContainerMetrics, podMetrics *v1beta1.PodMetrics) *ContainerMetricsSnapshot {
	usage := calculateUsage(containerMetrics.Usage)

	return &ContainerMetricsSnapshot{
		ID: model.ContainerID{
			ContainerName: containerMetrics.Name,
			PodID: model.PodID{
				Namespace: podMetrics.Namespace,
				PodName:   podMetrics.Name,
			},
		},
		Usage:          usage,
		SnapshotTime:   podMetrics.Timestamp.Time,
		SnapshotWindow: podMetrics.Window.Duration,
	}
}

func calculateUsage(containerUsage corev1.ResourceList) model.Resources {
	cpuQuantity := containerUsage[corev1.ResourceCPU]
	cpuMillicores := cpuQuantity.MilliValue()

	memoryQuantity := containerUsage[corev1.ResourceMemory]
	memoryBytes := memoryQuantity.Value()

	return model.Resources{
		model.ResourceCPU:    model.ResourceAmount(cpuMillicores),
		model.ResourceMemory: model.ResourceAmount(memoryBytes),
	}
}
