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

package multinamespace

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	listersv1 "k8s.io/client-go/listers/core/v1"
	"k8s.io/client-go/tools/cache"
)

func appIndexFunc(obj any) ([]string, error) {
	m, err := meta.Accessor(obj)
	if err != nil {
		return nil, err
	}
	return []string{m.GetLabels()["app"]}, nil
}

func newPod(namespace, name string) *corev1.Pod {
	return &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
		Namespace: namespace,
		Name:      name,
		Labels:    map[string]string{"app": "web"},
	}}
}

func newTestIndexer(t *testing.T, namespace string) cache.Indexer {
	idx := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{
		cache.NamespaceIndex: cache.MetaNamespaceIndexFunc,
		"byApp":              appIndexFunc,
	})
	require.NoError(t, idx.Add(newPod(namespace, "p1")))
	return idx
}

func newFixture(t *testing.T) (composite, idxA, idxB cache.Indexer) {
	idxA = newTestIndexer(t, "ns-a")
	idxB = newTestIndexer(t, "ns-b")
	composite = NewIndexer(map[string]cache.Indexer{"ns-a": idxA, "ns-b": idxB})
	return composite, idxA, idxB
}

func TestNewIndexerSingleReturnsUnwrapped(t *testing.T) {
	idxA := newTestIndexer(t, "ns-a")
	assert.Same(t, idxA, NewIndexer(map[string]cache.Indexer{"ns-a": idxA}))
}

func TestNewIndexerPanics(t *testing.T) {
	idx := newTestIndexer(t, "ns-a")
	assert.Panics(t, func() { NewIndexer(nil) })
	assert.Panics(t, func() { NewIndexer(map[string]cache.Indexer{}) })
	assert.Panics(t, func() { NewIndexer(map[string]cache.Indexer{"": idx, "ns-a": idx}) })
	assert.NotPanics(t, func() { NewIndexer(map[string]cache.Indexer{"": idx}) })
}

func TestIndexerGetByKeyRoutes(t *testing.T) {
	idx, _, _ := newFixture(t)
	item, exists, err := idx.GetByKey("ns-b/p1")
	require.NoError(t, err)
	require.True(t, exists)
	assert.Equal(t, "ns-b", item.(*corev1.Pod).Namespace)
}

func TestIndexerGetByKeyUnknownNamespace(t *testing.T) {
	idx, _, _ := newFixture(t)
	_, exists, err := idx.GetByKey("ns-c/p1")
	assert.NoError(t, err)
	assert.False(t, exists)
}

func TestIndexerGetRoutes(t *testing.T) {
	idx, _, _ := newFixture(t)
	item, exists, err := idx.Get(newPod("ns-b", "p1"))
	require.NoError(t, err)
	require.True(t, exists)
	assert.Equal(t, "ns-b", item.(*corev1.Pod).Namespace)

	_, exists, err = idx.Get(newPod("ns-c", "p1"))
	assert.NoError(t, err)
	assert.False(t, exists)
}

func TestIndexerListConcatenates(t *testing.T) {
	idx, _, _ := newFixture(t)
	assert.Len(t, idx.List(), 2)
	assert.Equal(t, []string{"ns-a/p1", "ns-b/p1"}, idx.ListKeys())
}

func TestIndexerTypedListerByNamespace(t *testing.T) {
	idx, _, _ := newFixture(t)
	lister := listersv1.NewPodLister(idx)

	pods, err := lister.Pods("ns-a").List(labels.Everything())
	require.NoError(t, err)
	require.Len(t, pods, 1)
	assert.Equal(t, "ns-a", pods[0].Namespace)

	pods, err = lister.List(labels.Everything())
	require.NoError(t, err)
	assert.Len(t, pods, 2)

	pod, err := lister.Pods("ns-a").Get("p1")
	require.NoError(t, err)
	assert.Equal(t, "ns-a", pod.Namespace)
}

func TestIndexerTypedListerUnknownNamespace(t *testing.T) {
	idx, _, _ := newFixture(t)
	lister := listersv1.NewPodLister(idx)

	pods, err := lister.Pods("ns-c").List(labels.Everything())
	assert.NoError(t, err)
	assert.Empty(t, pods)

	_, err = lister.Pods("ns-c").Get("p1")
	assert.True(t, apierrors.IsNotFound(err))
}

func TestIndexerByIndexCustom(t *testing.T) {
	idx, _, _ := newFixture(t)
	items, err := idx.ByIndex("byApp", "web")
	require.NoError(t, err)
	assert.Len(t, items, 2)

	keys, err := idx.IndexKeys("byApp", "web")
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{"ns-a/p1", "ns-b/p1"}, keys)

	items, err = idx.Index("byApp", newPod("ns-a", "x"))
	require.NoError(t, err)
	assert.Len(t, items, 2)
}

func TestIndexerNamespaceIndexRoutes(t *testing.T) {
	idx, _, _ := newFixture(t)

	items, err := idx.ByIndex(cache.NamespaceIndex, "ns-a")
	require.NoError(t, err)
	assert.Len(t, items, 1)

	items, err = idx.ByIndex(cache.NamespaceIndex, "ns-c")
	assert.NoError(t, err)
	assert.Empty(t, items)

	keys, err := idx.IndexKeys(cache.NamespaceIndex, "ns-b")
	require.NoError(t, err)
	assert.Equal(t, []string{"ns-b/p1"}, keys)

	keys, err = idx.IndexKeys(cache.NamespaceIndex, "ns-c")
	assert.NoError(t, err)
	assert.Empty(t, keys)

	items, err = idx.Index(cache.NamespaceIndex, &metav1.ObjectMeta{Namespace: "ns-c"})
	assert.NoError(t, err)
	assert.Empty(t, items)
}

func TestIndexerListIndexFuncValues(t *testing.T) {
	idx, _, _ := newFixture(t)
	assert.Equal(t, []string{"web"}, idx.ListIndexFuncValues("byApp"))
	assert.ElementsMatch(t, []string{"ns-a", "ns-b"}, idx.ListIndexFuncValues(cache.NamespaceIndex))
}

func TestIndexerGetIndexers(t *testing.T) {
	idx, _, _ := newFixture(t)
	assert.Contains(t, idx.GetIndexers(), "byApp")
	assert.Contains(t, idx.GetIndexers(), cache.NamespaceIndex)
}

func TestIndexerAddIndexersAppliesToAll(t *testing.T) {
	idx, idxA, idxB := newFixture(t)
	err := idx.AddIndexers(cache.Indexers{"byName": func(obj any) ([]string, error) {
		m, err := meta.Accessor(obj)
		if err != nil {
			return nil, err
		}
		return []string{m.GetName()}, nil
	}})
	require.NoError(t, err)
	assert.Contains(t, idxA.GetIndexers(), "byName")
	assert.Contains(t, idxB.GetIndexers(), "byName")
	items, err := idx.ByIndex("byName", "p1")
	require.NoError(t, err)
	assert.Len(t, items, 2)
}

func TestIndexerAddUpdateDelete(t *testing.T) {
	idx, idxA, _ := newFixture(t)

	require.NoError(t, idx.Add(newPod("ns-a", "p2")))
	_, exists, _ := idxA.GetByKey("ns-a/p2")
	assert.True(t, exists)

	require.NoError(t, idx.Update(newPod("ns-a", "p2")))

	require.NoError(t, idx.Delete(newPod("ns-a", "p2")))
	_, exists, _ = idxA.GetByKey("ns-a/p2")
	assert.False(t, exists)
}

func TestIndexerAddRejectsUnknownNamespace(t *testing.T) {
	idx, _, _ := newFixture(t)
	assert.Error(t, idx.Add(newPod("ns-c", "p1")))
	assert.Error(t, idx.Update(newPod("ns-c", "p1")))
	assert.Error(t, idx.Delete(newPod("ns-c", "p1")))
}

func TestIndexerReplaceErrors(t *testing.T) {
	idx, _, _ := newFixture(t)
	assert.Error(t, idx.Replace(nil, ""))
}

func TestIndexerResync(t *testing.T) {
	idx, _, _ := newFixture(t)
	assert.NoError(t, idx.Resync())
}

func TestIndexerBookmarkAndResourceVersion(t *testing.T) {
	idx, _, _ := newFixture(t)
	idx.Bookmark("5")
	assert.Equal(t, "", idx.LastStoreSyncResourceVersion())
}
