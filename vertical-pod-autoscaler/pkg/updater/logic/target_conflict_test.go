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

package logic

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	autoscalingv1 "k8s.io/api/autoscaling/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/record"

	vpa_types "k8s.io/autoscaler/vertical-pod-autoscaler/pkg/apis/autoscaling.k8s.io/v1"
	vpa_fake "k8s.io/autoscaler/vertical-pod-autoscaler/pkg/client/clientset/versioned/fake"
	"k8s.io/autoscaler/vertical-pod-autoscaler/pkg/utils/test"
	vpa_api_util "k8s.io/autoscaler/vertical-pod-autoscaler/pkg/utils/vpa"
)

var conflictTestBase = time.Date(2026, time.January, 1, 0, 0, 0, 0, time.UTC)

func deploymentRef(name string) *autoscalingv1.CrossVersionObjectReference {
	return &autoscalingv1.CrossVersionObjectReference{
		Kind: "Deployment",
		Name: name,
	}
}

func getVpa(t *testing.T, client *vpa_fake.Clientset, namespace, name string) *vpa_types.VerticalPodAutoscaler {
	t.Helper()
	vpa, err := client.AutoscalingV1().VerticalPodAutoscalers(namespace).Get(context.Background(), name, metav1.GetOptions{})
	require.NoError(t, err)
	return vpa
}

func findCondition(vpa *vpa_types.VerticalPodAutoscaler, condType vpa_types.VerticalPodAutoscalerConditionType) *vpa_types.VerticalPodAutoscalerCondition {
	for i := range vpa.Status.Conditions {
		if vpa.Status.Conditions[i].Type == condType {
			return &vpa.Status.Conditions[i]
		}
	}
	return nil
}

// conflictVpa describes a VPA used in the tests. All VPAs target Deployment "app".
type conflictVpa struct {
	name      string
	namespace string               // defaults to "default"
	mode      vpa_types.UpdateMode // defaults to Recreate
	age       time.Duration        // larger age means created earlier
	policies  []vpa_types.ContainerResourcePolicy
	// noTargetRef drops the targetRef.
	noTargetRef bool
	// startupBoost sets a startupBoost config.
	startupBoost bool
	// priorMessage, if set, gives the VPA an existing TargetConflict=True
	// condition with this message.
	priorMessage string
}

func (c conflictVpa) ns() string {
	if c.namespace == "" {
		return "default"
	}
	return c.namespace
}

func (c conflictVpa) build() *vpa_types.VerticalPodAutoscaler {
	mode := c.mode
	if mode == "" {
		mode = vpa_types.UpdateModeRecreate
	}
	b := test.VerticalPodAutoscaler().WithName(c.name).WithNamespace(c.ns()).WithContainer("main").
		WithUpdateMode(mode).WithTargetRef(deploymentRef("app"))
	if c.priorMessage != "" {
		b = b.AppendCondition(vpa_types.TargetConflict, corev1.ConditionTrue, targetConflictReason,
			c.priorMessage, time.Now().Add(-time.Hour))
	}
	v := b.Get()
	v.CreationTimestamp = metav1.NewTime(conflictTestBase.Add(-c.age))
	if c.noTargetRef {
		v.Spec.TargetRef = nil
	}
	if c.startupBoost {
		v.Spec.StartupBoost = &vpa_types.StartupBoost{}
	}
	if c.policies != nil {
		v.Spec.ResourcePolicy = &vpa_types.PodResourcePolicy{ContainerPolicies: c.policies}
	}
	return v
}

// runReconcile creates the VPAs in a fake client and runs reconcileTargetConflicts
// on them, optionally passing them in reverse order.
func runReconcile(vpas []conflictVpa, reverse bool, ignoredNamespaces ...string) (*vpa_fake.Clientset, *record.FakeRecorder) {
	built := make([]*vpa_types.VerticalPodAutoscaler, 0, len(vpas))
	objs := make([]runtime.Object, 0, len(vpas))
	for _, c := range vpas {
		v := c.build()
		built = append(built, v)
		objs = append(objs, v)
	}
	if reverse {
		for i, j := 0, len(built)-1; i < j; i, j = i+1, j-1 {
			built[i], built[j] = built[j], built[i]
		}
	}
	client := vpa_fake.NewSimpleClientset(objs...)
	recorder := record.NewFakeRecorder(20)
	u := &updater{vpaClient: client, eventRecorder: recorder, ignoredNamespaces: ignoredNamespaces}
	u.reconcileTargetConflicts(u.withoutIgnoredNamespaces(built))
	return client, recorder
}

func TestReconcileTargetConflicts(t *testing.T) {
	cpu, mem := corev1.ResourceCPU, corev1.ResourceMemory
	cpuOnly := []vpa_types.ContainerResourcePolicy{{ContainerName: "*", ControlledResources: &[]corev1.ResourceName{cpu}}}
	memOnly := []vpa_types.ContainerResourcePolicy{{ContainerName: "*", ControlledResources: &[]corev1.ResourceName{mem}}}

	tests := []struct {
		name              string
		vpas              []conflictVpa
		ignoredNamespaces []string
		// wantConflict maps a VPA name to the name of the VPA that controls
		// the target instead of it. VPAs not listed must not be in conflict:
		// the condition is absent, or False if they had one before.
		wantConflict map[string]string
	}{
		{
			name:         "older VPA controls, newer one conflicts",
			vpas:         []conflictVpa{{name: "vpa-1", age: 2 * time.Hour}, {name: "vpa-2", age: time.Hour}},
			wantConflict: map[string]string{"vpa-2": "vpa-1"},
		},
		{
			name:         "creation time wins over name",
			vpas:         []conflictVpa{{name: "vpa-a", age: time.Hour}, {name: "vpa-b", age: 2 * time.Hour}},
			wantConflict: map[string]string{"vpa-a": "vpa-b"},
		},
		{
			name:         "same creation time, lower name controls",
			vpas:         []conflictVpa{{name: "vpa-1"}, {name: "vpa-2"}},
			wantConflict: map[string]string{"vpa-2": "vpa-1"},
		},
		{
			name: "three VPAs, only the oldest controls",
			vpas: []conflictVpa{
				{name: "vpa-1", age: 3 * time.Hour},
				{name: "vpa-2", age: 2 * time.Hour},
				{name: "vpa-3", age: time.Hour},
			},
			wantConflict: map[string]string{"vpa-2": "vpa-1", "vpa-3": "vpa-1"},
		},
		{
			name: "Initial VPAs are ignored",
			vpas: []conflictVpa{
				{name: "vpa-1", age: 2 * time.Hour, mode: vpa_types.UpdateModeInitial},
				{name: "vpa-2", age: time.Hour, mode: vpa_types.UpdateModeInitial},
			},
		},
		{
			name: "older Initial does not conflict with newer Recreate",
			vpas: []conflictVpa{
				{name: "vpa-1", age: 2 * time.Hour, mode: vpa_types.UpdateModeInitial},
				{name: "vpa-2", age: time.Hour},
			},
		},
		{
			name: "Initial VPA with startupBoost is active",
			vpas: []conflictVpa{
				{name: "vpa-1", age: 2 * time.Hour, mode: vpa_types.UpdateModeInitial, startupBoost: true},
				{name: "vpa-2", age: time.Hour},
			},
			wantConflict: map[string]string{"vpa-2": "vpa-1"},
		},
		{
			name: "Off VPA is ignored",
			vpas: []conflictVpa{
				{name: "vpa-1", age: 2 * time.Hour, mode: vpa_types.UpdateModeOff},
				{name: "vpa-2", age: time.Hour},
			},
		},
		{
			name: "Off VPA with startupBoost is active",
			vpas: []conflictVpa{
				{name: "vpa-1", age: 2 * time.Hour, mode: vpa_types.UpdateModeOff, startupBoost: true},
				{name: "vpa-2", age: time.Hour},
			},
			wantConflict: map[string]string{"vpa-2": "vpa-1"},
		},
		{
			name: "single VPA",
			vpas: []conflictVpa{{name: "vpa-1"}},
		},
		{
			name: "same target name in different namespaces",
			vpas: []conflictVpa{
				{name: "vpa-1", namespace: "ns-a", age: 2 * time.Hour},
				{name: "vpa-2", namespace: "ns-b", age: time.Hour},
			},
		},
		{
			name: "ignored namespace is skipped",
			vpas: []conflictVpa{
				{name: "vpa-1", namespace: "ignored-ns", age: 2 * time.Hour},
				{name: "vpa-2", namespace: "ignored-ns", age: time.Hour},
			},
			ignoredNamespaces: []string{"ignored-ns"},
		},
		{
			// Stronger() picks one VPA per pod regardless of the resources
			// each VPA controls, so disjoint resources still conflict.
			name: "different controlled resources still conflict",
			vpas: []conflictVpa{
				{name: "vpa-1", age: 2 * time.Hour, policies: cpuOnly},
				{name: "vpa-2", age: time.Hour, policies: memOnly},
			},
			wantConflict: map[string]string{"vpa-2": "vpa-1"},
		},
		{
			name: "condition cleared when the other VPA is gone",
			vpas: []conflictVpa{{name: "vpa-1", priorMessage: "old"}},
		},
		{
			name: "controlling VPA's stale condition is cleared",
			vpas: []conflictVpa{
				{name: "vpa-1", age: 2 * time.Hour, priorMessage: "old"},
				{name: "vpa-2", age: time.Hour},
			},
			wantConflict: map[string]string{"vpa-2": "vpa-1"},
		},
		{
			name: "condition cleared when a VPA turns Off or loses its targetRef",
			vpas: []conflictVpa{
				{name: "vpa-1", mode: vpa_types.UpdateModeOff, priorMessage: "old"},
				{name: "vpa-2", noTargetRef: true, priorMessage: "old"},
			},
		},
	}

	for _, tc := range tests {
		for _, reverse := range []bool{false, true} {
			name := tc.name
			if reverse {
				name += " (reversed input)"
			}
			t.Run(name, func(t *testing.T) {
				client, _ := runReconcile(tc.vpas, reverse, tc.ignoredNamespaces...)
				for _, c := range tc.vpas {
					got := getVpa(t, client, c.ns(), c.name)
					cond := findCondition(got, vpa_types.TargetConflict)
					if controlling, ok := tc.wantConflict[c.name]; ok {
						require.NotNil(t, cond, "expected TargetConflict condition on %s", c.name)
						assert.Equal(t, corev1.ConditionTrue, cond.Status)
						assert.Equal(t, targetConflictReason, cond.Reason)
						assert.Contains(t, cond.Message, controlling)
						assert.Equal(t, got.Generation, cond.ObservedGeneration)
						continue
					}
					if c.priorMessage != "" {
						require.NotNil(t, cond, "stale condition on %s should be updated, not left dangling", c.name)
						assert.Equal(t, corev1.ConditionFalse, cond.Status)
						assert.Equal(t, noTargetConflictReason, cond.Reason)
						assert.True(t, cond.LastTransitionTime.After(time.Now().Add(-10*time.Minute)),
							"LastTransitionTime should be bumped when the status changes")
						continue
					}
					assert.Nil(t, cond, "%s should not have a TargetConflict condition", c.name)
				}
			})
		}
	}
}

func TestReconcileTargetConflictsEvents(t *testing.T) {
	warning := "Warning " + targetConflictReason
	normal := "Normal " + noTargetConflictReason

	tests := []struct {
		name       string
		vpas       []conflictVpa
		wantEvents []string
	}{
		{
			name:       "new conflict emits one warning",
			vpas:       []conflictVpa{{name: "vpa-1", age: 2 * time.Hour}, {name: "vpa-2", age: time.Hour}},
			wantEvents: []string{warning},
		},
		{
			name: "persisting conflict emits nothing",
			vpas: []conflictVpa{
				{name: "vpa-1", age: 2 * time.Hour},
				{name: "vpa-2", age: time.Hour, priorMessage: `Conflict: VPA "vpa-1" controls it`},
			},
		},
		{
			name: "changed controlling VPA updates the message but emits nothing",
			vpas: []conflictVpa{
				{name: "vpa-1", age: 2 * time.Hour},
				{name: "vpa-2", age: time.Hour, priorMessage: `Conflict: VPA "vpa-9" controls it`},
			},
		},
		{
			name: "third VPA joining emits one warning, for the new one",
			vpas: []conflictVpa{
				{name: "vpa-1", age: 3 * time.Hour},
				{name: "vpa-2", age: 2 * time.Hour, priorMessage: `Conflict: VPA "vpa-1" controls it`},
				{name: "vpa-3", age: time.Hour},
			},
			wantEvents: []string{warning},
		},
		{
			name:       "resolved conflict emits a normal event",
			vpas:       []conflictVpa{{name: "vpa-1", priorMessage: "old"}},
			wantEvents: []string{normal},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, recorder := runReconcile(tc.vpas, false)
			var got []string
			for len(recorder.Events) > 0 {
				f := strings.Fields(<-recorder.Events)
				got = append(got, f[0]+" "+f[1])
			}
			assert.ElementsMatch(t, tc.wantEvents, got)
		})
	}
}

var vpaGVR = schema.GroupVersionResource{Group: "autoscaling.k8s.io", Version: "v1", Resource: "verticalpodautoscalers"}

// appendStoredCondition simulates another writer (e.g. the recommender) adding
// a condition to the VPA stored in the API server, behind the updater's back.
func appendStoredCondition(t *testing.T, client *vpa_fake.Clientset, name, reason string) {
	t.Helper()
	obj, err := client.Tracker().Get(vpaGVR, "default", name)
	require.NoError(t, err)
	stored := obj.(*vpa_types.VerticalPodAutoscaler).DeepCopy()
	stored.Status.Conditions = append(stored.Status.Conditions, vpa_types.VerticalPodAutoscalerCondition{
		Type:   vpa_types.RecommendationProvided,
		Status: corev1.ConditionTrue,
		Reason: reason,
	})
	require.NoError(t, client.Tracker().Update(vpaGVR, stored, "default"))
}

func statusPatchCount(client *vpa_fake.Clientset) int {
	n := 0
	for _, a := range client.Actions() {
		if a.GetVerb() == "patch" && a.GetSubresource() == "status" {
			n++
		}
	}
	return n
}

// vpa-1 controls the target; vpa-2 already carries an outdated TargetConflict
// condition (so its patch is guarded) and is listed before the concurrent write.
func concurrentWriteSetup() (older, newer conflictVpa) {
	older = conflictVpa{name: "vpa-1", age: 2 * time.Hour}
	newer = conflictVpa{name: "vpa-2", age: time.Hour, priorMessage: `Conflict: VPA "vpa-9" controls it`}
	return older, newer
}

func TestReconcileTargetConflictsKeepsConcurrentConditionWrite(t *testing.T) {
	older, newer := concurrentWriteSetup()
	client := vpa_fake.NewSimpleClientset(older.build(), newer.build())
	// What the updater listed, before the other writer got in.
	listed := []*vpa_types.VerticalPodAutoscaler{older.build(), newer.build()}
	appendStoredCondition(t, client, "vpa-2", "concurrent")
	client.ClearActions()

	u := &updater{vpaClient: client, eventRecorder: record.NewFakeRecorder(20)}
	u.reconcileTargetConflicts(listed)

	got := getVpa(t, client, "default", "vpa-2")
	tc := findCondition(got, vpa_types.TargetConflict)
	require.NotNil(t, tc)
	assert.Equal(t, corev1.ConditionTrue, tc.Status)
	assert.Contains(t, tc.Message, "vpa-1", "message should be recomputed and name the controlling VPA")
	rp := findCondition(got, vpa_types.RecommendationProvided)
	require.NotNil(t, rp, "the concurrently written condition must not be overwritten")
	assert.Equal(t, "concurrent", rp.Reason)
	assert.Equal(t, 2, statusPatchCount(client), "first patch is rejected by the guard, the retry succeeds")
}

func TestReconcileTargetConflictsGivesUpWhenConditionsKeepChanging(t *testing.T) {
	older, newer := concurrentWriteSetup()
	client := vpa_fake.NewSimpleClientset(older.build(), newer.build())
	listed := []*vpa_types.VerticalPodAutoscaler{older.build(), newer.build()}
	recorder := record.NewFakeRecorder(20)

	// Every patch attempt is preceded by yet another concurrent write.
	writes := 0
	client.PrependReactor("patch", "verticalpodautoscalers", func(k8stesting.Action) (bool, runtime.Object, error) {
		writes++
		appendStoredCondition(t, client, "vpa-2", fmt.Sprintf("concurrent-%d", writes))
		return false, nil, nil
	})
	client.ClearActions()

	u := &updater{vpaClient: client, eventRecorder: recorder}
	u.reconcileTargetConflicts(listed)

	assert.Equal(t, targetConflictPatchAttempts, statusPatchCount(client), "retries must be bounded")
	tc := findCondition(getVpa(t, client, "default", "vpa-2"), vpa_types.TargetConflict)
	require.NotNil(t, tc)
	assert.Contains(t, tc.Message, "vpa-9", "nothing was written, the old condition is left as is")
	assert.Empty(t, recorder.Events, "no event for a persisting conflict")
}

func TestReconcileTargetConflictsStopsRetryWhenGenerationChanged(t *testing.T) {
	older, newer := concurrentWriteSetup()
	client := vpa_fake.NewSimpleClientset(older.build(), newer.build())
	listed := []*vpa_types.VerticalPodAutoscaler{older.build(), newer.build()}
	recorder := record.NewFakeRecorder(20)

	// Another writer adds a condition and the VPA spec changes (generation bump).
	appendStoredCondition(t, client, "vpa-2", "concurrent")
	obj, err := client.Tracker().Get(vpaGVR, "default", "vpa-2")
	require.NoError(t, err)
	stored := obj.(*vpa_types.VerticalPodAutoscaler).DeepCopy()
	stored.Generation = 2
	require.NoError(t, client.Tracker().Update(vpaGVR, stored, "default"))
	client.ClearActions()

	u := &updater{vpaClient: client, eventRecorder: recorder}
	u.reconcileTargetConflicts(listed)

	assert.Equal(t, 1, statusPatchCount(client), "no retry once the generation changed")
	tc := findCondition(getVpa(t, client, "default", "vpa-2"), vpa_types.TargetConflict)
	require.NotNil(t, tc)
	assert.Contains(t, tc.Message, "vpa-9", "nothing was written for a stale decision")
	assert.Empty(t, recorder.Events)
}

// A VPA that has no status/conditions yet (the updater ran before the
// recommender populated it) must still get the condition, via a merge patch
// rather than a JSON Patch "add" on a missing parent path.
func TestReconcileTargetConflictsVPAWithoutStatus(t *testing.T) {
	client, _ := runReconcile([]conflictVpa{
		{name: "vpa-1", age: 2 * time.Hour},
		{name: "vpa-2", age: time.Hour},
	}, false)

	got := getVpa(t, client, "default", "vpa-2")
	require.Empty(t, got.Status.Recommendation, "test setup: VPA should have no recommendation")
	cond := findCondition(got, vpa_types.TargetConflict)
	require.NotNil(t, cond)
	assert.Equal(t, corev1.ConditionTrue, cond.Status)

	patches := 0
	for _, a := range client.Actions() {
		if a.GetVerb() != "patch" || a.GetSubresource() != "status" {
			continue
		}
		patches++
		pa, ok := a.(k8stesting.PatchAction)
		require.True(t, ok)
		assert.Equal(t, types.MergePatchType, pa.GetPatchType(),
			"no existing conditions: must not use a JSON Patch add on a possibly missing /status")
	}
	assert.Equal(t, 1, patches)
}

func TestReconcileTargetConflictsPatches(t *testing.T) {
	// The message updateTargetConflictCondition builds for vpa-2 when vpa-1 controls the target.
	const upToDate = `Conflict: multiple active VPAs target the same resource; VPA "vpa-1" takes precedence and this VPA may not be fully applied`

	tests := []struct {
		name        string
		vpas        []conflictVpa
		wantPatches int
	}{
		{
			name: "unchanged conflict sends no patch",
			vpas: []conflictVpa{
				{name: "vpa-1", age: 2 * time.Hour},
				{name: "vpa-2", age: time.Hour, priorMessage: upToDate},
			},
			wantPatches: 0,
		},
		{
			name: "changed message still patches",
			vpas: []conflictVpa{
				{name: "vpa-1", age: 2 * time.Hour},
				{name: "vpa-2", age: time.Hour, priorMessage: `Conflict: VPA "vpa-9" controls it`},
			},
			wantPatches: 1,
		},
		{
			name: "new conflict patches once",
			vpas: []conflictVpa{
				{name: "vpa-1", age: 2 * time.Hour},
				{name: "vpa-2", age: time.Hour},
			},
			wantPatches: 1,
		},
		{
			name:        "resolved conflict patches once",
			vpas:        []conflictVpa{{name: "vpa-1", priorMessage: "old"}},
			wantPatches: 1,
		},
		{
			name:        "no conflict and no prior condition sends no patch",
			vpas:        []conflictVpa{{name: "vpa-1"}},
			wantPatches: 0,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			client, _ := runReconcile(tc.vpas, false)
			assert.Equal(t, tc.wantPatches, statusPatchCount(client))
		})
	}
}

// With no existing conditions the merge patch has no JSON Patch "test" op, so it
// must be guarded by metadata.resourceVersion instead.
func TestReconcileTargetConflictsMergePatchCarriesResourceVersion(t *testing.T) {
	older := conflictVpa{name: "vpa-1", age: 2 * time.Hour}
	newer := conflictVpa{name: "vpa-2", age: time.Hour}
	client := vpa_fake.NewSimpleClientset(older.build(), newer.build())

	listedNewer := newer.build()
	listedNewer.ResourceVersion = "42"
	listed := []*vpa_types.VerticalPodAutoscaler{older.build(), listedNewer}

	var patchBody []byte
	client.PrependReactor("patch", "verticalpodautoscalers", func(a k8stesting.Action) (bool, runtime.Object, error) {
		if pa, ok := a.(k8stesting.PatchAction); ok && pa.GetName() == "vpa-2" {
			patchBody = pa.GetPatch()
		}
		return false, nil, nil
	})

	u := &updater{vpaClient: client, eventRecorder: record.NewFakeRecorder(20)}
	u.reconcileTargetConflicts(listed)

	require.NotEmpty(t, patchBody, "expected a status patch for vpa-2")
	var body map[string]any
	require.NoError(t, json.Unmarshal(patchBody, &body))
	meta, ok := body["metadata"].(map[string]any)
	require.True(t, ok, "merge patch must carry metadata.resourceVersion as a concurrency guard")
	assert.Equal(t, "42", meta["resourceVersion"])
}

// A 409 from the resourceVersion guard must be retried on fresh data, even if
// the conditions themselves did not change.
func TestReconcileTargetConflictsRetriesOnResourceVersionConflict(t *testing.T) {
	older := conflictVpa{name: "vpa-1", age: 2 * time.Hour}
	newer := conflictVpa{name: "vpa-2", age: time.Hour}
	client := vpa_fake.NewSimpleClientset(older.build(), newer.build())

	listedNewer := newer.build()
	listedNewer.ResourceVersion = "42"
	listed := []*vpa_types.VerticalPodAutoscaler{older.build(), listedNewer}

	calls := 0
	client.PrependReactor("patch", "verticalpodautoscalers", func(k8stesting.Action) (bool, runtime.Object, error) {
		calls++
		if calls == 1 {
			return true, nil, apierrors.NewConflict(vpaGVR.GroupResource(), "vpa-2", fmt.Errorf("stale resourceVersion"))
		}
		return false, nil, nil
	})

	u := &updater{vpaClient: client, eventRecorder: record.NewFakeRecorder(20)}
	u.reconcileTargetConflicts(listed)

	assert.Equal(t, 2, statusPatchCount(client), "first patch conflicts, the retry succeeds")
	tc := findCondition(getVpa(t, client, "default", "vpa-2"), vpa_types.TargetConflict)
	require.NotNil(t, tc)
	assert.Equal(t, corev1.ConditionTrue, tc.Status)
}

// If another component (the recommender replaces all of /status from a stale
// snapshot) drops the TargetConflict condition, the updater must not repeat
// the Warning event when it adds the condition back.
func TestRecommenderStatusWriteDoesNotRepeatWarning(t *testing.T) {
	old := conflictVpa{name: "old", age: 2 * time.Hour}.build()
	newer := conflictVpa{name: "new", age: time.Hour}.build()
	client := vpa_fake.NewSimpleClientset(old, newer)
	recorder := record.NewFakeRecorder(20)
	u := &updater{vpaClient: client, eventRecorder: recorder}
	list := func() []*vpa_types.VerticalPodAutoscaler {
		return []*vpa_types.VerticalPodAutoscaler{getVpa(t, client, "default", "old"), getVpa(t, client, "default", "new")}
	}

	recommenderSnapshot := getVpa(t, client, "default", "new") // recommender's LoadVPAs
	u.reconcileTargetConflicts(list())
	require.Len(t, recorder.Events, 1)

	// recommender's UpdateVPAs, computed from the stale snapshot
	recStatus := recommenderSnapshot.Status.DeepCopy()
	recStatus.Recommendation = &vpa_types.RecommendedPodResources{ContainerRecommendations: []vpa_types.RecommendedContainerResources{{
		ContainerName: "main", Target: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("100m")},
	}}}
	_, err := vpa_api_util.UpdateVpaStatusIfNeeded(client.AutoscalingV1().VerticalPodAutoscalers("default"), "new", recStatus, &recommenderSnapshot.Status)
	require.NoError(t, err)

	u.reconcileTargetConflicts(list())
	assert.Len(t, recorder.Events, 1, "the condition may come back, but no second Warning")
	assert.NotNil(t, findCondition(getVpa(t, client, "default", "new"), vpa_types.TargetConflict))
}
