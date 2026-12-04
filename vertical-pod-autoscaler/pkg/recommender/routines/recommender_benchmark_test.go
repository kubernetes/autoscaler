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

package routines

import (
	"context"
	"fmt"
	"testing"
	"time"

	autoscalingv1 "k8s.io/api/autoscaling/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	listersv1 "k8s.io/client-go/listers/core/v1"
	metricsv1beta1 "k8s.io/metrics/pkg/apis/metrics/v1beta1"

	vpa_types "k8s.io/autoscaler/vertical-pod-autoscaler/pkg/apis/autoscaling.k8s.io/v1"
	vpa_api "k8s.io/autoscaler/vertical-pod-autoscaler/pkg/client/clientset/versioned/typed/autoscaling.k8s.io/v1"
	vpa_lister "k8s.io/autoscaler/vertical-pod-autoscaler/pkg/client/listers/autoscaling.k8s.io/v1"
	"k8s.io/autoscaler/vertical-pod-autoscaler/pkg/recommender/checkpoint"
	"k8s.io/autoscaler/vertical-pod-autoscaler/pkg/recommender/input"
	"k8s.io/autoscaler/vertical-pod-autoscaler/pkg/recommender/input/metrics"
	"k8s.io/autoscaler/vertical-pod-autoscaler/pkg/recommender/input/oom"
	"k8s.io/autoscaler/vertical-pod-autoscaler/pkg/recommender/logic"
	"k8s.io/autoscaler/vertical-pod-autoscaler/pkg/recommender/model"
	controllerfetcher "k8s.io/autoscaler/vertical-pod-autoscaler/pkg/target/controller_fetcher"
)

type benchVPAClient struct {
	vpa_api.VerticalPodAutoscalerInterface
}

func (c *benchVPAClient) VerticalPodAutoscalers(string) vpa_api.VerticalPodAutoscalerInterface {
	return c
}

func (*benchVPAClient) Patch(context.Context, string, types.PatchType, []byte, metav1.PatchOptions, ...string) (*vpa_types.VerticalPodAutoscaler, error) {
	return nil, nil
}

type benchCheckpointClient struct {
	vpa_api.VerticalPodAutoscalerCheckpointInterface
}

func (c *benchCheckpointClient) VerticalPodAutoscalerCheckpoints(string) vpa_api.VerticalPodAutoscalerCheckpointInterface {
	return c
}

func (*benchCheckpointClient) Patch(context.Context, string, types.PatchType, []byte, metav1.PatchOptions, ...string) (*vpa_types.VerticalPodAutoscalerCheckpoint, error) {
	return nil, nil
}

type benchPodLister struct {
	listersv1.PodLister
	pods []*corev1.Pod
}

func (l *benchPodLister) List(labels.Selector) ([]*corev1.Pod, error) {
	return l.pods, nil
}

type benchVPALister struct {
	vpa_lister.VerticalPodAutoscalerLister
	vpas []*vpa_types.VerticalPodAutoscaler
}

func (l *benchVPALister) List(labels.Selector) ([]*vpa_types.VerticalPodAutoscaler, error) {
	return l.vpas, nil
}

type benchCheckpointLister struct {
	vpa_lister.VerticalPodAutoscalerCheckpointLister
}

func (*benchCheckpointLister) List(labels.Selector) ([]*vpa_types.VerticalPodAutoscalerCheckpoint, error) {
	return nil, nil
}

type benchSelectorFetcher struct {
	selectors map[string]labels.Selector
}

func (f *benchSelectorFetcher) Fetch(_ context.Context, vpa *vpa_types.VerticalPodAutoscaler) (labels.Selector, error) {
	return f.selectors[vpa.Name], nil
}

type benchPodMetricsLister struct {
	list *metricsv1beta1.PodMetricsList
	tick int64
	base time.Time
}

func (m *benchPodMetricsLister) List(context.Context, string, metav1.ListOptions) (*metricsv1beta1.PodMetricsList, error) {
	m.tick++
	ts := metav1.NewTime(m.base.Add(time.Duration(m.tick) * time.Minute))
	for i := range m.list.Items {
		m.list.Items[i].Timestamp = ts
	}
	return m.list, nil
}

func newRecommenderBenchmarkHarness(b *testing.B, podCount, vpaCount int, useCheckpoints bool) Recommender {
	b.Helper()
	t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	vpas := make([]*vpa_types.VerticalPodAutoscaler, vpaCount)
	selectors := make(map[string]labels.Selector, vpaCount)
	minAllowed := corev1.ResourceList{
		corev1.ResourceCPU:    resource.MustParse("25m"),
		corev1.ResourceMemory: resource.MustParse("64Mi"),
	}
	maxAllowed := corev1.ResourceList{
		corev1.ResourceCPU:    resource.MustParse("4"),
		corev1.ResourceMemory: resource.MustParse("8Gi"),
	}
	mode := vpa_types.UpdateModeInPlaceOrRecreate
	for i := range vpaCount {
		name := fmt.Sprintf("vpa-%d", i)
		app := fmt.Sprintf("app-%d", i)
		vpas[i] = &vpa_types.VerticalPodAutoscaler{
			ObjectMeta: metav1.ObjectMeta{
				Namespace:         "default",
				Name:              name,
				UID:               types.UID(fmt.Sprintf("vpa-uid-%d", i)),
				CreationTimestamp: metav1.NewTime(t0),
				Generation:        1,
			},
			Spec: vpa_types.VerticalPodAutoscalerSpec{
				TargetRef: &autoscalingv1.CrossVersionObjectReference{
					APIVersion: "apps/v1",
					Kind:       "Deployment",
					Name:       app,
				},
				UpdatePolicy: &vpa_types.PodUpdatePolicy{UpdateMode: &mode},
				ResourcePolicy: &vpa_types.PodResourcePolicy{
					ContainerPolicies: []vpa_types.ContainerResourcePolicy{{
						ContainerName: "*",
						MinAllowed:    minAllowed,
						MaxAllowed:    maxAllowed,
					}},
				},
			},
		}
		selectors[name] = labels.SelectorFromSet(labels.Set{"app": app})
	}

	pods := make([]*corev1.Pod, podCount)
	pmItems := make([]metricsv1beta1.PodMetrics, podCount)
	cpuReq := resource.MustParse("250m")
	memReq := resource.MustParse("512Mi")
	for i := range podCount {
		app := fmt.Sprintf("app-%d", i%vpaCount)
		podName := fmt.Sprintf("pod-%d", i)
		pods[i] = &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Namespace:       "default",
				Name:            podName,
				UID:             types.UID(fmt.Sprintf("pod-uid-%d", i)),
				ResourceVersion: "1",
				Labels:          map[string]string{"app": app},
			},
			Spec: corev1.PodSpec{
				Containers: []corev1.Container{{
					Name:  "app",
					Image: "registry.k8s.io/app:v1",
					Resources: corev1.ResourceRequirements{
						Requests: corev1.ResourceList{
							corev1.ResourceCPU:    cpuReq,
							corev1.ResourceMemory: memReq,
						},
					},
				}},
			},
			Status: corev1.PodStatus{Phase: corev1.PodRunning},
		}
		pmItems[i] = metricsv1beta1.PodMetrics{
			ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: podName},
			Window:     metav1.Duration{Duration: time.Minute},
			Containers: []metricsv1beta1.ContainerMetrics{{
				Name: "app",
				Usage: corev1.ResourceList{
					corev1.ResourceCPU:    *resource.NewMilliQuantity(int64(120+(i%8)*20), resource.DecimalSI),
					corev1.ResourceMemory: *resource.NewQuantity(int64(192+(i%8)*32)*1024*1024, resource.BinarySI),
				},
			}},
		}
	}

	cluster := model.NewClusterState(10 * time.Minute)
	metricsLister := &benchPodMetricsLister{
		list: &metricsv1beta1.PodMetricsList{Items: pmItems},
		base: t0,
	}
	chkClient := &benchCheckpointClient{}
	feeder := input.ClusterStateFeederFactory{
		ClusterState:        cluster,
		MetricsClient:       metrics.NewMetricsClient(metricsLister, corev1.NamespaceAll, "bench-metrics"),
		VpaCheckpointClient: chkClient,
		VpaCheckpointLister: &benchCheckpointLister{},
		VpaLister:           &benchVPALister{vpas: vpas},
		PodLister:           &benchPodLister{pods: pods},
		OOMObserver:         oom.NewObserver(),
		SelectorFetcher:     &benchSelectorFetcher{selectors: selectors},
		ControllerFetcher:   controllerfetcher.FakeControllerFetcher{},
		RecommenderName:     input.DefaultRecommenderName,
	}.Make()

	recConfig := logic.RecommendationConfig{
		SafetyMarginFraction:       0.15,
		PodMinCPUMillicores:        25,
		PodMinMemoryMb:             250,
		TargetCPUPercentile:        0.9,
		LowerBoundCPUPercentile:    0.5,
		UpperBoundCPUPercentile:    0.95,
		ConfidenceIntervalCPU:      24 * time.Hour,
		TargetMemoryPercentile:     0.9,
		LowerBoundMemoryPercentile: 0.5,
		UpperBoundMemoryPercentile: 0.95,
		ConfidenceIntervalMemory:   24 * time.Hour,
	}
	rec := RecommenderFactory{
		ClusterState:                 cluster,
		ClusterStateFeeder:           feeder,
		ControllerFetcher:            controllerfetcher.FakeControllerFetcher{},
		CheckpointWriter:             checkpoint.NewCheckpointWriter(cluster, chkClient),
		PodResourceRecommender:       logic.CreatePodResourceRecommender(recConfig),
		RecommendationFormat:         logic.RecommendationFormat{RoundCPUMillicores: 1, RoundMemoryBytes: 1},
		VpaClient:                    &benchVPAClient{},
		RecommendationPostProcessors: []RecommendationPostProcessor{NewCappingRecommendationProcessor(maxAllowed)},
		CheckpointsGCInterval:        time.Hour,
		CheckpointsGCTimeout:         time.Minute,
		CheckpointsWriteTimeout:      time.Minute,
		UseCheckpoints:               useCheckpoints,
		UpdateWorkerCount:            4,
	}.Make()

	// Warm up initial cluster state and first recommendation pass.
	rec.RunOnce()
	return rec
}

// BenchmarkUpdateVPAs360 measures computing capped recommendations and issuing
// VPA status updates across 360 VPAs managing 4,800 pods.
func BenchmarkUpdateVPAs360(b *testing.B) {
	rec := newRecommenderBenchmarkHarness(b, 4800, 360, false)
	b.ReportAllocs()
	for b.Loop() {
		rec.UpdateVPAs()
	}
}

// BenchmarkRecommenderRunOnce4800Pods measures a complete recommender
// reconciliation cycle (LoadVPAs, LoadPods, LoadRealTimeMetrics, UpdateVPAs,
// MaintainCheckpoints, GarbageCollect) across 4,800 pods and 360 VPAs.
func BenchmarkRecommenderRunOnce4800Pods(b *testing.B) {
	rec := newRecommenderBenchmarkHarness(b, 4800, 360, true)
	b.ReportAllocs()
	for b.Loop() {
		rec.RunOnce()
	}
}
