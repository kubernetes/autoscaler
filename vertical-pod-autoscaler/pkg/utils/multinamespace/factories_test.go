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
	"reflect"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes/fake"
	listersv1 "k8s.io/client-go/listers/core/v1"
	"k8s.io/client-go/tools/cache"
)

func podsFn(f informers.SharedInformerFactory) cache.SharedIndexInformer {
	return f.Core().V1().Pods().Informer()
}

func newTestClient() *fake.Clientset {
	return fake.NewClientset(newPod("ns-a", "p1"), newPod("ns-b", "p1"), newPod("ns-c", "p1"))
}

func newStopCh(t *testing.T) chan struct{} {
	stopCh := make(chan struct{})
	t.Cleanup(func() { close(stopCh) })
	return stopCh
}

// Generated Informer() methods wrap the factory's cached informer in a new value
// on every call, so the tests compare the informer's indexer, which is shared.
func TestFromFactoryReturnsFactoryInformer(t *testing.T) {
	sf := informers.NewSharedInformerFactory(newTestClient(), 0)
	inf := FromFactory(sf).Informer(podsFn)
	_, wrapped := inf.(*informer)
	assert.False(t, wrapped)
	assert.Same(t, sf.Core().V1().Pods().Informer().GetIndexer(), inf.GetIndexer())
}

func TestFactoriesInformerIsCached(t *testing.T) {
	f := NewFactories(newTestClient(), []string{"ns-a", "ns-b"}, 0)
	assert.Same(t, f.Informer(podsFn), f.Informer(podsFn))
}

func TestFactoriesSingleNamespaceReturnsFactoryInformer(t *testing.T) {
	f := NewFactories(newTestClient(), []string{"ns-a"}, 0)
	inf := f.Informer(podsFn)
	_, wrapped := inf.(*informer)
	assert.False(t, wrapped)
	assert.Same(t, podsFn(f.factories[0]).GetIndexer(), inf.GetIndexer())
}

func TestFactoriesListsOnlyListedNamespaces(t *testing.T) {
	stopCh := newStopCh(t)
	f := NewFactories(newTestClient(), []string{"ns-a", "ns-b"}, 0)
	inf := f.Informer(podsFn)
	f.Start(stopCh)

	synced := f.WaitForCacheSync(stopCh)
	require.NotEmpty(t, synced)
	for typ, ok := range synced {
		assert.True(t, ok, "type %v not synced", typ)
	}

	pods, err := listersv1.NewPodLister(inf.GetIndexer()).List(labels.Everything())
	require.NoError(t, err)
	namespaces := make([]string, 0, len(pods))
	for _, pod := range pods {
		namespaces = append(namespaces, pod.Namespace)
	}
	assert.ElementsMatch(t, []string{"ns-a", "ns-b"}, namespaces)
	assert.True(t, inf.HasSynced())

	ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
	defer cancel()
	assert.True(t, cache.WaitFor(ctx, "", inf.HasSyncedChecker()))
}

func TestMergeSynced(t *testing.T) {
	podType := reflect.TypeFor[*corev1.Pod]()
	nodeType := reflect.TypeFor[*corev1.Node]()

	testCases := []struct {
		name  string
		input []map[reflect.Type]bool
		want  map[reflect.Type]bool
	}{
		{
			name:  "unsynced in one factory is unsynced",
			input: []map[reflect.Type]bool{{podType: true}, {podType: false}},
			want:  map[reflect.Type]bool{podType: false},
		},
		{
			name:  "missing from one factory is unsynced",
			input: []map[reflect.Type]bool{{podType: true, nodeType: true}, {podType: true}},
			want:  map[reflect.Type]bool{podType: true, nodeType: false},
		},
		{
			name:  "synced in every factory is synced",
			input: []map[reflect.Type]bool{{podType: true, nodeType: true}, {podType: true, nodeType: true}},
			want:  map[reflect.Type]bool{podType: true, nodeType: true},
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, mergeSynced(tc.input))
		})
	}
}

const testTimeout = 10 * time.Second
