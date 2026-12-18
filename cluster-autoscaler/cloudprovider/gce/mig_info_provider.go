/*
Copyright 2021 The Kubernetes Authors.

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
	"errors"
	"fmt"
	"net/http"
	"path"
	"regexp"
	"sync"
	"time"

	gce "google.golang.org/api/compute/v1"
	"google.golang.org/api/googleapi"
	"k8s.io/client-go/util/workqueue"
	"k8s.io/klog/v2"
	"sigs.k8s.io/cluster-autoscaler/pkg/cloudprovider"
	"sigs.k8s.io/cluster-autoscaler/pkg/metrics"
	caerrors "sigs.k8s.io/cluster-autoscaler/pkg/utils/errors"
)

// MigInfoProvider allows obtaining information about MIGs
type MigInfoProvider interface {
	// GetMigInstances returns instances for a given MIG ref
	GetMigInstances(ctx context.Context, migRef GceRef) ([]GceInstance, error)
	// GetMigForInstance returns MIG ref for a given instance
	GetMigForInstance(ctx context.Context, instanceRef GceRef) (Mig, error)
	// RegenerateMigInstancesCache regenerates MIGs to instances mapping cache
	RegenerateMigInstancesCache(ctx context.
		// GetMigTargetSize returns target size for given MIG ref
		Context) error

	GetMigTargetSize(ctx context.Context, migRef GceRef) (int64, error)
	// GetMigBasename returns basename for given MIG ref
	GetMigBasename(ctx context.Context, migRef GceRef) (string, error)
	// GetMigInstanceTemplateName returns instance template name for given MIG ref
	GetMigInstanceTemplateName(ctx context.Context, migRef GceRef) (InstanceTemplateName, error)
	// GetMigInstanceTemplate returns instance template for given MIG ref
	GetMigInstanceTemplate(ctx context.Context, migRef GceRef) (*gce.InstanceTemplate, error)
	// GetMigKubeEnv returns kube-env for given MIG ref
	GetMigKubeEnv(ctx context.Context, migRef GceRef) (KubeEnv, error)
	// GetMigMachineType returns machine type used by a MIG.
	// For custom machines cpu and memory information is based on parsing
	// machine name. For standard types it's retrieved from GCE API.
	GetMigMachineType(ctx context.Context, migRef GceRef) (MachineType, error)
	// Returns the pagination behavior of the listManagedInstances Results API method for a given MIG ref
	GetListManagedInstancesResults(ctx context.Context, migRef GceRef) (string, error)
	// GetMigIsStable returns whether given MIG is stable. A stable state means that: none of the instances in the managed instance group is currently undergoing any type of change (for example, creation, restart, or deletion); no future changes are scheduled for instances in the managed instance group; and the managed instance group itself is not being modified.
	GetMigIsStable(ctx context.Context, migRef GceRef) (bool, error)
	// RefreshMigInfo updates the cached information for a specific MIG without rebuilding the full zone cache
	RefreshMigInfo(ctx context.Context, migRef GceRef) error
}

type timeProvider interface {
	Now() time.Time
}

var (
	// Compile a regular expression to find the text between "projects/" and the next "/".
	migProjectSelfLinkRe = regexp.MustCompile(`projects/([^/]+)`)
)

type cachingMigInfoProvider struct {
	migInfoMutex                      sync.Mutex
	cache                             *GceCache
	migLister                         MigLister
	gceClient                         AutoscalingGceClient
	projectId                         string
	concurrentGceRefreshes            int
	migInstanceMutex                  sync.Mutex
	migInstancesMinRefreshWaitTime    time.Duration
	timeProvider                      timeProvider
	bulkGceMigInstancesListingEnabled bool
	multiProjectCachingEnabled        bool
}

type realTime struct{}

func (r *realTime) Now() time.Time {
	return time.Now()
}

// NewCachingMigInfoProvider creates an instance of caching MigInfoProvider
func NewCachingMigInfoProvider(cache *GceCache, migLister MigLister, gceClient AutoscalingGceClient, projectId string, concurrentGceRefreshes int, migInstancesMinRefreshWaitTime time.Duration, bulkGceMigInstancesListingEnabled bool, multiProjectCachingEnabled bool) MigInfoProvider {
	return &cachingMigInfoProvider{
		cache:                             cache,
		migLister:                         migLister,
		gceClient:                         gceClient,
		projectId:                         projectId,
		concurrentGceRefreshes:            concurrentGceRefreshes,
		migInstancesMinRefreshWaitTime:    migInstancesMinRefreshWaitTime,
		timeProvider:                      &realTime{},
		bulkGceMigInstancesListingEnabled: bulkGceMigInstancesListingEnabled,
		multiProjectCachingEnabled:        multiProjectCachingEnabled,
	}
}

// GetMigInstances returns instances for a given MIG ref
func (c *cachingMigInfoProvider) GetMigInstances(ctx context.Context, migRef GceRef) ([]GceInstance, error) {
	instances, found := c.cache.GetMigInstances(ctx, migRef)
	if found {
		return instances, nil
	}

	// MIG is not in the cache.
	err := c.fillMigInstances(ctx, migRef)
	if err != nil {
		return nil, err
	}
	instances, _ = c.cache.GetMigInstances(ctx, migRef)
	return instances, nil
}

// GetMigForInstance returns MIG ref for a given instance
func (c *cachingMigInfoProvider) GetMigForInstance(ctx context.Context, instanceRef GceRef) (Mig, error) {
	c.migInstanceMutex.Lock()
	defer c.migInstanceMutex.Unlock()

	mig, found, err := c.getCachedMigForInstance(ctx, instanceRef)
	if found {
		return mig, err
	}

	migRef, found, err := c.findMigWithMatchingBasename(ctx, instanceRef)
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, nil
	}

	// Cache is cleared every loop.
	// If it's not empty, it's been refreshed this loop, and we don't want to refresh it again.
	// Only mark the instance as unknown when the basename fallback scan completed cleanly;
	// otherwise an uncached longer-prefix MIG could be shadowed by a shorter cached prefix
	// and permanently poisoned in instancesFromUnknownMig across refreshes.
	if !c.cache.IsMigInstancesCacheEmpty(migRef) {
		if c.cache.isMigBasenameFallbackComplete(instanceRef.Project, instanceRef.Zone) {
			c.cache.MarkInstanceMigUnknown(instanceRef)
		}
		return nil, nil
	}

	err = c.fillMigInstances(ctx, migRef)
	if err != nil {
		return nil, err
	}
	// Check in the cache again after it's been refilled
	mig, found, err = c.getCachedMigForInstance(ctx, instanceRef)
	if !found && c.cache.isMigBasenameFallbackComplete(instanceRef.Project, instanceRef.Zone) {
		c.cache.MarkInstanceMigUnknown(instanceRef)
	}
	return mig, err

}

func (c *cachingMigInfoProvider) getCachedMigForInstance(ctx context.Context, instanceRef GceRef) (Mig, bool, error) {
	if migRef, found := c.cache.GetMigForInstance(ctx, instanceRef); found {
		mig, found := c.cache.GetMig(migRef)
		if !found {
			return nil, true, fmt.Errorf("instance %v belongs to unregistered mig %v", instanceRef, migRef)
		}
		return mig, true, nil
	} else if c.cache.IsMigUnknownForInstance(ctx, instanceRef) {
		return nil, true, nil
	}
	return nil, false, nil
}

// RegenerateMigInstancesCache regenerates MIGs to instances mapping cache
func (c *cachingMigInfoProvider) RegenerateMigInstancesCache(ctx context.Context) error {
	c.cache.InvalidateAllMigInstances(ctx)
	c.cache.InvalidateAllInstancesToMig(ctx)

	if c.bulkGceMigInstancesListingEnabled {
		return c.bulkListMigInstances(ctx)
	}

	migs := c.migLister.GetMigs()
	errors := make([]error, len(migs))
	workqueue.ParallelizeUntil(ctx, c.concurrentGceRefreshes, len(migs), func(piece int) {
		errors[piece] = c.fillMigInstances(ctx, migs[piece].GceRef())
	}, workqueue.WithChunkSize(c.concurrentGceRefreshes))

	for _, err := range errors {
		if err != nil {
			return err
		}
	}
	return nil
}

func (c *cachingMigInfoProvider) bulkListMigInstances(ctx context.Context) error {
	c.cache.InvalidateMigInstancesStateCount()
	err := func() error {
		c.migInfoMutex.Lock()
		defer c.migInfoMutex.Unlock()
		return c.fillMigInfoCache(ctx)
	}()
	if err != nil {
		return err
	}
	instances, listErr := c.listInstancesInAllZonesWithMigs(ctx)
	migToInstances := groupInstancesToMigs(instances)
	updateErr := c.updateMigInstancesCache(ctx, migToInstances)

	if listErr != nil {
		return listErr
	}
	return updateErr
}

func (c *cachingMigInfoProvider) listInstancesInAllZonesWithMigs(ctx context.Context) ([]GceInstance, error) {
	var zones []string
	for zone := range c.listAllZonesWithMigs() {
		zones = append(zones, zone)
	}
	var allInstances []GceInstance
	errors := make([]error, len(zones))
	zoneInstances := make([][]GceInstance, len(zones))
	defer metrics.UpdateDurationFromStart(ctx, metrics.BulkListAllGceInstances, time.Now())

	workqueue.ParallelizeUntil(ctx, len(zones), len(zones), func(piece int) {
		zoneInstances[piece], errors[piece] = c.gceClient.FetchAllInstances(ctx, c.projectId, zones[piece], "")
	})

	for _, instances := range zoneInstances {
		allInstances = append(allInstances, instances...)
	}
	for _, err := range errors {
		if err != nil {
			return allInstances, err
		}
	}
	return allInstances, nil
}

func groupInstancesToMigs(instances []GceInstance) map[GceRef][]GceInstance {
	migToInstances := map[GceRef][]GceInstance{}
	for _, instance := range instances {
		migToInstances[instance.Igm] = append(migToInstances[instance.Igm], instance)
	}
	return migToInstances
}

func (c *cachingMigInfoProvider) isMigInstancesConsistent(mig Mig, migToInstances map[GceRef][]GceInstance) bool {
	migRef := mig.GceRef()
	instancesStateCount, found := c.cache.GetMigInstancesStateCount(migRef)
	if !found {
		return false
	}
	instanceCount := instancesStateCount[cloudprovider.InstanceRunning] + instancesStateCount[cloudprovider.InstanceCreating] + instancesStateCount[cloudprovider.InstanceDeleting]

	instances, found := migToInstances[migRef]
	if !found && instanceCount > 0 {
		return false
	}
	return instanceCount == int64(len(instances))
}

func (c *cachingMigInfoProvider) isMigCreatingOrDeletingInstances(mig Mig) bool {
	migRef := mig.GceRef()
	instancesStateCount, found := c.cache.GetMigInstancesStateCount(migRef)
	if !found {
		return false
	}
	return instancesStateCount[cloudprovider.InstanceCreating] > 0 || instancesStateCount[cloudprovider.InstanceDeleting] > 0
}

// updateMigInstancesCache updates the mig instances for each mig
func (c *cachingMigInfoProvider) updateMigInstancesCache(ctx context.Context, migToInstances map[GceRef][]GceInstance) error {
	logger := klog.FromContext(ctx)
	defer metrics.UpdateDurationFromStart(ctx, metrics.BulkListMigInstances, time.Now())
	inconsistentInstancesMigsCount := 0
	defer func() {
		if inconsistentInstancesMigsCount > 0 {
			logger.Info("Inconsistent instances migs count", "count", inconsistentInstancesMigsCount)
		}
		metrics.UpdateInconsistentInstancesMigsCount(inconsistentInstancesMigsCount)
	}()
	var errors []error
	for _, mig := range c.migLister.GetMigs() {
		migRef := mig.GceRef()
		// If there is an inconsistency between number of instances according to instances.List
		// and number of instances according to migInstancesStateCount for the given mig, which can be due to
		// - abandoned instance
		// - missing/malformed "created-by" reference
		// we use an igm.ListInstances call as the authoritative source of instance information
		if !c.isMigInstancesConsistent(mig, migToInstances) {
			if err := c.fillMigInstances(ctx, migRef); err != nil {
				errors = append(errors, err)
			}
			inconsistentInstancesMigsCount += 1
			continue
		}

		// mig instances are re-fetched along with instance.Status.ErrorInfo for migs with
		// instances in creating or deleting state
		if c.isMigCreatingOrDeletingInstances(mig) {
			if err := c.fillMigInstances(ctx, migRef); err != nil {
				errors = append(errors, err)
			}
			continue
		}

		// for all other cases, mig instances cache is updated with the instances obtained from instance.List api
		instances := migToInstances[migRef]
		err := c.cache.SetMigInstances(migRef, instances, c.timeProvider.Now())
		if err != nil {
			errors = append(errors, err)
		}
	}
	if len(errors) > 0 {
		return errors[0]
	}
	return nil
}

// findMigByBasenameInCache finds a listed MIG whose cached basename matches the
// longest hyphen-delimited prefix of instanceRef.Name (standard GCE MIG
// instances are named "<basename>-<suffix>").
func (c *cachingMigInfoProvider) findMigByBasenameInCache(instanceRef GceRef) (GceRef, bool) {
	instanceName := instanceRef.Name
	checker, hasChecker := c.migLister.(MigChecker)
	var listedMigs map[GceRef]bool
	isListed := func(migRef GceRef) bool {
		if hasChecker {
			return checker.HasMig(migRef)
		}
		if listedMigs == nil {
			listedMigs = c.getRegisteredMigRefs()
		}
		return listedMigs[migRef]
	}

	for i := len(instanceName) - 1; i > 0; i-- {
		if instanceName[i] != '-' {
			continue
		}
		basename := instanceName[:i]
		for _, migRef := range c.cache.GetMigsByBasename(instanceRef.Project, instanceRef.Zone, basename) {
			if isListed(migRef) {
				return migRef, true
			}
		}
	}
	return GceRef{}, false
}

// populateMissingBasenames populates missing basenames for listed MIGs in the
// given (project, zone) at most once per fallback-gate cycle. On context
// cancellation it resets the fallback gate and returns ctx.Err() so the caller
// aborts without matching against an incomplete cache (a panic also resets the
// gate while unwinding). On non-404 errors it marks the fallback scan incomplete
// (preventing unknown-MIG cache poisoning on overlapping prefixes), and on
// rate-limit errors it also breaks early while keeping the gate closed so
// already-cached MIGs remain matchable without burning further quota.
func (c *cachingMigInfoProvider) populateMissingBasenames(ctx context.Context, project, zone string) error {
	if !c.cache.tryStartMigBasenameFallback(project, zone) {
		return nil
	}
	completed := false
	defer func() {
		if !completed {
			c.cache.resetMigBasenameFallback(project, zone)
		}
	}()

	for _, mig := range c.migLister.GetMigs() {
		migRef := mig.GceRef()
		if migRef.Project != project || migRef.Zone != zone {
			continue
		}
		if _, found := c.cache.GetMigBasename(migRef); found {
			continue
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		_, err := c.GetMigBasename(ctx, migRef)
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		if err != nil && !isNotFoundError(err) {
			klog.FromContext(ctx).V(4).Info("Failed to populate MIG basename during fallback scan", "mig", migRef, "err", err)
			c.cache.markMigBasenameFallbackIncomplete(project, zone)
			if isRateLimitError(err) {
				break
			}
		}
	}
	completed = true
	return nil
}

func (c *cachingMigInfoProvider) findMigWithMatchingBasename(ctx context.Context, instanceRef GceRef) (GceRef, bool, error) {
	if err := c.populateMissingBasenames(ctx, instanceRef.Project, instanceRef.Zone); err != nil {
		return GceRef{}, false, err
	}
	migRef, found := c.findMigByBasenameInCache(instanceRef)
	return migRef, found, nil
}

func (c *cachingMigInfoProvider) fillMigInstances(ctx context.Context, migRef GceRef) error {
	logger := klog.FromContext(ctx)
	if val, ok := c.cache.GetMigInstancesUpdateTime(ctx, migRef); ok {
		// do not regenerate MIG instances cache if last refresh happened recently.
		if c.timeProvider.Now().Sub(val) < c.migInstancesMinRefreshWaitTime {
			logger.V(4).Info("Not regenerating MIG instances cache for mig as it was refreshed in last MinRefreshWaitTime", "mig", migRef, "MinRefreshWaitTime", c.migInstancesMinRefreshWaitTime)
			return nil
		}
	}
	logger.V(4).Info("Regenerating MIG instances cache for mig", "mig", migRef)
	instances, err := c.gceClient.FetchMigInstances(ctx, migRef)
	if err != nil {
		if isNotFoundError(err) {
			c.cache.evictMigBasename(migRef)
		}
		c.migLister.HandleMigIssue(migRef, err)
		return err
	}
	// only save information for successful calls, given the errors above may be transient.
	return c.cache.SetMigInstances(migRef, instances, c.timeProvider.Now())
}

func (c *cachingMigInfoProvider) GetMigTargetSize(ctx context.Context, migRef GceRef) (int64, error) {
	c.migInfoMutex.Lock()
	defer c.migInfoMutex.Unlock()

	targetSize, found := c.cache.GetMigTargetSize(ctx, migRef)
	if found {
		return targetSize, nil
	}

	err := c.fillMigInfoCacheIfCold(ctx)
	targetSize, found = c.cache.GetMigTargetSize(ctx, migRef)
	if found && err == nil {
		return targetSize, nil
	}

	// We get here in one of 3 cases:
	//  * InvalidateMigTargetSize was called for this specific mig, so it's not found in cache
	//  * fillMigInfoCache returned an error, now or earlier since the cache was last invalidated
	//  * MIG not found, e.g. because it was deleted or registered after MIGs were listed
	err = c.fillSingleMigInfo(ctx, migRef)
	if err != nil {
		return 0, err
	}
	targetSize, found = c.cache.GetMigTargetSize(ctx, migRef)
	if !found {
		return 0, fmt.Errorf("target size for %v not found in cache after refresh", migRef)
	}
	return targetSize, nil
}

func (c *cachingMigInfoProvider) GetMigBasename(ctx context.Context, migRef GceRef) (string, error) {
	c.migInfoMutex.Lock()
	defer c.migInfoMutex.Unlock()

	basename, found := c.cache.GetMigBasename(migRef)
	if found {
		return basename, nil
	}

	err := c.fillMigInfoCacheIfCold(ctx)
	basename, found = c.cache.GetMigBasename(migRef)
	if err == nil && found {
		return basename, nil
	}

	err = c.fillSingleMigInfo(ctx, migRef)
	if err != nil {
		return "", err
	}
	basename, found = c.cache.GetMigBasename(migRef)
	if !found {
		return "", fmt.Errorf("basename for %v not found in cache after refresh", migRef)
	}
	return basename, nil
}

func (c *cachingMigInfoProvider) GetMigInstanceTemplateName(ctx context.Context, migRef GceRef) (InstanceTemplateName, error) {
	c.migInfoMutex.Lock()
	defer c.migInfoMutex.Unlock()

	instanceTemplateName, found := c.cache.GetMigInstanceTemplateName(ctx, migRef)
	if found {
		return instanceTemplateName, nil
	}

	err := c.fillMigInfoCacheIfCold(ctx)
	instanceTemplateName, found = c.cache.GetMigInstanceTemplateName(ctx, migRef)
	if err == nil && found {
		return instanceTemplateName, nil
	}

	err = c.fillSingleMigInfo(ctx, migRef)
	if err != nil {
		return InstanceTemplateName{}, err
	}
	instanceTemplateName, found = c.cache.GetMigInstanceTemplateName(ctx, migRef)
	if !found {
		return InstanceTemplateName{}, fmt.Errorf("instance template name for %v not found in cache after refresh", migRef)
	}
	return instanceTemplateName, nil
}

func (c *cachingMigInfoProvider) GetMigInstanceTemplate(ctx context.Context, migRef GceRef) (*gce.InstanceTemplate, error) {
	logger := klog.FromContext(ctx)
	instanceTemplateName, err := c.GetMigInstanceTemplateName(ctx, migRef)
	if err != nil {
		return nil, err
	}

	template, found := c.cache.GetMigInstanceTemplate(ctx, migRef)
	if found && template.Name == instanceTemplateName.Name {
		return template, nil
	}
	logger.V(2).Info("Instance template of mig", "mig", migRef, "templateName", instanceTemplateName.Name)
	template, err = c.gceClient.FetchMigTemplate(ctx, migRef, instanceTemplateName.Name, instanceTemplateName.Regional)
	if err != nil {
		return nil, err
	}
	c.cache.SetMigInstanceTemplate(migRef, template)
	return template, nil
}

func (c *cachingMigInfoProvider) GetMigKubeEnv(ctx context.Context, migRef GceRef) (KubeEnv, error) {
	instanceTemplateName, err := c.GetMigInstanceTemplateName(ctx, migRef)
	if err != nil {
		return KubeEnv{}, err
	}

	kubeEnv, kubeEnvFound := c.cache.GetMigKubeEnv(ctx, migRef)
	if kubeEnvFound && kubeEnv.templateName == instanceTemplateName.Name {
		return kubeEnv, nil
	}

	template, err := c.GetMigInstanceTemplate(ctx, migRef)
	if err != nil {
		return KubeEnv{}, err
	}
	kubeEnv, err = ExtractKubeEnv(template)
	if err != nil {
		return KubeEnv{}, err
	}
	c.cache.SetMigKubeEnv(migRef, kubeEnv)
	return kubeEnv, nil
}

// fillMigInfoCacheIfCold lists all MIGs to populate the MIG info cache, unless it has already been
// attempted since the cache was last invalidated. It needs to be called with migInfoMutex locked.
func (c *cachingMigInfoProvider) fillMigInfoCacheIfCold(ctx context.Context) error {
	if c.cache.IsMigInfoCacheWarm() {
		return nil
	}
	return c.fillMigInfoCache(ctx)
}

// fillMigInfoCache needs to be called with migInfoMutex locked.
//
// It marks the MIG info cache as warm even if listing MIGs fails, so that a failed listing is only
// retried after the cache is invalidated, rather than for every MIG missing from the cache.
// Zones whose listing failed or whose single-MIG fetch was rate limited in this
// loop are not listed again; their cached error is treated as if the listing failed again.
func (c *cachingMigInfoProvider) fillMigInfoCache(ctx context.Context) error {
	defer c.cache.MarkMigInfoCacheWarm()
	logger := klog.FromContext(ctx)
	registeredMigRefs := c.getRegisteredMigRefs()
	allZones := make(map[string]bool)
	for migRef := range registeredMigRefs {
		allZones[migRef.Zone] = true
	}
	type zoneListResult struct {
		zone   string
		migs   []*gce.InstanceGroupManager
		err    error
		listed bool
	}
	var zoneResults []zoneListResult
	failedZones := map[string]error{}
	for zone := range allZones {
		if err := c.cache.GetMigListingError(zone); err != nil {
			failedZones[zone] = err
			continue
		}
		zoneResults = append(zoneResults, zoneListResult{zone: zone})
	}

	workqueue.ParallelizeUntil(ctx, len(zoneResults), len(zoneResults), func(piece int) {
		zoneResults[piece].migs, zoneResults[piece].err = c.gceClient.FetchAllMigs(zoneResults[piece].zone)
		zoneResults[piece].listed = true
	})

	succeededZones := make(map[string]bool, len(zoneResults))
	for _, res := range zoneResults {
		if !res.listed {
			continue
		}
		if res.err != nil {
			logger.Error(res.err, "Error listing migs from zone", "zone", res.zone)
			failedZones[res.zone] = res.err
			c.cache.SetMigListingError(res.zone, res.err)
		} else {
			succeededZones[res.zone] = true
		}
	}

	if len(failedZones) > 0 && len(failedZones) == len(allZones) {
		return fmt.Errorf("%v", failedZones)
	}

	for migRef := range registeredMigRefs {
		err, ok := failedZones[migRef.Zone]
		if ok {
			c.migLister.HandleMigIssue(migRef, err)
		}
	}

	for _, res := range zoneResults {
		if !succeededZones[res.zone] {
			continue
		}
		for _, zoneMig := range res.migs {
			projectId := c.projectId
			if c.multiProjectCachingEnabled {
				var err error
				projectId, err = extractProjectWithRegex(zoneMig.SelfLink)
				if err != nil {
					// At this point we assume its the default project but this could eventually lead to a cache miss
					// if the project information is incorrect.
					projectId = c.projectId
					// Disable stale-basename eviction for this zone below so a mis-attributed
					// project ID cannot falsely evict a live cross-project MIG.
					delete(succeededZones, res.zone)
					logger.Error(err, "Unable to extract projectID from MIG self link", "selfLink", zoneMig.SelfLink)
				}
			}
			zoneMigRef := GceRef{
				projectId,
				res.zone,
				zoneMig.Name,
			}

			if registeredMigRefs[zoneMigRef] {
				delete(registeredMigRefs, zoneMigRef)
				c.setMigInfoCache(ctx, zoneMigRef, zoneMig)
			}
		}
	}

	for migRef := range registeredMigRefs {
		if succeededZones[migRef.Zone] && (c.multiProjectCachingEnabled || migRef.Project == c.projectId) {
			c.cache.evictMigBasename(migRef)
		}
	}

	return nil
}

// RefreshMigInfo updates the cached information for a specific MIG without rebuilding the full zone cache
func (c *cachingMigInfoProvider) RefreshMigInfo(ctx context.Context, migRef GceRef) error {
	return c.fillSingleMigInfo(ctx, migRef)
}

func (c *cachingMigInfoProvider) fillSingleMigInfo(ctx context.Context, migRef GceRef) error {
	// If listing or fetching MIGs in this zone was rate limited in this loop
	// (e.g. read quota exhausted), fetching the MIG individually would most
	// likely fail the same way and only consume more quota. Handle the cached
	// error as if the fetch had failed with it instead of sending the request.
	useZoneListingError := !c.multiProjectCachingEnabled || migRef.Project == c.projectId
	if useZoneListingError {
		if err := c.cache.GetMigListingError(migRef.Zone); isRateLimitError(err) {
			c.migLister.HandleMigIssue(migRef, err)
			return err
		}
	}
	igm, err := c.gceClient.FetchMig(ctx, migRef)
	if err != nil {
		if isNotFoundError(err) {
			c.cache.evictMigBasename(migRef)
		} else if isRateLimitError(err) && useZoneListingError {
			c.cache.SetMigListingError(migRef.Zone, err)
		}
		c.migLister.HandleMigIssue(migRef, err)
		return err
	}
	c.setMigInfoCache(ctx, migRef, igm)
	return nil
}

func isNotFoundError(err error) bool {
	var gErr *googleapi.Error
	if errors.As(err, &gErr) && gErr.Code == http.StatusNotFound {
		return true
	}
	var caErr caerrors.AutoscalerError
	if errors.As(err, &caErr) {
		return caErr.Type() == caerrors.NodeGroupDoesNotExistError
	}
	return false
}

// isRateLimitError returns true if err is a GCE API rate limiting error, such
// as the one returned when the per-minute read requests quota is exhausted:
//
//	HTTP 403 {"message": "Quota exceeded for quota metric 'Read requests' and limit 'Read requests per minute per region' ...",
//	          "errors": [{"domain": "usageLimits", "reason": "rateLimitExceeded", ...}],
//	          "details": [{"@type": "type.googleapis.com/google.rpc.ErrorInfo", "reason": "RATE_LIMIT_EXCEEDED", ...}]}
//
// Rate limits apply to the whole project rather than to a specific resource,
// so a different request to the same zone will most likely fail too.
func isRateLimitError(err error) bool {
	var gErr *googleapi.Error
	if !errors.As(err, &gErr) {
		return false
	}
	switch gErr.Code {
	case http.StatusTooManyRequests:
		return true
	case http.StatusForbidden:
		for _, item := range gErr.Errors {
			if item.Reason == "rateLimitExceeded" || item.Reason == "userRateLimitExceeded" {
				return true
			}
		}
		for _, detail := range gErr.Details {
			if info, ok := detail.(map[string]interface{}); ok && info["@type"] == "type.googleapis.com/google.rpc.ErrorInfo" && info["reason"] == "RATE_LIMIT_EXCEEDED" {
				return true
			}
		}
	}
	return false
}

func (c *cachingMigInfoProvider) setMigInfoCache(ctx context.Context, migRef GceRef, mig *gce.InstanceGroupManager) {
	logger := klog.FromContext(ctx)
	c.cache.SetMigTargetSize(migRef, mig.TargetSize+mig.TargetSuspendedSize)
	c.cache.SetMigBasename(migRef, mig.BaseInstanceName)
	if mig.Status != nil {
		c.cache.SetMigIsStable(migRef, mig.Status.IsStable)
	} else {
		logger.Info("MIG has nil status, assuming isStable=false", "mig", migRef)
		c.cache.SetMigIsStable(migRef, false)
	}
	c.cache.SetListManagedInstancesResults(migRef, mig.ListManagedInstancesResults)
	c.cache.SetMigInstancesStateCount(migRef, createInstancesStateCount(mig.TargetSize, mig.CurrentActions))

	_, templateName := path.Split(mig.InstanceTemplate)
	regional := IsInstanceTemplateRegional(mig.InstanceTemplate)
	c.cache.SetMigInstanceTemplateName(migRef, InstanceTemplateName{templateName, regional})
}

func (c *cachingMigInfoProvider) GetMigIsStable(ctx context.Context, migRef GceRef) (bool, error) {
	c.migInfoMutex.Lock()
	defer c.migInfoMutex.Unlock()

	isStable, found := c.cache.GetMigIsStable(migRef)
	if found {
		return isStable, nil
	}

	err := c.fillMigInfoCacheIfCold(ctx)
	isStable, found = c.cache.GetMigIsStable(migRef)
	if err == nil && found {
		return isStable, nil
	}

	err = c.fillSingleMigInfo(ctx, migRef)
	if err != nil {
		return false, err
	}
	isStable, found = c.cache.GetMigIsStable(migRef)
	if !found {
		return false, fmt.Errorf("isStable for %v not found in cache after refresh", migRef)
	}
	return isStable, nil
}

// extractProjectWithRegex uses a regular expression to find and return the project name
// from the selfLink of a MIG.
func extractProjectWithRegex(selflink string) (string, error) {
	// FindStringSubmatch returns an array with the full match and all captured groups.
	// matches[0] will be the full matched string (e.g., "/projects/some-project").
	// matches[1] will be the content of the first capturing group (e.g., "some-project").
	matches := migProjectSelfLinkRe.FindStringSubmatch(selflink)
	if len(matches) < 2 {
		return "", fmt.Errorf("could not find project name in self link: %s", selflink)
	}
	return matches[1], nil
}

func (c *cachingMigInfoProvider) getRegisteredMigRefs() map[GceRef]bool {
	migRefs := make(map[GceRef]bool)
	for _, mig := range c.migLister.GetMigs() {
		migRefs[mig.GceRef()] = true
	}
	return migRefs
}

func (c *cachingMigInfoProvider) listAllZonesWithMigs() map[string]bool {
	zones := map[string]bool{}
	for _, mig := range c.migLister.GetMigs() {
		zones[mig.GceRef().Zone] = true
	}
	return zones
}

func (c *cachingMigInfoProvider) GetMigMachineType(ctx context.Context, migRef GceRef) (MachineType, error) {
	template, err := c.GetMigInstanceTemplate(ctx, migRef)
	if err != nil {
		return MachineType{}, err
	}
	machineName := template.Properties.MachineType
	if IsCustomMachine(machineName) {
		return NewCustomMachineType(machineName)
	}
	zone := migRef.Zone
	machine, found := c.cache.GetMachine(machineName, zone)
	if !found {
		rawMachine, err := c.gceClient.FetchMachineType(ctx, zone, machineName)
		if err != nil {
			c.migLister.HandleMigIssue(migRef, err)
			return MachineType{}, err
		}
		machine, err = NewMachineTypeFromAPI(machineName, rawMachine)
		if err != nil {
			c.migLister.HandleMigIssue(migRef, err)
			return MachineType{}, err
		}
		c.cache.AddMachine(machine, zone)
	}
	return machine, nil
}

func (c *cachingMigInfoProvider) GetListManagedInstancesResults(ctx context.Context, migRef GceRef) (string, error) {
	c.migInfoMutex.Lock()
	defer c.migInfoMutex.Unlock()

	listManagedInstancesResults, found := c.cache.GetListManagedInstancesResults(migRef)
	if found {
		return listManagedInstancesResults, nil
	}

	err := c.fillMigInfoCacheIfCold(ctx)
	listManagedInstancesResults, found = c.cache.GetListManagedInstancesResults(migRef)
	if err == nil && found {
		return listManagedInstancesResults, nil
	}

	err = c.fillSingleMigInfo(ctx, migRef)
	if err != nil {
		return "", err
	}
	listManagedInstancesResults, found = c.cache.GetListManagedInstancesResults(migRef)
	if !found {
		return "", fmt.Errorf("listManagedInstancesResults for %v not found in cache after refresh", migRef)
	}
	return listManagedInstancesResults, nil
}

func createInstancesStateCount(targetSize int64, actionsSummary *gce.InstanceGroupManagerActionsSummary) map[cloudprovider.InstanceState]int64 {
	if actionsSummary == nil {
		return nil
	}
	stateCount := map[cloudprovider.InstanceState]int64{
		cloudprovider.InstanceCreating: 0,
		cloudprovider.InstanceDeleting: 0,
		cloudprovider.InstanceRunning:  0,
	}
	stateCount[getInstanceState("ABANDONING")] += actionsSummary.Abandoning
	stateCount[getInstanceState("CREATING")] += actionsSummary.Creating
	stateCount[getInstanceState("CREATING_WITHOUT_RETRIES")] += actionsSummary.CreatingWithoutRetries
	stateCount[getInstanceState("DELETING")] += actionsSummary.Deleting
	stateCount[getInstanceState("RECREATING")] += actionsSummary.Recreating
	stateCount[cloudprovider.InstanceRunning] = targetSize - stateCount[cloudprovider.InstanceCreating]
	return stateCount
}
