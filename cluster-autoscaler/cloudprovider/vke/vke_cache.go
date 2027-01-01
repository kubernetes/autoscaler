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
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"k8s.io/autoscaler/cluster-autoscaler/cloudprovider/vke/sdk"
	"k8s.io/klog/v2"
	"sigs.k8s.io/cluster-autoscaler/pkg/cloudprovider"
)

const (
	// defaultNodePoolsCacheTTL is how long a node pool listing is reused by Refresh.
	defaultNodePoolsCacheTTL = 30 * time.Second
	// defaultNodesCacheTTL is how long the node listing of a pool is reused.
	defaultNodesCacheTTL = 60 * time.Second
	// maxCacheTTL bounds the configurable TTLs, so changes made outside the autoscaler are never missed for long.
	maxCacheTTL = 5 * time.Minute

	// mutationSettleTime is how long after an add or delete attempt the node pool cache is bypassed, so the
	// target sizes follow the API while the change is taking effect.
	mutationSettleTime = 60 * time.Second

	// nodesMaxStaleness is the oldest node listing that may be served when the API fails.
	nodesMaxStaleness = 5 * time.Minute
	// nodesRetryInterval is the minimum time between a failed node listing of a pool and the next attempt.
	nodesRetryInterval = 10 * time.Second

	// missSweepInterval is the minimum time between two sweeps of all pools for an unknown provider ID.
	missSweepInterval = 30 * time.Second
	// missSweepMaxAge is the age from which a sweep lists a pool again.
	missSweepMaxAge = 10 * time.Second

	// statsInterval is how often the number of API calls is logged.
	statsInterval = 5 * time.Minute
)

// nodesFetch is a node listing in progress, shared by all the callers that need it.
type nodesFetch struct {
	done      chan struct{}
	instances []cloudprovider.Instance
	err       error
}

// poolNodes is the cached node listing of a pool.
type poolNodes struct {
	instances []cloudprovider.Instance
	fetchedAt time.Time
	// dirty is set when a node was added or deleted since the listing.
	dirty bool

	failedAt time.Time
	lastErr  error

	inflight *nodesFetch
}

// missSweep is a listing of all the pools, looking for provider IDs that are not indexed.
type missSweep struct {
	done chan struct{}
	err  error
}

// apiCallStats counts the VKE API calls since the last time they were logged.
type apiCallStats struct {
	since                                                          time.Time
	listPools, listNodes, listFlavors, addNode, deleteNode, sweeps int
}

// cloudState is the VKE API state shared by the main loop and the goroutines of the autoscaler core.
// Its mutex is never held during an API call.
type cloudState struct {
	mu sync.Mutex

	pools          []sdk.NodePool
	poolsFetchedAt time.Time
	lastMutationAt time.Time
	// overlap holds the size changes made since the running node pool listing started, nil if there is none.
	overlap map[string]int

	nodes map[string]*poolNodes
	// poolByProviderID maps the provider ID of a node to the ID of its pool.
	poolByProviderID map[string]string

	lastSweepAt  time.Time
	lastSweepErr error
	sweep        *missSweep

	deleteLocks map[string]*sync.Mutex

	stats apiCallStats
}

func newCloudState() cloudState {
	return cloudState{
		nodes:            make(map[string]*poolNodes),
		poolByProviderID: make(map[string]string),
		deleteLocks:      make(map[string]*sync.Mutex),
	}
}

// client returns the current API client.
func (m *VKEManager) client() ClientInterface {
	m.state.mu.Lock()
	defer m.state.mu.Unlock()
	return m.Client
}

// setClient replaces the API client.
func (m *VKEManager) setClient(client ClientInterface) {
	m.state.mu.Lock()
	defer m.state.mu.Unlock()
	m.Client = client
}

// nodePools returns a copy of the last known node pools.
func (m *VKEManager) nodePools() []sdk.NodePool {
	m.state.mu.Lock()
	defer m.state.mu.Unlock()
	return append([]sdk.NodePool(nil), m.state.pools...)
}

// nodePool returns the last known state of a node pool.
func (m *VKEManager) nodePool(poolID string) (sdk.NodePool, bool) {
	m.state.mu.Lock()
	defer m.state.mu.Unlock()
	for _, pool := range m.state.pools {
		if pool.ID == poolID {
			return pool, true
		}
	}
	return sdk.NodePool{}, false
}

// refreshNodePools lists the node pools, unless the last listing is recent and no node was added or deleted lately.
func (m *VKEManager) refreshNodePools() error {
	s := &m.state
	now := m.now()

	s.mu.Lock()
	m.logStatsLocked(now)
	fresh := !s.poolsFetchedAt.IsZero() && now.Sub(s.poolsFetchedAt) < m.nodePoolsTTL
	settled := s.lastMutationAt.IsZero() || now.Sub(s.lastMutationAt) >= mutationSettleTime
	if fresh && settled {
		s.mu.Unlock()
		return nil
	}
	s.mu.Unlock()

	for attempt := 0; ; attempt++ {
		s.mu.Lock()
		s.stats.listPools++
		s.overlap = make(map[string]int)
		client := m.Client
		s.mu.Unlock()

		pools, err := client.ListNodePools(context.Background(), m.ClusterID)

		s.mu.Lock()
		overlap := s.overlap
		s.overlap = nil
		if err != nil {
			s.mu.Unlock()
			return err
		}
		if len(overlap) > 0 && attempt == 0 {
			// A node was added or deleted (or an attempt was made) during the listing, so its sizes may be outdated: list once more.
			s.mu.Unlock()
			continue
		}
		m.setNodePoolsLocked(pools)
		// Overtaken again. Counting a deletion twice until the next listing is safer than missing it.
		for poolID, delta := range overlap {
			s.resizeLocked(poolID, delta)
		}
		s.mu.Unlock()
		return nil
	}
}

// setNodePools replaces the known node pools and forgets the nodes of the pools that are gone.
func (m *VKEManager) setNodePools(pools []sdk.NodePool) {
	m.state.mu.Lock()
	defer m.state.mu.Unlock()
	m.setNodePoolsLocked(pools)
}

func (m *VKEManager) setNodePoolsLocked(pools []sdk.NodePool) {
	s := &m.state

	previous := make(map[string]bool, len(s.pools))
	for _, pool := range s.pools {
		previous[pool.ID] = true
	}
	current := make(map[string]bool, len(pools))
	for _, pool := range pools {
		current[pool.ID] = true
		if !previous[pool.ID] {
			// The nodes of a new pool are not indexed yet: do not make them wait for the next sweep.
			s.lastSweepAt = time.Time{}
		}
	}

	for poolID := range s.nodes {
		if !current[poolID] {
			delete(s.nodes, poolID)
		}
	}
	for providerID, poolID := range s.poolByProviderID {
		if !current[poolID] {
			delete(s.poolByProviderID, providerID)
		}
	}

	s.pools = append([]sdk.NodePool(nil), pools...)
	s.poolsFetchedAt = m.now()
}

// resizeLocked adjusts the size of a node pool.
func (s *cloudState) resizeLocked(poolID string, delta int) {
	for i := range s.pools {
		if s.pools[i].ID == poolID {
			s.pools[i].CurrentNodes += delta
		}
	}
}

// hasPoolLocked returns whether the node pool is in the last listing.
func (s *cloudState) hasPoolLocked(poolID string) bool {
	for _, pool := range s.pools {
		if pool.ID == poolID {
			return true
		}
	}
	return false
}

// recordMutation accounts for an attempt to add or delete a node. The API may have acted on a failed attempt too,
// so every attempt invalidates the caches, but only a successful one changes the size (delta).
// The size is corrected by the next listing of the node pools.
func (m *VKEManager) recordMutation(poolID string, delta int) {
	s := &m.state
	s.mu.Lock()
	defer s.mu.Unlock()

	s.lastMutationAt = m.now()
	// The node listings are outdated: the next unknown node, such as the added one, must not wait for a sweep.
	s.lastSweepAt = time.Time{}
	s.resizeLocked(poolID, delta)
	if s.overlap != nil {
		s.overlap[poolID] += delta
	}
	if entry := s.nodes[poolID]; entry != nil {
		entry.dirty = true
		// The result of a listing started before the change must not be cached.
		entry.inflight = nil
	}
}

// addNode adds a node to a pool.
func (m *VKEManager) addNode(poolID string) error {
	m.state.mu.Lock()
	m.state.stats.addNode++
	client := m.Client
	m.state.mu.Unlock()

	_, err := client.AddNode(context.Background(), m.ClusterID, poolID)
	if err != nil {
		m.recordMutation(poolID, 0)
		return err
	}
	m.recordMutation(poolID, 1)
	return nil
}

// deleteNode deletes a node from a pool.
func (m *VKEManager) deleteNode(poolID, instanceID string) error {
	m.state.mu.Lock()
	m.state.stats.deleteNode++
	client := m.Client
	m.state.mu.Unlock()

	err := client.DeleteNode(context.Background(), m.ClusterID, poolID, instanceID)
	if err != nil {
		m.recordMutation(poolID, 0)
		return err
	}
	m.recordMutation(poolID, -1)
	return nil
}

// deleteLock returns the lock that serializes the deletions of a pool.
func (m *VKEManager) deleteLock(poolID string) *sync.Mutex {
	m.state.mu.Lock()
	defer m.state.mu.Unlock()
	lock, ok := m.state.deleteLocks[poolID]
	if !ok {
		lock = &sync.Mutex{}
		m.state.deleteLocks[poolID] = lock
	}
	return lock
}

// poolInstances returns the instances of a pool from a listing younger than maxAge, listing them again if needed.
// If the API fails, the last listing is served as long as it is younger than nodesMaxStaleness.
func (m *VKEManager) poolInstances(poolID string, maxAge time.Duration) ([]cloudprovider.Instance, error) {
	instances, err := m.listInstances(poolID, maxAge)
	if instances != nil {
		return instances, nil
	}
	return nil, err
}

// listInstances is poolInstances, except that the API error is returned together with the last listing.
// The instances are nil only if there is nothing to serve.
func (m *VKEManager) listInstances(poolID string, maxAge time.Duration) ([]cloudprovider.Instance, error) {
	s := &m.state

	s.mu.Lock()
	entry := s.nodes[poolID]
	if entry == nil {
		entry = &poolNodes{}
		s.nodes[poolID] = entry
	}

	now := m.now()
	if !entry.dirty && !entry.fetchedAt.IsZero() && now.Sub(entry.fetchedAt) < maxAge {
		defer s.mu.Unlock()
		return copyInstances(entry.instances), nil
	}
	if fetch := entry.inflight; fetch != nil {
		s.mu.Unlock()
		<-fetch.done
		if fetch.instances == nil {
			return nil, fetch.err
		}
		return copyInstances(fetch.instances), fetch.err
	}
	if entry.lastErr != nil && now.Sub(entry.failedAt) < nodesRetryInterval {
		defer s.mu.Unlock()
		return entry.staleInstances(now), entry.lastErr
	}

	fetch := &nodesFetch{done: make(chan struct{})}
	entry.inflight = fetch
	s.stats.listNodes++
	client := m.Client
	s.mu.Unlock()

	nodes, err := client.ListNodePoolNodes(context.Background(), m.ClusterID, poolID)

	s.mu.Lock()
	defer s.mu.Unlock()
	defer close(fetch.done)

	now = m.now()
	// False if a node was added or deleted, or the pool was removed, during the listing.
	current := s.nodes[poolID] == entry && entry.inflight == fetch && s.hasPoolLocked(poolID)
	if entry.inflight == fetch {
		entry.inflight = nil
	}

	if err != nil {
		entry.failedAt = now
		entry.lastErr = err
		klog.Warningf("Failed to list the nodes of node pool %s: %v", poolID, err)
		fetch.instances, fetch.err = entry.staleInstances(now), err
		return entry.staleInstances(now), err
	}

	klog.V(4).Infof("%d nodes are listed in node pool %s", len(nodes), poolID)
	fetch.instances = toInstances(nodes)
	entry.lastErr = nil
	if current {
		s.indexLocked(poolID, entry.instances, fetch.instances)
		entry.instances = fetch.instances
		entry.fetchedAt = now
		entry.dirty = false
	}
	return copyInstances(fetch.instances), nil
}

// indexLocked replaces the provider IDs indexed for a pool.
func (s *cloudState) indexLocked(poolID string, previous, current []cloudprovider.Instance) {
	for _, instance := range previous {
		if s.poolByProviderID[instance.Id] == poolID {
			delete(s.poolByProviderID, instance.Id)
		}
	}
	for _, instance := range current {
		s.poolByProviderID[instance.Id] = poolID
	}
}

// staleInstances returns a copy of the last listing, or nil if it is too old.
func (n *poolNodes) staleInstances(now time.Time) []cloudprovider.Instance {
	if n.fetchedAt.IsZero() || now.Sub(n.fetchedAt) >= nodesMaxStaleness {
		return nil
	}
	return copyInstances(n.instances)
}

// findPoolID returns the ID of the pool that contains the given provider ID, or an empty string if there is none.
// An unknown ID triggers a listing of all the pools, at most once per missSweepInterval whatever the number of IDs.
func (m *VKEManager) findPoolID(providerID string) (string, error) {
	s := &m.state

	s.mu.Lock()
	if poolID, ok := s.poolByProviderID[providerID]; ok {
		s.mu.Unlock()
		return poolID, nil
	}

	sweep := s.sweep
	if sweep == nil {
		interval := missSweepInterval
		if s.lastSweepErr != nil {
			interval = nodesRetryInterval
		}
		if !s.lastSweepAt.IsZero() && m.now().Sub(s.lastSweepAt) < interval {
			// After an incomplete sweep the node may still belong to a pool, so it is not reported as unmanaged.
			defer s.mu.Unlock()
			return "", s.lastSweepErr
		}

		sweep = &missSweep{done: make(chan struct{})}
		s.sweep = sweep
		s.lastSweepAt = m.now()
		s.stats.sweeps++
		pools := append([]sdk.NodePool(nil), s.pools...)
		s.mu.Unlock()

		klog.V(4).Infof("Provider ID %s is unknown, listing the nodes of all node pools", providerID)
		for _, pool := range pools {
			if _, err := m.listInstances(pool.ID, missSweepMaxAge); err != nil && sweep.err == nil {
				sweep.err = fmt.Errorf("failed to list nodes in node group %s: %w", pool.Name, err)
			}
		}

		s.mu.Lock()
		s.sweep = nil
		s.lastSweepErr = sweep.err
		close(sweep.done)
		s.mu.Unlock()
	} else {
		s.mu.Unlock()
		<-sweep.done
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if poolID, ok := s.poolByProviderID[providerID]; ok {
		return poolID, nil
	}
	return "", sweep.err
}

// logStatsLocked periodically logs the number of API calls.
func (m *VKEManager) logStatsLocked(now time.Time) {
	stats := &m.state.stats
	if stats.since.IsZero() {
		stats.since = now
		return
	}
	if now.Sub(stats.since) < statsInterval {
		return
	}
	klog.Infof("VKE API calls in the last %s: list node pools %d, list nodes %d (sweeps for unknown nodes: %d), list flavors %d, add node %d, delete node %d",
		now.Sub(stats.since).Round(time.Second), stats.listPools, stats.listNodes, stats.sweeps, stats.listFlavors, stats.addNode, stats.deleteNode)
	*stats = apiCallStats{since: now}
}

// toInstances casts API nodes into instances.
func toInstances(nodes []sdk.Node) []cloudprovider.Instance {
	instances := make([]cloudprovider.Instance, 0, len(nodes))
	for _, node := range nodes {
		instances = append(instances, cloudprovider.Instance{
			Id:     providerIDPrefix + strings.TrimPrefix(node.Id, providerIDPrefix),
			Status: toInstanceStatus(node.Status),
		})
	}
	return instances
}

// copyInstances returns a copy that the caller may modify.
func copyInstances(instances []cloudprovider.Instance) []cloudprovider.Instance {
	result := make([]cloudprovider.Instance, 0, len(instances))
	for _, instance := range instances {
		if instance.Status != nil {
			status := *instance.Status
			if status.ErrorInfo != nil {
				errorInfo := *status.ErrorInfo
				status.ErrorInfo = &errorInfo
			}
			instance.Status = &status
		}
		result = append(result, instance)
	}
	return result
}
