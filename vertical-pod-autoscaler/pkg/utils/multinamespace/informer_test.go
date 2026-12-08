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
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/informers"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/cache"
)

func TestNewInformerSingleReturnsUnwrapped(t *testing.T) {
	inf := podsFn(informers.NewSharedInformerFactory(newTestClient(), 0))
	assert.Same(t, inf, NewInformer(map[string]cache.SharedIndexInformer{"ns-a": inf}))
}

func TestNewInformerPanics(t *testing.T) {
	inf := podsFn(informers.NewSharedInformerFactory(newTestClient(), 0))
	testCases := []struct {
		name     string
		children map[string]cache.SharedIndexInformer
	}{
		{name: "nil map", children: nil},
		{name: "all namespaces mixed with a namespace", children: map[string]cache.SharedIndexInformer{"": inf, "ns-a": inf}},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Panics(t, func() { NewInformer(tc.children) })
		})
	}
}

func TestInformerGetStoreIsComposite(t *testing.T) {
	inf := NewFactories(newTestClient(), []string{"ns-a", "ns-b"}, 0).Informer(podsFn)
	assert.Same(t, inf.GetIndexer(), inf.GetIndexer())
	assert.Same(t, inf.GetIndexer(), inf.GetStore())
	assert.Equal(t, "", inf.LastSyncResourceVersion())
}

// recorder collects the keys of added objects. Children deliver events from
// their own goroutines, so it locks.
type recorder struct {
	mu   sync.Mutex
	keys []string
}

func (r *recorder) add(obj any) {
	key, _ := cache.MetaNamespaceKeyFunc(obj)
	r.mu.Lock()
	defer r.mu.Unlock()
	r.keys = append(r.keys, key)
}

func (r *recorder) snapshot() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.keys...)
}

func TestInformerEventHandlerFiresPerNamespace(t *testing.T) {
	client := newTestClient()
	// Wait for each watch before creating pods: the fake clientset does not
	// replay objects created between the list and the watch.
	var watchMu sync.Mutex
	watched := map[string]bool{}
	client.PrependWatchReactor("pods", func(action k8stesting.Action) (bool, watch.Interface, error) {
		watchMu.Lock()
		defer watchMu.Unlock()
		watched[action.GetNamespace()] = true
		return false, nil, nil
	})

	stopCh := newStopCh(t)
	f := NewFactories(client, []string{"ns-a", "ns-b"}, 0)
	inf := f.Informer(podsFn)
	rec := &recorder{}
	reg, err := inf.AddEventHandler(cache.ResourceEventHandlerFuncs{AddFunc: rec.add})
	require.NoError(t, err)
	f.Start(stopCh)
	f.WaitForCacheSync(stopCh)

	require.Eventually(t, reg.HasSynced, testTimeout, 10*time.Millisecond)
	assert.ElementsMatch(t, []string{"ns-a/p1", "ns-b/p1"}, rec.snapshot())

	require.Eventually(t, func() bool {
		watchMu.Lock()
		defer watchMu.Unlock()
		return watched["ns-a"] && watched["ns-b"]
	}, testTimeout, 10*time.Millisecond)

	ctx := context.Background()
	_, err = client.CoreV1().Pods("ns-c").Create(ctx, newPod("ns-c", "p2"), metav1.CreateOptions{})
	require.NoError(t, err)
	_, err = client.CoreV1().Pods("ns-a").Create(ctx, newPod("ns-a", "p2"), metav1.CreateOptions{})
	require.NoError(t, err)

	require.Eventually(t, func() bool {
		return slices.Contains(rec.snapshot(), "ns-a/p2")
	}, testTimeout, 10*time.Millisecond)
	for _, key := range rec.snapshot() {
		assert.False(t, strings.HasPrefix(key, "ns-c/"), "event from unwatched namespace: %s", key)
	}

	require.NoError(t, inf.RemoveEventHandler(reg))
}

func TestInformerRemoveEventHandlerRejectsForeignRegistration(t *testing.T) {
	testCases := []struct {
		name string
		// foreign returns an informer that is not the composite under test.
		foreign func(f *Factories) cache.SharedIndexInformer
	}{
		{
			name:    "registration on one of its children",
			foreign: func(f *Factories) cache.SharedIndexInformer { return podsFn(f.factories[0]) },
		},
		{
			name: "registration on another composite",
			foreign: func(*Factories) cache.SharedIndexInformer {
				return NewFactories(newTestClient(), []string{"ns-a", "ns-b"}, 0).Informer(podsFn)
			},
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			f := NewFactories(newTestClient(), []string{"ns-a", "ns-b"}, 0)
			inf := f.Informer(podsFn)
			reg, err := tc.foreign(f).AddEventHandler(cache.ResourceEventHandlerFuncs{})
			require.NoError(t, err)
			assert.Error(t, inf.RemoveEventHandler(reg))
		})
	}
}

func TestInformerAddEventHandlerFailsWhenAChildIsStopped(t *testing.T) {
	f := NewFactories(newTestClient(), []string{"ns-a", "ns-b"}, 0)
	inf := f.Informer(podsFn)
	childB := podsFn(f.factories[1])
	stopCh := make(chan struct{})
	close(stopCh)
	childB.Run(stopCh)
	require.True(t, childB.IsStopped())

	_, err := inf.AddEventHandler(cache.ResourceEventHandlerFuncs{})
	assert.ErrorContains(t, err, `namespace "ns-b"`)
}

func TestInformerSetTransformAppliesToEveryChild(t *testing.T) {
	stopCh := newStopCh(t)
	f := NewFactories(newTestClient(), []string{"ns-a", "ns-b"}, 0)
	inf := f.Informer(podsFn)
	require.NoError(t, inf.SetTransform(func(obj any) (any, error) {
		pod := obj.(*corev1.Pod).DeepCopy()
		pod.Labels["transformed"] = "true"
		return pod, nil
	}))
	f.Start(stopCh)
	f.WaitForCacheSync(stopCh)

	items := inf.GetIndexer().List()
	require.Len(t, items, 2)
	for _, item := range items {
		assert.Equal(t, "true", item.(*corev1.Pod).Labels["transformed"])
	}
	assert.Error(t, inf.SetTransform(nil), "children are running, so SetTransform must fail")
}

func TestInformerRunStopsEveryChild(t *testing.T) {
	stopCh := make(chan struct{})
	inf := NewFactories(newTestClient(), []string{"ns-a", "ns-b"}, 0).Informer(podsFn)
	assert.False(t, inf.IsStopped())

	done := make(chan struct{})
	go func() {
		inf.Run(stopCh)
		close(done)
	}()
	require.Eventually(t, inf.HasSynced, testTimeout, 10*time.Millisecond)

	close(stopCh)
	select {
	case <-done:
	case <-time.After(testTimeout):
		t.Fatal("Run did not return after stop")
	}
	assert.True(t, inf.IsStopped())
}
