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

package spec

import (
	"fmt"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	listersv1 "k8s.io/client-go/listers/core/v1"
)

type staticPodLister struct {
	listersv1.PodLister
	pods []*corev1.Pod
}

func (l *staticPodLister) List(labels.Selector) ([]*corev1.Pod, error) {
	return l.pods, nil
}

// BenchmarkSpecClientGetPodSpecs measures extracting container specifications
// and requests across 4,800 pods with two containers each.
func BenchmarkSpecClientGetPodSpecs(b *testing.B) {
	pods := make([]*corev1.Pod, 4800)
	cpuReq := resource.MustParse("250m")
	memReq := resource.MustParse("512Mi")
	sidecarCPU := resource.MustParse("50m")
	sidecarMem := resource.MustParse("64Mi")
	for i := range pods {
		pods[i] = &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: "default",
				Name:      fmt.Sprintf("workload-pod-%d", i),
				Labels:    map[string]string{"app": fmt.Sprintf("app-%d", i%360)},
			},
			Spec: corev1.PodSpec{
				Containers: []corev1.Container{
					{
						Name:  "app",
						Image: "registry.k8s.io/app:v1",
						Resources: corev1.ResourceRequirements{
							Requests: corev1.ResourceList{
								corev1.ResourceCPU:    cpuReq,
								corev1.ResourceMemory: memReq,
							},
						},
					},
					{
						Name:  "sidecar",
						Image: "registry.k8s.io/sidecar:v1",
						Resources: corev1.ResourceRequirements{
							Requests: corev1.ResourceList{
								corev1.ResourceCPU:    sidecarCPU,
								corev1.ResourceMemory: sidecarMem,
							},
						},
					},
				},
			},
			Status: corev1.PodStatus{Phase: corev1.PodRunning},
		}
	}

	client := NewSpecClient(&staticPodLister{pods: pods})
	got, err := client.GetPodSpecs()
	if err != nil || len(got) != len(pods) {
		b.Fatalf("unexpected GetPodSpecs result: len=%d err=%v", len(got), err)
	}

	b.ReportAllocs()
	for b.Loop() {
		specs, err := client.GetPodSpecs()
		if err != nil || len(specs) != len(pods) {
			b.Fatal(err)
		}
	}
}
