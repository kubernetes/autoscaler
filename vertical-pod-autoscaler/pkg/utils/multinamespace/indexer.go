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
	"errors"
	"fmt"
	"maps"
	"slices"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/client-go/tools/cache"
)

// NewIndexer wraps indexers keyed by namespace into a single cache.Indexer that
// routes by namespace. One entry returns that indexer unchanged. It panics on an
// empty map, and on the all-namespaces key "" combined with other keys.
func NewIndexer(byNamespace map[string]cache.Indexer) cache.Indexer {
	namespaces := sortedNamespaces(byNamespace)
	if len(namespaces) == 1 {
		return byNamespace[namespaces[0]]
	}
	return &indexer{byNamespace: byNamespace, namespaces: namespaces}
}

// sortedNamespaces returns the sorted keys of byNamespace. It panics on an empty
// map, and on the all-namespaces key "" combined with other keys.
func sortedNamespaces[V any](byNamespace map[string]V) []string {
	if len(byNamespace) == 0 {
		panic("multinamespace: at least one namespace is required")
	}
	if _, ok := byNamespace[metav1.NamespaceAll]; ok && len(byNamespace) > 1 {
		panic("multinamespace: the all-namespaces key \"\" cannot be combined with other namespaces")
	}
	return slices.Sorted(maps.Keys(byNamespace))
}

// indexer is read-only after construction, so it needs no locking of its own.
type indexer struct {
	byNamespace map[string]cache.Indexer
	// namespaces is the sorted key set of byNamespace.
	namespaces []string
}

var _ cache.Indexer = &indexer{}

func (i *indexer) forObject(obj any) (cache.Indexer, string, error) {
	m, err := meta.Accessor(obj)
	if err != nil {
		return nil, "", err
	}
	ns := m.GetNamespace()
	return i.byNamespace[ns], ns, nil
}

func (i *indexer) write(obj any, op func(cache.Indexer) error) error {
	idx, ns, err := i.forObject(obj)
	if err != nil {
		return err
	}
	if idx == nil {
		return fmt.Errorf("namespace %q is not watched", ns)
	}
	return op(idx)
}

func (i *indexer) Add(obj any) error {
	return i.write(obj, func(idx cache.Indexer) error { return idx.Add(obj) })
}

func (i *indexer) Update(obj any) error {
	return i.write(obj, func(idx cache.Indexer) error { return idx.Update(obj) })
}

func (i *indexer) Delete(obj any) error {
	return i.write(obj, func(idx cache.Indexer) error { return idx.Delete(obj) })
}

func (i *indexer) Get(obj any) (any, bool, error) {
	idx, _, err := i.forObject(obj)
	if err != nil || idx == nil {
		return nil, false, err
	}
	return idx.Get(obj)
}

func (i *indexer) GetByKey(key string) (any, bool, error) {
	ns, _, err := cache.SplitMetaNamespaceKey(key)
	if err != nil {
		return nil, false, err
	}
	idx := i.byNamespace[ns]
	if idx == nil {
		return nil, false, nil
	}
	return idx.GetByKey(key)
}

func (i *indexer) List() []any {
	var out []any
	for _, ns := range i.namespaces {
		out = append(out, i.byNamespace[ns].List()...)
	}
	return out
}

func (i *indexer) ListKeys() []string {
	var out []string
	for _, ns := range i.namespaces {
		out = append(out, i.byNamespace[ns].ListKeys()...)
	}
	return out
}

// LastStoreSyncResourceVersion returns "". There is no single resource version
// across namespaces.
func (*indexer) LastStoreSyncResourceVersion() string {
	return ""
}

// Bookmark forwards the resource version to every child.
func (i *indexer) Bookmark(rv string) {
	for _, ns := range i.namespaces {
		i.byNamespace[ns].Bookmark(rv)
	}
}

// Replace always fails. Informers own their stores and replace each one separately.
func (*indexer) Replace([]any, string) error {
	return errors.New("multinamespace indexer does not support Replace")
}

func (i *indexer) Resync() error {
	var errs []error
	for _, ns := range i.namespaces {
		if err := i.byNamespace[ns].Resync(); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// Index routes by the object's namespace for cache.NamespaceIndex, and
// concatenates across namespaces for any other index.
func (i *indexer) Index(indexName string, obj any) ([]any, error) {
	if indexName == cache.NamespaceIndex {
		idx, _, err := i.forObject(obj)
		if err != nil || idx == nil {
			return nil, err
		}
		return idx.Index(indexName, obj)
	}
	return fanOut(i, func(idx cache.Indexer) ([]any, error) { return idx.Index(indexName, obj) })
}

// IndexKeys routes by the indexed value for cache.NamespaceIndex, and
// concatenates across namespaces for any other index.
func (i *indexer) IndexKeys(indexName, indexedValue string) ([]string, error) {
	if indexName == cache.NamespaceIndex {
		idx := i.byNamespace[indexedValue]
		if idx == nil {
			return nil, nil
		}
		return idx.IndexKeys(indexName, indexedValue)
	}
	return fanOut(i, func(idx cache.Indexer) ([]string, error) { return idx.IndexKeys(indexName, indexedValue) })
}

// ByIndex routes by the indexed value for cache.NamespaceIndex, and
// concatenates across namespaces for any other index.
func (i *indexer) ByIndex(indexName, indexedValue string) ([]any, error) {
	if indexName == cache.NamespaceIndex {
		idx := i.byNamespace[indexedValue]
		if idx == nil {
			return nil, nil
		}
		return idx.ByIndex(indexName, indexedValue)
	}
	return fanOut(i, func(idx cache.Indexer) ([]any, error) { return idx.ByIndex(indexName, indexedValue) })
}

// ListIndexFuncValues returns the sorted union of values across namespaces.
func (i *indexer) ListIndexFuncValues(indexName string) []string {
	values := sets.New[string]()
	for _, ns := range i.namespaces {
		values.Insert(i.byNamespace[ns].ListIndexFuncValues(indexName)...)
	}
	return sets.List(values)
}

// fanOut calls fn on every namespace's indexer in order and concatenates the results.
func fanOut[T any](i *indexer, fn func(cache.Indexer) ([]T, error)) ([]T, error) {
	var out []T
	for _, ns := range i.namespaces {
		items, err := fn(i.byNamespace[ns])
		if err != nil {
			return nil, err
		}
		out = append(out, items...)
	}
	return out, nil
}

// GetIndexers returns the indexers of the first namespace. All children share them.
func (i *indexer) GetIndexers() cache.Indexers {
	return i.byNamespace[i.namespaces[0]].GetIndexers()
}

// AddIndexers adds the indexers to every child and returns the first error.
func (i *indexer) AddIndexers(newIndexers cache.Indexers) error {
	for _, ns := range i.namespaces {
		if err := i.byNamespace[ns].AddIndexers(newIndexers); err != nil {
			return err
		}
	}
	return nil
}
