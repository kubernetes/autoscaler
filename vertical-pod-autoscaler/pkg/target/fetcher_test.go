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

package target

import (
	"context"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	autoscalingv1 "k8s.io/api/autoscaling/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/cache"

	vpa_types "k8s.io/autoscaler/vertical-pod-autoscaler/pkg/apis/autoscaling.k8s.io/v1"
)

type stubInformer struct {
	cache.SharedIndexInformer
	store cache.Store
}

func (s *stubInformer) GetStore() cache.Store {
	return s.store
}

func newStubInformer(objs ...any) cache.SharedIndexInformer {
	store := cache.NewStore(cache.MetaNamespaceKeyFunc)
	for _, obj := range objs {
		_ = store.Add(obj)
	}
	return &stubInformer{store: store}
}

func makeVPA(ns, name, kind, targetName string) *vpa_types.VerticalPodAutoscaler {
	return &vpa_types.VerticalPodAutoscaler{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name},
		Spec: vpa_types.VerticalPodAutoscalerSpec{
			TargetRef: &autoscalingv1.CrossVersionObjectReference{
				APIVersion: "apps/v1",
				Kind:       kind,
				Name:       targetName,
			},
		},
	}
}

func TestVpaTargetSelectorFetcherCacheAndInvalidation(t *testing.T) {
	ctx := context.Background()

	// 1. Populated ResourceVersion: cache hit and RV invalidation.
	depRV := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Namespace:       "ns1",
			Name:            "dep-rv",
			UID:             types.UID("uid-1"),
			ResourceVersion: "10",
		},
		Spec: appsv1.DeploymentSpec{
			Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "v1"}},
		},
	}
	// 2. Empty ResourceVersion: value-verified cache hit and in-place mutation invalidation.
	depNoRV := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "ns1",
			Name:      "dep-norv",
		},
		Spec: appsv1.DeploymentSpec{
			Selector: &metav1.LabelSelector{
				MatchLabels: map[string]string{"app": "alpha"},
				MatchExpressions: []metav1.LabelSelectorRequirement{
					{Key: "env", Operator: metav1.LabelSelectorOpIn, Values: []string{"prod"}},
				},
			},
		},
	}
	// 3. CronJob with map selector and empty selector.
	cj := &batchv1.CronJob{
		ObjectMeta: metav1.ObjectMeta{Namespace: "ns1", Name: "cj1"},
		Spec: batchv1.CronJobSpec{
			JobTemplate: batchv1.JobTemplateSpec{
				Spec: batchv1.JobSpec{
					Template: corev1.PodTemplateSpec{
						ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"job": "nightly"}},
					},
				},
			},
		},
	}

	depInf := newStubInformer(depRV, depNoRV)
	cjInf := newStubInformer(cj)
	f := &vpaTargetSelectorFetcher{
		informersMap: map[wellKnownController]cache.SharedIndexInformer{
			deployment: depInf,
			cronJob:    cjInf,
		},
		selectorCache: make(map[selectorCacheKey]selectorCacheEntry),
	}

	// RV hit + update.
	vpaRV := makeVPA("ns1", "vpa-rv", "Deployment", "dep-rv")
	sel1, str1, err := f.FetchWithString(ctx, vpaRV)
	require.NoError(t, err)
	assert.Equal(t, "app=v1", str1)
	assert.Equal(t, sel1.String(), str1)

	sel2, str2, err := f.FetchWithString(ctx, vpaRV)
	require.NoError(t, err)
	assert.Equal(t, "app=v1", str2)
	assert.True(t, sel2.Matches(labels.Set{"app": "v1"}))

	// Replace with new RV.
	depRV2 := depRV.DeepCopy()
	depRV2.ResourceVersion = "11"
	depRV2.Spec.Selector.MatchLabels["app"] = "v2"
	require.NoError(t, depInf.GetStore().Update(depRV2))

	sel3, str3, err := f.FetchWithString(ctx, vpaRV)
	require.NoError(t, err)
	assert.Equal(t, "app=v2", str3)
	assert.True(t, sel3.Matches(labels.Set{"app": "v2"}))

	// Empty RV hit + in-place mutation invalidation (both MatchLabels and MatchExpressions).
	vpaNoRV := makeVPA("ns1", "vpa-norv", "Deployment", "dep-norv")
	_, strA, err := f.FetchWithString(ctx, vpaNoRV)
	require.NoError(t, err)
	assert.Equal(t, "app=alpha,env in (prod)", strA)

	// Second call hits cache with zero allocations.
	_, strB, err := f.FetchWithString(ctx, vpaNoRV)
	require.NoError(t, err)
	assert.Equal(t, strA, strB)

	// Mutate MatchLabels in place with empty RV.
	depNoRV.Spec.Selector.MatchLabels["app"] = "beta"
	_, strC, err := f.FetchWithString(ctx, vpaNoRV)
	require.NoError(t, err)
	assert.Equal(t, "app=beta,env in (prod)", strC)

	// Mutate MatchExpressions Values slice in place with empty RV.
	depNoRV.Spec.Selector.MatchExpressions[0].Values[0] = "staging"
	_, strD, err := f.FetchWithString(ctx, vpaNoRV)
	require.NoError(t, err)
	assert.Equal(t, "app=beta,env in (staging)", strD)

	// CronJob non-empty -> empty selector transitions to labels.Nothing().
	vpaCJ := makeVPA("ns1", "vpa-cj", "CronJob", "cj1")
	selCJ, strCJ, err := f.FetchWithString(ctx, vpaCJ)
	require.NoError(t, err)
	assert.Equal(t, "job=nightly", strCJ)
	assert.True(t, selCJ.Matches(labels.Set{"job": "nightly"}))

	cj.Spec.JobTemplate.Spec.Template.Labels = nil
	selCJEmpty, strCJEmpty, err := f.FetchWithString(ctx, vpaCJ)
	require.NoError(t, err)
	assert.True(t, selCJEmpty.Empty() == labels.Nothing().Empty())
	assert.False(t, selCJEmpty.Matches(labels.Set{"job": "nightly"}))
	assert.Equal(t, labels.Nothing().String(), strCJEmpty)

	// Eviction on delete.
	require.NoError(t, depInf.GetStore().Delete(depRV2))
	_, _, err = f.FetchWithString(ctx, vpaRV)
	assert.Error(t, err)
	_, present := f.selectorCache[selectorCacheKey{kind: deployment, namespace: "ns1", name: "dep-rv"}]
	assert.False(t, present)

	// Concurrent FetchWithString calls under -race.
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			for range 20 {
				sel, str, fetchErr := f.FetchWithString(ctx, vpaNoRV)
				assert.NoError(t, fetchErr)
				assert.Equal(t, "app=beta,env in (staging)", str)
				assert.True(t, sel.Matches(labels.Set{"app": "beta", "env": "staging"}))
			}
		})
	}
	wg.Wait()
}

type emptyRESTMappingsMapper struct {
	apimeta.RESTMapper
}

func (emptyRESTMappingsMapper) RESTMappings(gk schema.GroupKind, versions ...string) ([]*apimeta.RESTMapping, error) {
	return nil, nil
}

func TestVpaTargetSelectorFetcherNilSelectorOnEmptyRESTMappings(t *testing.T) {
	ctx := context.Background()
	f := &vpaTargetSelectorFetcher{
		mapper: emptyRESTMappingsMapper{},
	}
	customVPA := &vpa_types.VerticalPodAutoscaler{
		ObjectMeta: metav1.ObjectMeta{Namespace: "ns1", Name: "vpa-custom"},
		Spec: vpa_types.VerticalPodAutoscalerSpec{
			TargetRef: &autoscalingv1.CrossVersionObjectReference{
				APIVersion: "example.com/v1",
				Kind:       "CustomWorkload",
				Name:       "cw-1",
			},
		},
	}

	sel, selStr, err := f.FetchWithString(ctx, customVPA)
	require.NoError(t, err)
	assert.Nil(t, sel)
	assert.Empty(t, selStr)

	selOnly, err := f.Fetch(ctx, customVPA)
	require.NoError(t, err)
	assert.Nil(t, selOnly)
}
