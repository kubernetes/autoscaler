/*
Copyright 2026 The Kubernetes Authors.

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

package vke

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	apiv1 "k8s.io/api/core/v1"
	"k8s.io/autoscaler/cluster-autoscaler/cloudprovider/vke/sdk"
)

var errAPI = errors.New("api error")

// fakeAPI is an in-memory VKE API that counts the calls.
type fakeAPI struct {
	mu sync.Mutex

	pools   []sdk.NodePool
	nodes   map[string][]string
	flavors []sdk.Flavor

	poolsErr, nodesErr, flavorsErr error
	// failAdd and failDelete are the 1-based numbers of the calls that fail.
	failAdd, failDelete int
	// onListNodes is called during a node listing, once its result is known.
	onListNodes func()
	// onListPools is called during a node pool listing, once its result is known.
	onListPools func()
	// onDelete is called at the start of a deletion.
	onDelete func()

	listPools, listNodes, listFlavors, adds, deletes int
}

func (f *fakeAPI) ListNodePools(context.Context, string) ([]sdk.NodePool, error) {
	f.mu.Lock()
	f.listPools++
	err := f.poolsErr
	pools := append([]sdk.NodePool(nil), f.pools...)
	for i := range pools {
		pools[i].CurrentNodes = len(f.nodes[pools[i].ID])
	}
	hook := f.onListPools
	f.mu.Unlock()
	if hook != nil {
		hook()
	}
	if err != nil {
		return nil, err
	}
	return pools, nil
}

func (f *fakeAPI) ListNodePoolNodes(_ context.Context, _ string, poolID string) ([]sdk.Node, error) {
	f.mu.Lock()
	f.listNodes++
	err := f.nodesErr
	nodes := make([]sdk.Node, 0)
	for _, id := range f.nodes[poolID] {
		nodes = append(nodes, sdk.Node{Id: providerIDPrefix + id, Status: "READY"})
	}
	hook := f.onListNodes
	f.mu.Unlock()
	if hook != nil {
		hook()
	}
	if err != nil {
		return nil, err
	}
	return nodes, nil
}

func (f *fakeAPI) DeleteNode(_ context.Context, _ string, poolID string, id string) error {
	if f.onDelete != nil {
		f.onDelete()
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.deletes++
	if f.deletes == f.failDelete {
		return errAPI
	}
	kept := make([]string, 0)
	for _, node := range f.nodes[poolID] {
		if node != id {
			kept = append(kept, node)
		}
	}
	f.nodes[poolID] = kept
	return nil
}

func (f *fakeAPI) ListClusterFlavors(context.Context, string) ([]sdk.Flavor, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.listFlavors++
	return f.flavors, f.flavorsErr
}

func (f *fakeAPI) AddNode(_ context.Context, _ string, poolID string) (*sdk.Node, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.adds++
	if f.adds == f.failAdd {
		return nil, errAPI
	}
	f.nodes[poolID] = append(f.nodes[poolID], fmt.Sprintf("%s-new-%d", poolID, f.adds))
	return &sdk.Node{}, nil
}

// set changes the API state while other goroutines may be using it.
func (f *fakeAPI) set(change func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	change()
}

func (f *fakeAPI) nodeListings() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.listNodes
}

type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

// newCacheTest returns a provider with two pools: a with nodes a1, a2 and a3, and b with node b1.
func newCacheTest(t *testing.T) (*VKEProvider, *fakeAPI, *fakeClock) {
	t.Helper()
	provider, _ := newTestProvider(t)
	api := &fakeAPI{
		pools: []sdk.NodePool{
			{ID: "a", Name: "pool-a", Flavor: "small", MinNodes: 1, MaxNodes: 10},
			{ID: "b", Name: "pool-b", Flavor: "small", MinNodes: 0, MaxNodes: 10},
		},
		nodes: map[string][]string{"a": {"a1", "a2", "a3"}, "b": {"b1"}},
	}
	clock := &fakeClock{now: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
	provider.manager.Client = api
	provider.manager.now = clock.Now
	assert.NoError(t, provider.manager.refreshNodePools())
	return provider, api, clock
}

func k8sNode(id string) *apiv1.Node {
	return &apiv1.Node{Spec: apiv1.NodeSpec{ProviderID: providerIDPrefix + id}}
}

func view(t *testing.T, provider *VKEProvider, id string) *NodeGroup {
	t.Helper()
	ng, err := provider.NodeGroupForNode(k8sNode(id))
	assert.NoError(t, err)
	if !assert.NotNil(t, ng) {
		t.FailNow()
	}
	return ng.(*NodeGroup)
}

func assertNoGroup(t *testing.T, provider *VKEProvider, id string) {
	t.Helper()
	ng, err := provider.NodeGroupForNode(k8sNode(id))
	assert.NoError(t, err)
	assert.True(t, ng == nil, "expected an untyped nil")
}

func TestNodePoolsCache(t *testing.T) {
	provider, api, clock := newCacheTest(t)
	m := provider.manager

	for i := 0; i < 3; i++ {
		assert.NoError(t, m.refreshNodePools())
	}
	assert.Equal(t, 1, api.listPools)

	clock.advance(defaultNodePoolsCacheTTL)
	assert.NoError(t, m.refreshNodePools())
	assert.Equal(t, 2, api.listPools)

	m.nodePoolsTTL = 0
	assert.NoError(t, m.refreshNodePools())
	assert.NoError(t, m.refreshNodePools())
	assert.Equal(t, 4, api.listPools)

	api.poolsErr = errAPI
	assert.ErrorIs(t, m.refreshNodePools(), errAPI)
}

func TestNodePoolsCacheBypassedAfterMutation(t *testing.T) {
	mutations := map[string]func(*VKEManager, *fakeAPI) error{
		"add":           func(m *VKEManager, _ *fakeAPI) error { return m.addNode("a") },
		"failed add":    func(m *VKEManager, api *fakeAPI) error { api.failAdd = 1; return m.addNode("a") },
		"delete":        func(m *VKEManager, _ *fakeAPI) error { return m.deleteNode("a", "a1") },
		"failed delete": func(m *VKEManager, api *fakeAPI) error { api.failDelete = 1; return m.deleteNode("a", "a1") },
	}
	for name, mutate := range mutations {
		t.Run(name, func(t *testing.T) {
			provider, api, clock := newCacheTest(t)
			m := provider.manager
			_ = mutate(m, api)

			for i := 0; i < 6; i++ {
				assert.NoError(t, m.refreshNodePools())
				clock.advance(10 * time.Second)
			}
			assert.Equal(t, 7, api.listPools)

			// The change has settled and the last listing is 10 seconds old.
			assert.NoError(t, m.refreshNodePools())
			assert.Equal(t, 7, api.listPools)
		})
	}
}

func TestNodePoolsListingOvertakenByDeletion(t *testing.T) {
	for overtaken, want := range map[int]struct{ size, listings int }{
		1: {size: 2, listings: 2},
		// The last deletion is subtracted from a listing that does not include it.
		2: {size: 1, listings: 2},
	} {
		t.Run(fmt.Sprintf("%d times", overtaken), func(t *testing.T) {
			provider, api, clock := newCacheTest(t)
			clock.advance(defaultNodePoolsCacheTTL)
			api.listPools = 0
			deleted := 0
			api.onListPools = func() {
				if deleted < overtaken {
					deleted++
					assert.NoError(t, provider.manager.deleteNode("a", fmt.Sprintf("a%d", deleted)))
				}
			}

			assert.NoError(t, provider.manager.refreshNodePools())
			assert.Equal(t, want.size, targetSize(t, provider.NodeGroups()[0]))
			assert.Equal(t, want.listings, api.listPools)
		})
	}
}

func TestNodesCache(t *testing.T) {
	provider, api, clock := newCacheTest(t)
	ng := provider.NodeGroups()[0]

	for i := 0; i < 3; i++ {
		instances, err := ng.Nodes()
		assert.NoError(t, err)
		assert.Len(t, instances, 3)
		// Callers own the result.
		instances[0].Id = "changed"
		instances[1].Status.State = 0
	}
	assert.Equal(t, 1, api.listNodes)

	clock.advance(defaultNodesCacheTTL)
	_, err := ng.Nodes()
	assert.NoError(t, err)
	assert.Equal(t, 2, api.listNodes)

	provider.manager.nodesTTL = 0
	_, err = ng.Nodes()
	assert.NoError(t, err)
	assert.Equal(t, 3, api.listNodes)
}

func TestNodesConcurrentCallersShareOneListing(t *testing.T) {
	provider, api, _ := newCacheTest(t)
	release := make(chan struct{})
	api.onListNodes = func() { <-release }

	var wg, started sync.WaitGroup
	for i := 0; i < 50; i++ {
		wg.Add(1)
		started.Add(1)
		go func() {
			defer wg.Done()
			started.Done()
			instances, err := provider.NodeGroups()[0].Nodes()
			assert.NoError(t, err)
			assert.Len(t, instances, 3)
		}()
	}
	started.Wait()
	close(release)
	wg.Wait()
	assert.Equal(t, 1, api.nodeListings())
}

func TestNodesListingFailure(t *testing.T) {
	provider, api, clock := newCacheTest(t)
	ng := provider.NodeGroups()[0]

	_, err := ng.Nodes()
	assert.NoError(t, err)
	api.nodesErr = errAPI

	clock.advance(defaultNodesCacheTTL)
	for i := 0; i < 3; i++ {
		instances, err := ng.Nodes()
		assert.NoError(t, err)
		assert.Len(t, instances, 3)
	}
	assert.Equal(t, 2, api.listNodes, "no retry right after a failure")

	clock.advance(nodesRetryInterval)
	_, err = ng.Nodes()
	assert.NoError(t, err)
	assert.Equal(t, 3, api.listNodes)

	clock.advance(nodesMaxStaleness)
	_, err = ng.Nodes()
	assert.ErrorIs(t, err, errAPI)
	_, err = ng.Nodes()
	assert.ErrorIs(t, err, errAPI)
	assert.Equal(t, 4, api.listNodes)

	api.nodesErr = nil
	clock.advance(nodesRetryInterval)
	_, err = ng.Nodes()
	assert.NoError(t, err)
}

func TestNodesListingOvertakenByMutationIsNotCached(t *testing.T) {
	provider, api, _ := newCacheTest(t)
	ng := provider.NodeGroups()[0]

	api.onListNodes = func() {
		api.set(func() { api.onListNodes = nil })
		assert.NoError(t, provider.manager.addNode("a"))
	}
	_, err := ng.Nodes()
	assert.NoError(t, err)

	instances, err := ng.Nodes()
	assert.NoError(t, err)
	assert.Len(t, instances, 4)
	assert.Equal(t, 2, api.listNodes)
}

func TestUnknownNodesShareOneSweep(t *testing.T) {
	provider, api, clock := newCacheTest(t)
	miss := func() {
		for i := 0; i < 100; i++ {
			assertNoGroup(t, provider, fmt.Sprintf("unknown-%d", i%10))
		}
	}

	miss()
	assert.Equal(t, 2, api.listNodes)

	clock.advance(missSweepInterval - time.Second)
	miss()
	assert.Equal(t, 2, api.listNodes)

	// A node added outside the autoscaler is found by the next sweep.
	api.nodes["b"] = append(api.nodes["b"], "external")
	clock.advance(time.Second)
	assert.Equal(t, "pool-b", view(t, provider, "external").Id())
	miss()
	assert.Equal(t, 4, api.listNodes)
}

func TestConcurrentLookupsWaitForTheSweep(t *testing.T) {
	provider, api, _ := newCacheTest(t)
	release := make(chan struct{})
	api.onListNodes = func() { <-release }

	var wg, started sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		started.Add(1)
		go func() {
			defer wg.Done()
			started.Done()
			ng, err := provider.NodeGroupForNode(k8sNode("b1"))
			assert.NoError(t, err)
			assert.NotNil(t, ng)
		}()
	}
	started.Wait()
	close(release)
	wg.Wait()
	assert.Equal(t, 2, api.nodeListings())
}

func TestIncompleteSweepIsAnError(t *testing.T) {
	provider, api, clock := newCacheTest(t)
	api.nodesErr = errAPI

	// The node must not be taken for an unmanaged one because the API is down.
	for i := 0; i < 10; i++ {
		_, err := provider.NodeGroupForNode(k8sNode("a1"))
		assert.ErrorIs(t, err, errAPI)
	}
	assert.Equal(t, 2, api.listNodes)

	api.nodesErr = nil
	clock.advance(nodesRetryInterval)
	assert.Equal(t, "pool-a", view(t, provider, "a1").Id())
}

func TestSweepServedWithOldListingIsIncomplete(t *testing.T) {
	provider, api, clock := newCacheTest(t)
	view(t, provider, "a1")
	view(t, provider, "b1")
	assert.NoError(t, provider.NodeGroups()[0].IncreaseSize(1))
	api.nodesErr = errAPI

	// The old listing is still served, but it cannot tell that the new node is unmanaged.
	instances, err := provider.NodeGroups()[0].Nodes()
	assert.NoError(t, err)
	assert.Len(t, instances, 3)
	for i := 0; i < 3; i++ {
		_, err = provider.NodeGroupForNode(k8sNode("a-new-1"))
		assert.ErrorIs(t, err, errAPI)
	}
	assert.Equal(t, "pool-a", view(t, provider, "a1").Id(), "known nodes are not affected")

	api.nodesErr = nil
	clock.advance(nodesRetryInterval)
	assert.Equal(t, "pool-a", view(t, provider, "a-new-1").Id())
}

func TestNodeIsRecognizedAfterSweepOvertakenByDeletion(t *testing.T) {
	provider, api, _ := newCacheTest(t)
	api.onListNodes = func() {
		api.set(func() { api.onListNodes = nil })
		assert.NoError(t, provider.manager.deleteNode("a", "a3"))
	}
	_, _ = provider.NodeGroupForNode(k8sNode("a1"))
	assert.Equal(t, "pool-a", view(t, provider, "a1").Id())
}

func TestNodesOfRemovedPoolAreNotIndexed(t *testing.T) {
	provider, api, _ := newCacheTest(t)
	removed := provider.NodeGroups()[1]
	provider.manager.setNodePools(api.pools[:1])

	_, err := removed.Nodes()
	assert.NoError(t, err)
	assert.Empty(t, provider.manager.state.poolByProviderID)
}

func TestAddedNodeIsRecognizedDespiteRecentSweep(t *testing.T) {
	provider, api, _ := newCacheTest(t)
	assertNoGroup(t, provider, "unknown")

	assert.NoError(t, provider.NodeGroups()[0].IncreaseSize(1))
	assert.Equal(t, "pool-a", view(t, provider, "a-new-1").Id())
	assert.Equal(t, 3, api.listNodes, "only the changed pool is listed again")
}

func TestIncreaseSizePartialFailure(t *testing.T) {
	provider, api, _ := newCacheTest(t)
	ng := provider.NodeGroups()[0]
	_, err := ng.Nodes()
	assert.NoError(t, err)

	api.failAdd = 2
	assert.ErrorIs(t, ng.IncreaseSize(3), errAPI)
	assert.Equal(t, 4, targetSize(t, ng))
	assert.Equal(t, 4, targetSize(t, provider.NodeGroups()[0]), "every view sees the new size")

	instances, err := ng.Nodes()
	assert.NoError(t, err)
	assert.Len(t, instances, 4)
}

func TestDeleteNodesPartialFailure(t *testing.T) {
	provider, api, _ := newCacheTest(t)
	api.nodes["a"] = []string{"a1", "a2", "a3", "a4", "a5"}
	provider.manager.nodePoolsTTL = 0
	assert.NoError(t, provider.manager.refreshNodePools())
	ng := view(t, provider, "a1")

	api.failDelete = 2
	assert.ErrorIs(t, ng.DeleteNodes([]*apiv1.Node{k8sNode("a1"), k8sNode("a2"), k8sNode("a3")}), errAPI)
	assert.Equal(t, 4, targetSize(t, ng))
}

func TestConcurrentDeletionsRespectMinSize(t *testing.T) {
	provider, api, _ := newCacheTest(t)
	views := []*NodeGroup{view(t, provider, "a1"), view(t, provider, "a2"), view(t, provider, "a3")}

	// Each deletion lasts long enough for the others to overtake it if they were not serialized.
	var running, overlapping atomic.Int32
	api.onDelete = func() {
		if running.Add(1) > 1 {
			overlapping.Add(1)
		}
		time.Sleep(50 * time.Millisecond)
		running.Add(-1)
	}

	var wg sync.WaitGroup
	errs := make([]error, len(views))
	for i := range views {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs[i] = views[i].DeleteNodes([]*apiv1.Node{k8sNode(fmt.Sprintf("a%d", i+1))})
		}()
	}
	wg.Wait()

	failed := 0
	for _, err := range errs {
		if err != nil {
			failed++
		}
	}
	assert.Zero(t, overlapping.Load())
	assert.Equal(t, 1, failed)
	assert.Equal(t, 2, api.deletes)
	assert.Equal(t, 1, targetSize(t, views[0]))
}

func TestViewFollowsTheNodePool(t *testing.T) {
	provider, api, clock := newCacheTest(t)
	ng := view(t, provider, "a1")

	api.pools[0].MinNodes, api.pools[0].MaxNodes = 2, 4
	api.nodes["a"] = append(api.nodes["a"], "a4")
	clock.advance(defaultNodePoolsCacheTTL)
	assert.NoError(t, provider.manager.refreshNodePools())

	assert.Equal(t, 2, ng.MinSize())
	assert.Equal(t, 4, ng.MaxSize())
	assert.Equal(t, 4, targetSize(t, ng))
}

func TestRemovedNodesAndPoolsAreForgotten(t *testing.T) {
	provider, api, clock := newCacheTest(t)
	view(t, provider, "a1")
	view(t, provider, "b1")

	poolB := api.pools[1]
	api.nodes["a"] = []string{"a2", "a3"}
	api.pools = api.pools[:1]
	clock.advance(defaultNodesCacheTTL)
	assert.NoError(t, provider.manager.refreshNodePools())
	_, err := provider.NodeGroups()[0].Nodes()
	assert.NoError(t, err)

	assertNoGroup(t, provider, "a1")
	assertNoGroup(t, provider, "b1")
	assert.Len(t, provider.manager.state.poolByProviderID, 2)

	// A pool that comes back is recognized without waiting for the next sweep.
	api.pools = append(api.pools, poolB)
	provider.manager.nodePoolsTTL = 0
	assert.NoError(t, provider.manager.refreshNodePools())
	assert.Equal(t, "pool-b", view(t, provider, "b1").Id())
}

func TestFlavorsCache(t *testing.T) {
	t.Run("empty result is cached", func(t *testing.T) {
		provider, api, _ := newCacheTest(t)
		for i := 0; i < 3; i++ {
			assert.Empty(t, provider.GetAvailableGPUTypes())
		}
		assert.Equal(t, 1, api.listFlavors)
	})

	t.Run("failure serves the previous flavors", func(t *testing.T) {
		provider, api, clock := newCacheTest(t)
		api.flavors = []sdk.Flavor{{Id: "small", VCPUs: 2}}
		_, err := provider.manager.getFlavorByName("small")
		assert.NoError(t, err)

		api.flavorsErr = errAPI
		clock.advance(flavorCacheDuration)
		for i := 0; i < 3; i++ {
			flavor, err := provider.manager.getFlavorByName("small")
			assert.NoError(t, err)
			assert.Equal(t, 2, flavor.VCPUs)
		}
		assert.Equal(t, 2, api.listFlavors)

		clock.advance(flavorRetryInterval)
		_, err = provider.manager.getFlavorByName("small")
		assert.NoError(t, err)
		assert.Equal(t, 3, api.listFlavors)
	})

	t.Run("failure without previous flavors", func(t *testing.T) {
		provider, api, _ := newCacheTest(t)
		api.flavorsErr = errAPI
		for i := 0; i < 3; i++ {
			_, err := provider.manager.getFlavorByName("small")
			assert.ErrorIs(t, err, errAPI)
		}
		assert.Equal(t, 1, api.listFlavors)
	})

	t.Run("unknown flavor is looked up again once a minute", func(t *testing.T) {
		provider, api, clock := newCacheTest(t)
		for i := 0; i < 3; i++ {
			_, err := provider.manager.getFlavorByName("new")
			assert.Error(t, err)
		}
		assert.Equal(t, 1, api.listFlavors)

		api.flavors = []sdk.Flavor{{Id: "new"}}
		clock.advance(flavorRetryInterval)
		_, err := provider.manager.getFlavorByName("new")
		assert.NoError(t, err)
		assert.Equal(t, 2, api.listFlavors)
	})
}

func TestCacheTTLConfig(t *testing.T) {
	newManager := func(extra string) (*VKEManager, error) {
		return NewManager(bytes.NewBufferString(`{"cluster_id": "c", "tenant_id": "t", "application_key": "k",
			"application_secret": "s", "openstack_auth_url": "https://example.com"` + extra + `}`))
	}

	m, err := newManager("")
	assert.NoError(t, err)
	assert.Equal(t, 30*time.Second, m.nodePoolsTTL)
	assert.Equal(t, 60*time.Second, m.nodesTTL)

	m, err = newManager(`, "node_pools_cache_ttl_seconds": 0, "nodes_cache_ttl_seconds": 300`)
	assert.NoError(t, err)
	assert.Equal(t, time.Duration(0), m.nodePoolsTTL)
	assert.Equal(t, 5*time.Minute, m.nodesTTL)

	for _, key := range []string{"node_pools_cache_ttl_seconds", "nodes_cache_ttl_seconds"} {
		for _, value := range []int{-1, 301} {
			_, err = newManager(fmt.Sprintf(`, "%s": %d`, key, value))
			assert.ErrorContains(t, err, key)
		}
	}
}

func TestConcurrentUse(t *testing.T) {
	provider, _, clock := newCacheTest(t)

	var wg sync.WaitGroup
	run := func(f func(i int)) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 200; i++ {
				f(i)
			}
		}()
	}
	run(func(int) {
		clock.advance(5 * time.Second)
		provider.manager.setClient(provider.manager.client())
		assert.NoError(t, provider.manager.refreshNodePools())
	})
	run(func(int) {
		for _, ng := range provider.NodeGroups() {
			_, err := ng.Nodes()
			assert.NoError(t, err)
			_ = ng.Debug()
		}
	})
	run(func(i int) {
		_, err := provider.NodeGroupForNode(k8sNode(fmt.Sprintf("a%d", i%6)))
		assert.NoError(t, err)
	})
	run(func(int) { _ = provider.GetAvailableGPUTypes() })
	run(func(i int) {
		ng := provider.NodeGroups()[1]
		if i%2 == 0 {
			_ = ng.IncreaseSize(1)
		} else {
			_ = ng.DeleteNodes([]*apiv1.Node{k8sNode(fmt.Sprintf("b-new-%d", i/2+1))})
		}
	})
	wg.Wait()
}

// TestAPICallsPerMinute replays the calls of the autoscaler core on an idle cluster with one unmanaged node.
func TestAPICallsPerMinute(t *testing.T) {
	provider, api, clock := newCacheTest(t)
	api.listPools = 0
	clock.advance(defaultNodePoolsCacheTTL)

	const minutes = 10
	for loop := 0; loop < minutes*6; loop++ {
		assert.NoError(t, provider.manager.refreshNodePools())
		if loop%12 == 0 {
			for _, ng := range provider.NodeGroups() {
				_, err := ng.Nodes()
				assert.NoError(t, err)
			}
		}
		for i := 0; i < 6; i++ {
			for _, id := range []string{"a1", "a2", "a3", "b1"} {
				view(t, provider, id)
			}
			assertNoGroup(t, provider, "orphan")
		}
		clock.advance(10 * time.Second)
	}
	t.Logf("per minute: %.1f node pool listings, %.1f node listings", float64(api.listPools)/minutes, float64(api.listNodes)/minutes)
	assert.LessOrEqual(t, api.listPools, 2*minutes)
	assert.LessOrEqual(t, api.listNodes, 2*2*minutes+2)
}
