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

package api

import (
	"context"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"

	vpa_types "k8s.io/autoscaler/vertical-pod-autoscaler/pkg/apis/autoscaling.k8s.io/v1"
	vpa_api "k8s.io/autoscaler/vertical-pod-autoscaler/pkg/client/clientset/versioned/typed/autoscaling.k8s.io/v1"
	controllerfetcher "k8s.io/autoscaler/vertical-pod-autoscaler/pkg/target/controller_fetcher"
)

type benchmarkVPAClient struct {
	vpa_api.VerticalPodAutoscalerInterface
}

func (*benchmarkVPAClient) Patch(context.Context, string, types.PatchType, []byte, metav1.PatchOptions, ...string) (*vpa_types.VerticalPodAutoscaler, error) {
	return nil, nil
}

// BenchmarkFindParentControllerForPod measures resolving a pod's controller ownerReference
// into the key handed to the ControllerFetcher. The fetcher is faked out, so this is the
// fixed per-pod cost the updater and admission controller pay before any controller lookup.
func BenchmarkFindParentControllerForPod(b *testing.B) {
	ctx := context.Background()
	const ownerName = "workload-7c9d8f6b5"
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      ownerName + "-x2k9q",
			Namespace: "default",
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: "apps/v1",
				Kind:       "ReplicaSet",
				Name:       ownerName,
				Controller: ptr.To(true),
			}},
		},
	}
	var fetcher controllerfetcher.ControllerFetcher = controllerfetcher.FakeControllerFetcher{}

	b.ReportAllocs()
	got, err := FindParentControllerForPod(ctx, pod, fetcher)
	if err != nil || got.Name != ownerName {
		b.Fatalf("expected the pod's parent controller to be %s, got %v (err: %v)", ownerName, got, err)
	}
	for b.Loop() {
		_, _ = FindParentControllerForPod(ctx, pod, fetcher)
	}
}

// BenchmarkUpdateVpaStatusIfNeeded measures VPA /status semantic comparison and
// JSON patch serialization for both steady-state unchanged and changed statuses.
func BenchmarkUpdateVpaStatusIfNeeded(b *testing.B) {
	t0 := metav1.NewTime(time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC))
	gen := int64(7)
	makeStatus := func(cpuTarget string) *vpa_types.VerticalPodAutoscalerStatus {
		return &vpa_types.VerticalPodAutoscalerStatus{
			ObservedGeneration: &gen,
			Conditions: []vpa_types.VerticalPodAutoscalerCondition{{
				Type:               vpa_types.RecommendationProvided,
				Status:             corev1.ConditionTrue,
				LastTransitionTime: t0,
			}},
			Recommendation: &vpa_types.RecommendedPodResources{
				ContainerRecommendations: []vpa_types.RecommendedContainerResources{
					{
						ContainerName: "app",
						Target: corev1.ResourceList{
							corev1.ResourceCPU:    resource.MustParse(cpuTarget),
							corev1.ResourceMemory: resource.MustParse("512Mi"),
						},
						LowerBound: corev1.ResourceList{
							corev1.ResourceCPU:    resource.MustParse("100m"),
							corev1.ResourceMemory: resource.MustParse("256Mi"),
						},
						UpperBound: corev1.ResourceList{
							corev1.ResourceCPU:    resource.MustParse("1500m"),
							corev1.ResourceMemory: resource.MustParse("2Gi"),
						},
						UncappedTarget: corev1.ResourceList{
							corev1.ResourceCPU:    resource.MustParse(cpuTarget),
							corev1.ResourceMemory: resource.MustParse("512Mi"),
						},
					},
					{
						ContainerName: "sidecar",
						Target: corev1.ResourceList{
							corev1.ResourceCPU:    resource.MustParse("50m"),
							corev1.ResourceMemory: resource.MustParse("64Mi"),
						},
						LowerBound: corev1.ResourceList{
							corev1.ResourceCPU:    resource.MustParse("25m"),
							corev1.ResourceMemory: resource.MustParse("32Mi"),
						},
						UpperBound: corev1.ResourceList{
							corev1.ResourceCPU:    resource.MustParse("200m"),
							corev1.ResourceMemory: resource.MustParse("256Mi"),
						},
					},
				},
			},
		}
	}

	client := &benchmarkVPAClient{}
	oldStatus := makeStatus("250m")
	unchangedStatus := makeStatus("250m")
	changedStatus := makeStatus("300m")

	b.Run("Unchanged", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			if _, err := UpdateVpaStatusIfNeeded(client, "vpa-bench", unchangedStatus, oldStatus); err != nil {
				b.Fatal(err)
			}
		}
	})

	b.Run("Changed", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			if _, err := UpdateVpaStatusIfNeeded(client, "vpa-bench", changedStatus, oldStatus); err != nil {
				b.Fatal(err)
			}
		}
	})
}
