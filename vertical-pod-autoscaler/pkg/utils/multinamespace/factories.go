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
	"reflect"
	"sync"
	"time"

	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/cache"
)

// Factories holds one SharedInformerFactory per namespace in the list.
type Factories struct {
	// namespaces lines up with factories. It is nil when built by FromFactory,
	// and is only read when there is more than one factory.
	namespaces []string
	factories  []informers.SharedInformerFactory

	mu sync.Mutex
	// composites maps the indexer of the first factory's informer to the
	// composite over all factories' informers of the same type. Generated
	// Informer() methods return a new wrapper on every call around the
	// factory's cached informer, so the informer value is not a stable key. Its
	// indexer is.
	composites map[cache.Indexer]cache.SharedIndexInformer
}

// NewFactories builds one factory per namespace, each restricted to its
// namespace with informers.WithNamespace. It panics on an empty list.
func NewFactories(client kubernetes.Interface, namespaces []string, resync time.Duration, opts ...informers.SharedInformerOption) *Factories {
	if len(namespaces) == 0 {
		panic("multinamespace: NewFactories requires at least one namespace")
	}
	factories := make([]informers.SharedInformerFactory, 0, len(namespaces))
	for _, ns := range namespaces {
		nsOpts := append(append([]informers.SharedInformerOption(nil), opts...), informers.WithNamespace(ns))
		factories = append(factories, informers.NewSharedInformerFactoryWithOptions(client, resync, nsOpts...))
	}
	return &Factories{
		namespaces: namespaces,
		factories:  factories,
		composites: map[cache.Indexer]cache.SharedIndexInformer{},
	}
}

// FromFactory wraps a single factory. Informer returns that factory's informers.
func FromFactory(f informers.SharedInformerFactory) *Factories {
	return &Factories{factories: []informers.SharedInformerFactory{f}}
}

// Informer calls get on every factory, which registers that informer with the
// factory. Start then starts it. With one factory it returns get's result.
// Otherwise it returns a composite informer over every factory's result, built
// on the first call and reused afterwards.
func (f *Factories) Informer(get func(informers.SharedInformerFactory) cache.SharedIndexInformer) cache.SharedIndexInformer {
	first := get(f.factories[0])
	if len(f.factories) == 1 {
		return first
	}

	key := first.GetIndexer()
	f.mu.Lock()
	defer f.mu.Unlock()
	if composite, ok := f.composites[key]; ok {
		return composite
	}
	byNamespace := map[string]cache.SharedIndexInformer{f.namespaces[0]: first}
	for n, factory := range f.factories[1:] {
		byNamespace[f.namespaces[n+1]] = get(factory)
	}
	composite := NewInformer(byNamespace)
	f.composites[key] = composite
	return composite
}

// Start starts every factory.
func (f *Factories) Start(stopCh <-chan struct{}) {
	for _, factory := range f.factories {
		factory.Start(stopCh)
	}
}

// WaitForCacheSync waits on every factory and merges the results: a type is
// synced only if it synced in every factory.
func (f *Factories) WaitForCacheSync(stopCh <-chan struct{}) map[reflect.Type]bool {
	results := make([]map[reflect.Type]bool, 0, len(f.factories))
	for _, factory := range f.factories {
		results = append(results, factory.WaitForCacheSync(stopCh))
	}
	return mergeSynced(results)
}

// mergeSynced marks a type true only if it is true in every map. A type missing
// from any map is false.
func mergeSynced(results []map[reflect.Type]bool) map[reflect.Type]bool {
	merged := map[reflect.Type]bool{}
	for _, result := range results {
		for typ := range result {
			merged[typ] = true
		}
	}
	for typ := range merged {
		for _, result := range results {
			if !result[typ] {
				merged[typ] = false
				break
			}
		}
	}
	return merged
}
