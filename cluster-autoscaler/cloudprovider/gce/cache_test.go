/*
Copyright 2020 The Kubernetes Authors.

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

package gce

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

func TestMachineCache(t *testing.T) {
	type CacheQuery struct {
		zone    string
		machine MachineType
	}
	testCases := []struct {
		desc        string
		machines    []CacheQuery
		wantCPU     map[MachineTypeKey]int64
		wantMissing []MachineTypeKey
	}{
		{
			desc: "replacement",
			machines: []CacheQuery{
				{
					zone: "myzone",
					machine: MachineType{
						Name: "e2-standard-2",
						CPU:  1,
					},
				},
				{
					zone: "myzone",
					machine: MachineType{
						Name: "e2-standard-2",
						CPU:  2,
					},
				},
			},
			wantCPU: map[MachineTypeKey]int64{
				{
					MachineTypeName: "e2-standard-2",
					Zone:            "myzone",
				}: 2,
			},
			wantMissing: []MachineTypeKey{
				{
					Zone:            "myzone2",
					MachineTypeName: "e2-standard-4",
				},
			},
		},
	}
	c := NewGceCache()
	for _, tc := range testCases {
		t.Run(tc.desc, func(t *testing.T) {
			for _, m := range tc.machines {
				c.AddMachine(m.machine, m.zone)
			}
			for mt, wantCPU := range tc.wantCPU {
				m, found := c.GetMachine(mt.MachineTypeName, mt.Zone)
				if !found {
					t.Errorf("Expected to find machine in cache type = %q, zone = %q", mt.MachineTypeName, mt.Zone)
				}
				if m.CPU != wantCPU {
					t.Errorf("Wanted CPU %d but got CPU %d for machine type = %q, zone = %q", wantCPU, m.CPU, mt.MachineTypeName, mt.Zone)
				}
			}
			for _, mt := range tc.wantMissing {
				_, found := c.GetMachine(mt.MachineTypeName, mt.Zone)
				if found {
					t.Errorf("Didn't expect to find in cache machine type = %q, zone = %q", mt.MachineTypeName, mt.Zone)
				}
			}
		})
	}
}

func TestListManagedInstancesResultsCache(t *testing.T) {
	checkInCache := func(c *GceCache, migRef GceRef, expectedResults string) {
		result, found := c.GetListManagedInstancesResults(migRef)
		if !found {
			t.Errorf("Results not found for MIG ref: %s", migRef.String())
		}
		if result != expectedResults {
			t.Errorf("Expected results %s for MIG ref: %s, but got: %s", expectedResults, migRef.String(), result)
		}
	}
	migRef := GceRef{
		Project: "project",
		Zone:    "us-test1",
		Name:    "mig",
	}
	c := NewGceCache()
	c.SetListManagedInstancesResults(migRef, "PAGINATED")
	checkInCache(c, migRef, "PAGINATED")
	c.SetListManagedInstancesResults(migRef, "PAGELESS")
	checkInCache(c, migRef, "PAGELESS")
	c.InvalidateAllListManagedInstancesResults()
	if cacheSize := len(c.listManagedInstancesResultsCache); cacheSize > 0 {
		t.Errorf("Expected listManagedInstancesResultsCache to be empty, but it still contains %d entries", cacheSize)
	}
}

func TestMigInstancesCache(t *testing.T) {
	c := NewGceCache()
	migRef := GceRef{
		Project: "project",
		Zone:    "us-test1",
		Name:    "mig",
	}

	// Pecondition: Cache is empty before it is set
	assert.True(t, c.IsMigInstancesCacheEmpty(migRef), "Expected MIG instances cache to be empty before SetMigInstances was called")

	// When: set MIG instances cache
	instances := make([]GceInstance, 0)
	instances = append(instances, GceInstance{NumericId: 123})
	instances = append(instances, GceInstance{NumericId: 456})
	c.SetMigInstances(migRef, instances, time.Now())

	// Then: can retrieve instances from cache by MIG reference
	gotInstances, found := c.GetMigInstances(context.Background(), migRef)
	assert.False(t, c.IsMigInstancesCacheEmpty(migRef), "Expected MIG instances cache to not be empty after SetMigInstances was called")
	assert.True(t, found, "Expected MIG insatcnes cache to be populated")
	assert.Equal(t, gotInstances, instances)

	// When: Invalidate the cache
	c.InvalidateAllMigInstances(context.Background())

	// Then: Cache is empty
	_, found = c.GetMigInstances(context.Background(), migRef)
	assert.False(t, found, "Expected MIG instances cache to be empty after InvalidateAllMigInstances was called")
	assert.True(t, c.IsMigInstancesCacheEmpty(migRef))
}

func TestMigListingErrorsCache(t *testing.T) {
	c := NewGceCache()

	assert.NoError(t, c.GetMigListingError("us-test1"))

	c.SetMigListingError("us-test1", errFetchMigs)
	assert.Equal(t, errFetchMigs, c.GetMigListingError("us-test1"))
	assert.NoError(t, c.GetMigListingError("us-test2"))

	// Setting an error for another zone must not drop the existing one.
	c.SetMigListingError("us-test2", errFetchMig)
	assert.Equal(t, errFetchMigs, c.GetMigListingError("us-test1"))
	assert.Equal(t, errFetchMig, c.GetMigListingError("us-test2"))

	c.InvalidateMigListingErrors()
	assert.NoError(t, c.GetMigListingError("us-test1"))
	assert.NoError(t, c.GetMigListingError("us-test2"))
}

func TestMigInfoCacheWarm(t *testing.T) {
	migRef := GceRef{
		Project: "project",
		Zone:    "us-test1",
		Name:    "mig",
	}
	testCases := []struct {
		name       string
		invalidate func(c *GceCache)
		wantWarm   bool
	}{
		{
			name:       "InvalidateAllMigTargetSizes",
			invalidate: func(c *GceCache) { c.InvalidateAllMigTargetSizes(context.Background()) },
			wantWarm:   false,
		},
		{
			name:       "InvalidateAllMigIsStable",
			invalidate: func(c *GceCache) { c.InvalidateAllMigIsStable(context.Background()) },
			wantWarm:   false,
		},
		{
			name:       "InvalidateAllMigBasenames",
			invalidate: func(c *GceCache) { c.InvalidateAllMigBasenames() },
			wantWarm:   false,
		},
		{
			name:       "InvalidateAllListManagedInstancesResults",
			invalidate: func(c *GceCache) { c.InvalidateAllListManagedInstancesResults() },
			wantWarm:   false,
		},
		{
			name:       "InvalidateAllMigInstanceTemplateNames",
			invalidate: func(c *GceCache) { c.InvalidateAllMigInstanceTemplateNames(context.Background()) },
			wantWarm:   false,
		},
		{
			name:       "InvalidateMigTargetSize",
			invalidate: func(c *GceCache) { c.InvalidateMigTargetSize(context.Background(), migRef) },
			wantWarm:   true,
		},
		{
			name:       "InvalidateMigBasename",
			invalidate: func(c *GceCache) { c.InvalidateMigBasename(migRef) },
			wantWarm:   true,
		},
		{
			name:       "InvalidateMigInstanceTemplateName",
			invalidate: func(c *GceCache) { c.InvalidateMigInstanceTemplateName(migRef) },
			wantWarm:   true,
		},
		{
			name:       "InvalidateAllMigInstances",
			invalidate: func(c *GceCache) { c.InvalidateAllMigInstances(context.Background()) },
			wantWarm:   true,
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			c := NewGceCache()
			assert.False(t, c.IsMigInfoCacheWarm(), "Expected a new cache to be cold")

			c.MarkMigInfoCacheWarm()
			assert.True(t, c.IsMigInfoCacheWarm(), "Expected the cache to be warm after MarkMigInfoCacheWarm was called")

			tc.invalidate(c)
			assert.Equal(t, tc.wantWarm, c.IsMigInfoCacheWarm())
		})
	}
}

func TestMigBasenameCache(t *testing.T) {
	c := NewGceCache()
	mig1 := &gceMig{gceRef: GceRef{Project: "project1", Zone: "us-central1-a", Name: "mig-1"}}
	mig1SameBase := &gceMig{gceRef: GceRef{Project: "project1", Zone: "us-central1-a", Name: "mig-1b"}}
	mig2 := &gceMig{gceRef: GceRef{Project: "project1", Zone: "us-central1-b", Name: "mig-2"}}
	unregisteredMig := &gceMig{gceRef: GceRef{Project: "project1", Zone: "us-central1-a", Name: "mig-unreg"}}

	c.RegisterMig(context.Background(), mig1)
	c.RegisterMig(context.Background(), mig1SameBase)
	c.RegisterMig(context.Background(), mig2)

	// SetMigBasename and GetMigBasename
	c.SetMigBasename(mig1.GceRef(), "base-mig-1")
	c.SetMigBasename(mig2.GceRef(), "base-mig-1")

	basename, found := c.GetMigBasename(mig1.GceRef())
	assert.True(t, found)
	assert.Equal(t, "base-mig-1", basename)

	// GetMigsByBasename isolates by (project, zone, basename)
	assert.Equal(t, []GceRef{mig1.GceRef()}, c.GetMigsByBasename("project1", "us-central1-a", "base-mig-1"))
	assert.Equal(t, []GceRef{mig2.GceRef()}, c.GetMigsByBasename("project1", "us-central1-b", "base-mig-1"))
	assert.Empty(t, c.GetMigsByBasename("project2", "us-central1-a", "base-mig-1"))
	assert.Empty(t, c.GetMigsByBasename("project1", "us-central1-c", "base-mig-1"))
	assert.Empty(t, c.GetMigsByBasename("project1", "us-central1-a", "unknown"))

	// Unregistered MIG with cached basename is filtered out by gc.migs guard (unique and shared buckets)
	c.SetMigBasename(unregisteredMig.GceRef(), "base-unreg")
	assert.Empty(t, c.GetMigsByBasename("project1", "us-central1-a", "base-unreg"))
	unregisteredShared := &gceMig{gceRef: GceRef{Project: "project1", Zone: "us-central1-a", Name: "mig-unregistered-shared"}}
	c.SetMigBasename(unregisteredShared.GceRef(), "base-mig-1")
	gotShared := c.GetMigsByBasename("project1", "us-central1-a", "base-mig-1")
	assert.Equal(t, []GceRef{mig1.GceRef()}, gotShared)
	// Mutating the returned slice does not corrupt internal cache state.
	gotShared[0] = unregisteredShared.GceRef()
	assert.Equal(t, []GceRef{mig1.GceRef()}, c.GetMigsByBasename("project1", "us-central1-a", "base-mig-1"))

	// DropMigBasenamesForUnregisteredMigs prunes orphaned entries (unique and shared) while preserving registered MIGs
	c.DropMigBasenamesForUnregisteredMigs()
	_, found = c.GetMigBasename(unregisteredMig.GceRef())
	assert.False(t, found)
	_, exists := c.basenameToMigsCache[migBasenameKey{project: "project1", zone: "us-central1-a", basename: "base-unreg"}]
	assert.False(t, exists)
	_, found = c.GetMigBasename(unregisteredShared.GceRef())
	assert.False(t, found)
	assert.Equal(t, []GceRef{mig1.GceRef()}, c.basenameToMigsCache[migBasenameKey{project: "project1", zone: "us-central1-a", basename: "base-mig-1"}])
	_, found = c.GetMigBasename(mig1.GceRef())
	assert.True(t, found)

	// Registering a new MIG clears any orphaned stale basename entry
	c.SetMigBasename(unregisteredMig.GceRef(), "stale-orphan")
	c.RegisterMig(context.Background(), unregisteredMig)
	_, found = c.GetMigBasename(unregisteredMig.GceRef())
	assert.False(t, found)
	assert.Empty(t, c.GetMigsByBasename("project1", "us-central1-a", "stale-orphan"))
	c.UnregisterMig(context.Background(), unregisteredMig)

	// Empty basename is cached in migBaseNameCache, removes prior reverse-index entry, and is not indexed
	c.SetMigBasename(mig2.GceRef(), "")
	basename, found = c.GetMigBasename(mig2.GceRef())
	assert.True(t, found)
	assert.Equal(t, "", basename)
	assert.Empty(t, c.GetMigsByBasename("project1", "us-central1-b", "base-mig-1"))
	_, exists = c.basenameToMigsCache[migBasenameKey{project: "project1", zone: "us-central1-b", basename: "base-mig-1"}]
	assert.False(t, exists)
	_, exists = c.basenameToMigsCache[migBasenameKey{project: "project1", zone: "us-central1-b", basename: ""}]
	assert.False(t, exists)
	c.SetMigBasename(mig2.GceRef(), "base-mig-1")

	// Idempotent SetMigBasename does not append duplicates
	c.SetMigBasename(mig1.GceRef(), "base-mig-1")
	key := migBasenameKey{project: "project1", zone: "us-central1-a", basename: "base-mig-1"}
	assert.Len(t, c.basenameToMigsCache[key], 1)
	assert.Equal(t, []GceRef{mig1.GceRef()}, c.GetMigsByBasename("project1", "us-central1-a", "base-mig-1"))

	// Shared basename in the same (project, zone): invalidating one preserves the other
	c.SetMigBasename(mig1SameBase.GceRef(), "base-mig-1")
	assert.Equal(t, []GceRef{mig1.GceRef(), mig1SameBase.GceRef()}, c.GetMigsByBasename("project1", "us-central1-a", "base-mig-1"))

	// Updating mig1 basename removes only mig1 from old key and preserves mig1SameBase
	c.SetMigBasename(mig1.GceRef(), "base-mig-1-updated")
	assert.Equal(t, []GceRef{mig1SameBase.GceRef()}, c.GetMigsByBasename("project1", "us-central1-a", "base-mig-1"))
	assert.Equal(t, []GceRef{mig1.GceRef()}, c.GetMigsByBasename("project1", "us-central1-a", "base-mig-1-updated"))

	// InvalidateMigBasename removes only that MIG and deletes empty map keys
	c.InvalidateMigBasename(mig1.GceRef())
	_, found = c.GetMigBasename(mig1.GceRef())
	assert.False(t, found)
	assert.Empty(t, c.GetMigsByBasename("project1", "us-central1-a", "base-mig-1-updated"))
	_, exists = c.basenameToMigsCache[migBasenameKey{project: "project1", zone: "us-central1-a", basename: "base-mig-1-updated"}]
	assert.False(t, exists)
	assert.Equal(t, []GceRef{mig1SameBase.GceRef()}, c.GetMigsByBasename("project1", "us-central1-a", "base-mig-1"))

	// UnregisterMig invalidates basename for the unregistered MIG only and deletes empty map keys
	lister := NewMigLister(c)
	assert.True(t, lister.HasMig(mig1SameBase.GceRef()))
	assert.False(t, lister.HasMig(unregisteredMig.GceRef()))
	c.UnregisterMig(context.Background(), mig1SameBase)
	assert.False(t, lister.HasMig(mig1SameBase.GceRef()))
	_, found = c.GetMigBasename(mig1SameBase.GceRef())
	assert.False(t, found)
	assert.Empty(t, c.GetMigsByBasename("project1", "us-central1-a", "base-mig-1"))
	_, exists = c.basenameToMigsCache[key]
	assert.False(t, exists)
	assert.Equal(t, []GceRef{mig2.GceRef()}, c.GetMigsByBasename("project1", "us-central1-b", "base-mig-1"))

	// InvalidateAllMigBasenames clears everything
	c.InvalidateAllMigBasenames()
	_, found = c.GetMigBasename(mig2.GceRef())
	assert.False(t, found)
	assert.Empty(t, c.GetMigsByBasename("project1", "us-central1-b", "base-mig-1"))
}

func TestMigBasenameFallbackGate(t *testing.T) {
	existingMigA := &gceMig{gceRef: GceRef{Project: "project1", Zone: "us-central1-a", Name: "mig-a1"}, maxSize: 10}
	updatedMigA := &gceMig{gceRef: GceRef{Project: "project1", Zone: "us-central1-a", Name: "mig-a1"}, maxSize: 20}
	newMigA := &gceMig{gceRef: GceRef{Project: "project1", Zone: "us-central1-a", Name: "mig-a2"}}
	existingMigB := &gceMig{gceRef: GceRef{Project: "project1", Zone: "us-central1-b", Name: "mig-b1"}}
	uncachedMigA := GceRef{Project: "project1", Zone: "us-central1-a", Name: "mig-uncached"}

	testCases := []struct {
		name                   string
		action                 func(c *GceCache)
		wantCanStartA          bool
		wantCanStartB          bool
		wantCanStartOtherProj  bool
		wantExistingMigACached bool
	}{
		{
			name:                   "InvalidateAllMigInstances resets all (project, zone) pairs",
			action:                 func(c *GceCache) { c.InvalidateAllMigInstances(context.Background()) },
			wantCanStartA:          true,
			wantCanStartB:          true,
			wantCanStartOtherProj:  true,
			wantExistingMigACached: true,
		},
		{
			name:                   "InvalidateAllMigBasenames resets all (project, zone) pairs",
			action:                 func(c *GceCache) { c.InvalidateAllMigBasenames() },
			wantCanStartA:          true,
			wantCanStartB:          true,
			wantCanStartOtherProj:  true,
			wantExistingMigACached: false,
		},
		{
			name:                   "RegisterMig for new MIG resets only its (project, zone)",
			action:                 func(c *GceCache) { c.RegisterMig(context.Background(), newMigA) },
			wantCanStartA:          true,
			wantCanStartB:          false,
			wantCanStartOtherProj:  false,
			wantExistingMigACached: true,
		},
		{
			name:                   "RegisterMig for identical existing MIG keeps gate closed",
			action:                 func(c *GceCache) { c.RegisterMig(context.Background(), existingMigA) },
			wantCanStartA:          false,
			wantCanStartB:          false,
			wantCanStartOtherProj:  false,
			wantExistingMigACached: true,
		},
		{
			name:                   "RegisterMig updating existing MIG config keeps gate closed",
			action:                 func(c *GceCache) { c.RegisterMig(context.Background(), updatedMigA) },
			wantCanStartA:          false,
			wantCanStartB:          false,
			wantCanStartOtherProj:  false,
			wantExistingMigACached: true,
		},
		{
			name:                   "UnregisterMig removes basename and keeps gate closed",
			action:                 func(c *GceCache) { c.UnregisterMig(context.Background(), existingMigA) },
			wantCanStartA:          false,
			wantCanStartB:          false,
			wantCanStartOtherProj:  false,
			wantExistingMigACached: false,
		},
		{
			name:                   "InvalidateMigBasename resets only its (project, zone)",
			action:                 func(c *GceCache) { c.InvalidateMigBasename(existingMigA.GceRef()) },
			wantCanStartA:          true,
			wantCanStartB:          false,
			wantCanStartOtherProj:  false,
			wantExistingMigACached: false,
		},
		{
			name:                   "InvalidateMigBasename on uncached MIG still resets its (project, zone)",
			action:                 func(c *GceCache) { c.InvalidateMigBasename(uncachedMigA) },
			wantCanStartA:          true,
			wantCanStartB:          false,
			wantCanStartOtherProj:  false,
			wantExistingMigACached: true,
		},
		{
			name:                   "evictMigBasename removes basename and keeps gate closed",
			action:                 func(c *GceCache) { c.evictMigBasename(existingMigA.GceRef()) },
			wantCanStartA:          false,
			wantCanStartB:          false,
			wantCanStartOtherProj:  false,
			wantExistingMigACached: false,
		},
		{
			name:                   "resetMigBasenameFallback resets only target (project, zone)",
			action:                 func(c *GceCache) { c.resetMigBasenameFallback("project1", "us-central1-a") },
			wantCanStartA:          true,
			wantCanStartB:          false,
			wantCanStartOtherProj:  false,
			wantExistingMigACached: true,
		},
		{
			name: "DropMigBasenamesForUnregisteredMigs prunes orphans and keeps gate closed",
			action: func(c *GceCache) {
				orphan := GceRef{Project: "project1", Zone: "us-central1-a", Name: "orphan"}
				c.SetMigBasename(orphan, "orphan-base")
				c.DropMigBasenamesForUnregisteredMigs()
			},
			wantCanStartA:          false,
			wantCanStartB:          false,
			wantCanStartOtherProj:  false,
			wantExistingMigACached: true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			c := NewGceCache()
			c.RegisterMig(context.Background(), existingMigA)
			c.RegisterMig(context.Background(), existingMigB)
			c.SetMigBasename(existingMigA.GceRef(), "base-a")

			assert.False(t, c.isMigBasenameFallbackComplete("project1", "us-central1-a"))
			assert.True(t, c.tryStartMigBasenameFallback("project1", "us-central1-a"))
			assert.True(t, c.isMigBasenameFallbackComplete("project1", "us-central1-a"))
			assert.False(t, c.tryStartMigBasenameFallback("project1", "us-central1-a"))
			assert.True(t, c.tryStartMigBasenameFallback("project1", "us-central1-b"))
			assert.False(t, c.tryStartMigBasenameFallback("project1", "us-central1-b"))
			assert.True(t, c.tryStartMigBasenameFallback("project2", "us-central1-a"))
			assert.False(t, c.tryStartMigBasenameFallback("project2", "us-central1-a"))

			tc.action(c)
			assert.Equal(t, tc.wantCanStartA, c.tryStartMigBasenameFallback("project1", "us-central1-a"))
			assert.Equal(t, tc.wantCanStartB, c.tryStartMigBasenameFallback("project1", "us-central1-b"))
			assert.Equal(t, tc.wantCanStartOtherProj, c.tryStartMigBasenameFallback("project2", "us-central1-a"))
			_, found := c.GetMigBasename(existingMigA.GceRef())
			assert.Equal(t, tc.wantExistingMigACached, found)
		})
	}

	t.Run("markMigBasenameFallbackIncomplete downgrades Complete only and preserves NotRun", func(t *testing.T) {
		c := NewGceCache()
		// Calling on NotRun must not close the gate.
		c.markMigBasenameFallbackIncomplete("project1", "us-central1-a")
		assert.False(t, c.isMigBasenameFallbackComplete("project1", "us-central1-a"))
		assert.True(t, c.tryStartMigBasenameFallback("project1", "us-central1-a"))
		assert.True(t, c.isMigBasenameFallbackComplete("project1", "us-central1-a"))

		// Downgrading Complete -> Incomplete keeps gate closed while reporting incomplete.
		c.markMigBasenameFallbackIncomplete("project1", "us-central1-a")
		assert.False(t, c.isMigBasenameFallbackComplete("project1", "us-central1-a"))
		assert.False(t, c.tryStartMigBasenameFallback("project1", "us-central1-a"))

		// Registering a new MIG resets Incomplete -> NotRun.
		c.RegisterMig(context.Background(), newMigA)
		assert.True(t, c.tryStartMigBasenameFallback("project1", "us-central1-a"))
		assert.True(t, c.isMigBasenameFallbackComplete("project1", "us-central1-a"))
	})
}

func TestMigBasenameCacheConcurrency(t *testing.T) {
	c := NewGceCache()
	const workers = 16

	// Exactly one goroutine wins tryStartMigBasenameFallback per cycle.
	var winners atomic.Int32
	var startWg sync.WaitGroup
	startCh := make(chan struct{})
	for i := 0; i < workers; i++ {
		startWg.Add(1)
		go func() {
			defer startWg.Done()
			<-startCh
			if c.tryStartMigBasenameFallback("project1", "us-central1-a") {
				winners.Add(1)
			}
		}()
	}
	close(startCh)
	startWg.Wait()
	assert.Equal(t, int32(1), winners.Load())

	// Concurrent cache mutations and lookups remain race-free under -race.
	migA := &gceMig{gceRef: GceRef{Project: "project1", Zone: "us-central1-a", Name: "mig-a"}}
	migB := &gceMig{gceRef: GceRef{Project: "project1", Zone: "us-central1-a", Name: "mig-b"}}
	ctx := context.Background()
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for j := 0; j < 50; j++ {
				switch id % 4 {
				case 0:
					c.RegisterMig(ctx, migA)
					c.SetMigBasename(migA.GceRef(), "shared-base")
				case 1:
					c.RegisterMig(ctx, migB)
					c.SetMigBasename(migB.GceRef(), "shared-base")
					c.evictMigBasename(migB.GceRef())
				case 2:
					_ = c.GetMigsByBasename("project1", "us-central1-a", "shared-base")
					_, _ = c.GetMigBasename(migA.GceRef())
					_ = c.isMigBasenameFallbackComplete("project1", "us-central1-a")
				case 3:
					c.UnregisterMig(ctx, migA)
					c.DropMigBasenamesForUnregisteredMigs()
					c.markMigBasenameFallbackIncomplete("project1", "us-central1-a")
					c.InvalidateAllMigInstances(ctx)
				}
			}
		}(i)
	}
	wg.Wait()
}
