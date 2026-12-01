/*
Copyright 2018 The Kubernetes Authors.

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
	"encoding/json"
	"errors"
	"flag"
	"math"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	corev1 "k8s.io/api/core/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/utils/ptr"

	vpa_types "k8s.io/autoscaler/vertical-pod-autoscaler/pkg/apis/autoscaling.k8s.io/v1"
	vpa_fake "k8s.io/autoscaler/vertical-pod-autoscaler/pkg/client/clientset/versioned/fake"
	controllerfetcher "k8s.io/autoscaler/vertical-pod-autoscaler/pkg/target/controller_fetcher"
	"k8s.io/autoscaler/vertical-pod-autoscaler/pkg/utils/test"
)

const (
	containerName = "container1"
)

var (
	anytime = time.Unix(0, 0)
)

func init() {
	flag.Set("alsologtostderr", "true") //nolint:errcheck
	flag.Set("v", "5")                  //nolint:errcheck
}

func parseLabelSelector(selector string) labels.Selector {
	labelSelector, _ := metav1.ParseToLabelSelector(selector)
	parsedSelector, _ := metav1.LabelSelectorAsSelector(labelSelector)
	return parsedSelector
}

func TestUpdateVpaIfNeeded(t *testing.T) {
	updatedVpa := test.VerticalPodAutoscaler().WithName("vpa").WithNamespace("test").WithContainer(containerName).
		AppendCondition(vpa_types.RecommendationProvided, corev1.ConditionTrue, "reason", "msg", anytime).Get()
	recommendation := test.Recommendation().WithContainer(containerName).WithTarget("5", "200").Get()
	updatedVpa.Status.Recommendation = recommendation
	observedVpaBuilder := test.VerticalPodAutoscaler().WithName("vpa").WithNamespace("test").WithContainer(containerName)

	testCases := []struct {
		caseName       string
		updatedVpa     *vpa_types.VerticalPodAutoscaler
		observedVpa    *vpa_types.VerticalPodAutoscaler
		expectedUpdate bool
	}{
		{
			caseName:   "Doesn't update if no changes.",
			updatedVpa: updatedVpa,
			observedVpa: observedVpaBuilder.WithTarget("5", "200").
				AppendCondition(vpa_types.RecommendationProvided, corev1.ConditionTrue, "reason", "msg", anytime).Get(),
			expectedUpdate: false,
		}, {
			caseName:   "Updates on recommendation change.",
			updatedVpa: updatedVpa,
			observedVpa: observedVpaBuilder.WithTarget("10", "200").
				AppendCondition(vpa_types.RecommendationProvided, corev1.ConditionTrue, "reason", "msg", anytime).Get(),
			expectedUpdate: true,
		}, {
			caseName:   "Updates on condition change.",
			updatedVpa: updatedVpa,
			observedVpa: observedVpaBuilder.WithTarget("5", "200").
				AppendCondition(vpa_types.RecommendationProvided, corev1.ConditionFalse, "reason", "msg", anytime).Get(),
			expectedUpdate: true,
		}, {
			caseName:   "Updates on condition added.",
			updatedVpa: updatedVpa,
			observedVpa: observedVpaBuilder.WithTarget("5", "200").
				AppendCondition(vpa_types.RecommendationProvided, corev1.ConditionTrue, "reason", "msg", anytime).
				AppendCondition(vpa_types.LowConfidence, corev1.ConditionTrue, "reason", "msg", anytime).Get(),
			expectedUpdate: true,
		},
	}
	for _, tc := range testCases {
		t.Run(tc.caseName, func(t *testing.T) {
			fakeClient := vpa_fake.NewSimpleClientset(&vpa_types.VerticalPodAutoscalerList{Items: []vpa_types.VerticalPodAutoscaler{*tc.observedVpa}}) //nolint:staticcheck // https://github.com/kubernetes/autoscaler/issues/8954
			_, err := UpdateVpaStatusIfNeeded(fakeClient.AutoscalingV1().VerticalPodAutoscalers(tc.updatedVpa.Namespace),
				tc.updatedVpa.Name, &tc.updatedVpa.Status, &tc.observedVpa.Status)
			assert.NoError(t, err, "Unexpected error occurred.")
			actions := fakeClient.Actions()
			if tc.expectedUpdate {
				assert.Equal(t, 1, len(actions), "Unexpected number of actions")
			} else {
				assert.Equal(t, 0, len(actions), "Unexpected number of actions")
			}
		})
	}
}

func TestPodLabelsMatchVPA(t *testing.T) {
	type testCase struct {
		pod             *corev1.Pod
		vpaWithSelector VpaWithSelector
		result          bool
	}

	pod := test.Pod().WithName("test-pod").AddContainer(test.Container().WithName(containerName).WithCPURequest(resource.MustParse("1")).WithMemRequest(resource.MustParse("100M")).Get()).Get()
	pod.Labels = map[string]string{"app": "testingApp"}

	vpaBuilder := test.VerticalPodAutoscaler().
		WithContainer(containerName).
		WithTarget("2", "200M").
		WithMinAllowed(containerName, "1", "100M").
		WithMaxAllowed(containerName, "3", "1G")

	vpa := vpaBuilder.Get()
	otherNamespaceVPA := vpaBuilder.WithNamespace("other").Get()

	testCases := []testCase{
		{pod, VpaWithSelector{vpa, parseLabelSelector("app = testingApp")}, true},
		{pod, VpaWithSelector{otherNamespaceVPA, parseLabelSelector("app = testingApp")}, false},
		{pod, VpaWithSelector{vpa, parseLabelSelector("app = other")}, false}}

	for _, tc := range testCases {
		actual := PodLabelsMatchVPA(tc.pod.Namespace, labels.Set(tc.pod.Labels), tc.vpaWithSelector.Vpa.Namespace, tc.vpaWithSelector.Selector)
		assert.Equal(t, tc.result, actual)
	}
}

func TestGetContainerResourcePolicy(t *testing.T) {
	containerPolicy1 := vpa_types.ContainerResourcePolicy{
		ContainerName: "container1",
		MinAllowed: corev1.ResourceList{
			corev1.ResourceCPU: *resource.NewScaledQuantity(10, 1),
		},
	}
	containerPolicy2 := vpa_types.ContainerResourcePolicy{
		ContainerName: "container2",
		MaxAllowed: corev1.ResourceList{
			corev1.ResourceMemory: *resource.NewScaledQuantity(100, 1),
		},
	}
	policy := vpa_types.PodResourcePolicy{
		ContainerPolicies: []vpa_types.ContainerResourcePolicy{
			containerPolicy1, containerPolicy2,
		},
	}
	assert.Equal(t, &containerPolicy1, GetContainerResourcePolicy("container1", &policy))
	assert.Equal(t, &containerPolicy2, GetContainerResourcePolicy("container2", &policy))
	assert.Nil(t, GetContainerResourcePolicy("container3", &policy))

	// Add the wildcard ("*") policy.
	defaultPolicy := vpa_types.ContainerResourcePolicy{
		ContainerName: "*",
		MinAllowed: corev1.ResourceList{
			corev1.ResourceCPU: *resource.NewScaledQuantity(20, 1),
		},
	}
	policy = vpa_types.PodResourcePolicy{
		ContainerPolicies: []vpa_types.ContainerResourcePolicy{
			containerPolicy1, defaultPolicy, containerPolicy2,
		},
	}
	assert.Equal(t, &containerPolicy1, GetContainerResourcePolicy("container1", &policy))
	assert.Equal(t, &containerPolicy2, GetContainerResourcePolicy("container2", &policy))
	assert.Equal(t, &defaultPolicy, GetContainerResourcePolicy("container3", &policy))
}

func TestGetContainerControlledResources(t *testing.T) {
	requestsAndLimits := vpa_types.ContainerControlledValuesRequestsAndLimits
	requestsOnly := vpa_types.ContainerControlledValuesRequestsOnly
	for _, tc := range []struct {
		name          string
		containerName string
		policy        *vpa_types.PodResourcePolicy
		expected      vpa_types.ContainerControlledValues
	}{
		{
			name:          "default policy is RequestAndLimits",
			containerName: "any",
			policy:        nil,
			expected:      vpa_types.ContainerControlledValuesRequestsAndLimits,
		}, {
			name:          "container default policy is RequestsAndLimits",
			containerName: "any",
			policy: &vpa_types.PodResourcePolicy{
				ContainerPolicies: []vpa_types.ContainerResourcePolicy{{
					ContainerName:    vpa_types.DefaultContainerResourcePolicy,
					ControlledValues: &requestsAndLimits,
				}},
			},
			expected: vpa_types.ContainerControlledValuesRequestsAndLimits,
		}, {
			name:          "container default policy is RequestsOnly",
			containerName: "any",
			policy: &vpa_types.PodResourcePolicy{
				ContainerPolicies: []vpa_types.ContainerResourcePolicy{{
					ContainerName:    vpa_types.DefaultContainerResourcePolicy,
					ControlledValues: &requestsOnly,
				}},
			},
			expected: vpa_types.ContainerControlledValuesRequestsOnly,
		}, {
			name:          "RequestAndLimits is used when no policy for given container specified",
			containerName: "other",
			policy: &vpa_types.PodResourcePolicy{
				ContainerPolicies: []vpa_types.ContainerResourcePolicy{{
					ContainerName:    "some",
					ControlledValues: &requestsOnly,
				}},
			},
			expected: vpa_types.ContainerControlledValuesRequestsAndLimits,
		}, {
			name:          "RequestsOnly specified explicitly",
			containerName: "some",
			policy: &vpa_types.PodResourcePolicy{
				ContainerPolicies: []vpa_types.ContainerResourcePolicy{{
					ContainerName:    "some",
					ControlledValues: &requestsOnly,
				}},
			},
			expected: vpa_types.ContainerControlledValuesRequestsOnly,
		}, {
			name:          "RequestsAndLimits specified explicitly overrides default",
			containerName: "some",
			policy: &vpa_types.PodResourcePolicy{
				ContainerPolicies: []vpa_types.ContainerResourcePolicy{{
					ContainerName:    vpa_types.DefaultContainerResourcePolicy,
					ControlledValues: &requestsOnly,
				}, {
					ContainerName:    "some",
					ControlledValues: &requestsAndLimits,
				}},
			},
			expected: vpa_types.ContainerControlledValuesRequestsAndLimits,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := GetContainerControlledValues(tc.containerName, tc.policy)
			assert.Equal(t, got, tc.expected)
		})
	}
}

func TestFindParentControllerForPod(t *testing.T) {
	for _, tc := range []struct {
		name        string
		pod         *corev1.Pod
		ctrlFetcher controllerfetcher.ControllerFetcher
		expected    *controllerfetcher.ControllerKeyWithAPIVersion
	}{
		{
			name: "should return nil for Pod without ownerReferences",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					OwnerReferences: nil,
				},
			},
			ctrlFetcher: &controllerfetcher.NilControllerFetcher{},
			expected:    nil,
		},
		{
			name: "should return nil for Pod with ownerReference with controller=nil",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					OwnerReferences: []metav1.OwnerReference{
						{
							APIVersion: "apps/v1",
							Controller: nil,
							Kind:       "ReplicaSet",
							Name:       "foo",
						},
					},
				},
			},
			ctrlFetcher: &controllerfetcher.FakeControllerFetcher{},
			expected:    nil,
		},
		{
			name: "should return nil for Pod with ownerReference with controller=false",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					OwnerReferences: []metav1.OwnerReference{
						{
							APIVersion: "apps/v1",
							Controller: ptr.To(false),
							Kind:       "ReplicaSet",
							Name:       "foo",
						},
					},
				},
			},
			ctrlFetcher: &controllerfetcher.FakeControllerFetcher{},
			expected:    nil,
		},
		{
			name: "should pass the Pod ownerReference to the fake ControllerFetcher",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: "bar",
					OwnerReferences: []metav1.OwnerReference{
						{
							APIVersion: "apps/v1",
							Controller: ptr.To(true),
							Kind:       "ReplicaSet",
							Name:       "foo",
						},
					},
				},
			},
			ctrlFetcher: &controllerfetcher.FakeControllerFetcher{},
			expected: &controllerfetcher.ControllerKeyWithAPIVersion{
				ControllerKey: controllerfetcher.ControllerKey{
					Namespace: "bar",
					Kind:      "ReplicaSet",
					Name:      "foo",
				},
				ApiVersion: "apps/v1",
			},
		},
		{
			name: "should not return an error for Node owner reference",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: "bar",
					OwnerReferences: []metav1.OwnerReference{
						{
							APIVersion: "v1",
							Controller: ptr.To(true),
							Kind:       "Node",
							Name:       "foo",
						},
					},
				},
			},
			ctrlFetcher: &controllerfetcher.FakeControllerFetcher{},
			expected:    nil,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := FindParentControllerForPod(context.Background(), tc.pod, tc.ctrlFetcher)
			assert.NoError(t, err, "Unexpected error occurred.")
			assert.Equal(t, got, tc.expected)
		})
	}
}

func TestGetExpiredStartupCPUBoostAnnotations(t *testing.T) {
	now := metav1.Now()
	past := metav1.Time{Time: now.Add(-2 * time.Minute)}
	duration60 := int32(60)
	duration180 := int32(180)
	duration300 := int32(300)
	testCases := []struct {
		name     string
		pod      *corev1.Pod
		vpa      *vpa_types.VerticalPodAutoscaler
		expected []string
	}{
		{
			name:     "No StartupBoost config",
			pod:      &corev1.Pod{},
			vpa:      &vpa_types.VerticalPodAutoscaler{},
			expected: nil,
		},
		{
			name:     "No duration in StartupBoost, no annotation",
			pod:      &corev1.Pod{},
			vpa:      test.VerticalPodAutoscaler().WithContainer(containerName).WithCPUStartupBoost(vpa_types.FactorStartupBoostType, nil, nil, 0).Get(),
			expected: nil,
		},
		{
			name: "No duration in StartupBoost, with annotation and pod ready",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						"vpaCpuStartupBoost/c1": "",
					},
				},
				Status: corev1.PodStatus{
					Conditions: []corev1.PodCondition{
						{
							Type:   corev1.PodReady,
							Status: corev1.ConditionTrue,
						},
					},
				},
			},
			vpa:      test.VerticalPodAutoscaler().WithContainer(containerName).WithCPUStartupBoost(vpa_types.FactorStartupBoostType, nil, nil, 0).Get(),
			expected: []string{"vpaCpuStartupBoost/c1"},
		},
		{
			name: "Pod not ready",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						"vpaCpuStartupBoost/c1": "",
					},
				},
				Status: corev1.PodStatus{
					Conditions: []corev1.PodCondition{
						{
							Type:   corev1.PodReady,
							Status: corev1.ConditionFalse,
						},
					},
				},
			},
			vpa:      test.VerticalPodAutoscaler().WithContainer(containerName).WithCPUStartupBoost(vpa_types.FactorStartupBoostType, nil, nil, 60).Get(),
			expected: nil,
		},
		{
			name: "Duration passed",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						"vpaCpuStartupBoost/c1": "",
					},
				},
				Status: corev1.PodStatus{
					Conditions: []corev1.PodCondition{
						{
							Type:               corev1.PodReady,
							Status:             corev1.ConditionTrue,
							LastTransitionTime: past,
						},
					},
				},
			},
			vpa:      test.VerticalPodAutoscaler().WithContainer(containerName).WithCPUStartupBoost(vpa_types.FactorStartupBoostType, nil, nil, 60).Get(),
			expected: []string{"vpaCpuStartupBoost/c1"},
		},
		{
			name: "Duration not passed",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						"vpaCpuStartupBoost/c1": "",
					},
				},
				Status: corev1.PodStatus{
					Conditions: []corev1.PodCondition{
						{
							Type:               corev1.PodReady,
							Status:             corev1.ConditionTrue,
							LastTransitionTime: now,
						},
					},
				},
			},
			vpa:      test.VerticalPodAutoscaler().WithContainer(containerName).WithCPUStartupBoost(vpa_types.FactorStartupBoostType, nil, nil, 60).Get(),
			expected: nil,
		},
		{
			name: "Container-level boost duration",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						"vpaCpuStartupBoost/c1": "",
						"vpaCpuStartupBoost/c2": "",
					},
				},
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{
						{Name: "c1"},
						{Name: "c2"},
					},
				},
				Status: corev1.PodStatus{
					Conditions: []corev1.PodCondition{
						{
							Type:               corev1.PodReady,
							Status:             corev1.ConditionTrue,
							LastTransitionTime: past,
						},
					},
				},
			},
			vpa: &vpa_types.VerticalPodAutoscaler{
				Spec: vpa_types.VerticalPodAutoscalerSpec{
					ResourcePolicy: &vpa_types.PodResourcePolicy{
						ContainerPolicies: []vpa_types.ContainerResourcePolicy{
							{
								ContainerName: "c1",
								StartupBoost: &vpa_types.StartupBoost{
									CPU: &vpa_types.GenericStartupBoost{
										DurationSeconds: &duration180,
									},
								},
							},
							{
								ContainerName: "c2",
								StartupBoost: &vpa_types.StartupBoost{
									CPU: &vpa_types.GenericStartupBoost{
										DurationSeconds: &duration60,
									},
								},
							},
						},
					},
				},
			},
			expected: []string{"vpaCpuStartupBoost/c2"},
		},
		{
			name: "Container-level boost duration passed",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						"vpaCpuStartupBoost/c1": "",
						"vpaCpuStartupBoost/c2": "",
					},
				},
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{
						{Name: "c1"},
						{Name: "c2"},
					},
				},
				Status: corev1.PodStatus{
					Conditions: []corev1.PodCondition{
						{
							Type:               corev1.PodReady,
							Status:             corev1.ConditionTrue,
							LastTransitionTime: metav1.Time{Time: now.Add(-4 * time.Minute)},
						},
					},
				},
			},
			vpa: &vpa_types.VerticalPodAutoscaler{
				Spec: vpa_types.VerticalPodAutoscalerSpec{
					ResourcePolicy: &vpa_types.PodResourcePolicy{
						ContainerPolicies: []vpa_types.ContainerResourcePolicy{
							{
								ContainerName: "c1",
								StartupBoost: &vpa_types.StartupBoost{
									CPU: &vpa_types.GenericStartupBoost{
										DurationSeconds: &duration180,
									},
								},
							},
							{
								ContainerName: "c2",
								StartupBoost: &vpa_types.StartupBoost{
									CPU: &vpa_types.GenericStartupBoost{
										DurationSeconds: &duration60,
									},
								},
							},
						},
					},
				},
			},
			expected: []string{"vpaCpuStartupBoost/c1", "vpaCpuStartupBoost/c2"},
		},
		{
			name: "Pod-level boost duration is higher",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						"vpaCpuStartupBoost/c1": "",
					},
				},
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{
						{Name: "c1"},
						{Name: "c2"},
					},
				},
				Status: corev1.PodStatus{
					Conditions: []corev1.PodCondition{
						{
							Type:               corev1.PodReady,
							Status:             corev1.ConditionTrue,
							LastTransitionTime: metav1.Time{Time: now.Add(-4 * time.Minute)},
						},
					},
				},
			},
			vpa: &vpa_types.VerticalPodAutoscaler{
				Spec: vpa_types.VerticalPodAutoscalerSpec{
					StartupBoost: &vpa_types.StartupBoost{
						CPU: &vpa_types.GenericStartupBoost{
							DurationSeconds: &duration300,
						},
					},
					ResourcePolicy: &vpa_types.PodResourcePolicy{
						ContainerPolicies: []vpa_types.ContainerResourcePolicy{
							{
								ContainerName: "c1",
								StartupBoost: &vpa_types.StartupBoost{
									CPU: &vpa_types.GenericStartupBoost{
										DurationSeconds: &duration180,
									},
								},
							},
							{
								ContainerName: "c2",
								StartupBoost: &vpa_types.StartupBoost{
									CPU: &vpa_types.GenericStartupBoost{
										DurationSeconds: &duration60,
									},
								},
							},
						},
					},
				},
			},
			expected: []string{"vpaCpuStartupBoost/c1"},
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			actual := GetExpiredStartupCPUBoostAnnotations(tc.pod, tc.vpa)
			assert.ElementsMatch(t, tc.expected, actual)
		})
	}
}

func TestPodHasCPUBoostInProgressAnnotation(t *testing.T) {
	testCases := []struct {
		name     string
		pod      *corev1.Pod
		expected bool
	}{
		{
			name:     "No annotations",
			pod:      &corev1.Pod{},
			expected: false,
		},
		{
			name: "Annotation present",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						"vpaCpuStartupBoost/c1": "",
					},
				},
			},
			expected: true,
		},
		{
			name: "Annotation not present",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						"another-annotation": "true",
					},
				},
			},
			expected: false,
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.expected, PodHasCPUBoostInProgressAnnotation(tc.pod))
		})
	}
}

func TestGetBoostRemainingDuration(t *testing.T) {
	makeVPAWithPodLevelBoost := func(duration int32) *vpa_types.VerticalPodAutoscaler {
		return test.VerticalPodAutoscaler().
			WithName("test-vpa").
			WithNamespace("default").
			WithContainer(containerName).
			WithCPUStartupBoost(vpa_types.FactorStartupBoostType, new(int32(2)), nil, duration).
			Get()
	}

	makeVPAWithContainerLevelBoost := func(container string, duration int32) *vpa_types.VerticalPodAutoscaler {
		return test.VerticalPodAutoscaler().
			WithName("test-vpa").
			WithNamespace("default").
			WithContainer(container).
			WithContainerCPUStartupBoost(container, vpa_types.FactorStartupBoostType, new(int32(2)), nil, duration).
			Get()
	}

	testCases := []struct {
		name        string
		pod         *corev1.Pod
		vpa         *vpa_types.VerticalPodAutoscaler
		expectZero  bool
		expectRange [2]time.Duration // [min, max] inclusive; ignored if expectZero
	}{
		{
			name: "pod not ready returns 0",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						"vpaCpuStartupBoost/container1": "true",
					},
				},
				Status: corev1.PodStatus{
					Conditions: []corev1.PodCondition{
						{
							Type:   corev1.PodReady,
							Status: corev1.ConditionFalse,
						},
					},
				},
			},
			vpa:        makeVPAWithPodLevelBoost(120),
			expectZero: true,
		},
		{
			name: "no ready condition returns 0",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						"vpaCpuStartupBoost/container1": "true",
					},
				},
				Status: corev1.PodStatus{},
			},
			vpa:        makeVPAWithPodLevelBoost(120),
			expectZero: true,
		},
		{
			name: "boost already expired returns 0",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						"vpaCpuStartupBoost/container1": "true",
					},
				},
				Status: corev1.PodStatus{
					Conditions: []corev1.PodCondition{
						{
							Type:               corev1.PodReady,
							Status:             corev1.ConditionTrue,
							LastTransitionTime: metav1.NewTime(time.Now().Add(-5 * time.Minute)),
						},
					},
				},
			},
			vpa:        makeVPAWithPodLevelBoost(60),
			expectZero: true,
		},
		{
			name: "no boost annotations returns 0",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{},
				},
				Status: corev1.PodStatus{
					Conditions: []corev1.PodCondition{
						{
							Type:               corev1.PodReady,
							Status:             corev1.ConditionTrue,
							LastTransitionTime: metav1.NewTime(time.Now()),
						},
					},
				},
			},
			vpa:        makeVPAWithPodLevelBoost(120),
			expectZero: true,
		},
		{
			name: "active boost returns remaining duration",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						"vpaCpuStartupBoost/container1": "true",
					},
				},
				Status: corev1.PodStatus{
					Conditions: []corev1.PodCondition{
						{
							Type:               corev1.PodReady,
							Status:             corev1.ConditionTrue,
							LastTransitionTime: metav1.NewTime(time.Now()),
						},
					},
				},
			},
			vpa:         makeVPAWithPodLevelBoost(120),
			expectZero:  false,
			expectRange: [2]time.Duration{110 * time.Second, 120 * time.Second},
		},
		{
			name: "multiple containers returns shortest remaining",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						"vpaCpuStartupBoost/c1": "true",
						"vpaCpuStartupBoost/c2": "true",
					},
				},
				Status: corev1.PodStatus{
					Conditions: []corev1.PodCondition{
						{
							Type:               corev1.PodReady,
							Status:             corev1.ConditionTrue,
							LastTransitionTime: metav1.NewTime(time.Now()),
						},
					},
				},
			},
			vpa: func() *vpa_types.VerticalPodAutoscaler {
				return test.VerticalPodAutoscaler().
					WithName("test-vpa").
					WithNamespace("default").
					WithContainer("c1").
					WithContainer("c2").
					WithContainerCPUStartupBoost("c1", vpa_types.FactorStartupBoostType, ptr.To[int32](2), nil, 60).
					WithContainerCPUStartupBoost("c2", vpa_types.FactorStartupBoostType, ptr.To[int32](2), nil, 300).
					Get()
			}(),
			expectZero:  false,
			expectRange: [2]time.Duration{50 * time.Second, 60 * time.Second},
		},
		{
			name: "one expired one active returns active remaining",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						"vpaCpuStartupBoost/c1": "true",
						"vpaCpuStartupBoost/c2": "true",
					},
				},
				Status: corev1.PodStatus{
					Conditions: []corev1.PodCondition{
						{
							Type:               corev1.PodReady,
							Status:             corev1.ConditionTrue,
							LastTransitionTime: metav1.NewTime(time.Now().Add(-90 * time.Second)),
						},
					},
				},
			},
			vpa: func() *vpa_types.VerticalPodAutoscaler {
				return test.VerticalPodAutoscaler().
					WithName("test-vpa").
					WithNamespace("default").
					WithContainer("c1").
					WithContainer("c2").
					WithContainerCPUStartupBoost("c1", vpa_types.FactorStartupBoostType, ptr.To[int32](2), nil, 60).
					WithContainerCPUStartupBoost("c2", vpa_types.FactorStartupBoostType, ptr.To[int32](2), nil, 300).
					Get()
			}(),
			expectZero:  false,
			expectRange: [2]time.Duration{200 * time.Second, 210 * time.Second},
		},
		{
			name: "non-boost annotations are ignored",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						"some-other-annotation": "true",
					},
				},
				Status: corev1.PodStatus{
					Conditions: []corev1.PodCondition{
						{
							Type:               corev1.PodReady,
							Status:             corev1.ConditionTrue,
							LastTransitionTime: metav1.NewTime(time.Now()),
						},
					},
				},
			},
			vpa:        makeVPAWithPodLevelBoost(120),
			expectZero: true,
		},
		{
			name: "container-level boost duration overrides pod-level",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						"vpaCpuStartupBoost/container1": "true",
					},
				},
				Status: corev1.PodStatus{
					Conditions: []corev1.PodCondition{
						{
							Type:               corev1.PodReady,
							Status:             corev1.ConditionTrue,
							LastTransitionTime: metav1.NewTime(time.Now()),
						},
					},
				},
			},
			vpa:         makeVPAWithContainerLevelBoost(containerName, 200),
			expectZero:  false,
			expectRange: [2]time.Duration{190 * time.Second, 200 * time.Second},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			result := GetBoostRemainingDuration(tc.pod, tc.vpa)
			if tc.expectZero {
				assert.Equal(t, time.Duration(0), result)
			} else {
				assert.GreaterOrEqual(t, result, tc.expectRange[0], "remaining duration should be >= lower bound")
				assert.LessOrEqual(t, result, tc.expectRange[1], "remaining duration should be <= upper bound")
			}
		})
	}
}

func TestMarshalVpaStatusPatchParity(t *testing.T) {
	est := time.FixedZone("EST", -5*3600)
	ts := metav1.NewTime(time.Date(2025, 6, 15, 10, 20, 30, 0, est))

	cases := []struct {
		name   string
		status vpa_types.VerticalPodAutoscalerStatus
	}{
		{
			name:   "empty status",
			status: vpa_types.VerticalPodAutoscalerStatus{},
		},
		{
			name: "zero observedGeneration and empty recommendation struct",
			status: vpa_types.VerticalPodAutoscalerStatus{
				Recommendation:     &vpa_types.RecommendedPodResources{},
				ObservedGeneration: ptr.To(int64(0)),
			},
		},
		{
			name: "nil target vs empty target and zero quantity",
			status: vpa_types.VerticalPodAutoscalerStatus{
				Recommendation: &vpa_types.RecommendedPodResources{
					ContainerRecommendations: []vpa_types.RecommendedContainerResources{
						{
							ContainerName: "",
							Target:        nil,
						},
						{
							ContainerName: "empty-target",
							Target:        corev1.ResourceList{},
							LowerBound:    corev1.ResourceList{},
						},
						{
							ContainerName: "zero-qty",
							Target: corev1.ResourceList{
								corev1.ResourceCPU:    resource.Quantity{},
								corev1.ResourceMemory: *resource.NewQuantity(math.MinInt64, resource.DecimalSI),
							},
						},
					},
				},
			},
		},
		{
			name: "humanized memory, millicore string preservation, extended resources, escaped strings and condition observedGeneration",
			status: vpa_types.VerticalPodAutoscalerStatus{
				Recommendation: &vpa_types.RecommendedPodResources{
					ContainerRecommendations: []vpa_types.RecommendedContainerResources{
						{
							ContainerName: `app<"1">&\ok`,
							Target: corev1.ResourceList{
								corev1.ResourceCPU:              resource.MustParse("1000m"),
								corev1.ResourceMemory:           resource.MustParse("1.40Gi"),
								corev1.ResourceEphemeralStorage: resource.MustParse("1024Mi"),
							},
							LowerBound: corev1.ResourceList{
								corev1.ResourceCPU:    *resource.NewScaledQuantity(25, -3),
								corev1.ResourceMemory: resource.MustParse("1.50Gi"),
							},
							UpperBound: corev1.ResourceList{
								corev1.ResourceCPU:    resource.MustParse("2"),
								corev1.ResourceMemory: *resource.NewQuantity(262144001, resource.BinarySI),
							},
							UncappedTarget: corev1.ResourceList{
								corev1.ResourceCPU: resource.MustParse("500m"),
							},
						},
					},
				},
				Conditions: []vpa_types.VerticalPodAutoscalerCondition{
					{
						Type:               vpa_types.RecommendationProvided,
						Status:             corev1.ConditionTrue,
						LastTransitionTime: ts,
						Reason:             `Reason<"A">&B`,
						Message:            "line1\nline2\u2028café",
						ObservedGeneration: 9,
					},
					{
						Type:               vpa_types.NoPodsMatched,
						Status:             corev1.ConditionFalse,
						LastTransitionTime: metav1.Time{},
					},
				},
				ObservedGeneration: ptr.To(int64(42)),
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			expected, err := json.Marshal([]patchRecord{{
				Op:    "add",
				Path:  "/status",
				Value: tc.status,
			}})
			assert.NoError(t, err)

			actual := marshalVpaStatusPatch(nil, &tc.status)
			assert.Equal(t, string(expected), string(actual))
		})
	}
}

func TestVpaStatusSemanticEqual(t *testing.T) {
	tUTC := metav1.NewTime(time.Date(2025, 1, 2, 12, 0, 0, 0, time.UTC))
	tEST := metav1.NewTime(time.Date(2025, 1, 2, 7, 0, 0, 0, time.FixedZone("EST", -5*3600)))

	pairs := []struct {
		name string
		a, b vpa_types.VerticalPodAutoscalerStatus
	}{
		{
			name: "nil vs empty conditions",
			a:    vpa_types.VerticalPodAutoscalerStatus{Conditions: nil},
			b:    vpa_types.VerticalPodAutoscalerStatus{Conditions: []vpa_types.VerticalPodAutoscalerCondition{}},
		},
		{
			name: "nil vs empty recommendation struct differs",
			a:    vpa_types.VerticalPodAutoscalerStatus{Recommendation: nil},
			b:    vpa_types.VerticalPodAutoscalerStatus{Recommendation: &vpa_types.RecommendedPodResources{}},
		},
		{
			name: "observedGeneration nil vs zero differs",
			a:    vpa_types.VerticalPodAutoscalerStatus{ObservedGeneration: nil},
			b:    vpa_types.VerticalPodAutoscalerStatus{ObservedGeneration: ptr.To(int64(0))},
		},
		{
			name: "1000m equals 1 semantically and UTC equals EST",
			a: vpa_types.VerticalPodAutoscalerStatus{
				Recommendation: &vpa_types.RecommendedPodResources{
					ContainerRecommendations: []vpa_types.RecommendedContainerResources{
						{
							ContainerName: "c1",
							Target:        corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1000m")},
							LowerBound:    nil,
						},
					},
				},
				Conditions: []vpa_types.VerticalPodAutoscalerCondition{
					{Type: vpa_types.RecommendationProvided, Status: corev1.ConditionTrue, LastTransitionTime: tUTC, ObservedGeneration: 3},
				},
				ObservedGeneration: ptr.To(int64(3)),
			},
			b: vpa_types.VerticalPodAutoscalerStatus{
				Recommendation: &vpa_types.RecommendedPodResources{
					ContainerRecommendations: []vpa_types.RecommendedContainerResources{
						{
							ContainerName: "c1",
							Target:        corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1")},
							LowerBound:    corev1.ResourceList{},
						},
					},
				},
				Conditions: []vpa_types.VerticalPodAutoscalerCondition{
					{Type: vpa_types.RecommendationProvided, Status: corev1.ConditionTrue, LastTransitionTime: tEST, ObservedGeneration: 3},
				},
				ObservedGeneration: ptr.To(int64(3)),
			},
		},
		{
			name: "condition observedGeneration mismatch differs",
			a: vpa_types.VerticalPodAutoscalerStatus{
				Conditions: []vpa_types.VerticalPodAutoscalerCondition{
					{Type: vpa_types.RecommendationProvided, Status: corev1.ConditionTrue, ObservedGeneration: 1},
				},
			},
			b: vpa_types.VerticalPodAutoscalerStatus{
				Conditions: []vpa_types.VerticalPodAutoscalerCondition{
					{Type: vpa_types.RecommendationProvided, Status: corev1.ConditionTrue, ObservedGeneration: 2},
				},
			},
		},
	}

	for _, tc := range pairs {
		t.Run(tc.name, func(t *testing.T) {
			want := apiequality.Semantic.DeepEqual(tc.a, tc.b)
			got := vpaStatusSemanticEqual(&tc.a, &tc.b)
			assert.Equal(t, want, got)
		})
	}
}

func TestIsCheckpointNotFoundErr(t *testing.T) {
	assert.False(t, isCheckpointNotFoundErr(nil, "foo"))
	assert.False(t, isCheckpointNotFoundErr(nil, ""))
	assert.True(t, isCheckpointNotFoundErr(errors.New(`verticalpodautoscalercheckpoints "" not found`), ""))
	assert.False(t, isCheckpointNotFoundErr(errors.New(`verticalpodautoscalercheckpoints "foo" not found`), ""))
	assert.True(t, isCheckpointNotFoundErr(errors.New(`verticalpodautoscalercheckpoints "foo-c1" not found`), "foo-c1"))
	assert.True(t, isCheckpointNotFoundErr(errors.New(`foo-c1 "foo-c1" not found`), "foo-c1"))
	assert.False(t, isCheckpointNotFoundErr(errors.New(`"aaa" not found`), "aa"))
	assert.False(t, isCheckpointNotFoundErr(errors.New(`a`), "a"))
	assert.False(t, isCheckpointNotFoundErr(errors.New(`"foo" forbidden`), "foo"))
}

func TestAppendQuantityJSONParityAndZeroAlloc(t *testing.T) {
	samples := []resource.Quantity{
		{},
		*resource.NewScaledQuantity(0, resource.Milli),
		*resource.NewScaledQuantity(1, resource.Milli),
		*resource.NewScaledQuantity(10, resource.Milli),
		*resource.NewScaledQuantity(25, resource.Milli),
		*resource.NewScaledQuantity(100, resource.Milli),
		*resource.NewScaledQuantity(250, resource.Milli),
		*resource.NewScaledQuantity(500, resource.Milli),
		*resource.NewScaledQuantity(999, resource.Milli),
		*resource.NewScaledQuantity(1000, resource.Milli),
		*resource.NewScaledQuantity(1500, resource.Milli),
		*resource.NewScaledQuantity(2000, resource.Milli),
		*resource.NewScaledQuantity(2500, resource.Milli),
		*resource.NewScaledQuantity(10000, resource.Milli),
		*resource.NewScaledQuantity(1000000, resource.Milli),
		*resource.NewScaledQuantity(1500000, resource.Milli),
		*resource.NewScaledQuantity(-250, resource.Milli),
		*resource.NewScaledQuantity(-1000, resource.Milli),
		*resource.NewScaledQuantity(-2500, resource.Milli),
		*resource.NewScaledQuantity(math.MaxInt64, resource.Milli),
		*resource.NewScaledQuantity(math.MinInt64, resource.Milli),
		*resource.NewQuantity(0, resource.BinarySI),
		*resource.NewQuantity(1, resource.BinarySI),
		*resource.NewQuantity(512, resource.BinarySI),
		*resource.NewQuantity(999, resource.BinarySI),
		*resource.NewQuantity(1000, resource.BinarySI),
		*resource.NewQuantity(1023, resource.BinarySI),
		*resource.NewQuantity(1024, resource.BinarySI),
		*resource.NewQuantity(1025, resource.BinarySI),
		*resource.NewQuantity(1536, resource.BinarySI),
		*resource.NewQuantity(1024*1024, resource.BinarySI),
		*resource.NewQuantity(262144000, resource.BinarySI),
		*resource.NewQuantity(262144001, resource.BinarySI),
		*resource.NewQuantity(1<<30, resource.BinarySI),
		*resource.NewQuantity(1<<40, resource.BinarySI),
		*resource.NewQuantity(1<<50, resource.BinarySI),
		*resource.NewQuantity(1<<60, resource.BinarySI),
		*resource.NewQuantity(-512, resource.BinarySI),
		*resource.NewQuantity(-1000, resource.BinarySI),
		*resource.NewQuantity(-1024, resource.BinarySI),
		*resource.NewQuantity(-1025, resource.BinarySI),
		*resource.NewQuantity(math.MaxInt64, resource.BinarySI),
		*resource.NewQuantity(math.MinInt64, resource.BinarySI),
		*resource.NewQuantity(math.MinInt64, resource.DecimalSI),
		*resource.NewQuantity(math.MaxInt64, resource.DecimalSI),
		resource.MustParse("1000m"),
		resource.MustParse("1.40Gi"),
		resource.MustParse("0.5m"),
		resource.MustParse("100Mi"),
	}

	for _, q := range samples {
		want, err := json.Marshal(q.String())
		assert.NoError(t, err)
		got := appendQuantityJSON(make([]byte, 0, 64), q)
		assert.Equal(t, string(want), string(got), "mismatch for quantity %v (%s)", q.String(), q.Format)
	}

	buf := make([]byte, 0, 64)
	cpuQ := *resource.NewScaledQuantity(250, resource.Milli)
	memQ := *resource.NewQuantity(262144000, resource.BinarySI)
	allocs := testing.AllocsPerRun(200, func() {
		buf = appendQuantityJSON(buf[:0], cpuQ)
		buf = appendQuantityJSON(buf[:0], memQ)
	})
	assert.Equal(t, float64(0), allocs)
}
