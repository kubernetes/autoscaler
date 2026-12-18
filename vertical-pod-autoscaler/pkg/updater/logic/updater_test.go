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

package logic

import (
	"context"
	"errors"
	"maps"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	"golang.org/x/time/rate"
	appsv1 "k8s.io/api/apps/v1"
	autoscalingv1 "k8s.io/api/autoscaling/v1"
	corev1 "k8s.io/api/core/v1"
	lifecyclev1alpha1 "k8s.io/api/lifecycle/v1alpha1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/tools/record"
	"k8s.io/client-go/util/workqueue"
	featuregatetesting "k8s.io/component-base/featuregate/testing"
	"k8s.io/utils/set"

	"k8s.io/autoscaler/vertical-pod-autoscaler/pkg/admission-controller/resource/pod/patch"
	"k8s.io/autoscaler/vertical-pod-autoscaler/pkg/admission-controller/resource/pod/recommendation"
	vpa_types "k8s.io/autoscaler/vertical-pod-autoscaler/pkg/apis/autoscaling.k8s.io/v1"
	vpa_scheme "k8s.io/autoscaler/vertical-pod-autoscaler/pkg/client/clientset/versioned/scheme"
	"k8s.io/autoscaler/vertical-pod-autoscaler/pkg/features"
	controllerfetcher "k8s.io/autoscaler/vertical-pod-autoscaler/pkg/target/controller_fetcher"
	target_mock "k8s.io/autoscaler/vertical-pod-autoscaler/pkg/target/mock"
	"k8s.io/autoscaler/vertical-pod-autoscaler/pkg/updater/inplace"
	"k8s.io/autoscaler/vertical-pod-autoscaler/pkg/updater/priority"
	"k8s.io/autoscaler/vertical-pod-autoscaler/pkg/updater/restriction"
	"k8s.io/autoscaler/vertical-pod-autoscaler/pkg/updater/utils"
	"k8s.io/autoscaler/vertical-pod-autoscaler/pkg/utils/annotations"
	"k8s.io/autoscaler/vertical-pod-autoscaler/pkg/utils/limitrange"
	"k8s.io/autoscaler/vertical-pod-autoscaler/pkg/utils/status"
	"k8s.io/autoscaler/vertical-pod-autoscaler/pkg/utils/test"
	vpa_api_util "k8s.io/autoscaler/vertical-pod-autoscaler/pkg/utils/vpa"
)

func parseLabelSelector(selector string) labels.Selector {
	labelSelector, _ := metav1.ParseToLabelSelector(selector)
	parsedSelector, _ := metav1.LabelSelectorAsSelector(labelSelector)
	return parsedSelector
}

// newVPAIndexer returns an indexer, as used by the updater, holding the given VPAs.
func newVPAIndexer(t testing.TB, vpas ...*vpa_types.VerticalPodAutoscaler) cache.Indexer {
	t.Helper()
	indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, vpa_api_util.VPAIndexers())
	for _, vpa := range vpas {
		if err := indexer.Add(vpa); err != nil {
			t.Fatal(err)
		}
	}
	return indexer
}

func TestRunOnce_Mode(t *testing.T) {
	tests := []struct {
		name                  string
		updateMode            vpa_types.UpdateMode
		shouldInPlaceFail     bool
		expectFetchCalls      bool
		expectedEvictionCount int
		expectedInPlacedCount int
		canEvict              bool
		canInPlaceUpdate      utils.InPlaceDecision
		isCPUBoostTest        bool
	}{
		{
			name:                  "with Auto mode",
			updateMode:            vpa_types.UpdateModeAuto, //nolint:staticcheck
			shouldInPlaceFail:     false,
			expectFetchCalls:      true,
			expectedEvictionCount: 5,
			expectedInPlacedCount: 0,
			canEvict:              true,
			canInPlaceUpdate:      utils.InPlaceApproved,
		},
		{
			name:                  "with Initial mode",
			updateMode:            vpa_types.UpdateModeInitial,
			shouldInPlaceFail:     false,
			expectFetchCalls:      false,
			expectedEvictionCount: 0,
			expectedInPlacedCount: 0,
			canEvict:              true,
			canInPlaceUpdate:      utils.InPlaceApproved,
		},
		{
			name:                  "with Off mode",
			updateMode:            vpa_types.UpdateModeOff,
			shouldInPlaceFail:     false,
			expectFetchCalls:      false,
			expectedEvictionCount: 0,
			expectedInPlacedCount: 0,
			canEvict:              true,
			canInPlaceUpdate:      utils.InPlaceApproved,
		},
		{
			name:                  "with InPlaceOrRecreate mode expecting in-place updates",
			updateMode:            vpa_types.UpdateModeInPlaceOrRecreate,
			shouldInPlaceFail:     false,
			expectFetchCalls:      true,
			expectedEvictionCount: 0,
			expectedInPlacedCount: 5,
			canEvict:              true,
			canInPlaceUpdate:      utils.InPlaceApproved,
		},
		{
			name:                  "with InPlaceOrRecreate mode expecting fallback to evictions",
			updateMode:            vpa_types.UpdateModeInPlaceOrRecreate,
			shouldInPlaceFail:     false,
			expectFetchCalls:      true,
			expectedEvictionCount: 5,
			expectedInPlacedCount: 0,
			canEvict:              true,
			canInPlaceUpdate:      utils.InPlaceEvict,
		},
		{
			name:                  "with InPlaceOrRecreate mode expecting no evictions or in-place",
			updateMode:            vpa_types.UpdateModeInPlaceOrRecreate,
			shouldInPlaceFail:     false,
			expectFetchCalls:      true,
			expectedEvictionCount: 0,
			expectedInPlacedCount: 0,
			canEvict:              false,
			canInPlaceUpdate:      utils.InPlaceDeferred,
		},
		{
			name:                  "with InPlaceOrRecreate mode and failed in-place update",
			updateMode:            vpa_types.UpdateModeInPlaceOrRecreate,
			shouldInPlaceFail:     true,
			expectFetchCalls:      true,
			expectedEvictionCount: 5, // All pods should be evicted after in-place update fails
			expectedInPlacedCount: 5, // All pods attempt in-place update first
			canEvict:              true,
			canInPlaceUpdate:      utils.InPlaceApproved,
		},
		{
			name:                  "with InPlaceOrRecreate mode and unboost",
			updateMode:            vpa_types.UpdateModeInPlaceOrRecreate,
			shouldInPlaceFail:     false,
			expectFetchCalls:      true,
			expectedEvictionCount: 0,
			expectedInPlacedCount: 0,
			canEvict:              true,
			canInPlaceUpdate:      utils.InPlaceApproved,
			isCPUBoostTest:        true,
		},
		{
			name:                  "with Recreate mode and unboost",
			updateMode:            vpa_types.UpdateModeRecreate,
			shouldInPlaceFail:     false,
			expectFetchCalls:      true,
			expectedEvictionCount: 0,
			expectedInPlacedCount: 0,
			canEvict:              true,
			canInPlaceUpdate:      utils.InPlaceApproved,
			isCPUBoostTest:        true,
		},
		{
			name:                  "with Auto mode and unboost",
			updateMode:            vpa_types.UpdateModeAuto, //nolint:staticcheck
			shouldInPlaceFail:     false,
			expectFetchCalls:      true,
			expectedEvictionCount: 0,
			expectedInPlacedCount: 0,
			canEvict:              true,
			canInPlaceUpdate:      utils.InPlaceApproved,
			isCPUBoostTest:        true,
		},
		{
			name:                  "with InPlaceOrRecreate mode and unboost and In-place fails",
			updateMode:            vpa_types.UpdateModeInPlaceOrRecreate,
			shouldInPlaceFail:     true,
			expectFetchCalls:      true,
			expectedEvictionCount: 0,
			expectedInPlacedCount: 0,
			canEvict:              true,
			canInPlaceUpdate:      utils.InPlaceApproved,
			isCPUBoostTest:        true,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			testRunOnceBase(
				t,
				tc.updateMode,
				tc.shouldInPlaceFail,
				newFakeValidator(true),
				tc.expectFetchCalls,
				tc.expectedEvictionCount,
				tc.expectedInPlacedCount,
				tc.canInPlaceUpdate,
				tc.isCPUBoostTest,
				nil,
			)
		})
	}
}

func TestRunOnce_Status(t *testing.T) {
	tests := []struct {
		name                  string
		statusValidator       status.Validator
		expectFetchCalls      bool
		expectedEvictionCount int
		expectedInPlacedCount int
	}{
		{
			name:                  "with valid status",
			statusValidator:       newFakeValidator(true),
			expectFetchCalls:      true,
			expectedEvictionCount: 5,
			expectedInPlacedCount: 0,
		},
		{
			name:                  "with invalid status",
			statusValidator:       newFakeValidator(false),
			expectFetchCalls:      false,
			expectedEvictionCount: 0,
			expectedInPlacedCount: 0,
		},
		{
			name:                  "with status check error",
			statusValidator:       newFakeValidatorErr(errors.New("failed to get status")),
			expectFetchCalls:      false,
			expectedEvictionCount: 0,
			expectedInPlacedCount: 0,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			testRunOnceBase(
				t,
				vpa_types.UpdateModeRecreate,
				false,
				tc.statusValidator,
				tc.expectFetchCalls,
				tc.expectedEvictionCount,
				tc.expectedInPlacedCount,
				utils.InPlaceApproved,
				false,
				nil,
			)
		})
	}
}

func TestRunOnce_InitialDelay(t *testing.T) {
	featuregatetesting.SetFeatureGateDuringTest(t, features.MutableFeatureGate, features.InPlace, true)
	tests := []struct {
		name                  string
		updateMode            vpa_types.UpdateMode
		created               time.Time
		featureEnabled        bool
		expectFetchCalls      bool
		expectedEvictionCount int
		expectedInPlacedCount int
	}{
		{
			name:                  "inside the window",
			updateMode:            vpa_types.UpdateModeRecreate,
			created:               time.Now(),
			featureEnabled:        true,
			expectFetchCalls:      true,
			expectedEvictionCount: 0,
			expectedInPlacedCount: 0,
		},
		{
			name:                  "after the window",
			updateMode:            vpa_types.UpdateModeRecreate,
			created:               time.Now().Add(-2 * time.Hour),
			featureEnabled:        true,
			expectFetchCalls:      true,
			expectedEvictionCount: 5,
			expectedInPlacedCount: 0,
		},
		{
			name:                  "inside the window, feature disabled",
			updateMode:            vpa_types.UpdateModeRecreate,
			created:               time.Now(),
			featureEnabled:        false,
			expectFetchCalls:      true,
			expectedEvictionCount: 5,
			expectedInPlacedCount: 0,
		},
		{
			name:                  "inside the window, InPlaceOrRecreate mode",
			updateMode:            vpa_types.UpdateModeInPlaceOrRecreate,
			created:               time.Now(),
			featureEnabled:        true,
			expectFetchCalls:      true,
			expectedEvictionCount: 0,
			expectedInPlacedCount: 0,
		},
		{
			name:                  "after the window, InPlaceOrRecreate mode",
			updateMode:            vpa_types.UpdateModeInPlaceOrRecreate,
			created:               time.Now().Add(-2 * time.Hour),
			featureEnabled:        true,
			expectFetchCalls:      true,
			expectedEvictionCount: 0,
			expectedInPlacedCount: 5,
		},
		{
			name:                  "inside the window, InPlace mode",
			updateMode:            vpa_types.UpdateModeInPlace,
			created:               time.Now(),
			featureEnabled:        true,
			expectFetchCalls:      true,
			expectedEvictionCount: 0,
			expectedInPlacedCount: 0,
		},
		{
			name:                  "after the window, InPlace mode",
			updateMode:            vpa_types.UpdateModeInPlace,
			created:               time.Now().Add(-2 * time.Hour),
			featureEnabled:        true,
			expectFetchCalls:      true,
			expectedEvictionCount: 0,
			expectedInPlacedCount: 5,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			featuregatetesting.SetFeatureGateDuringTest(t, features.MutableFeatureGate, features.VPAInitialDelay, tc.featureEnabled)
			testRunOnceBase(
				t,
				tc.updateMode,
				false,
				newFakeValidator(true),
				tc.expectFetchCalls,
				tc.expectedEvictionCount,
				tc.expectedInPlacedCount,
				utils.InPlaceApproved,
				false,
				func(vpa *vpa_types.VerticalPodAutoscaler) {
					vpa.CreationTimestamp = metav1.NewTime(tc.created)
					vpa.Spec.UpdatePolicy.InitialDelaySeconds = new(int32(3600))
				},
			)
		})
	}
}

func testRunOnceBase(
	t *testing.T,
	updateMode vpa_types.UpdateMode,
	shouldInPlaceFail bool,
	statusValidator status.Validator,
	expectFetchCalls bool,
	expectedEvictionCount int,
	expectedInPlacedCount int,
	canInPlaceUpdate utils.InPlaceDecision,
	isCPUBoostTest bool,
	modifyVpa func(*vpa_types.VerticalPodAutoscaler),
) {
	featuregatetesting.SetFeatureGateDuringTest(t, features.MutableFeatureGate, features.CPUStartupBoost, true)
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	replicas := int32(5)
	livePods := 5
	labels := map[string]string{"app": "testingApp"}
	selector := parseLabelSelector("app = testingApp")
	containerName := "container1"
	rc := corev1.ReplicationController{
		TypeMeta: metav1.TypeMeta{
			Kind:       "ReplicationController",
			APIVersion: "apps/v1",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:      "rc",
			Namespace: "default",
		},
		Spec: corev1.ReplicationControllerSpec{
			Replicas: &replicas,
		},
	}
	pods := make([]*corev1.Pod, livePods)
	eviction := &test.PodsEvictionRestrictionMock{}
	inplace := &test.PodsInPlaceRestrictionMock{}

	vpaObj := test.VerticalPodAutoscaler().
		WithContainer(containerName).
		WithTarget("2", "200M").
		WithMinAllowed(containerName, "1", "100M").
		WithMaxAllowed(containerName, "3", "1G").
		WithTargetRef(&autoscalingv1.CrossVersionObjectReference{
			Kind:       rc.Kind,
			Name:       rc.Name,
			APIVersion: rc.APIVersion,
		}).
		Get()

	for i := range pods {
		pods[i] = test.Pod().WithName("test_"+strconv.Itoa(i)).
			AddContainer(test.Container().WithName(containerName).WithCPURequest(resource.MustParse("1")).WithMemRequest(resource.MustParse("100M")).Get()).
			WithCreator(&rc.ObjectMeta, &rc.TypeMeta).
			Get()

		pods[i].Labels = labels
		if isCPUBoostTest {
			pods[i].Annotations = map[string]string{
				annotations.GetStartupCPUBoostAnnotationKey(containerName): "",
			}
			pods[i].Status.Conditions = []corev1.PodCondition{
				{
					Type:   corev1.PodReady,
					Status: corev1.ConditionTrue,
				},
			}
		}

		if !isCPUBoostTest {
			inplace.On("CanInPlaceUpdate", pods[i]).Return(canInPlaceUpdate)
			eviction.On("CanEvict", pods[i]).Return(true)
		} else {
			inplace.On("CanUnboost", pods[i], vpaObj).Return(isCPUBoostTest)
		}
		if shouldInPlaceFail {
			inplace.On("InPlaceUpdate", pods[i], nil).Return(errors.New("in-place update failed"))
		} else {
			inplace.On("InPlaceUpdate", pods[i], nil).Return(nil)
		}

		eviction.On("Evict", pods[i], nil).Return(nil)
	}

	factory := &restriction.FakePodsRestrictionFactory{
		Eviction: eviction,
		InPlace:  inplace,
	}

	podLister := &test.PodListerMock{}
	podLister.On("List").Return(pods, nil)

	vpaObj.Spec.UpdatePolicy = &vpa_types.PodUpdatePolicy{UpdateMode: &updateMode}
	if modifyVpa != nil {
		modifyVpa(vpaObj)
	}
	if isCPUBoostTest {
		durationSeconds := int32(60)
		cpuStartupBoost := &vpa_types.GenericStartupBoost{
			Type:            vpa_types.FactorStartupBoostType,
			DurationSeconds: &durationSeconds,
		}
		vpaObj.Spec.StartupBoost = &vpa_types.StartupBoost{
			CPU: cpuStartupBoost,
		}
	}

	mockSelectorFetcher := target_mock.NewMockVpaTargetSelectorFetcher(ctrl)

	updater := &updater{
		vpaIndexer:                   newVPAIndexer(t, vpaObj),
		podLister:                    podLister,
		restrictionFactory:           factory,
		evictionRateLimiter:          rate.NewLimiter(rate.Inf, 0),
		inPlaceRateLimiter:           rate.NewLimiter(rate.Inf, 0),
		evictionAdmission:            priority.NewDefaultPodEvictionAdmission(),
		recommendationProcessor:      &test.FakeRecommendationProcessor{},
		selectorFetcher:              mockSelectorFetcher,
		controllerFetcher:            controllerfetcher.FakeControllerFetcher{},
		useAdmissionControllerStatus: true,
		statusValidator:              statusValidator,
		priorityProcessor:            priority.NewProcessor(),
	}

	if expectFetchCalls {
		mockSelectorFetcher.EXPECT().Fetch(gomock.Eq(vpaObj)).Return(selector, nil)
	}
	updater.RunOnce(context.Background())
	eviction.AssertNumberOfCalls(t, "Evict", expectedEvictionCount)
	inplace.AssertNumberOfCalls(t, "InPlaceUpdate", expectedInPlacedCount)
}

// TestRunOnce_MultipleVPAs tests that if multiple VPAs target the same Pod and only one of them is 'active' (does NOT have `spec.updateMode: Off`):
// - the applied recommendation is always the one from the 'active' VPA
// - the 'active' VPA is always selected as the 'controlling' VPA for the Pod
func TestRunOnce_MultipleVPAs(t *testing.T) {
	featuregatetesting.SetFeatureGateDuringTest(t, features.MutableFeatureGate, features.InPlace, true)
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	podLabels := map[string]string{"app": "test"}
	selector := parseLabelSelector("app = test")
	containerName := "test"
	replicas := int32(1)
	rs := appsv1.ReplicaSet{
		TypeMeta: metav1.TypeMeta{
			Kind:       "ReplicaSet",
			APIVersion: "apps/v1",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:      "rs",
			Namespace: "default",
		},
		Spec: appsv1.ReplicaSetSpec{
			Replicas: &replicas,
		},
	}

	pod := test.Pod().WithName("test-pod").
		AddContainer(test.Container().WithName(containerName).
			WithCPURequest(resource.MustParse("1")).
			WithMemRequest(resource.MustParse("100M")).
			WithCPULimit(resource.MustParse("1")).
			WithMemLimit(resource.MustParse("100M")).Get()).
		WithLabels(podLabels).
		WithCreator(&rs.ObjectMeta, &rs.TypeMeta).
		Get()

	targetRef := &autoscalingv1.CrossVersionObjectReference{
		Kind:       rs.Kind,
		Name:       rs.Name,
		APIVersion: rs.APIVersion,
	}

	// If multiple VPAs match a Pod, a 'controlling' VPA is selected using VPA
	// timestamps.
	// The selector should be given a list that does NOT include any VPAs with
	// `updateMode: Off` and no startup boost, so the test here would catch if
	// that logic changed.
	now := time.Now()
	vpaInPlace := test.VerticalPodAutoscaler().
		WithName("vpa-in-place").
		WithNamespace("default").
		WithCreationTimestamp(now).
		WithContainer(containerName).
		WithUpdateMode(vpa_types.UpdateModeInPlace).
		WithTarget("3", "300M").
		WithTargetRef(targetRef).
		Get()

	vpaOff1 := test.VerticalPodAutoscaler().
		WithName("vpa-off-1").
		WithNamespace("default").
		WithCreationTimestamp(now.Add(-time.Hour)). // older than the InPlace VPA
		WithContainer(containerName).
		WithUpdateMode(vpa_types.UpdateModeOff).
		WithTarget("9", "900M").
		WithTargetRef(targetRef).
		Get()

	vpaOff2 := test.VerticalPodAutoscaler().
		WithName("vpa-off-2").
		WithNamespace("default").
		WithCreationTimestamp(now). // timestamp matches the InPlace VPA
		WithContainer(containerName).
		WithUpdateMode(vpa_types.UpdateModeOff).
		WithTarget("5", "500M").
		WithTargetRef(targetRef).
		Get()

	vpaOff3 := test.VerticalPodAutoscaler().
		WithName("vpa-off-3").
		WithNamespace("default").
		WithCreationTimestamp(now.Add(time.Hour)). // newer than the InPlace VPA
		WithContainer(containerName).
		WithUpdateMode(vpa_types.UpdateModeOff).
		WithTarget("7", "700M").
		WithTargetRef(targetRef).
		Get()

	kubeClient := fake.NewSimpleClientset(pod)

	informerFactory := informers.NewSharedInformerFactory(kubeClient, 0)
	require.NoError(t, informerFactory.Apps().V1().ReplicaSets().Informer().GetStore().Add(&rs))

	limitRangeCalculator := limitrange.NewNoopLimitsCalculator()
	recommendationProvider := recommendation.NewProvider(limitRangeCalculator, vpa_api_util.NewCappingRecommendationProcessor(limitRangeCalculator))
	calculators := []patch.Calculator{inplace.NewResourceInPlaceUpdatesCalculator(recommendationProvider)}
	restrictionFactory := restriction.NewPodsRestrictionFactory(kubeClient, informerFactory, 0, 0, calculators, false)

	podLister := &test.PodListerMock{}
	podLister.On("List").Return([]*corev1.Pod{pod}, nil)

	mockSelectorFetcher := target_mock.NewMockVpaTargetSelectorFetcher(ctrl)
	mockSelectorFetcher.EXPECT().Fetch(gomock.Eq(vpaInPlace)).Return(selector, nil)

	u := &updater{
		vpaIndexer:                   newVPAIndexer(t, vpaInPlace, vpaOff1, vpaOff2, vpaOff3),
		podLister:                    podLister,
		restrictionFactory:           restrictionFactory,
		evictionRateLimiter:          rate.NewLimiter(rate.Inf, 0),
		inPlaceRateLimiter:           rate.NewLimiter(rate.Inf, 0),
		evictionAdmission:            priority.NewDefaultPodEvictionAdmission(),
		recommendationProcessor:      &test.FakeRecommendationProcessor{},
		selectorFetcher:              mockSelectorFetcher,
		controllerFetcher:            controllerfetcher.FakeControllerFetcher{},
		useAdmissionControllerStatus: true,
		statusValidator:              newFakeValidator(true),
		priorityProcessor:            priority.NewProcessor(),
		eventRecorder:                record.NewFakeRecorder(10),
	}

	u.RunOnce(context.Background())

	updatedPod, err := kubeClient.CoreV1().Pods("default").Get(context.Background(), pod.Name, metav1.GetOptions{})
	require.NoError(t, err)

	// Test that the Pod got patched with the recommendation from the VPA with `updateMode: InPlace`.
	wantResources := vpaInPlace.Status.Recommendation.ContainerRecommendations[0].Target

	gotRequests := updatedPod.Spec.Containers[0].Resources.Requests
	test.AssertResourceListEqual(t, "requests", wantResources, gotRequests)

	gotLimits := updatedPod.Spec.Containers[0].Resources.Limits
	test.AssertResourceListEqual(t, "limits", wantResources, gotLimits)
}

func TestRunOnceNotingToProcess(t *testing.T) {
	eviction := &test.PodsEvictionRestrictionMock{}
	inplace := &test.PodsInPlaceRestrictionMock{}
	factory := &restriction.FakePodsRestrictionFactory{
		Eviction: eviction,
		InPlace:  inplace,
	}
	podLister := &test.PodListerMock{}

	updater := &updater{
		vpaIndexer:                   newVPAIndexer(t),
		podLister:                    podLister,
		restrictionFactory:           factory,
		evictionRateLimiter:          rate.NewLimiter(rate.Inf, 0),
		inPlaceRateLimiter:           rate.NewLimiter(rate.Inf, 0),
		evictionAdmission:            priority.NewDefaultPodEvictionAdmission(),
		recommendationProcessor:      &test.FakeRecommendationProcessor{},
		useAdmissionControllerStatus: true,
		statusValidator:              newFakeValidator(true),
	}
	updater.RunOnce(context.Background())
}

func TestGetRateLimiter(t *testing.T) {
	cases := []struct {
		rateLimit       float64
		rateLimitBurst  int
		expectedLimiter *rate.Limiter
	}{
		{0.0, 1, rate.NewLimiter(rate.Inf, 0)},
		{-1.0, 2, rate.NewLimiter(rate.Inf, 0)},
		{10.0, 3, rate.NewLimiter(rate.Limit(10), 3)},
	}
	for _, tc := range cases {
		limiter := getRateLimiter(tc.rateLimit, tc.rateLimitBurst)
		assert.Equal(t, tc.expectedLimiter.Burst(), limiter.Burst())
		assert.InDelta(t, float64(tc.expectedLimiter.Limit()), float64(limiter.Limit()), 1e-6)
	}
}

type fakeValidator struct {
	isValid bool
	err     error
}

func newFakeValidator(isValid bool) status.Validator {
	return &fakeValidator{isValid: isValid}
}

func newFakeValidatorErr(err error) status.Validator {
	return &fakeValidator{err: err}
}

func (f *fakeValidator) IsStatusValid(ctx context.Context, statusTimeout time.Duration) (bool, error) {
	return f.isValid, f.err
}

func TestRunOnceIgnoreNamespaceMatchingPods(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	replicas := int32(5)
	livePods := 5
	labels := map[string]string{"app": "testingApp"}
	selector := parseLabelSelector("app = testingApp")

	containerName := "container1"
	rc := corev1.ReplicationController{
		TypeMeta: metav1.TypeMeta{
			Kind:       "ReplicationController",
			APIVersion: "apps/v1",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:      "rc",
			Namespace: "default",
		},
		Spec: corev1.ReplicationControllerSpec{
			Replicas: &replicas,
		},
	}
	pods := make([]*corev1.Pod, livePods)
	eviction := &test.PodsEvictionRestrictionMock{}
	inplace := &test.PodsInPlaceRestrictionMock{}
	for i := range pods {
		pods[i] = test.Pod().WithName("test_"+strconv.Itoa(i)).
			AddContainer(test.Container().WithName(containerName).WithCPURequest(resource.MustParse("1")).WithMemRequest(resource.MustParse("100M")).Get()).
			WithCreator(&rc.ObjectMeta, &rc.TypeMeta).
			Get()

		pods[i].Labels = labels
		eviction.On("CanEvict", pods[i]).Return(true)
		eviction.On("Evict", pods[i], nil).Return(nil)
	}

	factory := &restriction.FakePodsRestrictionFactory{
		Eviction: eviction,
		InPlace:  inplace,
	}

	podLister := &test.PodListerMock{}
	podLister.On("List").Return(pods, nil)
	targetRef := &autoscalingv1.CrossVersionObjectReference{
		Kind:       rc.Kind,
		Name:       rc.Name,
		APIVersion: rc.APIVersion,
	}

	vpaObj := test.VerticalPodAutoscaler().
		WithNamespace("default").
		WithContainer(containerName).
		WithTarget("2", "200M").
		WithMinAllowed(containerName, "1", "100M").
		WithMaxAllowed(containerName, "3", "1G").
		WithTargetRef(targetRef).
		Get()

	mockSelectorFetcher := target_mock.NewMockVpaTargetSelectorFetcher(ctrl)
	mockSelectorFetcher.EXPECT().Fetch(gomock.Eq(vpaObj)).Return(selector, nil)

	updater := &updater{
		vpaIndexer:                   newVPAIndexer(t, vpaObj),
		podLister:                    podLister,
		restrictionFactory:           factory,
		evictionRateLimiter:          rate.NewLimiter(rate.Inf, 0),
		inPlaceRateLimiter:           rate.NewLimiter(rate.Inf, 0),
		evictionAdmission:            priority.NewDefaultPodEvictionAdmission(),
		recommendationProcessor:      &test.FakeRecommendationProcessor{},
		selectorFetcher:              mockSelectorFetcher,
		controllerFetcher:            controllerfetcher.FakeControllerFetcher{},
		useAdmissionControllerStatus: true,
		priorityProcessor:            priority.NewProcessor(),
		ignoredNamespaces:            []string{"not-default"},
		statusValidator:              newFakeValidator(true),
	}

	updater.RunOnce(context.Background())
	eviction.AssertNumberOfCalls(t, "Evict", 5)
}

func TestRunOnceIgnoreNamespaceMatching(t *testing.T) {
	eviction := &test.PodsEvictionRestrictionMock{}
	vpaObj := test.VerticalPodAutoscaler().
		WithNamespace("default").
		WithContainer("container").Get()

	updater := &updater{
		vpaIndexer:        newVPAIndexer(t, vpaObj),
		ignoredNamespaces: []string{"default"},
	}

	updater.RunOnce(context.Background())
	eviction.AssertNumberOfCalls(t, "Evict", 0)
	eviction.AssertNumberOfCalls(t, "InPlaceUpdate", 0)
}

func TestNewEventRecorder(t *testing.T) {
	testCases := []struct {
		name    string
		reason  string
		object  runtime.Object
		message string
		kind    string
		version string
	}{
		{
			name:    "pod",
			reason:  "EvictedByVPA",
			object:  &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "test-pod", Namespace: "default"}},
			message: "Evicted pod",
			kind:    "Pod",
			version: "v1",
		},
		{
			name:    "vpa",
			reason:  "EvictedPod",
			object:  &vpa_types.VerticalPodAutoscaler{ObjectMeta: metav1.ObjectMeta{Name: "test-vpa", Namespace: "default"}},
			message: "Evicted pod",
			kind:    "VerticalPodAutoscaler",
			version: "autoscaling.k8s.io/v1",
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			fakeClient := fake.NewClientset()
			er := newEventRecorder(fakeClient)
			er.Event(tc.object, corev1.EventTypeNormal, tc.reason, tc.message)

			var events *corev1.EventList
			require.Eventually(t, func() bool {
				var err error
				events, err = fakeClient.CoreV1().Events("default").List(context.Background(), metav1.ListOptions{})
				return err == nil && len(events.Items) == 1
			}, 5*time.Second, 100*time.Millisecond)

			event := events.Items[0]
			assert.Equal(t, tc.reason, event.Reason)
			assert.Equal(t, tc.message, event.Message)
			assert.Equal(t, corev1.EventTypeNormal, event.Type)
			assert.Equal(t, "vpa-updater", event.Source.Component)
			assert.Equal(t, tc.kind, event.InvolvedObject.Kind)
			assert.Equal(t, tc.version, event.InvolvedObject.APIVersion)
			assert.Equal(t, tc.object.(metav1.Object).GetName(), event.InvolvedObject.Name)
			assert.Equal(t, "default", event.InvolvedObject.Namespace)
		})
	}
}

func TestNewEventRecorderDoesNotModifyClientScheme(t *testing.T) {
	knownTypes := maps.Clone(vpa_scheme.Scheme.AllKnownTypes())
	gvk := vpa_types.SchemeGroupVersion.WithKind("VerticalPodAutoscaler")
	_, err := vpa_scheme.Scheme.New(gvk)
	require.NoError(t, err)

	started := make(chan struct{})
	stop := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		close(started)
		for {
			select {
			case <-stop:
				done <- nil
				return
			default:
				if _, err := vpa_scheme.Scheme.New(gvk); err != nil {
					done <- err
					return
				}
			}
		}
	}()
	<-started
	newEventRecorder(fake.NewClientset())
	close(stop)
	require.NoError(t, <-done)
	assert.Equal(t, knownTypes, vpa_scheme.Scheme.AllKnownTypes(), "recorder must not modify the VPA client scheme")
}

func TestLogDeprecationWarnings(t *testing.T) {
	tests := []struct {
		name             string
		updateMode       *vpa_types.UpdateMode
		updatePolicy     *vpa_types.PodUpdatePolicy
		shouldLogWarning bool
	}{
		{
			name:             "Auto mode should trigger deprecation warning logic",
			updateMode:       &[]vpa_types.UpdateMode{vpa_types.UpdateModeAuto}[0], //nolint:staticcheck
			shouldLogWarning: true,
		},
		{
			name:             "Recreate mode should not trigger warning logic",
			updateMode:       &[]vpa_types.UpdateMode{vpa_types.UpdateModeRecreate}[0],
			shouldLogWarning: false,
		},
		{
			name:             "Initial mode should not trigger warning logic",
			updateMode:       &[]vpa_types.UpdateMode{vpa_types.UpdateModeInitial}[0],
			shouldLogWarning: false,
		},
		{
			name:             "nil update policy should not trigger warning logic",
			updatePolicy:     nil,
			shouldLogWarning: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var updatePolicy *vpa_types.PodUpdatePolicy
			if tc.updatePolicy != nil {
				updatePolicy = tc.updatePolicy
			} else if tc.updateMode != nil {
				updatePolicy = &vpa_types.PodUpdatePolicy{
					UpdateMode: tc.updateMode,
				}
			}

			vpa := &vpa_types.VerticalPodAutoscaler{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-vpa",
					Namespace: "default",
				},
				Spec: vpa_types.VerticalPodAutoscalerSpec{
					UpdatePolicy: updatePolicy,
				},
			}

			shouldLogWarning := vpa.Spec.UpdatePolicy != nil &&
				vpa.Spec.UpdatePolicy.UpdateMode != nil &&
				*vpa.Spec.UpdatePolicy.UpdateMode == vpa_types.UpdateModeAuto //nolint:staticcheck

			assert.Equal(t, tc.shouldLogWarning, shouldLogWarning,
				"Expected shouldLogWarning=%v for test case %s", tc.shouldLogWarning, tc.name)

			// Call the function to ensure it doesn't panic
			logDeprecationWarnings(vpa)
		})
	}
}

func TestInfeasibleAttempts(t *testing.T) {
	containerName := "container1"
	pod1 := test.Pod().WithName("pod1").WithUID("pod1").AddContainer(test.Container().WithName(containerName).Get()).Get()
	pod2 := test.Pod().WithName("pod2").WithUID("pod2").AddContainer(test.Container().WithName(containerName).Get()).Get()

	vpa := test.VerticalPodAutoscaler().WithContainer(containerName).Get()

	// Initialize updater with required fields for these functions
	u := &updater{
		recommendationProcessor: &test.FakeRecommendationProcessor{},
		infeasibleAttempts:      make(map[types.UID]*vpa_types.RecommendedPodResources),
	}

	t.Run("recordInfeasibleAttempt stores recommendation", func(t *testing.T) {
		u.recordInfeasibleAttempt(pod1, vpa)
		u.recordInfeasibleAttempt(pod2, vpa)
		assert.Len(t, u.infeasibleAttempts, 2)
		assert.Contains(t, u.infeasibleAttempts, pod1.UID)
		assert.Contains(t, u.infeasibleAttempts, pod2.UID)
	})

	t.Run("cleanupStaleInfeasibleAttempts removes old pods", func(t *testing.T) {
		// Only pod1 is "live" now
		livePodUIDs := set.New(pod1.UID)
		u.cleanupStaleInfeasibleAttempts(livePodUIDs)
		// pod1 should stay, pod2 should be deleted
		assert.Len(t, u.infeasibleAttempts, 1)
		assert.Contains(t, u.infeasibleAttempts, pod1.UID)
		assert.NotContains(t, u.infeasibleAttempts, pod2.UID)
	})

	t.Run("cleanupStaleInfeasibleAttempts clears all if none live", func(t *testing.T) {
		u.cleanupStaleInfeasibleAttempts(set.New[types.UID]())
		assert.Empty(t, u.infeasibleAttempts)
	})
}

func TestRunOnce_AutoUnboostThenEvict(t *testing.T) {
	featuregatetesting.SetFeatureGateDuringTest(t, features.MutableFeatureGate, features.CPUStartupBoost, true)
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	replicas := int32(5)
	livePods := 5
	labels := map[string]string{"app": "testingApp"}
	selector := parseLabelSelector("app = testingApp")
	containerName := "container1"
	rc := corev1.ReplicationController{
		TypeMeta: metav1.TypeMeta{
			Kind:       "ReplicationController",
			APIVersion: "apps/v1",
		},
		ObjectMeta: metav1.ObjectMeta{Name: "rc", Namespace: "default"},
		Spec:       corev1.ReplicationControllerSpec{Replicas: &replicas},
	}
	pods := make([]*corev1.Pod, livePods)
	vpaObj := test.VerticalPodAutoscaler().
		WithContainer(containerName).
		WithTarget("2", "200M").
		WithMinAllowed(containerName, "1", "100M").
		WithMaxAllowed(containerName, "3", "1G").
		WithTargetRef(&autoscalingv1.CrossVersionObjectReference{Kind: rc.Kind, Name: rc.Name, APIVersion: rc.APIVersion}).
		WithCPUStartupBoost(vpa_types.FactorStartupBoostType, nil, nil, 60).
		Get()

	for i := range pods {
		pods[i] = test.Pod().WithName("test_"+strconv.Itoa(i)).
			AddContainer(test.Container().WithName(containerName).WithCPURequest(resource.MustParse("1")).WithMemRequest(resource.MustParse("100M")).Get()).
			WithCreator(&rc.ObjectMeta, &rc.TypeMeta).
			Get()
		pods[i].Labels = labels
	}

	eviction := &test.PodsEvictionRestrictionMock{}
	inplace := &test.PodsInPlaceRestrictionMock{}
	factory := &restriction.FakePodsRestrictionFactory{Eviction: eviction, InPlace: inplace}
	podLister := &test.PodListerMock{}
	mockSelectorFetcher := target_mock.NewMockVpaTargetSelectorFetcher(ctrl)

	updater := &updater{
		vpaIndexer:                   newVPAIndexer(t, vpaObj),
		podLister:                    podLister,
		restrictionFactory:           factory,
		evictionRateLimiter:          rate.NewLimiter(rate.Inf, 0),
		inPlaceRateLimiter:           rate.NewLimiter(rate.Inf, 0),
		evictionAdmission:            priority.NewDefaultPodEvictionAdmission(),
		recommendationProcessor:      &test.FakeRecommendationProcessor{},
		selectorFetcher:              mockSelectorFetcher,
		controllerFetcher:            controllerfetcher.FakeControllerFetcher{},
		useAdmissionControllerStatus: true,
		statusValidator:              newFakeValidator(true),
		priorityProcessor:            priority.NewProcessor(),
	}

	// Cycle 1: Pods have boost annotations — RunOnce skips them (handled by queue worker)
	for i := range pods {
		pods[i].Annotations = map[string]string{annotations.GetStartupCPUBoostAnnotationKey(containerName): ""}
		pods[i].Status.Conditions = []corev1.PodCondition{
			{
				Type:   corev1.PodReady,
				Status: corev1.ConditionTrue,
			},
		}
	}
	podLister.On("List").Return(pods, nil).Once()
	mockSelectorFetcher.EXPECT().Fetch(gomock.Eq(vpaObj)).Return(selector, nil)

	updater.RunOnce(context.Background())
	inplace.AssertNumberOfCalls(t, "InPlaceUpdate", 0)
	eviction.AssertNumberOfCalls(t, "Evict", 0)

	// Cycle 2: Boost annotations removed — pods go through normal eviction path
	for i := range pods {
		pods[i].Annotations = nil
		eviction.On("CanEvict", pods[i]).Return(true)
		eviction.On("Evict", pods[i], nil).Return(nil)
	}
	podLister.On("List").Return(pods, nil).Once()
	mockSelectorFetcher.EXPECT().Fetch(gomock.Eq(vpaObj)).Return(selector, nil)

	updater.RunOnce(context.Background())
	inplace.AssertNumberOfCalls(t, "InPlaceUpdate", 0)
	eviction.AssertNumberOfCalls(t, "Evict", 5)
}

func TestRunOnce_AutoUnboostThenInPlace(t *testing.T) {
	featuregatetesting.SetFeatureGateDuringTest(t, features.MutableFeatureGate, features.CPUStartupBoost, true)
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	replicas := int32(5)
	livePods := 5
	labels := map[string]string{"app": "testingApp"}
	selector := parseLabelSelector("app = testingApp")
	containerName := "container1"
	rc := corev1.ReplicationController{
		TypeMeta: metav1.TypeMeta{
			Kind:       "ReplicationController",
			APIVersion: "apps/v1",
		},
		ObjectMeta: metav1.ObjectMeta{Name: "rc", Namespace: "default"},
		Spec:       corev1.ReplicationControllerSpec{Replicas: &replicas},
	}
	pods := make([]*corev1.Pod, livePods)
	vpaObj := test.VerticalPodAutoscaler().
		WithContainer(containerName).
		WithUpdateMode(vpa_types.UpdateModeInPlaceOrRecreate).
		WithTarget("2", "200M").
		WithMinAllowed(containerName, "1", "100M").
		WithMaxAllowed(containerName, "3", "1G").
		WithTargetRef(&autoscalingv1.CrossVersionObjectReference{Kind: rc.Kind, Name: rc.Name, APIVersion: rc.APIVersion}).
		WithCPUStartupBoost(vpa_types.FactorStartupBoostType, nil, nil, 60).
		Get()

	for i := range pods {
		pods[i] = test.Pod().WithName("test_"+strconv.Itoa(i)).
			AddContainer(test.Container().WithName(containerName).WithCPURequest(resource.MustParse("1")).WithMemRequest(resource.MustParse("100M")).Get()).
			WithCreator(&rc.ObjectMeta, &rc.TypeMeta).
			Get()
		pods[i].Labels = labels
	}

	eviction := &test.PodsEvictionRestrictionMock{}
	inplace := &test.PodsInPlaceRestrictionMock{}
	factory := &restriction.FakePodsRestrictionFactory{Eviction: eviction, InPlace: inplace}
	podLister := &test.PodListerMock{}
	mockSelectorFetcher := target_mock.NewMockVpaTargetSelectorFetcher(ctrl)

	updater := &updater{
		vpaIndexer:                   newVPAIndexer(t, vpaObj),
		podLister:                    podLister,
		restrictionFactory:           factory,
		evictionRateLimiter:          rate.NewLimiter(rate.Inf, 0),
		inPlaceRateLimiter:           rate.NewLimiter(rate.Inf, 0),
		evictionAdmission:            priority.NewDefaultPodEvictionAdmission(),
		recommendationProcessor:      &test.FakeRecommendationProcessor{},
		selectorFetcher:              mockSelectorFetcher,
		controllerFetcher:            controllerfetcher.FakeControllerFetcher{},
		useAdmissionControllerStatus: true,
		statusValidator:              newFakeValidator(true),
		priorityProcessor:            priority.NewProcessor(),
	}

	// Cycle 1: Pods have boost annotations — RunOnce skips them (handled by queue worker)
	for i := range pods {
		pods[i].Annotations = map[string]string{annotations.GetStartupCPUBoostAnnotationKey(containerName): ""}
		pods[i].Status.Conditions = []corev1.PodCondition{
			{
				Type:   corev1.PodReady,
				Status: corev1.ConditionTrue,
			},
		}
	}
	podLister.On("List").Return(pods, nil).Once()
	mockSelectorFetcher.EXPECT().Fetch(gomock.Eq(vpaObj)).Return(selector, nil)

	updater.RunOnce(context.Background())
	inplace.AssertNumberOfCalls(t, "InPlaceUpdate", 0)
	eviction.AssertNumberOfCalls(t, "Evict", 0)

	// Cycle 2: Boost annotations removed — pods go through normal in-place update path
	for i := range pods {
		pods[i].Annotations = nil
		inplace.On("CanInPlaceUpdate", pods[i]).Return(utils.InPlaceApproved)
		inplace.On("InPlaceUpdate", pods[i], nil).Return(nil)
	}
	podLister.On("List").Return(pods, nil).Once()
	mockSelectorFetcher.EXPECT().Fetch(gomock.Eq(vpaObj)).Return(selector, nil)

	updater.RunOnce(context.Background())
	inplace.AssertNumberOfCalls(t, "InPlaceUpdate", 5)
	eviction.AssertNumberOfCalls(t, "Evict", 0)
}

func TestIsInfeasibleError(t *testing.T) {
	makeStatusErr := func(reason metav1.StatusReason, causeType metav1.CauseType) error {
		return &apierrors.StatusError{
			ErrStatus: metav1.Status{
				Reason: reason,
				Details: &metav1.StatusDetails{
					Causes: []metav1.StatusCause{
						{Type: causeType},
					},
				},
			},
		}
	}

	tests := []struct {
		name string
		err  error
		want bool
	}{
		{
			name: "NodeCapacity cause returns true",
			err:  makeStatusErr(metav1.StatusReasonForbidden, "NodeCapacity"),
			want: true,
		},
		{
			name: "Forbidden with unknown cause returns false",
			err:  makeStatusErr(metav1.StatusReasonForbidden, "SomethingElse"),
			want: false,
		},
		{
			name: "Non-Forbidden status error returns false",
			err:  makeStatusErr(metav1.StatusReasonNotFound, "NodeCapacity"),
			want: false,
		},
		{
			name: "Plain error returns false",
			err:  errors.New("plain error"),
			want: false,
		},
		{
			name: "Nil error returns false",
			err:  nil,
			want: false,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, isInfeasibleError(tc.err))
		})
	}
}

type podNamespaceListerStub struct {
	pods []*corev1.Pod
}

func (s *podNamespaceListerStub) List(_ labels.Selector) ([]*corev1.Pod, error) {
	return s.pods, nil
}

func (s *podNamespaceListerStub) Get(name string) (*corev1.Pod, error) {
	for _, p := range s.pods {
		if p.Name == name {
			return p, nil
		}
	}
	return nil, apierrors.NewNotFound(corev1.Resource("pods"), name)
}

func TestProcessNextBoostItem_RetryExhaustion_ThenResync(t *testing.T) {
	featuregatetesting.SetFeatureGateDuringTest(t, features.MutableFeatureGate, features.CPUStartupBoost, true)
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	containerName := "container1"
	replicas := int32(1)
	rc := corev1.ReplicationController{
		TypeMeta:   metav1.TypeMeta{Kind: "ReplicationController", APIVersion: "apps/v1"},
		ObjectMeta: metav1.ObjectMeta{Name: "rc", Namespace: "default"},
		Spec:       corev1.ReplicationControllerSpec{Replicas: &replicas},
	}

	pod := test.Pod().WithName("boost-pod").
		AddContainer(test.Container().WithName(containerName).WithCPURequest(resource.MustParse("1")).WithMemRequest(resource.MustParse("100M")).Get()).
		WithCreator(&rc.ObjectMeta, &rc.TypeMeta).
		WithLabels(map[string]string{"app": "testingApp"}).
		WithAnnotations(map[string]string{annotations.GetStartupCPUBoostAnnotationKey(containerName): ""}).
		WithPodConditions([]corev1.PodCondition{{
			Type:               corev1.PodReady,
			Status:             corev1.ConditionTrue,
			LastTransitionTime: metav1.NewTime(time.Now().Add(-2 * time.Minute)),
		}}).
		Get()

	selector := parseLabelSelector("app = testingApp")
	vpaObj := test.VerticalPodAutoscaler().
		WithContainer(containerName).
		WithTarget("2", "200M").
		WithMinAllowed(containerName, "1", "100M").
		WithMaxAllowed(containerName, "3", "1G").
		WithTargetRef(&autoscalingv1.CrossVersionObjectReference{Kind: rc.Kind, Name: rc.Name, APIVersion: rc.APIVersion}).
		WithCPUStartupBoost(vpa_types.FactorStartupBoostType, nil, nil, 60).
		Get()

	inplace := &test.PodsInPlaceRestrictionMock{}
	factory := &restriction.FakePodsRestrictionFactory{InPlace: inplace}

	podNSLister := &podNamespaceListerStub{pods: []*corev1.Pod{pod}}
	podLister := &test.PodListerMock{}
	podLister.On("Pods", "default").Return(podNSLister)

	// The VPA is added to the indexer only once retries are exhausted.
	vpaIndexer := newVPAIndexer(t)

	mockSelectorFetcher := target_mock.NewMockVpaTargetSelectorFetcher(ctrl)
	mockSelectorFetcher.EXPECT().Fetch(gomock.Eq(vpaObj)).Return(selector, nil)

	queue := workqueue.NewTypedRateLimitingQueueWithConfig(
		workqueue.NewTypedItemExponentialFailureRateLimiter[string](0, 0),
		workqueue.TypedRateLimitingQueueConfig[string]{Name: "test-boost"},
	)
	defer queue.ShutDown()

	u := &updater{
		vpaIndexer:           vpaIndexer,
		podLister:            podLister,
		restrictionFactory:   factory,
		inPlaceRateLimiter:   rate.NewLimiter(rate.Inf, 0),
		selectorFetcher:      mockSelectorFetcher,
		controllerFetcher:    controllerfetcher.FakeControllerFetcher{},
		cpuStartupBoostQueue: queue,
	}

	ctx := context.Background()
	queue.Add("default/boost-pod")

	// Phase 1: exhaust VPA-lookup retries.
	// Calls 1-6 find no VPA and re-enqueue (NumRequeues 0→5, all ≤ maxVPALookupRetries).
	// Call 7: NumRequeues=6 > 5, item is forgotten.
	for i := range maxVPALookupRetries + 2 {
		assert.True(t, u.processNextBoostItem(ctx), "iteration %d", i)
	}
	assert.Equal(t, 0, queue.Len(), "queue should be empty after retry exhaustion")

	// Phase 2: resync re-enqueues the pod via PodUpdateHandler.
	u.PodUpdateHandler(nil, pod)
	assert.Equal(t, 1, queue.Len(), "queue should have 1 item after resync")

	// Phase 3: VPA is now resolvable. Boost expired, unboost succeeds.
	assert.NoError(t, vpaIndexer.Add(vpaObj))
	inplace.On("CanUnboost", pod, vpaObj).Return(true)
	inplace.On("InPlaceUpdate", pod, nil).Return(nil)

	assert.True(t, u.processNextBoostItem(ctx))
	inplace.AssertNumberOfCalls(t, "InPlaceUpdate", 1)
	assert.Equal(t, 0, queue.Len(), "queue should be empty after successful unboost")
}

func TestReconcileEvictionRequests_CleanupOnPodDeleted(t *testing.T) {
	ctx := context.Background()
	fakeClient := fake.NewSimpleClientset()

	podUID := types.UID("deleted-pod-uid")
	req := &lifecyclev1alpha1.EvictionRequest{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-req-1",
			Namespace: "default",
			Labels: map[string]string{
				"app.kubernetes.io/managed-by": "vpa-updater",
			},
		},
		Spec: lifecyclev1alpha1.EvictionRequestSpec{
			Target: lifecyclev1alpha1.EvictionRequestTarget{
				Pod: &lifecyclev1alpha1.EvictionRequestPodReference{
					Name: "deleted-pod",
					UID:  podUID,
				},
			},
			Requester: "vpa.autoscaling.k8s.io/updater",
			Intent:    lifecyclev1alpha1.EvictionRequestIntentEviction,
		},
	}
	_, err := fakeClient.LifecycleV1alpha1().EvictionRequests("default").Create(ctx, req, metav1.CreateOptions{})
	require.NoError(t, err)

	u := &updater{
		kubeClient:               fakeClient,
		vpaNamespace:             "default",
		useEvictionRequest:       true,
		evictionRequestRequester: "vpa.autoscaling.k8s.io/updater",
		evictionRequestTimeout:   10 * time.Minute,
	}

	livePodUIDs := set.New[types.UID]()
	allLivePods := []*corev1.Pod{}

	activeUIDs := u.reconcileEvictionRequests(ctx, allLivePods, livePodUIDs)
	assert.Equal(t, 0, activeUIDs.Len())

	// Verify request was cleaned up (deleted)
	_, err = fakeClient.LifecycleV1alpha1().EvictionRequests("default").Get(ctx, "test-req-1", metav1.GetOptions{})
	assert.True(t, apierrors.IsNotFound(err))
}

func TestReconcileEvictionRequests_WithdrawalOnTimeout(t *testing.T) {
	ctx := context.Background()
	fakeClient := fake.NewSimpleClientset()

	podUID := types.UID("timedout-pod-uid")
	req := &lifecyclev1alpha1.EvictionRequest{
		ObjectMeta: metav1.ObjectMeta{
			Name:              "test-req-timeout",
			Namespace:         "default",
			CreationTimestamp: metav1.NewTime(time.Now().Add(-20 * time.Minute)),
			Labels: map[string]string{
				"app.kubernetes.io/managed-by": "vpa-updater",
			},
		},
		Spec: lifecyclev1alpha1.EvictionRequestSpec{
			Target: lifecyclev1alpha1.EvictionRequestTarget{
				Pod: &lifecyclev1alpha1.EvictionRequestPodReference{
					Name: "timedout-pod",
					UID:  podUID,
				},
			},
			Requester: "vpa.autoscaling.k8s.io/updater",
			Intent:    lifecyclev1alpha1.EvictionRequestIntentEviction,
		},
	}
	_, err := fakeClient.LifecycleV1alpha1().EvictionRequests("default").Create(ctx, req, metav1.CreateOptions{})
	require.NoError(t, err)

	pod := test.Pod().WithName("timedout-pod").AddContainer(test.Container().WithName("c").Get()).Get()
	pod.UID = podUID

	u := &updater{
		kubeClient:               fakeClient,
		vpaNamespace:             "default",
		useEvictionRequest:       true,
		evictionRequestRequester: "vpa.autoscaling.k8s.io/updater",
		evictionRequestTimeout:   10 * time.Minute,
	}

	livePodUIDs := set.New[types.UID](podUID)
	allLivePods := []*corev1.Pod{pod}

	activeUIDs := u.reconcileEvictionRequests(ctx, allLivePods, livePodUIDs)
	assert.Equal(t, 1, activeUIDs.Len())
	assert.True(t, activeUIDs.Has(podUID))

	// Verify request was updated to Withdrawn
	updated, err := fakeClient.LifecycleV1alpha1().EvictionRequests("default").Get(ctx, "test-req-timeout", metav1.GetOptions{})
	require.NoError(t, err)
	assert.Equal(t, lifecyclev1alpha1.EvictionRequestIntentWithdrawn, updated.Spec.Intent)
}

func TestReconcileEvictionRequests_ActiveRetained(t *testing.T) {
	ctx := context.Background()
	fakeClient := fake.NewSimpleClientset()

	podUID := types.UID("active-pod-uid")
	req := &lifecyclev1alpha1.EvictionRequest{
		ObjectMeta: metav1.ObjectMeta{
			Name:              "test-req-active",
			Namespace:         "default",
			CreationTimestamp: metav1.NewTime(time.Now()),
			Labels: map[string]string{
				"app.kubernetes.io/managed-by": "vpa-updater",
			},
		},
		Spec: lifecyclev1alpha1.EvictionRequestSpec{
			Target: lifecyclev1alpha1.EvictionRequestTarget{
				Pod: &lifecyclev1alpha1.EvictionRequestPodReference{
					Name: "active-pod",
					UID:  podUID,
				},
			},
			Requester: "vpa.autoscaling.k8s.io/updater",
			Intent:    lifecyclev1alpha1.EvictionRequestIntentEviction,
		},
	}
	_, err := fakeClient.LifecycleV1alpha1().EvictionRequests("default").Create(ctx, req, metav1.CreateOptions{})
	require.NoError(t, err)

	replicas := int32(1)
	rs := appsv1.ReplicaSet{
		TypeMeta: metav1.TypeMeta{
			Kind:       "ReplicaSet",
			APIVersion: "apps/v1",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:      "rs",
			Namespace: "default",
		},
		Spec: appsv1.ReplicaSetSpec{
			Replicas: &replicas,
		},
	}

	pod := test.Pod().WithName("active-pod").
		WithLabels(map[string]string{"app": "test"}).
		WithCreator(&rs.ObjectMeta, &rs.TypeMeta).
		AddContainer(test.Container().WithName("c").WithCPURequest(resource.MustParse("10m")).Get()).
		Get()
	pod.UID = podUID

	targetRef := &autoscalingv1.CrossVersionObjectReference{
		Kind: "ReplicaSet", Name: "rs", APIVersion: "apps/v1",
	}
	vpaObj := test.VerticalPodAutoscaler().
		WithName("vpa").
		WithNamespace("default").
		WithContainer("c").
		WithTarget("100m", "500Mi").
		WithTargetRef(targetRef).
		Get()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()
	mockSelectorFetcher := target_mock.NewMockVpaTargetSelectorFetcher(ctrl)
	mockSelectorFetcher.EXPECT().Fetch(gomock.Eq(vpaObj)).Return(labels.Everything(), nil).AnyTimes()

	vpasByTarget := make(vpasByTargetController)
	vpasByTarget.add(vpaObj, labels.Everything())

	u := &updater{
		kubeClient:               fakeClient,
		vpaNamespace:             "default",
		useEvictionRequest:       true,
		evictionRequestRequester: "vpa.autoscaling.k8s.io/updater",
		evictionRequestTimeout:   10 * time.Minute,
		vpaIndexer:               newVPAIndexer(t, vpaObj),
		vpasByTarget:             vpasByTarget,
		selectorFetcher:          mockSelectorFetcher,
		controllerFetcher:        controllerfetcher.FakeControllerFetcher{},
		recommendationProcessor:  &test.FakeRecommendationProcessor{},
		priorityProcessor:        priority.NewProcessor(),
		evictionAdmission:        priority.NewDefaultPodEvictionAdmission(),
	}

	livePodUIDs := set.New[types.UID](podUID)
	allLivePods := []*corev1.Pod{pod}

	activeUIDs := u.reconcileEvictionRequests(ctx, allLivePods, livePodUIDs)
	// Active request is retained and tracked
	assert.True(t, activeUIDs.Has(podUID))
}
