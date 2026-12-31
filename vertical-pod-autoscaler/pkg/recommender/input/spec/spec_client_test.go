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
	"testing"

	"github.com/stretchr/testify/assert"
	corev1 "k8s.io/api/core/v1"
	featuregatetesting "k8s.io/component-base/featuregate/testing"

	"k8s.io/autoscaler/vertical-pod-autoscaler/pkg/features"
	"k8s.io/autoscaler/vertical-pod-autoscaler/pkg/recommender/model"
	"k8s.io/autoscaler/vertical-pod-autoscaler/pkg/utils/test"
)

func TestGetPodSpecsReturnsNoResults(t *testing.T) {
	// given
	tc := newEmptySpecClientTestCase()
	client := tc.createFakeSpecClient()

	// when
	podSpecs, err := client.GetPodSpecs()

	// then
	assert.NoError(t, err)
	assert.Empty(t, podSpecs)
}

func TestGetPodSpecsReturnsSpecs(t *testing.T) {
	// given
	tc := newSpecClientTestCase()
	client := tc.createFakeSpecClient()

	// when
	podSpecs, err := client.GetPodSpecs()

	// then
	assert.NoError(t, err)
	assert.Equal(t, len(tc.podSpecs), len(podSpecs), "SpecClient returned different number of results then expected")
	for _, podSpec := range podSpecs {
		assert.Contains(t, tc.podSpecs, podSpec, "One of returned BasicPodSpec is different than expected")
	}
}

func TestBasicPodSpecExtraNodeAllocatableResources(t *testing.T) {
	extraResources := test.Resources("4", "8Gi")
	pod := test.Pod().WithName("pod").
		AddContainer(test.Container().WithName("app").Get()).
		AddContainer(test.Container().WithName("plain").Get()).
		WithExtraNodeAllocatableResources([]corev1.ExtraNodeAllocatableResource{
			{Requests: extraResources, Limits: extraResources},
			{ContainerName: "app", Limits: extraResources},
		}).Get()
	testCases := []struct {
		name        string
		gateEnabled bool
		wantApp     model.Resources
	}{
		{
			name:        "feature gate enabled",
			gateEnabled: true,
			wantApp:     model.Resources{model.ResourceCPU: 4000, model.ResourceMemory: 8 * 1024 * 1024 * 1024},
		},
		{
			name: "feature gate disabled",
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			featuregatetesting.SetFeatureGateDuringTest(t, features.MutableFeatureGate, features.ExtraNodeAllocatableResources, tc.gateEnabled)

			podSpec := newBasicPodSpec(pod)

			assert.Equal(t, tc.wantApp, podSpec.Containers[0].ExtraNodeAllocatable)
			assert.Nil(t, podSpec.Containers[1].ExtraNodeAllocatable)
		})
	}
}
