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
	testCases := []struct {
		name      string
		children  map[string]cache.Indexer
		wantPanic bool
	}{
		{name: "nil map", children: nil, wantPanic: true},
		{name: "empty map", children: map[string]cache.Indexer{}, wantPanic: true},
		{name: "all namespaces mixed with a namespace", children: map[string]cache.Indexer{"": idx, "ns-a": idx}, wantPanic: true},
		{name: "all namespaces alone", children: map[string]cache.Indexer{"": idx}, wantPanic: false},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			newIndexer := func() { NewIndexer(tc.children) }
			if tc.wantPanic {
				assert.Panics(t, newIndexer)
			} else {
				assert.NotPanics(t, newIndexer)
			}
		})
	}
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
	testCases := []struct {
		name       string
		pod        *corev1.Pod
		wantExists bool
	}{
		{name: "listed namespace", pod: newPod("ns-b", "p1"), wantExists: true},
		{name: "unlisted namespace", pod: newPod("ns-c", "p1"), wantExists: false},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			item, exists, err := idx.Get(tc.pod)
			require.NoError(t, err)
			require.Equal(t, tc.wantExists, exists)
			if tc.wantExists {
				assert.Equal(t, tc.pod.Namespace, item.(*corev1.Pod).Namespace)
			}
		})
	}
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

// indexLookup is one call to a cache.Indexer index method, normalised to the
// keys of the objects it returns.
type indexLookup struct {
	name string
	keys func(idx cache.Indexer) ([]string, error)
	want []string
}

func objectKeys(items []any, err error) ([]string, error) {
	keys := make([]string, 0, len(items))
	for _, item := range items {
		key, keyErr := cache.MetaNamespaceKeyFunc(item)
		if keyErr != nil {
			return nil, keyErr
		}
		keys = append(keys, key)
	}
	return keys, err
}

func runIndexLookups(t *testing.T, idx cache.Indexer, testCases []indexLookup) {
	t.Helper()
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := tc.keys(idx)
			require.NoError(t, err)
			assert.ElementsMatch(t, tc.want, got)
		})
	}
}

func TestIndexerByIndexCustom(t *testing.T) {
	idx, _, _ := newFixture(t)
	both := []string{"ns-a/p1", "ns-b/p1"}
	runIndexLookups(t, idx, []indexLookup{
		{
			name: "ByIndex",
			keys: func(idx cache.Indexer) ([]string, error) { return objectKeys(idx.ByIndex("byApp", "web")) },
			want: both,
		},
		{
			name: "IndexKeys",
			keys: func(idx cache.Indexer) ([]string, error) { return idx.IndexKeys("byApp", "web") },
			want: both,
		},
		{
			name: "Index",
			keys: func(idx cache.Indexer) ([]string, error) { return objectKeys(idx.Index("byApp", newPod("ns-a", "x"))) },
			want: both,
		},
	})
}

func TestIndexerNamespaceIndexRoutes(t *testing.T) {
	idx, _, _ := newFixture(t)
	runIndexLookups(t, idx, []indexLookup{
		{
			name: "ByIndex listed namespace",
			keys: func(idx cache.Indexer) ([]string, error) {
				return objectKeys(idx.ByIndex(cache.NamespaceIndex, "ns-a"))
			},
			want: []string{"ns-a/p1"},
		},
		{
			name: "ByIndex unlisted namespace",
			keys: func(idx cache.Indexer) ([]string, error) {
				return objectKeys(idx.ByIndex(cache.NamespaceIndex, "ns-c"))
			},
			want: nil,
		},
		{
			name: "IndexKeys listed namespace",
			keys: func(idx cache.Indexer) ([]string, error) { return idx.IndexKeys(cache.NamespaceIndex, "ns-b") },
			want: []string{"ns-b/p1"},
		},
		{
			name: "IndexKeys unlisted namespace",
			keys: func(idx cache.Indexer) ([]string, error) { return idx.IndexKeys(cache.NamespaceIndex, "ns-c") },
			want: nil,
		},
		{
			name: "Index unlisted namespace",
			keys: func(idx cache.Indexer) ([]string, error) {
				return objectKeys(idx.Index(cache.NamespaceIndex, &metav1.ObjectMeta{Namespace: "ns-c"}))
			},
			want: nil,
		},
	})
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
	testCases := []struct {
		name string
		op   func(obj any) error
	}{
		{name: "Add", op: idx.Add},
		{name: "Update", op: idx.Update},
		{name: "Delete", op: idx.Delete},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Error(t, tc.op(newPod("ns-c", "p1")))
		})
	}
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
