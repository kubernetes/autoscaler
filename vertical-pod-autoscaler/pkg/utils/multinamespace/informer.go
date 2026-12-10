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
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"k8s.io/apimachinery/pkg/sharding"
	"k8s.io/client-go/tools/cache"
)

// NewInformer wraps informers keyed by namespace into a single
// cache.SharedIndexInformer. One entry returns that informer unchanged. It panics
// on an empty map, and on the all-namespaces key "" combined with other keys.
//
// Each child delivers events from its own goroutine. A handler added to the
// composite receives events from different namespaces concurrently, so it must
// be safe for concurrent use.
func NewInformer(byNamespace map[string]cache.SharedIndexInformer) cache.SharedIndexInformer {
	namespaces := sortedNamespaces(byNamespace)
	if len(namespaces) == 1 {
		return byNamespace[namespaces[0]]
	}
	indexers := make(map[string]cache.Indexer, len(byNamespace))
	checkers := make([]cache.DoneChecker, 0, len(namespaces))
	for _, ns := range namespaces {
		indexers[ns] = byNamespace[ns].GetIndexer()
		checkers = append(checkers, byNamespace[ns].HasSyncedChecker())
	}
	return &informer{
		byNamespace: byNamespace,
		namespaces:  namespaces,
		indexer:     NewIndexer(indexers),
		synced:      newAllDone(namespaces, checkers),
	}
}

// informer is read-only after construction. The children do their own locking.
type informer struct {
	byNamespace map[string]cache.SharedIndexInformer
	// namespaces is the sorted key set of byNamespace.
	namespaces []string
	indexer    cache.Indexer
	synced     *allDone
}

var _ cache.SharedIndexInformer = &informer{}

// each calls fn on every child in namespace order and returns the first error.
func (i *informer) each(fn func(cache.SharedIndexInformer) error) error {
	for _, ns := range i.namespaces {
		if err := fn(i.byNamespace[ns]); err != nil {
			return err
		}
	}
	return nil
}

func (i *informer) all(fn func(cache.SharedIndexInformer) bool) bool {
	for _, ns := range i.namespaces {
		if !fn(i.byNamespace[ns]) {
			return false
		}
	}
	return true
}

func (i *informer) AddEventHandler(handler cache.ResourceEventHandler) (cache.ResourceEventHandlerRegistration, error) {
	return i.addEventHandler(func(child cache.SharedIndexInformer) (cache.ResourceEventHandlerRegistration, error) {
		return child.AddEventHandler(handler)
	})
}

func (i *informer) AddEventHandlerWithResyncPeriod(handler cache.ResourceEventHandler, resyncPeriod time.Duration) (cache.ResourceEventHandlerRegistration, error) {
	return i.addEventHandler(func(child cache.SharedIndexInformer) (cache.ResourceEventHandlerRegistration, error) {
		return child.AddEventHandlerWithResyncPeriod(handler, resyncPeriod)
	})
}

func (i *informer) AddEventHandlerWithOptions(handler cache.ResourceEventHandler, options cache.HandlerOptions) (cache.ResourceEventHandlerRegistration, error) {
	return i.addEventHandler(func(child cache.SharedIndexInformer) (cache.ResourceEventHandlerRegistration, error) {
		return child.AddEventHandlerWithOptions(handler, options)
	})
}

// addEventHandler registers on every child. If a child fails, it removes the
// registrations already made and returns that error.
func (i *informer) addEventHandler(add func(cache.SharedIndexInformer) (cache.ResourceEventHandlerRegistration, error)) (cache.ResourceEventHandlerRegistration, error) {
	reg := &registration{owner: i, children: make([]cache.ResourceEventHandlerRegistration, 0, len(i.namespaces))}
	for _, ns := range i.namespaces {
		child, err := add(i.byNamespace[ns])
		if err != nil {
			return nil, errors.Join(fmt.Errorf("namespace %q: %w", ns, err), i.removeChildren(reg))
		}
		reg.children = append(reg.children, child)
	}
	checkers := make([]cache.DoneChecker, 0, len(reg.children))
	for _, child := range reg.children {
		checkers = append(checkers, child.HasSyncedChecker())
	}
	reg.synced = newAllDone(i.namespaces, checkers)
	return reg, nil
}

// RemoveEventHandler accepts only a registration returned by this informer, and
// removes it from every child.
func (i *informer) RemoveEventHandler(handle cache.ResourceEventHandlerRegistration) error {
	reg, ok := handle.(*registration)
	if !ok || reg.owner != i {
		return fmt.Errorf("registration %v was not returned by this informer", handle)
	}
	return i.removeChildren(reg)
}

// removeChildren removes reg.children, which line up with the first
// len(reg.children) namespaces, and joins the errors.
func (i *informer) removeChildren(reg *registration) error {
	var errs []error
	for n, child := range reg.children {
		if err := i.byNamespace[i.namespaces[n]].RemoveEventHandler(child); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func (i *informer) GetStore() cache.Store {
	return i.indexer
}

func (i *informer) GetIndexer() cache.Indexer {
	return i.indexer
}

// GetController returns a controller that mirrors client-go's own deprecated
// one: Run does nothing, and the sync methods report the composite's state.
// The children's controllers are not reachable through it.
func (i *informer) GetController() cache.Controller {
	return controller{i}
}

// Run runs every child in its own goroutine and returns when all of them return.
func (i *informer) Run(stopCh <-chan struct{}) {
	var wg sync.WaitGroup
	for _, ns := range i.namespaces {
		child := i.byNamespace[ns]
		wg.Go(func() { child.Run(stopCh) })
	}
	wg.Wait()
}

// RunWithContext runs every child in its own goroutine and returns when all of
// them return.
func (i *informer) RunWithContext(ctx context.Context) {
	var wg sync.WaitGroup
	for _, ns := range i.namespaces {
		child := i.byNamespace[ns]
		wg.Go(func() { child.RunWithContext(ctx) })
	}
	wg.Wait()
}

// HasSynced is true when every child has synced.
func (i *informer) HasSynced() bool {
	return i.all(cache.SharedIndexInformer.HasSynced)
}

// HasSyncedChecker completes when every child has synced.
func (i *informer) HasSyncedChecker() cache.DoneChecker {
	return i.synced
}

// LastSyncResourceVersion returns "". There is no single resource version
// across namespaces.
func (*informer) LastSyncResourceVersion() string {
	return ""
}

func (i *informer) SetWatchErrorHandler(handler cache.WatchErrorHandler) error {
	return i.each(func(child cache.SharedIndexInformer) error { return child.SetWatchErrorHandler(handler) })
}

func (i *informer) SetWatchErrorHandlerWithContext(handler cache.WatchErrorHandlerWithContext) error {
	return i.each(func(child cache.SharedIndexInformer) error { return child.SetWatchErrorHandlerWithContext(handler) })
}

func (i *informer) SetTransform(handler cache.TransformFunc) error {
	return i.each(func(child cache.SharedIndexInformer) error { return child.SetTransform(handler) })
}

func (i *informer) SetShardSelector(selector sharding.Selector) error {
	return i.each(func(child cache.SharedIndexInformer) error { return child.SetShardSelector(selector) })
}

// IsStopped is true when every child is stopped.
func (i *informer) IsStopped() bool {
	return i.all(cache.SharedIndexInformer.IsStopped)
}

func (i *informer) AddIndexers(indexers cache.Indexers) error {
	return i.each(func(child cache.SharedIndexInformer) error { return child.AddIndexers(indexers) })
}

// registration holds one child registration per namespace, in namespace order.
type registration struct {
	owner    *informer
	children []cache.ResourceEventHandlerRegistration
	synced   *allDone
}

var _ cache.ResourceEventHandlerRegistration = &registration{}

// HasSynced is true when every child registration has synced.
func (r *registration) HasSynced() bool {
	for _, child := range r.children {
		if !child.HasSynced() {
			return false
		}
	}
	return true
}

// HasSyncedChecker completes when every child registration has synced.
func (r *registration) HasSyncedChecker() cache.DoneChecker {
	return r.synced
}

// controller is the composite's answer to GetController.
type controller struct {
	i *informer
}

var _ cache.Controller = controller{}

func (controller) Run(<-chan struct{})                   {}
func (controller) RunWithContext(context.Context)        {}
func (c controller) HasSynced() bool                     { return c.i.HasSynced() }
func (c controller) HasSyncedChecker() cache.DoneChecker { return c.i.HasSyncedChecker() }
func (controller) LastSyncResourceVersion() string       { return "" }

// allDone is a cache.DoneChecker that completes when every child checker has
// completed. The first call to Done starts one goroutine that waits on the
// children. If a child never completes, that goroutine lives until the process
// exits.
type allDone struct {
	namespaces []string
	checkers   []cache.DoneChecker
	once       sync.Once
	done       chan struct{}
}

var _ cache.DoneChecker = &allDone{}

func newAllDone(namespaces []string, checkers []cache.DoneChecker) *allDone {
	return &allDone{namespaces: namespaces, checkers: checkers}
}

func (a *allDone) Name() string {
	return fmt.Sprintf("%s in namespaces %s", a.checkers[0].Name(), strings.Join(a.namespaces, ","))
}

func (a *allDone) Done() <-chan struct{} {
	a.once.Do(func() {
		a.done = make(chan struct{})
		go func() {
			for _, c := range a.checkers {
				<-c.Done()
			}
			close(a.done)
		}()
	})
	return a.done
}
