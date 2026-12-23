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
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/utils/ptr"

	"k8s.io/autoscaler/vertical-pod-autoscaler/pkg/utils/test"
)

func TestContainerExtraNodeAllocatableResources(t *testing.T) {
	testCases := []struct {
		desc          string
		containerName string
		pod           *corev1.Pod
		want          corev1.ResourceList
	}{
		{
			desc:          "Container without an entry",
			containerName: "other",
			pod: test.Pod().
				AddContainer(test.Container().WithName("app").Get()).
				AddContainer(test.Container().WithName("other").Get()).
				WithExtraNodeAllocatableResources([]corev1.ExtraNodeAllocatableResource{
					{Requests: test.Resources("4", "8Gi"), Limits: test.Resources("4", "8Gi")},
					{ContainerName: "app", Limits: test.Resources("4", "8Gi")},
				}).Get(),
			want: nil,
		},
		{
			desc:          "The only container that uses a device gets all of it",
			containerName: "app",
			pod: test.Pod().
				AddContainer(test.Container().WithName("app").Get()).
				WithExtraNodeAllocatableResources([]corev1.ExtraNodeAllocatableResource{
					{Requests: test.Resources("4", "8Gi"), Limits: test.Resources("4", "8Gi")},
					{ContainerName: "app", Limits: test.Resources("4", "8Gi")},
				}).Get(),
			want: test.Resources("4", "8Gi"),
		},
		{
			desc:          "A container gets no more than it can use when the pod is charged for more",
			containerName: "app",
			pod: test.Pod().
				AddContainer(test.Container().WithName("app").Get()).
				WithExtraNodeAllocatableResources([]corev1.ExtraNodeAllocatableResource{
					{Requests: test.Resources("6", "12Gi"), Limits: test.Resources("6", "12Gi")},
					{ContainerName: "app", Limits: test.Resources("4", "8Gi")},
				}).Get(),
			want: test.Resources("4", "8Gi"),
		},
		{
			desc:          "Containers with a device each get their own device",
			containerName: "small",
			pod: test.Pod().
				AddContainer(test.Container().WithName("big").Get()).
				AddContainer(test.Container().WithName("small").Get()).
				WithExtraNodeAllocatableResources([]corev1.ExtraNodeAllocatableResource{
					{Requests: test.Resources("6", ""), Limits: test.Resources("6", "")},
					{ContainerName: "big", Limits: test.Resources("4", "")},
					{ContainerName: "small", Limits: test.Resources("2", "")},
				}).Get(),
			want: test.Resources("2", ""),
		},
		{
			desc:          "Containers that share a device split it",
			containerName: "app",
			pod: test.Pod().
				AddContainer(test.Container().WithName("app").Get()).
				AddContainer(test.Container().WithName("other").Get()).
				WithExtraNodeAllocatableResources([]corev1.ExtraNodeAllocatableResource{
					{Requests: test.Resources("4", "8Gi"), Limits: test.Resources("4", "8Gi")},
					{ContainerName: "app", Limits: test.Resources("4", "8Gi")},
					{ContainerName: "other", Limits: test.Resources("4", "8Gi")},
				}).Get(),
			want: test.Resources("2", "4Gi"),
		},
		{
			desc:          "Containers that can use different amounts split in proportion",
			containerName: "app",
			pod: test.Pod().
				AddContainer(test.Container().WithName("app").Get()).
				AddContainer(test.Container().WithName("other").Get()).
				WithExtraNodeAllocatableResources([]corev1.ExtraNodeAllocatableResource{
					{Requests: test.Resources("6", ""), Limits: test.Resources("6", "")},
					{ContainerName: "app", Limits: test.Resources("6", "")},
					{ContainerName: "other", Limits: test.Resources("4", "")},
				}).Get(),
			want: test.Resources("3600m", ""),
		},
		{
			desc:          "Resources that only one container can use are not split",
			containerName: "app",
			pod: test.Pod().
				AddContainer(test.Container().WithName("app").Get()).
				AddContainer(test.Container().WithName("other").Get()).
				WithExtraNodeAllocatableResources([]corev1.ExtraNodeAllocatableResource{
					{Requests: test.Resources("4300m", ""), Limits: test.Resources("4300m", "")},
					{ContainerName: "app", Requests: test.Resources("200m", ""), Limits: test.Resources("4200m", "")},
					{ContainerName: "other", Requests: test.Resources("100m", ""), Limits: test.Resources("4100m", "")},
				}).Get(),
			want: test.Resources("2200m", ""),
		},
		{
			desc:          "A sidecar that shares the device takes its part",
			containerName: "app",
			pod: test.Pod().
				AddInitContainer(corev1.Container{Name: "proxy", RestartPolicy: ptr.To(corev1.ContainerRestartPolicyAlways)}).
				AddContainer(test.Container().WithName("app").Get()).
				WithExtraNodeAllocatableResources([]corev1.ExtraNodeAllocatableResource{
					{Requests: test.Resources("4", ""), Limits: test.Resources("4", "")},
					{ContainerName: "proxy", Limits: test.Resources("4", "")},
					{ContainerName: "app", Limits: test.Resources("4", "")},
				}).Get(),
			want: test.Resources("2", ""),
		},
		{
			desc:          "A non-restartable init container that shares the device is left out",
			containerName: "app",
			pod: test.Pod().
				AddInitContainer(test.Container().WithName("setup").Get()).
				AddContainer(test.Container().WithName("app").Get()).
				WithExtraNodeAllocatableResources([]corev1.ExtraNodeAllocatableResource{
					{Requests: test.Resources("4", ""), Limits: test.Resources("4500m", "")},
					{ContainerName: "setup", Requests: test.Resources("500m", ""), Limits: test.Resources("4500m", "")},
					{ContainerName: "app", Limits: test.Resources("4", "")},
				}).Get(),
			want: test.Resources("4", ""),
		},
		{
			desc:          "An entry without limits counts its requests",
			containerName: "app",
			pod: test.Pod().
				AddContainer(test.Container().WithName("app").Get()).
				WithExtraNodeAllocatableResources([]corev1.ExtraNodeAllocatableResource{
					{Requests: test.Resources("500m", ""), Limits: test.Resources("500m", "")},
					{ContainerName: "app", Requests: test.Resources("500m", "")},
				}).Get(),
			want: test.Resources("500m", ""),
		},
		{
			desc:          "An entry without limits does not change how the others split",
			containerName: "app",
			pod: test.Pod().
				AddContainer(test.Container().WithName("app").Get()).
				AddContainer(test.Container().WithName("other").Get()).
				AddContainer(test.Container().WithName("third").Get()).
				WithExtraNodeAllocatableResources([]corev1.ExtraNodeAllocatableResource{
					{Requests: test.Resources("5", ""), Limits: test.Resources("5", "")},
					{ContainerName: "app", Limits: test.Resources("4", "")},
					{ContainerName: "other", Limits: test.Resources("4", "")},
					{ContainerName: "third", Requests: test.Resources("1", "")},
				}).Get(),
			want: test.Resources("2", ""),
		},
	}
	for _, tc := range testCases {
		t.Run(tc.desc, func(t *testing.T) {
			got := ContainerExtraNodeAllocatableResources(tc.containerName, tc.pod)
			test.AssertResourceListEqual(t, "extra resources", tc.want, got)
		})
	}
}
