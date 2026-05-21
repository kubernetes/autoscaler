/*
Copyright 2018 The Kubernetes Authors.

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
	"reflect"
	"slices"
	"sync"
	"time"

	"sigs.k8s.io/cluster-autoscaler/pkg/cloudprovider"

	gce "google.golang.org/api/compute/v1"
	klog "k8s.io/klog/v2"
)

// MachineTypeKey is used to identify MachineType.
type MachineTypeKey struct {
	Zone            string
	MachineTypeName string
}

// InstanceTemplateName is used to store the name, and
// whether or not the instance template is regional
type InstanceTemplateName struct {
	Name     string
	Regional bool
}

type migBasenameKey struct {
	project  string
	zone     string
	basename string
}

type migZoneKey struct {
	project string
	zone    string
}

type migBasenameFallbackState uint8

const (
	migBasenameFallbackNotRun migBasenameFallbackState = iota
	migBasenameFallbackComplete
	migBasenameFallbackIncomplete
)

// GceCache is used for caching cluster resources state.
//
// It is needed to:
// - keep track of MIGs in the cluster,
// - keep track of instances in the cluster,
// - keep track of MIGs to instances mapping,
// - keep track of MIGs configuration such as target size and basename,
// - keep track of resource limiters and machine types,
// - limit repetitive GCE API calls.
//
// Cache keeps these values and gives access to getters, setters and
// invalidators all guarded with mutex. Cache does not refresh the data by
// itself - it just provides an interface enabling access to this data.
//
// The caches maintained here differ in terms of expected lifetime. Mig instance,
// target size and instance template name caches need to be refreshed each loop
// to guarantee their freshness. Other values like Migs, basenames and instance
// templates are cached for longer periods of time and are refreshed either
// periodically or in response to detecting cluster state changes.
type GceCache struct {
	cacheMutex sync.Mutex

	// Cache content.
	migs                             map[GceRef]Mig
	instances                        map[GceRef][]GceInstance
	instancesUpdateTime              map[GceRef]time.Time
	instancesToMig                   map[GceRef]GceRef
	instancesFromUnknownMig          map[GceRef]bool
	resourceLimiter                  *cloudprovider.ResourceLimiter
	autoscalingOptionsCache          map[GceRef]map[string]string
	machinesCache                    map[MachineTypeKey]MachineType
	migTargetSizeCache               map[GceRef]int64
	migIsStableCache                 map[GceRef]bool
	migBaseNameCache                 map[GceRef]string
	migInstancesStateCountCache      map[GceRef]map[cloudprovider.InstanceState]int64
	listManagedInstancesResultsCache map[GceRef]string
	instanceTemplateNameCache        map[GceRef]InstanceTemplateName
	instanceTemplatesCache           map[GceRef]*gce.InstanceTemplate
	kubeEnvCache                     map[GceRef]KubeEnv
	migListingErrors                 map[string]error

	// migInfoCacheWarm tracks whether listing all MIGs to populate the MIG info caches has been
	// attempted since any of them was last invalidated as a whole, see IsMigInfoCacheWarm.
	migInfoCacheWarm bool

	// basenameToMigsCache maps (project, zone, basename) to MIG refs for fast instance-to-MIG lookup.
	basenameToMigsCache map[migBasenameKey][]GceRef

	// migBasenameFallbackState tracks per-(project, zone) whether the fallback scan
	// populating missing MIG basenames has been attempted since the last loop
	// refresh, basename invalidation, or new MIG registration in that project and
	// zone, and whether it completed without non-404 errors.
	migBasenameFallbackState map[migZoneKey]migBasenameFallbackState
}

// NewGceCache creates empty GceCache.
func NewGceCache() *GceCache {
	return &GceCache{
		migs:                             map[GceRef]Mig{},
		instances:                        map[GceRef][]GceInstance{},
		instancesUpdateTime:              map[GceRef]time.Time{},
		instancesToMig:                   map[GceRef]GceRef{},
		instancesFromUnknownMig:          map[GceRef]bool{},
		autoscalingOptionsCache:          map[GceRef]map[string]string{},
		machinesCache:                    map[MachineTypeKey]MachineType{},
		migTargetSizeCache:               map[GceRef]int64{},
		migIsStableCache:                 map[GceRef]bool{},
		migBaseNameCache:                 map[GceRef]string{},
		migInstancesStateCountCache:      map[GceRef]map[cloudprovider.InstanceState]int64{},
		listManagedInstancesResultsCache: map[GceRef]string{},
		instanceTemplateNameCache:        map[GceRef]InstanceTemplateName{},
		instanceTemplatesCache:           map[GceRef]*gce.InstanceTemplate{},
		kubeEnvCache:                     map[GceRef]KubeEnv{},
		migListingErrors:                 map[string]error{},
		basenameToMigsCache:              map[migBasenameKey][]GceRef{},
		migBasenameFallbackState:         map[migZoneKey]migBasenameFallbackState{},
	}
}

// RegisterMig returns true if the node group wasn't in cache before, or its config was updated.
func (gc *GceCache) RegisterMig(ctx context.Context, newMig Mig) bool {
	logger := klog.FromContext(ctx)
	gc.cacheMutex.Lock()
	defer gc.cacheMutex.Unlock()

	migRef := newMig.GceRef()
	oldMig, found := gc.migs[migRef]
	if found {
		if !reflect.DeepEqual(oldMig, newMig) {
			gc.migs[migRef] = newMig
			logger.V(4).Info("Updated mig", "mig", migRef)
			return true
		}
		return false
	}
	logger.V(1).Info("Registering mig", "mig", migRef)
	gc.removeMigBasenameLocked(migRef)
	gc.migs[migRef] = newMig
	delete(gc.migBasenameFallbackState, migZoneKey{project: migRef.Project, zone: migRef.Zone})
	return true
}

// UnregisterMig returns true if the node group has been removed, and false if it was already missing from cache.
func (gc *GceCache) UnregisterMig(ctx context.Context, toBeRemoved Mig) bool {
	logger := klog.FromContext(ctx)
	gc.cacheMutex.Lock()
	defer gc.cacheMutex.Unlock()

	migRef := toBeRemoved.GceRef()
	_, found := gc.migs[migRef]
	if found {
		logger.V(1).Info("Unregistered mig", "mig", migRef)
		delete(gc.migs, migRef)
		gc.removeMigInstances(migRef)
		gc.removeMigBasenameLocked(migRef)
		return true
	}
	return false
}

// GetMig returns a MIG for a given GceRef.
func (gc *GceCache) GetMig(migRef GceRef) (Mig, bool) {
	gc.cacheMutex.Lock()
	defer gc.cacheMutex.Unlock()

	mig, found := gc.migs[migRef]
	return mig, found
}

// GetMigs returns a copy of migs list.
func (gc *GceCache) GetMigs() []Mig {
	gc.cacheMutex.Lock()
	defer gc.cacheMutex.Unlock()

	migs := make([]Mig, 0, len(gc.migs))
	for _, mig := range gc.migs {
		migs = append(migs, mig)
	}
	return migs
}

// GetMigInstances returns the cached instances for a given MIG GceRef
func (gc *GceCache) GetMigInstances(ctx context.Context, migRef GceRef) ([]GceInstance, bool) {
	logger := klog.FromContext(ctx)
	gc.cacheMutex.Lock()
	defer gc.cacheMutex.Unlock()

	instances, found := gc.instances[migRef]
	if found {
		logger.V(5).Info("Instances cache hit for mig", "mig", migRef)
	}
	return append([]GceInstance{}, instances...), found
}

// GetMigInstancesUpdateTime returns the timestamp when the cached instances
// were updated for a given MIG GceRef
func (gc *GceCache) GetMigInstancesUpdateTime(ctx context.Context, migRef GceRef) (time.Time, bool) {
	logger := klog.FromContext(ctx)
	gc.cacheMutex.Lock()
	defer gc.cacheMutex.Unlock()

	timestamp, found := gc.instancesUpdateTime[migRef]
	if found {
		logger.V(5).Info("Instances update time cache hit for mig", "mig", migRef)
	}
	return timestamp, found
}

// IsMigInstancesCacheEmpty returns true if instances cache for the given MIG is empty.
func (gc *GceCache) IsMigInstancesCacheEmpty(migRef GceRef) bool {
	gc.cacheMutex.Lock()
	defer gc.cacheMutex.Unlock()

	_, found := gc.instances[migRef]
	return !found
}

// GetMigsByBasename returns registered MIG GceRefs for a given project, zone, and basename.
func (gc *GceCache) GetMigsByBasename(project, zone, basename string) []GceRef {
	gc.cacheMutex.Lock()
	defer gc.cacheMutex.Unlock()

	migs := gc.basenameToMigsCache[migBasenameKey{project: project, zone: zone, basename: basename}]
	if len(migs) == 0 {
		return nil
	}
	result := make([]GceRef, 0, len(migs))
	for _, migRef := range migs {
		if _, found := gc.migs[migRef]; found {
			result = append(result, migRef)
		}
	}
	return result
}

// GetMigForInstance returns the cached MIG for instance GceRef
func (gc *GceCache) GetMigForInstance(ctx context.Context, instanceRef GceRef) (GceRef, bool) {
	logger := klog.FromContext(ctx)
	gc.cacheMutex.Lock()
	defer gc.cacheMutex.Unlock()

	migRef, found := gc.instancesToMig[instanceRef]
	if found {
		logger.V(5).Info("MIG cache hit for instance", "instance", instanceRef)
	}
	return migRef, found
}

// IsMigUnknownForInstance checks if MIG was marked as unknown for instance, meaning that
// a Mig to which this instance should belong does not list it as one of its instances.
func (gc *GceCache) IsMigUnknownForInstance(ctx context.Context, instanceRef GceRef) bool {
	logger := klog.FromContext(ctx)
	gc.cacheMutex.Lock()
	defer gc.cacheMutex.Unlock()

	unknown, _ := gc.instancesFromUnknownMig[instanceRef]
	if unknown {
		logger.V(5).Info("Unknown MIG cache hit for instance", "instance", instanceRef)
	}
	return unknown
}

// SetMigInstances sets instances for a given Mig ref
func (gc *GceCache) SetMigInstances(migRef GceRef, instances []GceInstance, timeNow time.Time) error {
	gc.cacheMutex.Lock()
	defer gc.cacheMutex.Unlock()

	gc.removeMigInstances(migRef)
	gc.instances[migRef] = append([]GceInstance{}, instances...)
	gc.instancesUpdateTime[migRef] = timeNow
	for _, instance := range instances {
		instanceRef, err := GceRefFromProviderId(instance.Id)
		if err != nil {
			return err
		}
		delete(gc.instancesFromUnknownMig, instanceRef)
		gc.instancesToMig[instanceRef] = migRef
	}
	return nil
}

// MarkInstanceMigUnknown sets instance MIG to unknown, meaning that a Mig to which
// this instance should belong does not list it as one of its instances.
func (gc *GceCache) MarkInstanceMigUnknown(instanceRef GceRef) {
	gc.cacheMutex.Lock()
	defer gc.cacheMutex.Unlock()

	gc.instancesFromUnknownMig[instanceRef] = true
}

// InvalidateAllMigInstances clears the mig instances cache and resets the
// basename fallback gate for all (project, zone) pairs.
func (gc *GceCache) InvalidateAllMigInstances(ctx context.Context) {
	logger := klog.FromContext(ctx)
	gc.cacheMutex.Lock()
	defer gc.cacheMutex.Unlock()
	logger.V(5).Info("Mig instances cache invalidated")
	gc.instances = make(map[GceRef][]GceInstance)
	gc.instancesUpdateTime = make(map[GceRef]time.Time)
	gc.migBasenameFallbackState = make(map[migZoneKey]migBasenameFallbackState)
}

// InvalidateMigInstances clears the mig instances cache for a given Mig
func (gc *GceCache) InvalidateMigInstances(ctx context.Context, migRef GceRef) {
	logger := klog.FromContext(ctx)
	gc.cacheMutex.Lock()
	defer gc.cacheMutex.Unlock()
	logger.V(5).Info("Mig instances cache invalidated for mig", "mig", migRef)
	delete(gc.instances, migRef)
	delete(gc.instancesUpdateTime, migRef)
}

// InvalidateInstancesToMig clears the instance to mig mapping for a GceRef
func (gc *GceCache) InvalidateInstancesToMig(migRef GceRef) {
	gc.cacheMutex.Lock()
	defer gc.cacheMutex.Unlock()

	klog.V(5).Infof("Instances to mig cache invalidated for %s", migRef)
	gc.removeMigInstances(migRef)
}

// InvalidateAllInstancesToMig clears the instance to mig cache
func (gc *GceCache) InvalidateAllInstancesToMig(ctx context.Context) {
	logger := klog.FromContext(ctx)
	gc.cacheMutex.Lock()
	defer gc.cacheMutex.Unlock()
	logger.V(5).Info("Instances to migs cache invalidated")
	gc.instancesToMig = make(map[GceRef]GceRef)
	gc.instancesFromUnknownMig = make(map[GceRef]bool)
}

func (gc *GceCache) removeMigInstances(migRef GceRef) {
	for instanceRef, instanceMigRef := range gc.instancesToMig {
		if migRef == instanceMigRef {
			delete(gc.instancesToMig, instanceRef)
			delete(gc.instancesFromUnknownMig, instanceRef)
		}
	}
}

// SetAutoscalingOptions stores autoscaling options strings obtained from IT.
func (gc *GceCache) SetAutoscalingOptions(ref GceRef, options map[string]string) {
	gc.cacheMutex.Lock()
	defer gc.cacheMutex.Unlock()
	gc.autoscalingOptionsCache[ref] = options
}

// GetAutoscalingOptions return autoscaling options strings obtained from IT.
func (gc *GceCache) GetAutoscalingOptions(ref GceRef) map[string]string {
	gc.cacheMutex.Lock()
	defer gc.cacheMutex.Unlock()
	return gc.autoscalingOptionsCache[ref]
}

// SetResourceLimiter sets resource limiter.
func (gc *GceCache) SetResourceLimiter(resourceLimiter *cloudprovider.ResourceLimiter) {
	gc.cacheMutex.Lock()
	defer gc.cacheMutex.Unlock()

	gc.resourceLimiter = resourceLimiter
}

// GetResourceLimiter returns resource limiter.
func (gc *GceCache) GetResourceLimiter() (*cloudprovider.ResourceLimiter, error) {
	gc.cacheMutex.Lock()
	defer gc.cacheMutex.Unlock()

	return gc.resourceLimiter, nil
}

// GetMigTargetSize returns the cached targetSize for a GceRef
func (gc *GceCache) GetMigTargetSize(ctx context.Context, ref GceRef) (int64, bool) {
	logger := klog.FromContext(ctx)
	gc.cacheMutex.Lock()
	defer gc.cacheMutex.Unlock()

	size, found := gc.migTargetSizeCache[ref]
	if found {
		logger.V(5).Info("Target size cache hit for mig", "mig", ref)
	}
	return size, found
}

// SetMigTargetSize sets targetSize for a GceRef
func (gc *GceCache) SetMigTargetSize(ref GceRef, size int64) {
	gc.cacheMutex.Lock()
	defer gc.cacheMutex.Unlock()

	gc.migTargetSizeCache[ref] = size
}

// MarkMigInfoCacheWarm marks the MIG info cache as warm. It should be called after listing all MIGs
// to populate the MIG info cache has been attempted, even if the listing failed.
func (gc *GceCache) MarkMigInfoCacheWarm() {
	gc.cacheMutex.Lock()
	defer gc.cacheMutex.Unlock()

	gc.migInfoCacheWarm = true
}

// IsMigInfoCacheWarm returns true if listing all MIGs to populate the MIG info cache (target sizes,
// isStable, basenames, listManagedInstancesResults and instance template names) has been attempted
// since any of these caches was last invalidated as a whole. A MIG missing from a warm cache either
// wasn't returned by that listing (e.g. because it was deleted, registered afterwards, or the listing
// failed) or was invalidated individually, so it should be fetched on its own instead of listing all
// MIGs again.
// A note on race conditions:
// This check is done under a mutex which is released the moment the value is returned, so the value
// may be stale by the time it is used. This is benign: at worst, all MIGs are listed once more than
// necessary, or a single MIG is fetched instead of listing all of them.
func (gc *GceCache) IsMigInfoCacheWarm() bool {
	gc.cacheMutex.Lock()
	defer gc.cacheMutex.Unlock()

	return gc.migInfoCacheWarm
}

// InvalidateMigTargetSize clears the target size cache
func (gc *GceCache) InvalidateMigTargetSize(ctx context.Context, ref GceRef) {
	logger := klog.FromContext(ctx)
	gc.cacheMutex.Lock()
	defer gc.cacheMutex.Unlock()

	if _, found := gc.migTargetSizeCache[ref]; found {
		logger.V(5).Info("Target size cache invalidated for mig", "mig", ref)
		delete(gc.migTargetSizeCache, ref)
	}
}

// InvalidateAllMigTargetSizes clears the target size cache.
// It also marks the MIG info cache as cold, see IsMigInfoCacheWarm.
func (gc *GceCache) InvalidateAllMigTargetSizes(ctx context.Context) {
	logger := klog.FromContext(ctx)
	gc.cacheMutex.Lock()
	defer gc.cacheMutex.Unlock()
	logger.V(5).Info("Target size cache invalidated")
	gc.migTargetSizeCache = map[GceRef]int64{}
	gc.migInfoCacheWarm = false
}

// GetMigIsStable returns the cached isStable for a GceRef
func (gc *GceCache) GetMigIsStable(ref GceRef) (bool, bool) {
	gc.cacheMutex.Lock()
	defer gc.cacheMutex.Unlock()

	isStable, found := gc.migIsStableCache[ref]
	if found {
		klog.V(5).Infof("IsStable cache hit for %s", ref)
	}
	return isStable, found
}

// SetMigIsStable sets isStable for a GceRef
func (gc *GceCache) SetMigIsStable(ref GceRef, isStable bool) {
	gc.cacheMutex.Lock()
	defer gc.cacheMutex.Unlock()

	gc.migIsStableCache[ref] = isStable
}

// InvalidateAllMigIsStable clears the isStable cache.
// It also marks the MIG info cache as cold, see IsMigInfoCacheWarm.
func (gc *GceCache) InvalidateAllMigIsStable(ctx context.Context) {
	logger := klog.FromContext(ctx)
	gc.cacheMutex.Lock()
	defer gc.cacheMutex.Unlock()
	logger.V(5).Info("IsStable cache invalidated")
	gc.migIsStableCache = map[GceRef]bool{}
	gc.migInfoCacheWarm = false
}

// GetMigInstanceTemplateName returns the cached instance template ref for a mig GceRef
func (gc *GceCache) GetMigInstanceTemplateName(ctx context.Context, ref GceRef) (InstanceTemplateName, bool) {
	logger := klog.FromContext(ctx)
	gc.cacheMutex.Lock()
	defer gc.cacheMutex.Unlock()

	instanceTemplateName, found := gc.instanceTemplateNameCache[ref]
	if found {
		logger.V(5).Info("Instance template names cache hit for mig", "mig", ref)
	}
	return instanceTemplateName, found
}

// SetMigInstanceTemplateName sets instance template ref for a mig GceRef
func (gc *GceCache) SetMigInstanceTemplateName(ref GceRef, instanceTemplateName InstanceTemplateName) {
	gc.cacheMutex.Lock()
	defer gc.cacheMutex.Unlock()

	gc.instanceTemplateNameCache[ref] = instanceTemplateName
}

// InvalidateMigInstanceTemplateName clears the instance template ref cache for a mig GceRef
func (gc *GceCache) InvalidateMigInstanceTemplateName(ref GceRef) {
	gc.cacheMutex.Lock()
	defer gc.cacheMutex.Unlock()

	if _, found := gc.instanceTemplateNameCache[ref]; found {
		klog.V(5).Infof("Instance template names cache invalidated for %s", ref)
		delete(gc.instanceTemplateNameCache, ref)
	}
}

// InvalidateAllMigInstanceTemplateNames clears the instance template ref cache.
// It also marks the MIG info cache as cold, see IsMigInfoCacheWarm.
func (gc *GceCache) InvalidateAllMigInstanceTemplateNames(ctx context.Context) {
	logger := klog.FromContext(ctx)
	gc.cacheMutex.Lock()
	defer gc.cacheMutex.Unlock()
	logger.V(5).Info("Instance template names cache invalidated")
	gc.instanceTemplateNameCache = map[GceRef]InstanceTemplateName{}
	gc.migInfoCacheWarm = false
}

// GetMigInstanceTemplate returns the cached gce.InstanceTemplate for a mig GceRef
func (gc *GceCache) GetMigInstanceTemplate(ctx context.Context, ref GceRef) (*gce.InstanceTemplate, bool) {
	logger := klog.FromContext(ctx)
	gc.cacheMutex.Lock()
	defer gc.cacheMutex.Unlock()

	instanceTemplate, found := gc.instanceTemplatesCache[ref]
	if found {
		logger.V(5).Info("Instance template cache hit for mig", "mig", ref)
	}
	return instanceTemplate, found
}

// SetMigInstanceTemplate sets gce.InstanceTemplate for a mig GceRef
func (gc *GceCache) SetMigInstanceTemplate(ref GceRef, instanceTemplate *gce.InstanceTemplate) {
	gc.cacheMutex.Lock()
	defer gc.cacheMutex.Unlock()

	gc.instanceTemplatesCache[ref] = instanceTemplate
}

// InvalidateMigInstanceTemplate clears the instance template cache for a mig GceRef
func (gc *GceCache) InvalidateMigInstanceTemplate(ref GceRef) {
	gc.cacheMutex.Lock()
	defer gc.cacheMutex.Unlock()

	if _, found := gc.instanceTemplatesCache[ref]; found {
		klog.V(5).Infof("Instance template cache invalidated for %s", ref)
		delete(gc.instanceTemplatesCache, ref)
	}
}

// InvalidateAllMigInstanceTemplates clears the instance template cache
func (gc *GceCache) InvalidateAllMigInstanceTemplates() {
	gc.cacheMutex.Lock()
	defer gc.cacheMutex.Unlock()

	klog.V(5).Infof("Instance template cache invalidated")
	gc.instanceTemplatesCache = map[GceRef]*gce.InstanceTemplate{}
}

// DropInstanceTemplatesForMissingMigs clears the instance template
// cache intended MIGs which are no longer present in the cluster
func (gc *GceCache) DropInstanceTemplatesForMissingMigs(ctx context.Context, currentMigs []Mig) {
	logger := klog.FromContext(ctx)
	gc.cacheMutex.Lock()
	defer gc.cacheMutex.Unlock()

	requiredKeys := make(map[GceRef]struct{}, len(currentMigs))
	for _, mig := range currentMigs {
		requiredKeys[mig.GceRef()] = struct{}{}
	}
	logger.V(5).Info("Instance template cache partially invalidated")
	for key := range gc.instanceTemplatesCache {
		if _, exists := requiredKeys[key]; !exists {
			delete(gc.instanceTemplatesCache, key)
		}
	}
}

// GetMigKubeEnv returns the cached KubeEnv for a mig GceRef
func (gc *GceCache) GetMigKubeEnv(ctx context.Context, ref GceRef) (KubeEnv, bool) {
	logger := klog.FromContext(ctx)
	gc.cacheMutex.Lock()
	defer gc.cacheMutex.Unlock()

	kubeEnv, found := gc.kubeEnvCache[ref]
	if found {
		logger.V(5).Info("Kube-env cache hit for mig", "mig", ref)
	}
	return kubeEnv, found
}

// SetMigKubeEnv sets KubeEnv for a mig GceRef
func (gc *GceCache) SetMigKubeEnv(ref GceRef, kubeEnv KubeEnv) {
	gc.cacheMutex.Lock()
	defer gc.cacheMutex.Unlock()

	gc.kubeEnvCache[ref] = kubeEnv
}

// InvalidateMigKubeEnv clears the kube-env cache for a mig GceRef
func (gc *GceCache) InvalidateMigKubeEnv(ref GceRef) {
	gc.cacheMutex.Lock()
	defer gc.cacheMutex.Unlock()

	if _, found := gc.kubeEnvCache[ref]; found {
		klog.V(5).Infof("Kube-env cache invalidated for %s", ref)
		delete(gc.kubeEnvCache, ref)
	}
}

// InvalidateAllMigKubeEnvs clears the kube-env cache
func (gc *GceCache) InvalidateAllMigKubeEnvs() {
	gc.cacheMutex.Lock()
	defer gc.cacheMutex.Unlock()

	klog.V(5).Infof("Kube-env cache invalidated")
	gc.kubeEnvCache = map[GceRef]KubeEnv{}
}

// GetMachine retrieves machine type from cache under lock.
func (gc *GceCache) GetMachine(machineTypeName string, zone string) (MachineType, bool) {
	gc.cacheMutex.Lock()
	defer gc.cacheMutex.Unlock()

	m, found := gc.machinesCache[MachineTypeKey{zone, machineTypeName}]
	return m, found
}

// AddMachine adds machine to cache under lock.
func (gc *GceCache) AddMachine(machineType MachineType, zone string) {
	gc.cacheMutex.Lock()
	defer gc.cacheMutex.Unlock()

	gc.machinesCache[MachineTypeKey{zone, machineType.Name}] = machineType
}

// SetMachines sets the machines cache under lock.
func (gc *GceCache) SetMachines(machinesCache map[MachineTypeKey]MachineType) {
	gc.cacheMutex.Lock()
	defer gc.cacheMutex.Unlock()

	gc.machinesCache = map[MachineTypeKey]MachineType{}
	for k, v := range machinesCache {
		gc.machinesCache[k] = v
	}
}

// InvalidateAllMachines invalidates the machines cache under lock.
func (gc *GceCache) InvalidateAllMachines() {
	gc.cacheMutex.Lock()
	defer gc.cacheMutex.Unlock()

	gc.machinesCache = map[MachineTypeKey]MachineType{}
}

// SetMigBasename sets basename for given mig in cache
func (gc *GceCache) SetMigBasename(migRef GceRef, basename string) {
	gc.cacheMutex.Lock()
	defer gc.cacheMutex.Unlock()
	if oldBasename, found := gc.migBaseNameCache[migRef]; found {
		if oldBasename == basename {
			return
		}
		gc.removeMigBasenameLocked(migRef)
	}
	gc.migBaseNameCache[migRef] = basename
	if basename != "" {
		key := migBasenameKey{project: migRef.Project, zone: migRef.Zone, basename: basename}
		gc.basenameToMigsCache[key] = append(gc.basenameToMigsCache[key], migRef)
	}
}

// GetMigBasename get basename for given mig from cache.
func (gc *GceCache) GetMigBasename(migRef GceRef) (basename string, found bool) {
	gc.cacheMutex.Lock()
	defer gc.cacheMutex.Unlock()
	basename, found = gc.migBaseNameCache[migRef]
	return
}

// tryStartMigBasenameFallback atomically checks whether the fallback scan
// populating missing MIG basenames for the given project and zone has already
// been attempted since the last loop refresh, basename invalidation, or new MIG
// registration in that project and zone. If not, it marks the scan as complete
// (which can be downgraded to incomplete if a non-404 error occurs) and returns true.
func (gc *GceCache) tryStartMigBasenameFallback(project, zone string) bool {
	gc.cacheMutex.Lock()
	defer gc.cacheMutex.Unlock()
	key := migZoneKey{project: project, zone: zone}
	if gc.migBasenameFallbackState[key] != migBasenameFallbackNotRun {
		return false
	}
	gc.migBasenameFallbackState[key] = migBasenameFallbackComplete
	return true
}

// markMigBasenameFallbackIncomplete records that the current basename fallback
// scan for (project, zone) did not populate all missing basenames (e.g. due to
// rate limiting or transient errors). Only transitions Complete -> Incomplete
// so it never clobbers a concurrent reset back to NotRun.
func (gc *GceCache) markMigBasenameFallbackIncomplete(project, zone string) {
	gc.cacheMutex.Lock()
	defer gc.cacheMutex.Unlock()
	key := migZoneKey{project: project, zone: zone}
	if gc.migBasenameFallbackState[key] == migBasenameFallbackComplete {
		gc.migBasenameFallbackState[key] = migBasenameFallbackIncomplete
	}
}

// isMigBasenameFallbackComplete reports whether the basename fallback scan for
// (project, zone) ran and populated all missing basenames without non-404
// errors since the last reset. Callers must serialize with
// populateMissingBasenames (e.g. via migInstanceMutex), because
// tryStartMigBasenameFallback transitions NotRun -> Complete before the scan finishes.
func (gc *GceCache) isMigBasenameFallbackComplete(project, zone string) bool {
	gc.cacheMutex.Lock()
	defer gc.cacheMutex.Unlock()
	return gc.migBasenameFallbackState[migZoneKey{project: project, zone: zone}] == migBasenameFallbackComplete
}

// resetMigBasenameFallback clears the basename fallback gate for the given
// project and zone so the next lookup can attempt it again.
func (gc *GceCache) resetMigBasenameFallback(project, zone string) {
	gc.cacheMutex.Lock()
	defer gc.cacheMutex.Unlock()
	delete(gc.migBasenameFallbackState, migZoneKey{project: project, zone: zone})
}

// InvalidateMigBasename invalidates the basename entry for the given mig and
// resets the basename fallback gate for its project and zone.
func (gc *GceCache) InvalidateMigBasename(migRef GceRef) {
	gc.cacheMutex.Lock()
	defer gc.cacheMutex.Unlock()
	gc.removeMigBasenameLocked(migRef)
	delete(gc.migBasenameFallbackState, migZoneKey{project: migRef.Project, zone: migRef.Zone})
}

// evictMigBasename removes the cached basename for a MIG that no longer exists
// without resetting the basename fallback gate.
func (gc *GceCache) evictMigBasename(migRef GceRef) {
	gc.cacheMutex.Lock()
	defer gc.cacheMutex.Unlock()
	gc.removeMigBasenameLocked(migRef)
}

// DropMigBasenamesForUnregisteredMigs prunes orphaned basename cache entries
// for MIGs that are no longer registered in the cache.
func (gc *GceCache) DropMigBasenamesForUnregisteredMigs() {
	gc.cacheMutex.Lock()
	defer gc.cacheMutex.Unlock()
	for migRef := range gc.migBaseNameCache {
		if _, found := gc.migs[migRef]; !found {
			gc.removeMigBasenameLocked(migRef)
		}
	}
}

// removeMigBasenameLocked removes migRef from the basename caches without
// resetting the fallback gate. Caller must hold gc.cacheMutex.
func (gc *GceCache) removeMigBasenameLocked(migRef GceRef) {
	basename, found := gc.migBaseNameCache[migRef]
	if !found {
		return
	}
	delete(gc.migBaseNameCache, migRef)
	if basename == "" {
		return
	}

	key := migBasenameKey{project: migRef.Project, zone: migRef.Zone, basename: basename}
	migs := slices.DeleteFunc(gc.basenameToMigsCache[key], func(m GceRef) bool { return m == migRef })
	if len(migs) == 0 {
		delete(gc.basenameToMigsCache, key)
	} else {
		gc.basenameToMigsCache[key] = migs
	}
}

// InvalidateAllMigBasenames invalidates all basename entries.
// It also marks the MIG info cache as cold (see IsMigInfoCacheWarm) and resets
// the basename fallback gate for all (project, zone) pairs.
func (gc *GceCache) InvalidateAllMigBasenames() {
	gc.cacheMutex.Lock()
	defer gc.cacheMutex.Unlock()
	gc.migBaseNameCache = make(map[GceRef]string)
	gc.basenameToMigsCache = make(map[migBasenameKey][]GceRef)
	gc.migInfoCacheWarm = false
	gc.migBasenameFallbackState = make(map[migZoneKey]migBasenameFallbackState)
}

// SetListManagedInstancesResults sets listManagedInstancesResults for a given mig in cache
func (gc *GceCache) SetListManagedInstancesResults(migRef GceRef, listManagedInstancesResults string) {
	gc.cacheMutex.Lock()
	defer gc.cacheMutex.Unlock()
	gc.listManagedInstancesResultsCache[migRef] = listManagedInstancesResults
}

// GetListManagedInstancesResults gets listManagedInstancesResults for a given mig from cache.
func (gc *GceCache) GetListManagedInstancesResults(migRef GceRef) (string, bool) {
	gc.cacheMutex.Lock()
	defer gc.cacheMutex.Unlock()
	listManagedInstancesResults, found := gc.listManagedInstancesResultsCache[migRef]
	return listManagedInstancesResults, found
}

// InvalidateAllListManagedInstancesResults invalidates all listManagedInstancesResults entries.
// It also marks the MIG info cache as cold, see IsMigInfoCacheWarm.
func (gc *GceCache) InvalidateAllListManagedInstancesResults() {
	gc.cacheMutex.Lock()
	defer gc.cacheMutex.Unlock()
	gc.listManagedInstancesResultsCache = make(map[GceRef]string)
	gc.migInfoCacheWarm = false
}

// GetMigInstancesStateCount returns counts of instances in different states for the given mig from cache.
func (gc *GceCache) GetMigInstancesStateCount(migRef GceRef) (instanceState map[cloudprovider.InstanceState]int64, found bool) {
	gc.cacheMutex.Lock()
	defer gc.cacheMutex.Unlock()
	instanceState, found = gc.migInstancesStateCountCache[migRef]
	return
}

// SetMigInstancesStateCount sets the counts of instances in different states for a given mig in cache.
func (gc *GceCache) SetMigInstancesStateCount(migRef GceRef, instanceState map[cloudprovider.InstanceState]int64) {
	gc.cacheMutex.Lock()
	defer gc.cacheMutex.Unlock()
	gc.migInstancesStateCountCache[migRef] = instanceState
}

// InvalidateMigInstancesStateCount invalidates all migInstancesStateCountCache entries.
func (gc *GceCache) InvalidateMigInstancesStateCount() {
	gc.cacheMutex.Lock()
	defer gc.cacheMutex.Unlock()
	gc.migInstancesStateCountCache = make(map[GceRef]map[cloudprovider.InstanceState]int64)
}

// SetMigListingError records a MIG listing error (or a rate-limit error from a
// single-MIG fetch) for a zone. The error is kept until
// InvalidateMigListingErrors is called, so that the zone is not listed (or its
// MIGs fetched individually) again within the same loop.
func (gc *GceCache) SetMigListingError(zone string, err error) {
	gc.cacheMutex.Lock()
	defer gc.cacheMutex.Unlock()

	gc.migListingErrors[zone] = err
}

// GetMigListingError returns the cached MIG listing error (or single-MIG fetch
// rate-limit error) for a zone, or nil if no error was recorded since the last
// InvalidateMigListingErrors.
func (gc *GceCache) GetMigListingError(zone string) error {
	gc.cacheMutex.Lock()
	defer gc.cacheMutex.Unlock()

	return gc.migListingErrors[zone]
}

// InvalidateMigListingErrors clears all cached MIG listing errors.
func (gc *GceCache) InvalidateMigListingErrors() {
	gc.cacheMutex.Lock()
	defer gc.cacheMutex.Unlock()

	gc.migListingErrors = map[string]error{}
}
