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

package test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	corev1 "k8s.io/api/core/v1"

	vpa_types "k8s.io/autoscaler/vertical-pod-autoscaler/pkg/apis/autoscaling.k8s.io/v1"
)

func TestVerticalPodAutoscalerBuilderCopies(t *testing.T) {
	testCases := []struct {
		name   string
		mutate func(VerticalPodAutoscalerBuilder) VerticalPodAutoscalerBuilder
		check  func(t *testing.T, vpa *vpa_types.VerticalPodAutoscaler)
	}{
		{
			name: "WithMinAllowed",
			mutate: func(b VerticalPodAutoscalerBuilder) VerticalPodAutoscalerBuilder {
				return b.WithMinAllowed("container", "1", "1Gi")
			},
			check: func(t *testing.T, vpa *vpa_types.VerticalPodAutoscaler) {
				assert.Nil(t, vpa.Spec.ResourcePolicy.ContainerPolicies[0].MinAllowed)
			},
		},
		{
			name: "WithMaxAllowed",
			mutate: func(b VerticalPodAutoscalerBuilder) VerticalPodAutoscalerBuilder {
				return b.WithMaxAllowed("container", "2", "2Gi")
			},
			check: func(t *testing.T, vpa *vpa_types.VerticalPodAutoscaler) {
				assert.Nil(t, vpa.Spec.ResourcePolicy.ContainerPolicies[0].MaxAllowed)
			},
		},
		{
			name: "WithControlledValues",
			mutate: func(b VerticalPodAutoscalerBuilder) VerticalPodAutoscalerBuilder {
				return b.WithControlledValues("container", vpa_types.ContainerControlledValuesRequestsOnly)
			},
			check: func(t *testing.T, vpa *vpa_types.VerticalPodAutoscaler) {
				assert.Nil(t, vpa.Spec.ResourcePolicy.ContainerPolicies[0].ControlledValues)
			},
		},
		{
			name: "WithScalingMode",
			mutate: func(b VerticalPodAutoscalerBuilder) VerticalPodAutoscalerBuilder {
				return b.WithScalingMode("container", vpa_types.ContainerScalingModeOff)
			},
			check: func(t *testing.T, vpa *vpa_types.VerticalPodAutoscaler) {
				assert.Equal(t, vpa_types.ContainerScalingModeAuto, *vpa.Spec.ResourcePolicy.ContainerPolicies[0].Mode)
			},
		},
		{
			name: "WithContainerCPUStartupBoost",
			mutate: func(b VerticalPodAutoscalerBuilder) VerticalPodAutoscalerBuilder {
				return b.WithContainerCPUStartupBoost("container", vpa_types.FactorStartupBoostType, new(int32(2)), nil, 10)
			},
			check: func(t *testing.T, vpa *vpa_types.VerticalPodAutoscaler) {
				assert.Nil(t, vpa.Spec.ResourcePolicy.ContainerPolicies[0].StartupBoost)
			},
		},
		{
			name: "WithUpdateMode",
			mutate: func(b VerticalPodAutoscalerBuilder) VerticalPodAutoscalerBuilder {
				return b.WithUpdateMode(vpa_types.UpdateModeOff)
			},
			check: func(t *testing.T, vpa *vpa_types.VerticalPodAutoscaler) {
				assert.Equal(t, vpa_types.UpdateModeRecreate, *vpa.Spec.UpdatePolicy.UpdateMode)
			},
		},
		{
			name: "WithMinReplicas",
			mutate: func(b VerticalPodAutoscalerBuilder) VerticalPodAutoscalerBuilder {
				return b.WithMinReplicas(new(int32(2)))
			},
			check: func(t *testing.T, vpa *vpa_types.VerticalPodAutoscaler) {
				assert.Nil(t, vpa.Spec.UpdatePolicy.MinReplicas)
			},
		},
		{
			name: "AppendCondition",
			mutate: func(b VerticalPodAutoscalerBuilder) VerticalPodAutoscalerBuilder {
				return b.AppendCondition(vpa_types.RecommendationProvided, corev1.ConditionTrue, "", "", time.Now())
			},
			check: func(t *testing.T, vpa *vpa_types.VerticalPodAutoscaler) {
				assert.Empty(t, vpa.Status.Conditions)
			},
		},
		{
			name: "AppendRecommendation",
			mutate: func(b VerticalPodAutoscalerBuilder) VerticalPodAutoscalerBuilder {
				return b.AppendRecommendation(vpa_types.RecommendedContainerResources{ContainerName: "other"})
			},
			check: func(t *testing.T, vpa *vpa_types.VerticalPodAutoscaler) {
				assert.Empty(t, vpa.Status.Recommendation.ContainerRecommendations)
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			base := VerticalPodAutoscaler().WithContainer("container").WithUpdateMode(vpa_types.UpdateModeRecreate)
			_ = tc.mutate(base).Get()
			tc.check(t, base.Get())
		})
	}
}

func TestVerticalPodAutoscalerBuilderSiblingAppends(t *testing.T) {
	testCases := []struct {
		name  string
		start VerticalPodAutoscalerBuilder
		add   func(b VerticalPodAutoscalerBuilder, value string) VerticalPodAutoscalerBuilder
		last  func(vpa *vpa_types.VerticalPodAutoscaler) string
	}{
		{
			name:  "WithContainer",
			start: VerticalPodAutoscaler(),
			add: func(b VerticalPodAutoscalerBuilder, value string) VerticalPodAutoscalerBuilder {
				return b.WithContainer(value)
			},
			last: func(vpa *vpa_types.VerticalPodAutoscaler) string {
				policies := vpa.Spec.ResourcePolicy.ContainerPolicies
				return policies[len(policies)-1].ContainerName
			},
		},
		{
			name:  "AppendCondition",
			start: VerticalPodAutoscaler().WithContainer("container"),
			add: func(b VerticalPodAutoscalerBuilder, value string) VerticalPodAutoscalerBuilder {
				return b.AppendCondition(vpa_types.RecommendationProvided, corev1.ConditionTrue, value, "", time.Now())
			},
			last: func(vpa *vpa_types.VerticalPodAutoscaler) string {
				conditions := vpa.Status.Conditions
				return conditions[len(conditions)-1].Reason
			},
		},
		{
			name:  "AppendRecommendation",
			start: VerticalPodAutoscaler().WithContainer("container"),
			add: func(b VerticalPodAutoscalerBuilder, value string) VerticalPodAutoscalerBuilder {
				return b.AppendRecommendation(vpa_types.RecommendedContainerResources{ContainerName: value})
			},
			last: func(vpa *vpa_types.VerticalPodAutoscaler) string {
				recommendations := vpa.Status.Recommendation.ContainerRecommendations
				return recommendations[len(recommendations)-1].ContainerName
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			// Three appends leave spare capacity in the backing array.
			base := tc.add(tc.add(tc.add(tc.start, "a"), "b"), "c")
			first := tc.add(base, "first")
			_ = tc.add(base, "second")
			assert.Equal(t, "first", tc.last(first.Get()))
		})
	}
}
