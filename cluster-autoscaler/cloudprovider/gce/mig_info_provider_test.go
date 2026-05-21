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
	"regexp"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	gce "google.golang.org/api/compute/v1"
	"google.golang.org/api/googleapi"
	"sigs.k8s.io/cluster-autoscaler/pkg/cloudprovider"
	caerrors "sigs.k8s.io/cluster-autoscaler/pkg/utils/errors"
	"sigs.k8s.io/cluster-autoscaler/pkg/utils/units"
)

var (
	errFetchMigs         = errors.New("fetch migs error")
	errFetchMig          = errors.New("fetch single mig error")
	errFetchMigInstances = errors.New("fetch mig instances error")
	errFetchMigBaseName  = errors.New("fetch mig basename error")
	errFetchMigTemplate  = errors.New("fetch mig template error")
	errFetchMachineType  = errors.New("fetch machine type error")
	// errRateLimited mirrors the error returned by GCE when the per-minute read
	// requests quota is exhausted.
	errRateLimited = &googleapi.Error{
		Code:    http.StatusForbidden,
		Message: "Quota exceeded for quota metric 'Read requests' and limit 'Read requests per minute per region' of service 'compute.googleapis.com' for consumer 'project_number:123456789'.",
		Errors: []googleapi.ErrorItem{{
			Reason:  "rateLimitExceeded",
			Message: "Quota exceeded for quota metric 'Read requests' and limit 'Read requests per minute per region' of service 'compute.googleapis.com' for consumer 'project_number:123456789'.",
		}},
		Details: []interface{}{
			map[string]interface{}{
				"@type":  "type.googleapis.com/google.rpc.ErrorInfo",
				"reason": "RATE_LIMIT_EXCEEDED",
				"domain": "googleapis.com",
				"metadata": map[string]interface{}{
					"quota_limit":  "ReadRequestsPerMinutePerProjectPerRegion",
					"quota_metric": "compute.googleapis.com/read_requests_per_region",
				},
			},
			map[string]interface{}{
				"@type": "type.googleapis.com/google.rpc.Help",
			},
		},
	}

	mig = &gceMig{
		gceRef: GceRef{
			Project: "project",
			Zone:    "us-test1",
			Name:    "mig",
		},
	}
	mig1 = &gceMig{
		gceRef: GceRef{
			Project: "myprojid",
			Zone:    "myzone1",
			Name:    "mig1",
		},
	}
	mig2 = &gceMig{
		gceRef: GceRef{
			Project: "myprojid",
			Zone:    "myzone2",
			Name:    "mig2",
		},
	}

	instance1 = GceInstance{
		Instance: cloudprovider.Instance{
			Id:     "gce://myprojid/myzone1/test-instance-1",
			Status: &cloudprovider.InstanceStatus{State: cloudprovider.InstanceRunning},
		},
		Igm: mig1.GceRef(),
	}
	instance2 = GceInstance{
		Instance: cloudprovider.Instance{
			Id:     "gce://myprojid/myzone1/test-instance-2",
			Status: &cloudprovider.InstanceStatus{State: cloudprovider.InstanceCreating},
		},
		Igm: mig1.GceRef(),
	}
	instance3 = GceInstance{
		Instance: cloudprovider.Instance{
			Id:     "gce://myprojid/myzone2/test-instance-3",
			Status: &cloudprovider.InstanceStatus{State: cloudprovider.InstanceRunning},
		},
		Igm: mig2.GceRef(),
	}

	instance4 = GceInstance{
		Instance: cloudprovider.Instance{
			Id:     "gce://myprojid/myzone2/test-instance-4",
			Status: &cloudprovider.InstanceStatus{State: cloudprovider.InstanceRunning},
		},
		Igm: GceRef{},
	}

	instance5 = GceInstance{
		Instance: cloudprovider.Instance{
			Id:     "gce://myprojid/myzone2/test-instance-5",
			Status: &cloudprovider.InstanceStatus{State: cloudprovider.InstanceRunning},
		},
		Igm: GceRef{},
	}

	instance6 = GceInstance{
		Instance: cloudprovider.Instance{
			Id:     "gce://myprojid/myzone2/test-instance-6",
			Status: &cloudprovider.InstanceStatus{State: cloudprovider.InstanceRunning},
		},
		Igm: mig2.GceRef(),
	}
)

type mockAutoscalingGceClient struct {
	fetchMigs                        func(string) ([]*gce.InstanceGroupManager, error)
	fetchAllInstances                func(project, zone string, filter string) ([]GceInstance, error)
	fetchMig                         func(GceRef) (*gce.InstanceGroupManager, error)
	fetchMigTargetSize               func(GceRef) (int64, error)
	fetchMigBasename                 func(GceRef) (string, error)
	fetchMigTemplateName             func(GceRef) (InstanceTemplateName, error)
	fetchMigInstances                func(GceRef) ([]GceInstance, error)
	fetchMigTemplate                 func(GceRef, string, bool) (*gce.InstanceTemplate, error)
	fetchMachineType                 func(string, string) (*gce.MachineType, error)
	fetchListManagedInstancesResults func(GceRef) (string, error)
}

func (client *mockAutoscalingGceClient) FetchMachineType(ctx context.Context, zone, machineName string) (*gce.MachineType, error) {
	return client.fetchMachineType(zone, machineName)
}

func (client *mockAutoscalingGceClient) FetchMachineTypes(_ string) ([]*gce.MachineType, error) {
	return nil, nil
}

func (client *mockAutoscalingGceClient) FetchAllMigs(zone string) ([]*gce.InstanceGroupManager, error) {
	return client.fetchMigs(zone)
}

func (client *mockAutoscalingGceClient) FetchAllInstances(ctx context.Context, project, zone string, filter string) ([]GceInstance, error) {
	return client.fetchAllInstances(project, zone, filter)
}

func (client *mockAutoscalingGceClient) FetchMig(ctx context.Context, migRef GceRef) (*gce.InstanceGroupManager, error) {
	return client.fetchMig(migRef)
}

func (client *mockAutoscalingGceClient) FetchMigTargetSize(ctx context.Context, migRef GceRef) (int64, error) {
	return client.fetchMigTargetSize(migRef)
}

func (client *mockAutoscalingGceClient) FetchMigBasename(ctx context.Context, migRef GceRef) (string, error) {
	return client.fetchMigBasename(migRef)
}

func (client *mockAutoscalingGceClient) FetchListManagedInstancesResults(ctx context.Context, migRef GceRef) (string, error) {
	return client.fetchListManagedInstancesResults(migRef)
}

func (client *mockAutoscalingGceClient) FetchMigInstances(ctx context.Context, migRef GceRef) ([]GceInstance, error) {
	return client.fetchMigInstances(migRef)
}

func (client *mockAutoscalingGceClient) FetchMigTemplateName(ctx context.Context, migRef GceRef) (InstanceTemplateName, error) {
	return client.fetchMigTemplateName(migRef)
}

func (client *mockAutoscalingGceClient) FetchMigTemplate(ctx context.Context, migRef GceRef, templateName string, regional bool) (*gce.InstanceTemplate, error) {
	return client.fetchMigTemplate(migRef, templateName, regional)
}

func (client *mockAutoscalingGceClient) FetchMigsWithName(ctx context.Context, _ string, _ *regexp.Regexp) ([]string, error) {
	return nil, nil
}

func (client *mockAutoscalingGceClient) FetchZones(ctx context.Context, _ string) ([]string, error) {
	return nil, nil
}

func (client *mockAutoscalingGceClient) FetchAvailableCpuPlatforms() (map[string][]string, error) {
	return nil, nil
}

func (client *mockAutoscalingGceClient) FetchAvailableDiskTypes(_ string) ([]string, error) {
	return nil, nil
}

func (client *mockAutoscalingGceClient) FetchReservations() ([]*gce.Reservation, error) {
	return nil, nil
}

func (client *mockAutoscalingGceClient) FetchReservationsInProject(_ string) ([]*gce.Reservation, error) {
	return nil, nil
}

func (client *mockAutoscalingGceClient) ResizeMig(ctx context.Context, _ GceRef, _ int64) error {
	return nil
}

func (client *mockAutoscalingGceClient) DeleteInstances(ctx context.Context, _ GceRef, _ []GceRef) error {
	return nil
}

func (client *mockAutoscalingGceClient) CreateInstances(ctx context.Context, _ GceRef, _ string, _ int64, _ []string) ([]string, error) {
	return nil, nil
}

func (client *mockAutoscalingGceClient) WaitForOperation(ctx context.Context, _, _, _, _ string) error {
	return nil
}

func TestFillMigInstances(t *testing.T) {
	migRef := GceRef{Project: "test", Zone: "zone-A", Name: "some-mig"}
	oldInstances := []GceInstance{
		{Instance: cloudprovider.Instance{Id: "gce://test/zone-A/some-mig-old-instance-1"}, NumericId: 1},
		{Instance: cloudprovider.Instance{Id: "gce://test/zone-A/some-mig-old-instance-2"}, NumericId: 2},
	}
	newInstances := []GceInstance{
		{Instance: cloudprovider.Instance{Id: "gce://test/zone-A/some-mig-new-instance-1"}, NumericId: 3},
		{Instance: cloudprovider.Instance{Id: "gce://test/zone-A/some-mig-new-instance-2"}, NumericId: 4},
	}

	timeNow := time.Now()
	timeRecent := timeNow.Add(-30 * time.Minute)
	timeOld := timeNow.Add(-90 * time.Minute)

	testCases := []struct {
		name            string
		cache           *GceCache
		wantClientCalls int
		wantInstances   []GceInstance
		wantUpdateTime  time.Time
	}{
		{
			name:            "No instances in cache",
			cache:           NewGceCache(),
			wantClientCalls: 1,
			wantInstances:   newInstances,
			wantUpdateTime:  timeNow,
		},
		{
			name: "Old instances in cache",
			cache: NewGceCache().
				WithInstances(map[GceRef][]GceInstance{migRef: oldInstances}).
				WithInstancesUpdateTime(map[GceRef]time.Time{migRef: timeOld}),
			wantClientCalls: 1,
			wantInstances:   newInstances,
			wantUpdateTime:  timeNow,
		},
		{
			name: "Recently updated instances in cache",
			cache: NewGceCache().
				WithInstances(map[GceRef][]GceInstance{migRef: oldInstances}).
				WithInstancesUpdateTime(map[GceRef]time.Time{migRef: timeRecent}),
			wantClientCalls: 0,
			wantInstances:   oldInstances,
			wantUpdateTime:  timeRecent,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			callCounter := make(map[GceRef]int)
			client := &mockAutoscalingGceClient{
				fetchMigInstances: fetchMigInstancesWithCounter(newInstances, callCounter),
			}

			provider, ok := NewCachingMigInfoProvider(tc.cache, NewMigLister(tc.cache), client, mig.GceRef().Project, 1, time.Hour, false, false).(*cachingMigInfoProvider)
			assert.True(t, ok)
			provider.timeProvider = &fakeTime{now: timeNow}

			assert.NoError(t, provider.fillMigInstances(context.Background(), migRef))
			assert.Equal(t, tc.wantClientCalls, callCounter[migRef])

			updateTime, updateTimeFound := tc.cache.GetMigInstancesUpdateTime(context.Background(), migRef)
			assert.True(t, updateTimeFound)
			assert.Equal(t, tc.wantUpdateTime, updateTime)

			instances, instancesFound := tc.cache.GetMigInstances(context.Background(), migRef)
			assert.True(t, instancesFound)
			assert.ElementsMatch(t, tc.wantInstances, instances)
		})
	}
}

func TestMigInfoProviderGetMigForInstance(t *testing.T) {
	instance := GceInstance{
		Instance:  cloudprovider.Instance{Id: "gce://project/us-test1/base-instance-name-abcd"},
		NumericId: 777,
	}
	instanceRef, err := GceRefFromProviderId(instance.Id)
	assert.Nil(t, err)

	testCases := []struct {
		name                     string
		instanceRef              GceRef
		cache                    *GceCache
		fetchMigInstances        func(GceRef) ([]GceInstance, error)
		fetchMig                 func(GceRef) (*gce.InstanceGroupManager, error)
		expectedMig              Mig
		expectedErr              error
		expectedCachedMigRef     GceRef
		expectedCached           bool
		expectedCachedMigUnknown bool
	}{
		{
			name: "instance mig ref and mig in cache",
			cache: NewGceCache().
				WithMigs(map[GceRef]Mig{mig.GceRef(): mig}).
				WithInstancesToMig(map[GceRef]GceRef{instanceRef: mig.GceRef()}),
			expectedMig:          mig,
			expectedCachedMigRef: mig.GceRef(),
			expectedCached:       true,
		},
		{
			name: "only instance mig ref in cache",
			cache: NewGceCache().
				WithInstancesToMig(map[GceRef]GceRef{instanceRef: mig.GceRef()}),
			expectedMig:          nil,
			expectedErr:          fmt.Errorf("instance %v belongs to unregistered mig %v", instanceRef, mig.GceRef()),
			expectedCachedMigRef: mig.GceRef(),
			expectedCached:       true,
		},
		{
			name: "instance mig unknown in cache",
			cache: NewGceCache().
				WithInstancesFromUnknownMig(map[GceRef]bool{instanceRef: true}),
			expectedCachedMigUnknown: true,
		},
		{
			name: "mig from cache fill",
			cache: NewGceCache().
				WithMigs(map[GceRef]Mig{mig.GceRef(): mig}).
				WithMigBaseName(map[GceRef]string{mig.GceRef(): "base-instance-name"}),
			fetchMigInstances:    fetchMigInstancesConst([]GceInstance{instance}),
			expectedMig:          mig,
			expectedCachedMigRef: mig.GceRef(),
			expectedCached:       true,
		},
		{
			name: "mig and basename from cache fill",
			cache: NewGceCache().
				WithMigs(map[GceRef]Mig{mig.GceRef(): mig}),
			fetchMigInstances: fetchMigInstancesConst([]GceInstance{instance}),
			fetchMig: fetchMigConst(&gce.InstanceGroupManager{
				BaseInstanceName: "base-instance-name",
				Name:             mig.GceRef().Name,
			}),
			expectedMig:          mig,
			expectedCachedMigRef: mig.GceRef(),
			expectedCached:       true,
		},
		{
			name: "unknown mig from cache fill",
			cache: NewGceCache().
				WithMigs(map[GceRef]Mig{mig.GceRef(): mig}).
				WithMigBaseName(map[GceRef]string{mig.GceRef(): "base-instance-name"}),
			fetchMigInstances:        fetchMigInstancesConst([]GceInstance{}),
			expectedCachedMigUnknown: true,
		},
		{
			name: "no candidate mig during cache fill",
			cache: NewGceCache().
				WithMigs(map[GceRef]Mig{mig.GceRef(): mig}).
				WithMigBaseName(map[GceRef]string{mig.GceRef(): "different-base-instance-name"}),
			fetchMigInstances: fetchMigInstancesConst([]GceInstance{instance}),
		},
		{
			name: "fetch instances error during cache fill",
			cache: NewGceCache().
				WithMigs(map[GceRef]Mig{mig.GceRef(): mig}).
				WithMigBaseName(map[GceRef]string{mig.GceRef(): "base-instance-name"}),
			fetchMigInstances: fetchMigInstancesFail,
			expectedErr:       errFetchMigInstances,
		},
		{
			name: "fetch basename error during cache fill",
			cache: NewGceCache().
				WithMigs(map[GceRef]Mig{mig.GceRef(): mig}),
			fetchMig:    fetchMigFail,
			expectedErr: nil,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			client := &mockAutoscalingGceClient{
				fetchMigInstances: tc.fetchMigInstances,
				fetchMig:          tc.fetchMig,
				fetchMigs:         fetchMigsConst(nil),
			}
			migLister := NewMigLister(tc.cache)
			provider := NewCachingMigInfoProvider(tc.cache, migLister, client, mig.GceRef().Project, 1, 0*time.Second, false, false)

			mig, err := provider.GetMigForInstance(context.Background(), instanceRef)

			cachedMigRef, cached := tc.cache.GetMigForInstance(context.Background(), instanceRef)
			cachedMigUnknown := tc.cache.IsMigUnknownForInstance(context.Background(), instanceRef)

			assert.Equal(t, tc.expectedMig, mig)
			assert.Equal(t, tc.expectedErr, err)

			assert.Equal(t, tc.expectedCachedMigRef, cachedMigRef)
			assert.Equal(t, tc.expectedCached, cached)
			assert.Equal(t, tc.expectedCachedMigUnknown, cachedMigUnknown)
		})
	}
}

func TestGetMigInstances(t *testing.T) {
	oldRefreshTime := time.Now().Add(-time.Hour)
	newRefreshTime := time.Now()
	instances := []GceInstance{
		{Instance: cloudprovider.Instance{Id: "gce://project/us-test1/base-instance-name-abcd"}, NumericId: 7},
		{Instance: cloudprovider.Instance{Id: "gce://project/us-test1/base-instance-name-efgh"}, NumericId: 88},
	}

	testCases := []struct {
		name                    string
		cache                   *GceCache
		fetchMigInstances       func(GceRef) ([]GceInstance, error)
		expectedInstances       []GceInstance
		expectedErr             error
		expectedCachedInstances []GceInstance
		expectedCached          bool
		expectedRefreshTime     time.Time
		expectedRefreshed       bool
	}{
		{
			name: "instances in cache",
			cache: NewGceCache().
				WithMigs(map[GceRef]Mig{mig.GceRef(): mig}).
				WithInstances(map[GceRef][]GceInstance{mig.GceRef(): instances}).
				WithInstancesUpdateTime(map[GceRef]time.Time{mig.GceRef(): oldRefreshTime}),
			expectedInstances:       instances,
			expectedCachedInstances: instances,
			expectedCached:          true,
			expectedRefreshTime:     oldRefreshTime,
			expectedRefreshed:       true,
		},
		{
			name: "instances cache fill",
			cache: NewGceCache().
				WithMigs(map[GceRef]Mig{mig.GceRef(): mig}),
			fetchMigInstances:       fetchMigInstancesConst(instances),
			expectedInstances:       instances,
			expectedCachedInstances: instances,
			expectedCached:          true,
			expectedRefreshTime:     newRefreshTime,
			expectedRefreshed:       true,
		},
		{
			name: "error during instances cache fill",
			cache: NewGceCache().
				WithMigs(map[GceRef]Mig{mig.GceRef(): mig}),
			fetchMigInstances:       fetchMigInstancesFail,
			expectedErr:             errFetchMigInstances,
			expectedCachedInstances: []GceInstance{},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			client := &mockAutoscalingGceClient{
				fetchMigInstances: tc.fetchMigInstances,
			}
			migLister := NewMigLister(tc.cache)
			provider, ok := NewCachingMigInfoProvider(tc.cache, migLister, client, mig.GceRef().Project, 1, 0*time.Second, false, false).(*cachingMigInfoProvider)
			assert.True(t, ok)
			provider.timeProvider = &fakeTime{now: newRefreshTime}

			instances, err := provider.GetMigInstances(context.Background(), mig.GceRef())
			cachedInstances, cached := tc.cache.GetMigInstances(context.Background(), mig.GceRef())
			refreshTime, refreshed := tc.cache.GetMigInstancesUpdateTime(context.Background(), mig.GceRef())

			assert.Equal(t, tc.expectedInstances, instances)
			assert.Equal(t, tc.expectedErr, err)

			assert.Equal(t, tc.expectedCachedInstances, cachedInstances)
			assert.Equal(t, tc.expectedCached, cached)

			assert.Equal(t, tc.expectedRefreshTime, refreshTime)
			assert.Equal(t, tc.expectedRefreshed, refreshed)
		})
	}
}

func TestRegenerateMigInstancesCache(t *testing.T) {
	otherMig := &gceMig{
		gceRef: GceRef{
			Project: "project",
			Zone:    "us-test1",
			Name:    "other-mig",
		},
	}

	instances := []GceInstance{
		{Instance: cloudprovider.Instance{Id: "gce://project/us-test1/base-instance-name-abcd"}, NumericId: 1},
		{Instance: cloudprovider.Instance{Id: "gce://project/us-test1/base-instance-name-efgh"}, NumericId: 2},
	}
	mig1Instances := []GceInstance{instance1, instance2}
	mig2Instances := []GceInstance{instance3, instance6}
	otherInstances := []GceInstance{
		{Instance: cloudprovider.Instance{Id: "gce://project/us-test1/other-base-instance-name-abcd"}},
		{Instance: cloudprovider.Instance{Id: "gce://project/us-test1/other-base-instance-name-efgh"}},
	}

	mig1Igm := &gce.InstanceGroupManager{
		Zone:       mig1.GceRef().Zone,
		Name:       mig1.GceRef().Name,
		TargetSize: 2,
		CurrentActions: &gce.InstanceGroupManagerActionsSummary{
			Creating: 1,
		},
	}
	mig2Igm := &gce.InstanceGroupManager{
		Zone:           mig2.GceRef().Zone,
		Name:           mig2.GceRef().Name,
		TargetSize:     2,
		CurrentActions: &gce.InstanceGroupManagerActionsSummary{},
	}

	instancesRefs := toInstancesRefs(t, instances)
	mig1InstancesRefs := toInstancesRefs(t, mig1Instances)
	mig2InstancesRefs := toInstancesRefs(t, mig2Instances)
	otherInstancesRefs := toInstancesRefs(t, otherInstances)

	testCases := []struct {
		name                              string
		cache                             *GceCache
		fetchMigInstances                 func(GceRef) ([]GceInstance, error)
		fetchMigs                         func(string) ([]*gce.InstanceGroupManager, error)
		fetchAllInstances                 func(string, string, string) ([]GceInstance, error)
		bulkGceMigInstancesListingEnabled bool
		projectId                         string
		expectedErr                       error
		expectedMigInstances              map[GceRef][]GceInstance
		expectedInstancesToMig            map[GceRef]GceRef
	}{
		{
			name: "fill empty cache for one mig",
			cache: NewGceCache().
				WithMigs(map[GceRef]Mig{mig.GceRef(): mig}),
			fetchMigInstances: fetchMigInstancesConst(instances),
			projectId:         mig.GceRef().Project,
			expectedMigInstances: map[GceRef][]GceInstance{
				mig.GceRef(): instances,
			},
			expectedInstancesToMig: map[GceRef]GceRef{
				instancesRefs[0]: mig.GceRef(),
				instancesRefs[1]: mig.GceRef(),
			},
		},
		{
			name: "fill empty cache for two migs",
			cache: NewGceCache().
				WithMigs(map[GceRef]Mig{
					mig.GceRef():      mig,
					otherMig.GceRef(): otherMig,
				}),
			fetchMigInstances: fetchMigInstancesMapping(map[GceRef][]GceInstance{
				mig.GceRef():      instances,
				otherMig.GceRef(): otherInstances,
			}),
			projectId: mig.GceRef().Project,
			expectedMigInstances: map[GceRef][]GceInstance{
				mig.GceRef():      instances,
				otherMig.GceRef(): otherInstances,
			},
			expectedInstancesToMig: map[GceRef]GceRef{
				instancesRefs[0]:      mig.GceRef(),
				instancesRefs[1]:      mig.GceRef(),
				otherInstancesRefs[0]: otherMig.GceRef(),
				otherInstancesRefs[1]: otherMig.GceRef(),
			},
		},
		{
			name: "clear cache for removed mig",
			cache: NewGceCache().
				WithMigs(map[GceRef]Mig{
					mig.GceRef(): mig,
				}).
				WithInstances(map[GceRef][]GceInstance{
					mig.GceRef():      instances,
					otherMig.GceRef(): otherInstances,
				}).
				WithInstancesToMig(map[GceRef]GceRef{
					instancesRefs[0]:      mig.GceRef(),
					instancesRefs[1]:      mig.GceRef(),
					otherInstancesRefs[0]: otherMig.GceRef(),
					otherInstancesRefs[1]: otherMig.GceRef(),
				}),
			fetchMigInstances: fetchMigInstancesMapping(map[GceRef][]GceInstance{
				mig.GceRef():      instances,
				otherMig.GceRef(): otherInstances,
			}),
			projectId: mig.GceRef().Project,
			expectedMigInstances: map[GceRef][]GceInstance{
				mig.GceRef(): instances,
			},
			expectedInstancesToMig: map[GceRef]GceRef{
				instancesRefs[0]: mig.GceRef(),
				instancesRefs[1]: mig.GceRef(),
			},
		},
		{
			name: "override cache for changed instances",
			cache: NewGceCache().
				WithMigs(map[GceRef]Mig{
					mig.GceRef(): mig,
				}).
				WithInstances(map[GceRef][]GceInstance{
					mig.GceRef(): instances,
				}).
				WithInstancesToMig(map[GceRef]GceRef{
					instancesRefs[0]: mig.GceRef(),
					instancesRefs[1]: mig.GceRef(),
				}),
			fetchMigInstances: fetchMigInstancesConst(otherInstances),
			projectId:         mig.GceRef().Project,
			expectedMigInstances: map[GceRef][]GceInstance{
				mig.GceRef(): otherInstances,
			},
			expectedInstancesToMig: map[GceRef]GceRef{
				otherInstancesRefs[0]: mig.GceRef(),
				otherInstancesRefs[1]: mig.GceRef(),
			},
		},
		{
			name: "refill mig instances error",
			cache: NewGceCache().
				WithMigs(map[GceRef]Mig{
					mig.GceRef(): mig,
				}),
			fetchMigInstances: fetchMigInstancesFail,
			projectId:         mig.GceRef().Project,
			expectedErr:       errFetchMigInstances,
		},
		{
			name: "bulkGceMigInstancesListingEnabled - fill empty cache for one mig - instances in creating/deleting state",
			cache: NewGceCache().
				WithMigs(map[GceRef]Mig{mig1.GceRef(): mig1}),
			fetchMigInstances:                 fetchMigInstancesConst(mig1Instances),
			fetchMigs:                         fetchMigsConst([]*gce.InstanceGroupManager{mig1Igm}),
			fetchAllInstances:                 fetchAllInstancesInZone(map[string][]GceInstance{"myzone1": {instance1, instance2}}),
			bulkGceMigInstancesListingEnabled: true,
			projectId:                         mig1.GceRef().Project,
			expectedMigInstances: map[GceRef][]GceInstance{
				mig1.GceRef(): mig1Instances,
			},
			expectedInstancesToMig: map[GceRef]GceRef{
				mig1InstancesRefs[0]: mig1.GceRef(),
				mig1InstancesRefs[1]: mig1.GceRef(),
			},
		},
		{
			name: "bulkGceMigInstancesListingEnabled - fill empty cache for one mig - number of instances are inconsistent in bulk listing result",
			cache: NewGceCache().
				WithMigs(map[GceRef]Mig{mig2.GceRef(): mig2}),
			fetchMigInstances: fetchMigInstancesConst(mig2Instances),
			fetchMigs:         fetchMigsConst([]*gce.InstanceGroupManager{mig2Igm}),
			// one instance is missing from the instances of igm2 in myzone2
			fetchAllInstances:                 fetchAllInstancesInZone(map[string][]GceInstance{"myzone2": {instance3}}),
			bulkGceMigInstancesListingEnabled: true,
			projectId:                         mig2.GceRef().Project,
			expectedMigInstances: map[GceRef][]GceInstance{
				mig2.GceRef(): mig2Instances,
			},
			expectedInstancesToMig: map[GceRef]GceRef{
				mig2InstancesRefs[0]: mig2.GceRef(),
				mig2InstancesRefs[1]: mig2.GceRef(),
			},
		},
		{
			name: "bulkGceMigInstancesListingEnabled - fill empty cache for one mig - all instances in running state",
			cache: NewGceCache().
				WithMigs(map[GceRef]Mig{mig2.GceRef(): mig2}),
			fetchMigs:                         fetchMigsConst([]*gce.InstanceGroupManager{mig2Igm}),
			fetchAllInstances:                 fetchAllInstancesInZone(map[string][]GceInstance{"myzone2": {instance3, instance6}}),
			bulkGceMigInstancesListingEnabled: true,
			projectId:                         mig2.GceRef().Project,
			expectedMigInstances: map[GceRef][]GceInstance{
				mig2.GceRef(): mig2Instances,
			},
			expectedInstancesToMig: map[GceRef]GceRef{
				mig2InstancesRefs[0]: mig2.GceRef(),
				mig2InstancesRefs[1]: mig2.GceRef(),
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			client := &mockAutoscalingGceClient{
				fetchMigInstances: tc.fetchMigInstances,
				fetchMigs:         tc.fetchMigs,
				fetchAllInstances: tc.fetchAllInstances,
			}
			migLister := NewMigLister(tc.cache)
			provider := NewCachingMigInfoProvider(tc.cache, migLister, client, tc.projectId, 1, 0*time.Second, tc.bulkGceMigInstancesListingEnabled, false)
			err := provider.RegenerateMigInstancesCache(context.Background())

			assert.Equal(t, tc.expectedErr, err)
			if tc.expectedErr == nil {
				assert.Equal(t, tc.expectedMigInstances, tc.cache.instances)
				assert.Equal(t, tc.expectedInstancesToMig, tc.cache.instancesToMig)
			}
		})
	}
}

func toInstancesRefs(t *testing.T, instances []GceInstance) []GceRef {
	var refs []GceRef
	for _, instance := range instances {
		instanceRef, err := GceRefFromProviderId(instance.Id)
		assert.Nil(t, err)
		refs = append(refs, instanceRef)
	}
	return refs
}

func TestGetMigTargetSize(t *testing.T) {
	targetSize := int64(42)
	instanceGroupManager := &gce.InstanceGroupManager{
		Zone:       mig.GceRef().Zone,
		Name:       mig.GceRef().Name,
		TargetSize: targetSize,
		SelfLink:   fmt.Sprintf("projects/%s/zones/%s/instanceGroups/%s", mig.GceRef().Project, mig.GceRef().Zone, mig.GceRef().Name),
	}
	instanceGroupManager1 := &gce.InstanceGroupManager{
		Zone:       mig1.GceRef().Zone,
		Name:       mig1.GceRef().Name,
		TargetSize: targetSize,
		SelfLink:   fmt.Sprintf("projects/%s/zones/%s/instanceGroups/%s", mig1.GceRef().Project, mig1.GceRef().Zone, mig1.GceRef().Name),
	}
	targetSuspendedSize := int64(3)
	instanceGroupManagerWithSuspendedNodes := &gce.InstanceGroupManager{
		Zone:                mig.GceRef().Zone,
		Name:                mig.GceRef().Name,
		TargetSize:          targetSize,
		TargetSuspendedSize: targetSuspendedSize,
		SelfLink:            fmt.Sprintf("projects/%s/zones/%s/instanceGroups/%s", mig.GceRef().Project, mig.GceRef().Zone, mig.GceRef().Name),
	}

	testCases := []struct {
		name               string
		cache              *GceCache
		migQuery           *gceMig
		fetchMigs          func(string) ([]*gce.InstanceGroupManager, error)
		fetchMig           func(GceRef) (*gce.InstanceGroupManager, error)
		expectedTargetSize int64
		expectedErr        error
	}{
		{
			name: "target size in cache",
			cache: NewGceCache().
				WithMigs(map[GceRef]Mig{mig.GceRef(): mig}).
				WithMigTargetSize(map[GceRef]int64{mig.GceRef(): targetSize}),
			expectedTargetSize: targetSize,
			migQuery:           mig,
		},
		{
			name:               "target size from cache fill",
			cache:              emptyCache(),
			fetchMigs:          fetchMigsConst([]*gce.InstanceGroupManager{instanceGroupManager}),
			expectedTargetSize: targetSize,
			migQuery:           mig,
		},
		{
			name:               "target size from cache fill with suspended nodes",
			cache:              emptyCache(),
			fetchMigs:          fetchMigsConst([]*gce.InstanceGroupManager{instanceGroupManagerWithSuspendedNodes}),
			expectedTargetSize: targetSize + targetSuspendedSize,
			migQuery:           mig,
		},
		{
			name:               "target size from cache fill, multiple MIG projects",
			cache:              emptyCache(),
			fetchMigs:          fetchMigsConst([]*gce.InstanceGroupManager{instanceGroupManager, instanceGroupManager1}),
			expectedTargetSize: targetSize,
			migQuery:           mig1,
		},
		{
			name:               "cache fill without mig, fallback success",
			cache:              emptyCache(),
			fetchMigs:          fetchMigsConst([]*gce.InstanceGroupManager{}),
			fetchMig:           fetchMigConst(&gce.InstanceGroupManager{TargetSize: targetSize}),
			expectedTargetSize: targetSize,
			migQuery:           mig,
		},
		{
			name:               "cache fill failure, fallback success",
			cache:              emptyCache(),
			fetchMigs:          fetchMigsFail,
			fetchMig:           fetchMigConst(&gce.InstanceGroupManager{TargetSize: targetSize}),
			expectedTargetSize: targetSize,
			migQuery:           mig,
		},
		{
			name:        "cache fill without mig, fallback failure",
			cache:       emptyCache(),
			fetchMigs:   fetchMigsConst([]*gce.InstanceGroupManager{}),
			fetchMig:    fetchMigFail,
			expectedErr: errFetchMig,
			migQuery:    mig,
		},
		{
			name:        "cache fill failure, fallback failure",
			cache:       emptyCache(),
			fetchMigs:   fetchMigsFail,
			fetchMig:    fetchMigFail,
			expectedErr: errFetchMig,
			migQuery:    mig,
		},
		{
			name:        "cache fill rate limited, fallback skipped",
			cache:       emptyCache(),
			fetchMigs:   fetchMigsRateLimited,
			fetchMig:    fetchMigUnexpected(t),
			expectedErr: errRateLimited,
			migQuery:    mig,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			client := &mockAutoscalingGceClient{
				fetchMigs: tc.fetchMigs,
				fetchMig:  tc.fetchMig,
			}
			migLister := NewMigLister(tc.cache)
			provider := NewCachingMigInfoProvider(tc.cache, migLister, client, mig.GceRef().Project, 1, 0*time.Second, false, true)

			targetSize, err := provider.GetMigTargetSize(context.Background(), tc.migQuery.GceRef())
			cachedTargetSize, found := tc.cache.GetMigTargetSize(context.Background(), tc.migQuery.GceRef())

			assert.Equal(t, tc.expectedErr, err)
			assert.Equal(t, tc.expectedErr == nil, found)
			if tc.expectedErr == nil {
				assert.Equal(t, tc.expectedTargetSize, targetSize)
				assert.Equal(t, tc.expectedTargetSize, cachedTargetSize)
			}
		})
	}
}

func TestGetMigTargetSize_Optimization(t *testing.T) {
	targetSize := int64(42)
	igm := &gce.InstanceGroupManager{
		TargetSize: targetSize,
		SelfLink:   fmt.Sprintf("projects/%s/zones/%s/instanceGroups/%s", mig.GceRef().Project, mig.GceRef().Zone, mig.GceRef().Name),
	}

	testCases := []struct {
		name                   string
		cache                  *GceCache
		shouldCallFetchAllMigs bool
	}{
		{
			name:                   "cold cache",
			cache:                  emptyCache(),
			shouldCallFetchAllMigs: true,
		},
		{
			name: "warm cache & cache hit",
			cache: NewGceCache().
				WithMigs(map[GceRef]Mig{mig.GceRef(): mig}).
				WithMigTargetSize(map[GceRef]int64{mig.GceRef(): targetSize}),
			shouldCallFetchAllMigs: false,
		},
		{
			name: "warm cache & cache miss",
			cache: NewGceCache().
				WithMigs(map[GceRef]Mig{mig.GceRef(): mig, mig1.GceRef(): mig1}).
				WithMigTargetSize(map[GceRef]int64{mig1.GceRef(): targetSize}).
				WithMigInfoCacheWarm(),
			shouldCallFetchAllMigs: false,
		},
		{
			name: "cold cache with target sizes set without listing & cache miss",
			cache: NewGceCache().
				WithMigs(map[GceRef]Mig{mig.GceRef(): mig, mig1.GceRef(): mig1}).
				WithMigTargetSize(map[GceRef]int64{mig1.GceRef(): targetSize}),
			shouldCallFetchAllMigs: true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			var fetchAllMigsCalled atomic.Bool
			client := &mockAutoscalingGceClient{
				fetchMigs: func(zone string) ([]*gce.InstanceGroupManager, error) {
					fetchAllMigsCalled.Store(true)
					return []*gce.InstanceGroupManager{igm}, nil
				},
				fetchMig: fetchMigConst(igm),
			}
			migLister := NewMigLister(tc.cache)
			provider := NewCachingMigInfoProvider(tc.cache, migLister, client, mig.GceRef().Project, 1, 0*time.Second, false, true)

			size, err := provider.GetMigTargetSize(context.Background(), mig.GceRef())
			assert.NoError(t, err)
			assert.Equal(t, targetSize, size)
			assert.Equal(t, tc.shouldCallFetchAllMigs, fetchAllMigsCalled.Load(), "FetchAllMigs call status mismatch")
		})
	}
}

// migInfoGetter is a MigInfoProvider method which lists all MIGs to populate the MIG info cache when
// it's cold, along with the invalidation of the whole cache it reads from.
type migInfoGetter struct {
	name          string
	get           func(ctx context.Context, provider MigInfoProvider, migRef GceRef) error
	invalidateAll func(cache *GceCache)
}

func migInfoGetters() []migInfoGetter {
	return []migInfoGetter{
		{
			name: "GetMigTargetSize",
			get: func(ctx context.Context, provider MigInfoProvider, migRef GceRef) error {
				_, err := provider.GetMigTargetSize(ctx, migRef)
				return err
			},
			invalidateAll: func(cache *GceCache) { cache.InvalidateAllMigTargetSizes(context.Background()) },
		},
		{
			name: "GetMigBasename",
			get: func(ctx context.Context, provider MigInfoProvider, migRef GceRef) error {
				_, err := provider.GetMigBasename(ctx, migRef)
				return err
			},
			invalidateAll: func(cache *GceCache) { cache.InvalidateAllMigBasenames() },
		},
		{
			name: "GetMigInstanceTemplateName",
			get: func(ctx context.Context, provider MigInfoProvider, migRef GceRef) error {
				_, err := provider.GetMigInstanceTemplateName(ctx, migRef)
				return err
			},
			invalidateAll: func(cache *GceCache) { cache.InvalidateAllMigInstanceTemplateNames(context.Background()) },
		},
		{
			name: "GetMigIsStable",
			get: func(ctx context.Context, provider MigInfoProvider, migRef GceRef) error {
				_, err := provider.GetMigIsStable(ctx, migRef)
				return err
			},
			invalidateAll: func(cache *GceCache) { cache.InvalidateAllMigIsStable(context.Background()) },
		},
		{
			name: "GetListManagedInstancesResults",
			get: func(ctx context.Context, provider MigInfoProvider, migRef GceRef) error {
				_, err := provider.GetListManagedInstancesResults(ctx, migRef)
				return err
			},
			invalidateAll: func(cache *GceCache) { cache.InvalidateAllListManagedInstancesResults() },
		},
	}
}

func TestMigInfoGetters_ListAllMigsOnlyWhenCacheIsCold(t *testing.T) {
	igm := &gce.InstanceGroupManager{
		Zone:                        mig.GceRef().Zone,
		Name:                        mig.GceRef().Name,
		TargetSize:                  3,
		BaseInstanceName:            "base-instance-name",
		InstanceTemplate:            "https://www.googleapis.com/compute/v1/projects/project/global/instanceTemplates/template-name",
		ListManagedInstancesResults: "PAGELESS",
		Status:                      &gce.InstanceGroupManagerStatus{IsStable: true},
	}

	for _, getter := range migInfoGetters() {
		t.Run(getter.name, func(t *testing.T) {
			ctx := context.Background()
			// All MIGs are in the same zone, so only one zone is listed.
			migs := map[GceRef]Mig{mig.GceRef(): mig}
			var deletedMigRefs []GceRef
			for i := range 3 {
				deletedMigRef := GceRef{Project: mig.GceRef().Project, Zone: mig.GceRef().Zone, Name: fmt.Sprintf("deleted-mig-%d", i)}
				migs[deletedMigRef] = &gceMig{gceRef: deletedMigRef}
				deletedMigRefs = append(deletedMigRefs, deletedMigRef)
			}
			var fetchMigsCalls, fetchMigCalls atomic.Int32
			client := &mockAutoscalingGceClient{
				fetchMigs: func(string) ([]*gce.InstanceGroupManager, error) {
					fetchMigsCalls.Add(1)
					return []*gce.InstanceGroupManager{igm}, nil
				},
				fetchMig: func(GceRef) (*gce.InstanceGroupManager, error) {
					fetchMigCalls.Add(1)
					return nil, errFetchMig
				},
			}
			cache := NewGceCache().WithMigs(migs)
			provider := NewCachingMigInfoProvider(cache, NewMigLister(cache), client, mig.GceRef().Project, 1, 0*time.Second, false, false)

			// Cold cache: all MIGs are listed to populate it.
			assert.NoError(t, getter.get(ctx, provider, mig.GceRef()))
			assert.Equal(t, int32(1), fetchMigsCalls.Load())
			assert.Equal(t, int32(0), fetchMigCalls.Load())

			// Warm cache, MIGs missing from the listing: each of them is fetched on its own,
			// without listing all MIGs again.
			for _, deletedMigRef := range deletedMigRefs {
				assert.ErrorIs(t, getter.get(ctx, provider, deletedMigRef), errFetchMig)
			}
			assert.Equal(t, int32(1), fetchMigsCalls.Load())
			assert.Equal(t, int32(len(deletedMigRefs)), fetchMigCalls.Load())

			// Warm cache, cache hit: no API calls.
			assert.NoError(t, getter.get(ctx, provider, mig.GceRef()))
			assert.Equal(t, int32(1), fetchMigsCalls.Load())
			assert.Equal(t, int32(len(deletedMigRefs)), fetchMigCalls.Load())

			// Invalidated cache: all MIGs are listed again.
			getter.invalidateAll(cache)
			assert.NoError(t, getter.get(ctx, provider, mig.GceRef()))
			assert.Equal(t, int32(2), fetchMigsCalls.Load())
			assert.Equal(t, int32(len(deletedMigRefs)), fetchMigCalls.Load())
		})
	}
}

func TestMigInfoGetters_FailedListingIsNotRetriedUntilCacheIsInvalidated(t *testing.T) {
	// Both MIGs are in the same zone, so only one zone is listed.
	otherMigRef := GceRef{Project: mig.GceRef().Project, Zone: mig.GceRef().Zone, Name: "other-mig"}
	igm := &gce.InstanceGroupManager{
		TargetSize:                  3,
		BaseInstanceName:            "base-instance-name",
		InstanceTemplate:            "https://www.googleapis.com/compute/v1/projects/project/global/instanceTemplates/template-name",
		ListManagedInstancesResults: "PAGELESS",
		Status:                      &gce.InstanceGroupManagerStatus{IsStable: true},
	}

	for _, getter := range migInfoGetters() {
		t.Run(getter.name, func(t *testing.T) {
			ctx := context.Background()
			var fetchMigsCalls, fetchMigCalls atomic.Int32
			client := &mockAutoscalingGceClient{
				fetchMigs: func(string) ([]*gce.InstanceGroupManager, error) {
					fetchMigsCalls.Add(1)
					return nil, errFetchMigs
				},
				fetchMig: func(GceRef) (*gce.InstanceGroupManager, error) {
					fetchMigCalls.Add(1)
					return igm, nil
				},
			}
			cache := NewGceCache().WithMigs(map[GceRef]Mig{mig.GceRef(): mig, otherMigRef: &gceMig{gceRef: otherMigRef}})
			provider := NewCachingMigInfoProvider(cache, NewMigLister(cache), client, mig.GceRef().Project, 1, 0*time.Second, false, false)

			// Listing all MIGs fails, so the MIG is fetched on its own.
			assert.NoError(t, getter.get(ctx, provider, mig.GceRef()))
			assert.Equal(t, int32(1), fetchMigsCalls.Load())
			assert.Equal(t, int32(1), fetchMigCalls.Load())

			// The failed listing isn't retried for other MIGs missing from the cache.
			assert.NoError(t, getter.get(ctx, provider, otherMigRef))
			assert.Equal(t, int32(1), fetchMigsCalls.Load())
			assert.Equal(t, int32(2), fetchMigCalls.Load())

			// Listing all MIGs is retried once the cache is invalidated.
			cache.InvalidateMigListingErrors()
			getter.invalidateAll(cache)
			assert.NoError(t, getter.get(ctx, provider, otherMigRef))
			assert.Equal(t, int32(2), fetchMigsCalls.Load())
			assert.Equal(t, int32(3), fetchMigCalls.Load())
		})
	}
}

func TestRefreshMigInfo(t *testing.T) {
	targetSize := int64(42)
	instanceGroupManager := &gce.InstanceGroupManager{
		Zone:       mig.GceRef().Zone,
		Name:       mig.GceRef().Name,
		TargetSize: targetSize,
		SelfLink:   fmt.Sprintf("projects/%s/zones/%s/instanceGroups/%s", mig.GceRef().Project, mig.GceRef().Zone, mig.GceRef().Name),
	}

	testCases := []struct {
		name               string
		cache              *GceCache
		migQuery           *gceMig
		fetchMig           func(GceRef) (*gce.InstanceGroupManager, error)
		expectedTargetSize int64
		expectedErr        error
	}{
		{
			name:               "refresh cache success",
			cache:              emptyCache(),
			fetchMig:           fetchMigConst(instanceGroupManager),
			expectedTargetSize: targetSize,
			migQuery:           mig,
		},
		{
			name:        "refresh cache failure",
			cache:       emptyCache(),
			fetchMig:    fetchMigFail,
			expectedErr: errFetchMig,
			migQuery:    mig,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			client := &mockAutoscalingGceClient{
				fetchMig: tc.fetchMig,
			}
			migLister := NewMigLister(tc.cache)
			provider := NewCachingMigInfoProvider(tc.cache, migLister, client, mig.GceRef().Project, 1, 0*time.Second, false, true)

			err := provider.RefreshMigInfo(context.Background(), tc.migQuery.GceRef())
			assert.Equal(t, tc.expectedErr, err)

			cachedTargetSize, found := tc.cache.GetMigTargetSize(context.Background(), tc.migQuery.GceRef())
			assert.Equal(t, tc.expectedErr == nil, found)
			if tc.expectedErr == nil {
				assert.Equal(t, tc.expectedTargetSize, cachedTargetSize)
			}
		})
	}
}

func TestGetMigBasename(t *testing.T) {
	basename := "base-instance-name"
	instanceGroupManager := &gce.InstanceGroupManager{
		Zone:             mig.GceRef().Zone,
		Name:             mig.GceRef().Name,
		BaseInstanceName: basename,
	}

	testCases := []struct {
		name             string
		cache            *GceCache
		fetchMigs        func(string) ([]*gce.InstanceGroupManager, error)
		fetchMig         func(GceRef) (*gce.InstanceGroupManager, error)
		expectedBasename string
		expectedErr      error
	}{
		{
			name: "basename in cache",
			cache: NewGceCache().
				WithMigs(map[GceRef]Mig{mig.GceRef(): mig}).
				WithMigBaseName(map[GceRef]string{mig.GceRef(): basename}),
			expectedBasename: basename,
		},
		{
			name:             "basename from cache fill",
			cache:            emptyCache(),
			fetchMigs:        fetchMigsConst([]*gce.InstanceGroupManager{instanceGroupManager}),
			expectedBasename: basename,
		},
		{
			name:      "cache fill without mig, fallback success",
			cache:     emptyCache(),
			fetchMigs: fetchMigsConst([]*gce.InstanceGroupManager{}),
			fetchMig: fetchMigConst(&gce.InstanceGroupManager{
				BaseInstanceName: basename}),
			expectedBasename: basename,
		},
		{
			name:      "cache fill failure, fallback success",
			cache:     emptyCache(),
			fetchMigs: fetchMigsFail,
			fetchMig: fetchMigConst(&gce.InstanceGroupManager{
				BaseInstanceName: basename}),
			expectedBasename: basename,
		},
		{
			name:        "cache fill without mig, fallback failure",
			cache:       emptyCache(),
			fetchMigs:   fetchMigsConst([]*gce.InstanceGroupManager{}),
			fetchMig:    fetchMigFail,
			expectedErr: errFetchMig,
		},
		{
			name:        "cache fill failure, fallback failure",
			cache:       emptyCache(),
			fetchMigs:   fetchMigsFail,
			fetchMig:    fetchMigFail,
			expectedErr: errFetchMig,
		},
		{
			name:        "cache fill rate limited, fallback skipped",
			cache:       emptyCache(),
			fetchMigs:   fetchMigsRateLimited,
			fetchMig:    fetchMigUnexpected(t),
			expectedErr: errRateLimited,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			client := &mockAutoscalingGceClient{
				fetchMigs: tc.fetchMigs,
				fetchMig:  tc.fetchMig,
			}
			migLister := NewMigLister(tc.cache)
			provider := NewCachingMigInfoProvider(tc.cache, migLister, client, mig.GceRef().Project, 1, 0*time.Second, false, false)

			basename, err := provider.GetMigBasename(context.Background(), mig.GceRef())
			cachedBasename, found := tc.cache.GetMigBasename(mig.GceRef())

			assert.Equal(t, tc.expectedErr, err)
			assert.Equal(t, tc.expectedErr == nil, found)
			if tc.expectedErr == nil {
				assert.Equal(t, tc.expectedBasename, basename)
				assert.Equal(t, tc.expectedBasename, cachedBasename)
			}
		})
	}
}

func TestGetListManagedInstancesResults(t *testing.T) {
	results := "PAGELESS"
	instanceGroupManager := &gce.InstanceGroupManager{
		Zone:                        mig.GceRef().Zone,
		Name:                        mig.GceRef().Name,
		ListManagedInstancesResults: results,
	}
	testCases := []struct {
		name            string
		cache           *GceCache
		fetchMigs       func(string) ([]*gce.InstanceGroupManager, error)
		fetchMig        func(GceRef) (*gce.InstanceGroupManager, error)
		expectedResults string
		expectedErr     error
	}{
		{
			name: "results in cache",
			cache: NewGceCache().
				WithMigs(map[GceRef]Mig{mig.GceRef(): mig}).
				WithListManagedInstancesResults(map[GceRef]string{mig.GceRef(): results}),
			expectedResults: results,
		},
		{
			name:            "results from cache fill",
			cache:           emptyCache(),
			fetchMigs:       fetchMigsConst([]*gce.InstanceGroupManager{instanceGroupManager}),
			expectedResults: results,
		},
		{
			name:            "cache fill without mig, fallback success",
			cache:           emptyCache(),
			fetchMigs:       fetchMigsConst([]*gce.InstanceGroupManager{}),
			fetchMig:        fetchMigConst(instanceGroupManager),
			expectedResults: results,
		},
		{
			name:            "cache fill failure, fallback success",
			cache:           emptyCache(),
			fetchMigs:       fetchMigsFail,
			fetchMig:        fetchMigConst(instanceGroupManager),
			expectedResults: results,
		},
		{
			name:        "cache fill without mig, fallback failure",
			cache:       emptyCache(),
			fetchMigs:   fetchMigsConst([]*gce.InstanceGroupManager{}),
			fetchMig:    fetchMigFail,
			expectedErr: errFetchMig,
		},
		{
			name:        "cache fill failure, fallback failure",
			cache:       emptyCache(),
			fetchMigs:   fetchMigsFail,
			fetchMig:    fetchMigFail,
			expectedErr: errFetchMig,
		},
		{
			name:        "cache fill rate limited, fallback skipped",
			cache:       emptyCache(),
			fetchMigs:   fetchMigsRateLimited,
			fetchMig:    fetchMigUnexpected(t),
			expectedErr: errRateLimited,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			client := &mockAutoscalingGceClient{
				fetchMigs: tc.fetchMigs,
				fetchMig:  tc.fetchMig,
			}
			migLister := NewMigLister(tc.cache)
			provider := NewCachingMigInfoProvider(tc.cache, migLister, client, mig.GceRef().Project, 1, 0*time.Second, false, false)

			results, err := provider.GetListManagedInstancesResults(context.Background(), mig.GceRef())
			cachedResults, found := tc.cache.GetListManagedInstancesResults(mig.GceRef())

			assert.Equal(t, tc.expectedErr, err)
			assert.Equal(t, tc.expectedErr == nil, found)
			if tc.expectedErr == nil {
				assert.Equal(t, tc.expectedResults, results)
				assert.Equal(t, tc.expectedResults, cachedResults)
			}
		})
	}
}

func TestGetMigInstanceTemplateName(t *testing.T) {
	templateName := "template-name"
	instanceGroupManager := &gce.InstanceGroupManager{
		Zone:             mig.GceRef().Zone,
		Name:             mig.GceRef().Name,
		InstanceTemplate: "https://www.googleapis.com/compute/v1/projects/test-project/global/instanceTemplates/template-name",
	}

	instanceGroupManagerRegional := &gce.InstanceGroupManager{
		Zone:             mig.GceRef().Zone,
		Name:             mig.GceRef().Name,
		InstanceTemplate: "https://www.googleapis.com/compute/v1/projects/test-project/regions/us-central1/instanceTemplates/template-name",
	}

	testCases := []struct {
		name                 string
		cache                *GceCache
		fetchMigs            func(string) ([]*gce.InstanceGroupManager, error)
		fetchMig             func(GceRef) (*gce.InstanceGroupManager, error)
		expectedTemplateName string
		expectedRegion       bool
		expectedErr          error
	}{
		{
			name: "template name in cache",
			cache: NewGceCache().
				WithMigs(map[GceRef]Mig{mig.GceRef(): mig}).
				WithInstanceTemplateNames(map[GceRef]InstanceTemplateName{mig.GceRef(): {templateName, false}}),
			expectedTemplateName: templateName,
		},
		{
			name:                 "template name from cache fill",
			cache:                emptyCache(),
			fetchMigs:            fetchMigsConst([]*gce.InstanceGroupManager{instanceGroupManager}),
			expectedTemplateName: templateName,
		},
		{
			name:                 "target size from cache fill, regional",
			cache:                emptyCache(),
			fetchMigs:            fetchMigsConst([]*gce.InstanceGroupManager{instanceGroupManagerRegional}),
			expectedTemplateName: templateName,
		},
		{
			name:                 "cache fill without mig, fallback success",
			cache:                emptyCache(),
			fetchMigs:            fetchMigsConst([]*gce.InstanceGroupManager{}),
			fetchMig:             fetchMigConst(instanceGroupManager),
			expectedTemplateName: templateName,
		},
		{
			name:                 "cache fill failure, fallback success",
			cache:                emptyCache(),
			fetchMigs:            fetchMigsFail,
			fetchMig:             fetchMigConst(instanceGroupManager),
			expectedTemplateName: templateName,
		},
		{
			name:        "cache fill without mig, fallback failure",
			cache:       emptyCache(),
			fetchMigs:   fetchMigsConst([]*gce.InstanceGroupManager{}),
			fetchMig:    fetchMigFail,
			expectedErr: errFetchMig,
		},
		{
			name:        "cache fill failure, fallback failure",
			cache:       emptyCache(),
			fetchMigs:   fetchMigsFail,
			fetchMig:    fetchMigFail,
			expectedErr: errFetchMig,
		},
		{
			name:        "cache fill rate limited, fallback skipped",
			cache:       emptyCache(),
			fetchMigs:   fetchMigsRateLimited,
			fetchMig:    fetchMigUnexpected(t),
			expectedErr: errRateLimited,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			client := &mockAutoscalingGceClient{
				fetchMigs: tc.fetchMigs,
				fetchMig:  tc.fetchMig,
			}
			migLister := NewMigLister(tc.cache)
			provider := NewCachingMigInfoProvider(tc.cache, migLister, client, mig.GceRef().Project, 1, 0*time.Second, false, false)

			instanceTemplateName, err := provider.GetMigInstanceTemplateName(context.Background(), mig.GceRef())
			cachedInstanceTemplateName, found := tc.cache.GetMigInstanceTemplateName(context.Background(), mig.GceRef())

			assert.Equal(t, tc.expectedErr, err)
			assert.Equal(t, tc.expectedErr == nil, found)
			if tc.expectedErr == nil {
				assert.Equal(t, tc.expectedTemplateName, instanceTemplateName.Name)
				assert.Equal(t, tc.expectedTemplateName, cachedInstanceTemplateName.Name)
			}
		})
	}
}

func TestGetMigInstanceTemplate(t *testing.T) {
	templateName := "template-name"
	template := &gce.InstanceTemplate{
		Name:        templateName,
		Description: "instance template",
	}
	oldTemplate := &gce.InstanceTemplate{
		Name:        "old-template-name",
		Description: "old instance template",
	}

	testCases := []struct {
		name                   string
		cache                  *GceCache
		fetchMigs              func(string) ([]*gce.InstanceGroupManager, error)
		fetchMig               func(GceRef) (*gce.InstanceGroupManager, error)
		fetchMigTemplate       func(GceRef, string, bool) (*gce.InstanceTemplate, error)
		expectedTemplate       *gce.InstanceTemplate
		expectedCachedTemplate *gce.InstanceTemplate
		expectedErr            error
	}{
		{
			name: "template in cache",
			cache: NewGceCache().
				WithMigs(map[GceRef]Mig{mig.GceRef(): mig}).
				WithInstanceTemplateNames(map[GceRef]InstanceTemplateName{mig.GceRef(): {templateName, false}}).
				WithInstanceTemplates(map[GceRef]*gce.InstanceTemplate{mig.GceRef(): template}),
			expectedTemplate:       template,
			expectedCachedTemplate: template,
		},
		{
			name: "cache without template, fetch success",
			cache: NewGceCache().
				WithMigs(map[GceRef]Mig{mig.GceRef(): mig}).
				WithInstanceTemplateNames(map[GceRef]InstanceTemplateName{mig.GceRef(): {templateName, false}}),
			fetchMigTemplate:       fetchMigTemplateConst(template),
			expectedTemplate:       template,
			expectedCachedTemplate: template,
		},
		{
			name: "cache with old template, fetch success",
			cache: NewGceCache().
				WithMigs(map[GceRef]Mig{mig.GceRef(): mig}).
				WithInstanceTemplateNames(map[GceRef]InstanceTemplateName{mig.GceRef(): {templateName, false}}).
				WithInstanceTemplates(map[GceRef]*gce.InstanceTemplate{mig.GceRef(): oldTemplate}),
			fetchMigTemplate:       fetchMigTemplateConst(template),
			expectedTemplate:       template,
			expectedCachedTemplate: template,
		},
		{
			name: "cache without template, fetch failure",
			cache: NewGceCache().
				WithMigs(map[GceRef]Mig{mig.GceRef(): mig}).
				WithInstanceTemplateNames(map[GceRef]InstanceTemplateName{mig.GceRef(): {templateName, false}}),
			fetchMigTemplate: fetchMigTemplateFail,
			expectedErr:      errFetchMigTemplate,
		},
		{
			name: "cache with old template, fetch failure",
			cache: NewGceCache().
				WithMigs(map[GceRef]Mig{mig.GceRef(): mig}).
				WithInstanceTemplateNames(map[GceRef]InstanceTemplateName{mig.GceRef(): {templateName, false}}).
				WithInstanceTemplates(map[GceRef]*gce.InstanceTemplate{mig.GceRef(): oldTemplate}),
			fetchMigTemplate:       fetchMigTemplateFail,
			expectedCachedTemplate: oldTemplate,
			expectedErr:            errFetchMigTemplate,
		},
		{
			name:        "template name fetch failure",
			cache:       emptyCache(),
			fetchMigs:   fetchMigsFail,
			fetchMig:    fetchMigFail,
			expectedErr: errFetchMig,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			client := &mockAutoscalingGceClient{
				fetchMigs:        tc.fetchMigs,
				fetchMig:         tc.fetchMig,
				fetchMigTemplate: tc.fetchMigTemplate,
			}
			migLister := NewMigLister(tc.cache)
			provider := NewCachingMigInfoProvider(tc.cache, migLister, client, mig.GceRef().Project, 1, 0*time.Second, false, false)

			template, err := provider.GetMigInstanceTemplate(context.Background(), mig.GceRef())
			cachedTemplate, found := tc.cache.GetMigInstanceTemplate(context.Background(), mig.GceRef())

			assert.Equal(t, tc.expectedErr, err)
			if tc.expectedErr == nil {
				assert.Equal(t, tc.expectedTemplate, template)
			}

			assert.Equal(t, tc.expectedCachedTemplate != nil, found)
			if tc.expectedCachedTemplate != nil {
				assert.Equal(t, tc.expectedCachedTemplate, cachedTemplate)
			}
		})
	}
}

func TestCreateInstancesState(t *testing.T) {
	testCases := []struct {
		name          string
		targetSize    int64
		actionSummary *gce.InstanceGroupManagerActionsSummary
		want          map[cloudprovider.InstanceState]int64
	}{
		{
			name:          "actionSummary is nil",
			targetSize:    10,
			actionSummary: nil,
			want:          nil,
		},
		{
			name:          "actionSummary is empty",
			targetSize:    10,
			actionSummary: &gce.InstanceGroupManagerActionsSummary{},
			want: map[cloudprovider.InstanceState]int64{
				cloudprovider.InstanceCreating: 0,
				cloudprovider.InstanceDeleting: 0,
				cloudprovider.InstanceRunning:  10,
			},
		},
		{
			name:       "actionSummary with data",
			targetSize: 30,
			actionSummary: &gce.InstanceGroupManagerActionsSummary{
				Abandoning:             2,
				Creating:               3,
				CreatingWithoutRetries: 5,
				Deleting:               7,
				Recreating:             11,
			},
			want: map[cloudprovider.InstanceState]int64{
				cloudprovider.InstanceCreating: 19,
				cloudprovider.InstanceDeleting: 9,
				cloudprovider.InstanceRunning:  11,
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			stateCount := createInstancesStateCount(tc.targetSize, tc.actionSummary)
			assert.Equal(t, tc.want, stateCount)
		})
	}
}

func TestGetMigInstanceKubeEnv(t *testing.T) {
	templateName := "template-name"
	kubeEnvValue := "VAR1: VALUE1\nVAR2: VALUE2"
	kubeEnv, err := ParseKubeEnv(templateName, kubeEnvValue)
	assert.NoError(t, err)
	template := &gce.InstanceTemplate{
		Name:        templateName,
		Description: "instance template",
		Properties: &gce.InstanceProperties{
			Metadata: &gce.Metadata{
				Items: []*gce.MetadataItems{
					{Key: "kube-env", Value: &kubeEnvValue},
				},
			},
		},
	}

	oldTemplateName := "old-template-name"
	oldKubeEnvValue := "VAR3: VALUE3\nVAR4: VALUE4"
	oldKubeEnv, err := ParseKubeEnv(oldTemplateName, oldKubeEnvValue)
	assert.NoError(t, err)
	oldTemplate := &gce.InstanceTemplate{
		Name:        oldTemplateName,
		Description: "old instance template",
		Properties: &gce.InstanceProperties{
			Metadata: &gce.Metadata{
				Items: []*gce.MetadataItems{
					{Key: "kube-env", Value: &oldKubeEnvValue},
				},
			},
		},
	}

	testCases := []struct {
		name                  string
		cache                 *GceCache
		fetchMigs             func(string) ([]*gce.InstanceGroupManager, error)
		fetchMig              func(GceRef) (*gce.InstanceGroupManager, error)
		fetchMigTemplate      func(GceRef, string, bool) (*gce.InstanceTemplate, error)
		expectedKubeEnv       KubeEnv
		expectedCachedKubeEnv KubeEnv
		expectedErr           error
	}{
		{
			name: "kube-env in cache",
			cache: NewGceCache().
				WithMigs(map[GceRef]Mig{mig.GceRef(): mig}).
				WithInstanceTemplateNames(map[GceRef]InstanceTemplateName{mig.GceRef(): {templateName, false}}).
				WithKubeEnvs(map[GceRef]KubeEnv{mig.GceRef(): kubeEnv}),
			expectedKubeEnv:       kubeEnv,
			expectedCachedKubeEnv: kubeEnv,
		},
		{
			name: "cache without kube-env, template in cache",
			cache: NewGceCache().
				WithMigs(map[GceRef]Mig{mig.GceRef(): mig}).
				WithInstanceTemplateNames(map[GceRef]InstanceTemplateName{mig.GceRef(): {templateName, false}}).
				WithInstanceTemplates(map[GceRef]*gce.InstanceTemplate{mig.GceRef(): template}),
			expectedKubeEnv:       kubeEnv,
			expectedCachedKubeEnv: kubeEnv,
		},
		{
			name: "cache without kube-env, fetch success",
			cache: NewGceCache().
				WithMigs(map[GceRef]Mig{mig.GceRef(): mig}).
				WithInstanceTemplateNames(map[GceRef]InstanceTemplateName{mig.GceRef(): {templateName, false}}),
			fetchMigTemplate:      fetchMigTemplateConst(template),
			expectedKubeEnv:       kubeEnv,
			expectedCachedKubeEnv: kubeEnv,
		},
		{
			name: "cache with old kube-env, new template cached",
			cache: NewGceCache().
				WithMigs(map[GceRef]Mig{mig.GceRef(): mig}).
				WithInstanceTemplateNames(map[GceRef]InstanceTemplateName{mig.GceRef(): {templateName, false}}).
				WithInstanceTemplates(map[GceRef]*gce.InstanceTemplate{mig.GceRef(): template}).
				WithKubeEnvs(map[GceRef]KubeEnv{mig.GceRef(): oldKubeEnv}),
			expectedKubeEnv:       kubeEnv,
			expectedCachedKubeEnv: kubeEnv,
		},
		{
			name: "cache with old kube-env, fetch success",
			cache: NewGceCache().
				WithMigs(map[GceRef]Mig{mig.GceRef(): mig}).
				WithInstanceTemplateNames(map[GceRef]InstanceTemplateName{mig.GceRef(): {templateName, false}}).
				WithInstanceTemplates(map[GceRef]*gce.InstanceTemplate{mig.GceRef(): oldTemplate}).
				WithKubeEnvs(map[GceRef]KubeEnv{mig.GceRef(): oldKubeEnv}),
			fetchMigTemplate:      fetchMigTemplateConst(template),
			expectedKubeEnv:       kubeEnv,
			expectedCachedKubeEnv: kubeEnv,
		},
		{
			name: "cache without kube-env, fetch failure",
			cache: NewGceCache().
				WithMigs(map[GceRef]Mig{mig.GceRef(): mig}).
				WithInstanceTemplateNames(map[GceRef]InstanceTemplateName{mig.GceRef(): {templateName, false}}),
			fetchMigTemplate: fetchMigTemplateFail,
			expectedErr:      errFetchMigTemplate,
		},
		{
			name: "cache with old kube-env, fetch failure",
			cache: NewGceCache().
				WithMigs(map[GceRef]Mig{mig.GceRef(): mig}).
				WithInstanceTemplateNames(map[GceRef]InstanceTemplateName{mig.GceRef(): {templateName, false}}).
				WithInstanceTemplates(map[GceRef]*gce.InstanceTemplate{mig.GceRef(): oldTemplate}).
				WithKubeEnvs(map[GceRef]KubeEnv{mig.GceRef(): oldKubeEnv}),
			fetchMigTemplate:      fetchMigTemplateFail,
			expectedCachedKubeEnv: oldKubeEnv,
			expectedErr:           errFetchMigTemplate,
		},
		{
			name:        "template name fetch failure",
			cache:       emptyCache(),
			fetchMigs:   fetchMigsFail,
			fetchMig:    fetchMigFail,
			expectedErr: errFetchMig,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			client := &mockAutoscalingGceClient{
				fetchMigs:        tc.fetchMigs,
				fetchMig:         tc.fetchMig,
				fetchMigTemplate: tc.fetchMigTemplate,
			}
			migLister := NewMigLister(tc.cache)
			provider := NewCachingMigInfoProvider(tc.cache, migLister, client, mig.GceRef().Project, 1, 0*time.Second, false, false)

			kubeEnv, err := provider.GetMigKubeEnv(context.Background(), mig.GceRef())
			cachedKubeEnv, found := tc.cache.GetMigKubeEnv(context.Background(), mig.GceRef())

			assert.Equal(t, tc.expectedErr, err)
			if tc.expectedErr == nil {
				assert.Equal(t, tc.expectedKubeEnv, kubeEnv)
			}

			assert.Equal(t, tc.expectedCachedKubeEnv.env != nil, found)
			if tc.expectedCachedKubeEnv.env != nil {
				assert.Equal(t, tc.expectedCachedKubeEnv, cachedKubeEnv)
			}
		})
	}
}

func TestGetMigMachineType(t *testing.T) {
	knownZone := "us-cache1-a"
	unknownZone := "us-nocache42-c"
	testCases := []struct {
		name             string
		machine          string
		zone             string
		fetchMachineType func(string, string) (*gce.MachineType, error)
		cpu              int64
		memory           int64
		expectCpu        int64
		expectMemory     int64
		expectError      bool
	}{
		{
			name:         "custom machine",
			machine:      "custom-8-2",
			zone:         unknownZone,
			expectCpu:    8,
			expectMemory: 2 * units.MiB,
		},
		{
			name:         "machine in cache",
			machine:      "n1-standard-1",
			zone:         knownZone,
			cpu:          1,
			memory:       2,
			expectCpu:    1,
			expectMemory: 2 * units.MiB,
		},
		{
			name:             "machine not in cache",
			machine:          "n1-standard-2",
			zone:             unknownZone,
			fetchMachineType: fetchMachineTypeConst("n1-standard-2", 2, 3840),
			expectCpu:        2,
			expectMemory:     3840 * units.MiB,
		},
		{
			name:             "machine not in cache, request error",
			machine:          "n1-standard-1",
			zone:             unknownZone,
			fetchMachineType: fetchMachineTypeFail,
			expectError:      true,
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			mig := &gceMig{
				gceRef: GceRef{
					Project: "project",
					Zone:    tc.zone,
					Name:    "mig",
				},
			}
			cache := NewGceCache().
				WithInstanceTemplateNames(map[GceRef]InstanceTemplateName{mig.GceRef(): {"template", false}}).
				WithInstanceTemplates(map[GceRef]*gce.InstanceTemplate{
					mig.GceRef(): {
						Name: "template",
						Properties: &gce.InstanceProperties{
							MachineType: tc.machine,
						},
					},
				}).
				WithMachines(map[MachineTypeKey]MachineType{
					{knownZone, tc.machine}: {
						Name:   tc.machine,
						CPU:    tc.cpu,
						Memory: tc.memory * units.MiB,
					},
				})
			client := &mockAutoscalingGceClient{
				fetchMachineType: tc.fetchMachineType,
			}
			migLister := NewMigLister(cache)
			provider := NewCachingMigInfoProvider(cache, migLister, client, mig.GceRef().Project, 1, 0*time.Second, false, false)
			machine, err := provider.GetMigMachineType(context.Background(), mig.GceRef())
			if tc.expectError {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
				assert.Equal(t, tc.expectCpu, machine.CPU)
				assert.Equal(t, tc.expectMemory, machine.Memory)
			}
		})
	}
}

func TestMultipleFillMigInstancesCallsLimited(t *testing.T) {
	mig := &gceMig{
		gceRef: GceRef{
			Project: "project",
			Zone:    "zone",
			Name:    "base-instance-name",
		},
	}
	now := time.Now()
	for name, tc := range map[string]struct {
		refreshRateDuration              time.Duration
		firstCallTime                    time.Time
		secondCallTime                   time.Time
		expectedCallsToFetchMigInstances int
	}{
		"0s refresh rate duration, refetch expected": {
			refreshRateDuration:              0 * time.Second,
			firstCallTime:                    now,
			secondCallTime:                   now,
			expectedCallsToFetchMigInstances: 2,
		},
		"5s refresh rate duration, 0.01s between calls, no refetch expected": {
			refreshRateDuration:              5 * time.Second,
			firstCallTime:                    now,
			secondCallTime:                   now.Add(10 * time.Millisecond),
			expectedCallsToFetchMigInstances: 1,
		},
		"0.01s refresh rate duration, 0.01s between calls, refetch expected": {
			refreshRateDuration:              10 * time.Millisecond,
			firstCallTime:                    now,
			secondCallTime:                   now.Add(11 * time.Millisecond),
			expectedCallsToFetchMigInstances: 2,
		},
	} {
		t.Run(name, func(t *testing.T) {
			cache := NewGceCache().
				WithMigs(map[GceRef]Mig{mig.gceRef: mig}).
				WithMigBaseName(map[GceRef]string{mig.GceRef(): "base-instance-name"})
			callCounter := make(map[GceRef]int)
			client := &mockAutoscalingGceClient{
				fetchMigInstances: fetchMigInstancesWithCounter(nil, callCounter),
			}
			migLister := NewMigLister(cache)
			ft := &fakeTime{}
			provider := &cachingMigInfoProvider{
				cache:                          cache,
				migLister:                      migLister,
				gceClient:                      client,
				projectId:                      projectId,
				concurrentGceRefreshes:         1,
				migInstancesMinRefreshWaitTime: tc.refreshRateDuration,
				timeProvider:                   ft,
			}
			ft.now = tc.firstCallTime
			err := provider.fillMigInstances(context.Background(), mig.GceRef())
			assert.NoError(t, err)
			ft.now = tc.secondCallTime
			err = provider.fillMigInstances(context.Background(), mig.GceRef())
			assert.NoError(t, err)
			assert.Equal(t, tc.expectedCallsToFetchMigInstances, callCounter[mig.GceRef()])
		})
	}
}

func TestListInstancesInAllZonesWithMigs(t *testing.T) {
	testCases := []struct {
		name              string
		migs              map[GceRef]Mig
		fetchAllInstances func(string, string, string) ([]GceInstance, error)
		wantInstances     []GceInstance
		wantErr           bool
	}{
		{
			name:              "instance fetching failed",
			migs:              map[GceRef]Mig{mig1.GceRef(): mig1},
			fetchAllInstances: fetchAllInstancesInZone(map[string][]GceInstance{}),
			wantErr:           true,
		},
		{
			name:              "Successfully list mig instances in a single zone",
			migs:              map[GceRef]Mig{mig1.GceRef(): mig1},
			fetchAllInstances: fetchAllInstancesInZone(map[string][]GceInstance{"myzone1": {instance1, instance2}, "myzone2": {instance3}}),
			wantInstances:     []GceInstance{instance1, instance2},
		},
		{
			name:              "Successfully list mig instances in multiple zones",
			migs:              map[GceRef]Mig{mig1.GceRef(): mig1, mig2.GceRef(): mig2},
			fetchAllInstances: fetchAllInstancesInZone(map[string][]GceInstance{"myzone1": {instance1, instance2}, "myzone2": {instance3}}),
			wantInstances:     []GceInstance{instance1, instance2, instance3},
		},
		{
			name:              "Successfully list mig instances in one zones and got errors in another",
			migs:              map[GceRef]Mig{mig1.GceRef(): mig1, mig2.GceRef(): mig2},
			fetchAllInstances: fetchAllInstancesInZone(map[string][]GceInstance{"myzone1": {instance1, instance2}}),
			wantInstances:     []GceInstance{instance1, instance2},
			wantErr:           true,
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			cache := NewGceCache().WithMigs(tc.migs)
			client := &mockAutoscalingGceClient{
				fetchAllInstances: tc.fetchAllInstances,
			}
			migLister := NewMigLister(cache)
			provider := &cachingMigInfoProvider{
				cache:                  cache,
				migLister:              migLister,
				gceClient:              client,
				concurrentGceRefreshes: 1,
			}
			instances, err := provider.listInstancesInAllZonesWithMigs(context.Background())

			if tc.wantErr {
				assert.NotNil(t, err)
			} else {
				assert.NoError(t, err)
			}
			assert.ElementsMatch(t, tc.wantInstances, instances)
		})
	}
}

func TestGroupInstancesToMigs(t *testing.T) {
	testCases := []struct {
		name      string
		instances []GceInstance
		want      map[GceRef][]GceInstance
	}{
		{
			name: "no instances",
			want: map[GceRef][]GceInstance{},
		},
		{
			name:      "instances from multiple migs including unknown migs",
			instances: []GceInstance{instance1, instance2, instance3, instance4, instance5},
			want: map[GceRef][]GceInstance{
				mig1.GceRef(): {instance1, instance2},
				mig2.GceRef(): {instance3},
				{}:            {instance4, instance5},
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			groupedInstances := groupInstancesToMigs(tc.instances)
			assert.Equal(t, tc.want, groupedInstances)
		})
	}
}

func TestIsMigInstancesConsistent(t *testing.T) {
	testCases := []struct {
		name                   string
		mig                    Mig
		migToInstances         map[GceRef][]GceInstance
		migInstancesStateCache map[GceRef]map[cloudprovider.InstanceState]int64
		want                   bool
	}{
		{
			name:           "instance not found",
			mig:            mig1,
			migToInstances: map[GceRef][]GceInstance{},
			want:           false,
		},
		{
			name:           "instanceState not found",
			mig:            mig1,
			migToInstances: map[GceRef][]GceInstance{mig1.GceRef(): {instance1, instance2}},
			want:           false,
		},
		{
			name:           "inconsistent number of instances",
			mig:            mig1,
			migToInstances: map[GceRef][]GceInstance{mig1.GceRef(): {instance1, instance2}},
			migInstancesStateCache: map[GceRef]map[cloudprovider.InstanceState]int64{
				mig1.GceRef(): {
					cloudprovider.InstanceCreating: 2,
					cloudprovider.InstanceDeleting: 3,
					cloudprovider.InstanceRunning:  4,
				},
			},
			want: false,
		},
		{
			name:           "consistent number of instances",
			mig:            mig1,
			migToInstances: map[GceRef][]GceInstance{mig1.GceRef(): {instance1, instance2}},
			migInstancesStateCache: map[GceRef]map[cloudprovider.InstanceState]int64{
				mig1.GceRef(): {
					cloudprovider.InstanceCreating: 1,
					cloudprovider.InstanceDeleting: 0,
					cloudprovider.InstanceRunning:  1,
				},
			},
			want: true,
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			cache := NewGceCache().WithMigInstancesStateCount(tc.migInstancesStateCache)
			provider := &cachingMigInfoProvider{
				cache: cache,
			}
			got := provider.isMigInstancesConsistent(tc.mig, tc.migToInstances)
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestIsMigInCreatingOrDeletingInstanceState(t *testing.T) {
	testCases := []struct {
		name                   string
		mig                    Mig
		migInstancesStateCache map[GceRef]map[cloudprovider.InstanceState]int64
		want                   bool
	}{
		{
			name: "instanceState not found",
			mig:  mig1,
			want: false,
		},
		{
			name: "in creating state",
			mig:  mig1,
			migInstancesStateCache: map[GceRef]map[cloudprovider.InstanceState]int64{
				mig1.GceRef(): {
					cloudprovider.InstanceCreating: 2,
					cloudprovider.InstanceDeleting: 0,
					cloudprovider.InstanceRunning:  1,
				},
			},
			want: true,
		},
		{
			name: "in deleting state",
			mig:  mig1,
			migInstancesStateCache: map[GceRef]map[cloudprovider.InstanceState]int64{
				mig1.GceRef(): {
					cloudprovider.InstanceCreating: 0,
					cloudprovider.InstanceDeleting: 1,
					cloudprovider.InstanceRunning:  0,
				},
			},
			want: true,
		},
		{
			name: "not in creating or deleting states",
			mig:  mig1,
			migInstancesStateCache: map[GceRef]map[cloudprovider.InstanceState]int64{
				mig1.GceRef(): {
					cloudprovider.InstanceCreating: 0,
					cloudprovider.InstanceDeleting: 0,
					cloudprovider.InstanceRunning:  1,
				},
			},
			want: false,
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			cache := NewGceCache().WithMigInstancesStateCount(tc.migInstancesStateCache)
			provider := &cachingMigInfoProvider{
				cache: cache,
			}
			got := provider.isMigCreatingOrDeletingInstances(tc.mig)
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestUpdateMigInstancesCache(t *testing.T) {
	testCases := []struct {
		name                   string
		migs                   map[GceRef]Mig
		migToInstances         map[GceRef][]GceInstance
		fetchMigInstances      []GceInstance
		wantInstances          map[GceRef][]GceInstance
		migInstancesStateCache map[GceRef]map[cloudprovider.InstanceState]int64
	}{
		{
			name: "inconsistent mig instance state",
			migs: map[GceRef]Mig{mig1.GceRef(): mig1},
			migToInstances: map[GceRef][]GceInstance{
				mig1.GceRef(): {instance1},
			},
			migInstancesStateCache: map[GceRef]map[cloudprovider.InstanceState]int64{
				mig1.GceRef(): {cloudprovider.InstanceRunning: 2, cloudprovider.InstanceDeleting: 0, cloudprovider.InstanceCreating: 0},
			},
			fetchMigInstances: []GceInstance{instance1, instance2},
			wantInstances:     map[GceRef][]GceInstance{mig1.GceRef(): {instance1, instance2}},
		},
		{
			name: "mig with instance in creating or deleting state",
			migs: map[GceRef]Mig{mig1.GceRef(): mig1},
			migInstancesStateCache: map[GceRef]map[cloudprovider.InstanceState]int64{
				mig1.GceRef(): {cloudprovider.InstanceRunning: 0, cloudprovider.InstanceDeleting: 0, cloudprovider.InstanceCreating: 2},
			},
			fetchMigInstances: []GceInstance{instance1, instance2},
			wantInstances:     map[GceRef][]GceInstance{mig1.GceRef(): {instance1, instance2}},
		},
		{
			name: "consistent mig instance state",
			migs: map[GceRef]Mig{mig1.GceRef(): mig1},
			migToInstances: map[GceRef][]GceInstance{
				mig1.GceRef(): {instance1, instance2},
			},
			migInstancesStateCache: map[GceRef]map[cloudprovider.InstanceState]int64{
				mig1.GceRef(): {cloudprovider.InstanceRunning: 2, cloudprovider.InstanceDeleting: 0, cloudprovider.InstanceCreating: 0},
			},
			wantInstances: map[GceRef][]GceInstance{mig1.GceRef(): {instance1, instance2}},
		},
		{
			name: "mix of consistent and inconsistent states",
			migs: map[GceRef]Mig{mig1.GceRef(): mig1, mig2.GceRef(): mig2},
			migToInstances: map[GceRef][]GceInstance{
				mig1.GceRef(): {instance1, instance2},
			},
			migInstancesStateCache: map[GceRef]map[cloudprovider.InstanceState]int64{
				mig1.GceRef(): {cloudprovider.InstanceRunning: 2, cloudprovider.InstanceDeleting: 0, cloudprovider.InstanceCreating: 0},
				mig2.GceRef(): {cloudprovider.InstanceRunning: 1, cloudprovider.InstanceDeleting: 0, cloudprovider.InstanceCreating: 0},
			},
			fetchMigInstances: []GceInstance{instance3},
			wantInstances: map[GceRef][]GceInstance{
				mig1.GceRef(): {instance1, instance2},
				mig2.GceRef(): {instance3},
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			cache := NewGceCache().
				WithMigs(tc.migs).
				WithMigInstancesStateCount(tc.migInstancesStateCache)
			migLister := NewMigLister(cache)
			client := &mockAutoscalingGceClient{
				fetchMigInstances: fetchMigInstancesConst(tc.fetchMigInstances),
			}
			provider := &cachingMigInfoProvider{
				cache:        cache,
				migLister:    migLister,
				gceClient:    client,
				timeProvider: &realTime{},
			}
			err := provider.updateMigInstancesCache(context.Background(), tc.migToInstances)
			assert.NoError(t, err)
			for migRef, want := range tc.wantInstances {
				instances, found := cache.GetMigInstances(context.Background(), migRef)
				assert.True(t, found)
				assert.Equal(t, want, instances)
			}
		})
	}
}

type fakeTime struct {
	now time.Time
}

func (f *fakeTime) Now() time.Time {
	return f.now
}

func emptyCache() *GceCache {
	return NewGceCache().
		WithMigs(map[GceRef]Mig{mig.GceRef(): mig, mig1.GceRef(): mig1})
}

func fetchMigsFail(_ string) ([]*gce.InstanceGroupManager, error) {
	return nil, errFetchMigs
}
func fetchMigsRateLimited(_ string) ([]*gce.InstanceGroupManager, error) {
	return nil, errRateLimited
}
func fetchMigFail(_ GceRef) (*gce.InstanceGroupManager, error) {
	return nil, errFetchMig
}

// fetchMigUnexpected fails the test if FetchMig is called at all.
func fetchMigUnexpected(t *testing.T) func(GceRef) (*gce.InstanceGroupManager, error) {
	return func(migRef GceRef) (*gce.InstanceGroupManager, error) {
		t.Errorf("unexpected FetchMig call for %v", migRef)
		return nil, errFetchMig
	}
}

func fetchMigsConst(migs []*gce.InstanceGroupManager) func(string) ([]*gce.InstanceGroupManager, error) {
	return func(string) ([]*gce.InstanceGroupManager, error) {
		return migs, nil
	}
}

func fetchMigConst(igm *gce.InstanceGroupManager) func(GceRef) (*gce.InstanceGroupManager, error) {
	return func(GceRef) (*gce.InstanceGroupManager, error) {
		return igm, nil
	}
}

func fetchMigInstancesFail(_ GceRef) ([]GceInstance, error) {
	return nil, errFetchMigInstances
}

func fetchMigInstancesConst(instances []GceInstance) func(GceRef) ([]GceInstance, error) {
	return func(GceRef) ([]GceInstance, error) {
		return instances, nil
	}
}

func fetchMigInstancesWithCounter(instances []GceInstance, migCounter map[GceRef]int) func(GceRef) ([]GceInstance, error) {
	return func(ref GceRef) ([]GceInstance, error) {
		migCounter[ref] = migCounter[ref] + 1
		return instances, nil
	}
}

func fetchMigInstancesMapping(instancesMapping map[GceRef][]GceInstance) func(GceRef) ([]GceInstance, error) {
	return func(migRef GceRef) ([]GceInstance, error) {
		return instancesMapping[migRef], nil
	}
}

func (gc *GceCache) WithMigs(m map[GceRef]Mig) *GceCache {
	gc.migs = m
	return gc
}

func (gc *GceCache) WithInstances(m map[GceRef][]GceInstance) *GceCache {
	gc.instances = m
	return gc
}

func (gc *GceCache) WithInstancesUpdateTime(m map[GceRef]time.Time) *GceCache {
	gc.instancesUpdateTime = m
	return gc
}

func (gc *GceCache) WithInstancesToMig(m map[GceRef]GceRef) *GceCache {
	gc.instancesToMig = m
	return gc
}

func (gc *GceCache) WithInstancesFromUnknownMig(m map[GceRef]bool) *GceCache {
	gc.instancesFromUnknownMig = m
	return gc
}

func (gc *GceCache) WithAutoscalingOptions(m map[GceRef]map[string]string) *GceCache {
	gc.autoscalingOptionsCache = m
	return gc
}

func (gc *GceCache) WithMachines(m map[MachineTypeKey]MachineType) *GceCache {
	gc.machinesCache = m
	return gc
}

func (gc *GceCache) WithMigTargetSize(m map[GceRef]int64) *GceCache {
	gc.migTargetSizeCache = m
	return gc
}

func (gc *GceCache) WithMigIsStable(m map[GceRef]bool) *GceCache {
	gc.migIsStableCache = m
	return gc
}

func (gc *GceCache) WithMigBaseName(m map[GceRef]string) *GceCache {
	gc.migBaseNameCache = make(map[GceRef]string, len(m))
	gc.basenameToMigsCache = make(map[migBasenameKey][]GceRef, len(m))
	for migRef, basename := range m {
		gc.SetMigBasename(migRef, basename)
	}
	return gc
}

func (gc *GceCache) WithMigInstancesStateCount(m map[GceRef]map[cloudprovider.InstanceState]int64) *GceCache {
	gc.migInstancesStateCountCache = m
	return gc
}

func (gc *GceCache) WithListManagedInstancesResults(m map[GceRef]string) *GceCache {
	gc.listManagedInstancesResultsCache = m
	return gc
}

func (gc *GceCache) WithInstanceTemplateNames(m map[GceRef]InstanceTemplateName) *GceCache {
	gc.instanceTemplateNameCache = m
	return gc
}

func (gc *GceCache) WithInstanceTemplates(m map[GceRef]*gce.InstanceTemplate) *GceCache {
	gc.instanceTemplatesCache = m
	return gc
}

func (gc *GceCache) WithKubeEnvs(m map[GceRef]KubeEnv) *GceCache {
	gc.kubeEnvCache = m
	return gc
}

func (gc *GceCache) WithMigInfoCacheWarm() *GceCache {
	gc.migInfoCacheWarm = true
	return gc
}

func fetchMigTemplateFail(_ GceRef, _ string, _ bool) (*gce.InstanceTemplate, error) {
	return nil, errFetchMigTemplate
}

func fetchMigTemplateConst(template *gce.InstanceTemplate) func(GceRef, string, bool) (*gce.InstanceTemplate, error) {
	return func(GceRef, string, bool) (*gce.InstanceTemplate, error) {
		return template, nil
	}
}

func fetchMachineTypeFail(_, _ string) (*gce.MachineType, error) {
	return nil, errFetchMachineType
}

func fetchMachineTypeConst(name string, cpu int64, mem int64) func(string, string) (*gce.MachineType, error) {
	return func(string, string) (*gce.MachineType, error) {
		return &gce.MachineType{
			Name:      name,
			GuestCpus: cpu,
			MemoryMb:  mem,
		}, nil
	}
}

func fetchAllInstancesInZone(allInstances map[string][]GceInstance) func(string, string, string) ([]GceInstance, error) {
	return func(project, zone, filter string) ([]GceInstance, error) {
		instances, found := allInstances[zone]
		if !found {
			return nil, errors.New("")
		}
		return instances, nil
	}
}

// countingGceClient wraps a mockAutoscalingGceClient and counts FetchAllMigs
// calls per zone and FetchMig calls per MIG.
type countingGceClient struct {
	mu                sync.Mutex
	fetchAllMigsCalls map[string]int
	fetchMigCalls     map[GceRef]int
}

func newCountingGceClient(fetchMigs func(string) ([]*gce.InstanceGroupManager, error), fetchMig func(GceRef) (*gce.InstanceGroupManager, error)) (*countingGceClient, *mockAutoscalingGceClient) {
	counter := &countingGceClient{
		fetchAllMigsCalls: map[string]int{},
		fetchMigCalls:     map[GceRef]int{},
	}
	client := &mockAutoscalingGceClient{
		fetchMigs: func(zone string) ([]*gce.InstanceGroupManager, error) {
			counter.mu.Lock()
			counter.fetchAllMigsCalls[zone]++
			counter.mu.Unlock()
			return fetchMigs(zone)
		},
		fetchMig: func(migRef GceRef) (*gce.InstanceGroupManager, error) {
			counter.mu.Lock()
			counter.fetchMigCalls[migRef]++
			counter.mu.Unlock()
			return fetchMig(migRef)
		},
	}
	return counter, client
}

func (c *countingGceClient) listCalls(zone string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.fetchAllMigsCalls[zone]
}

func (c *countingGceClient) getCalls(migRef GceRef) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.fetchMigCalls[migRef]
}

func (c *countingGceClient) totalGetCalls() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	total := 0
	for _, n := range c.fetchMigCalls {
		total += n
	}
	return total
}

// migListingErrorTestCase describes how MIG info getters are expected to behave
// after listing MIGs in a zone failed with listErr.
type migListingErrorTestCase struct {
	name    string
	listErr error
	// wantErr is the error expected from getters for MIGs in the failed zone.
	wantErr error
	// wantGetsPerMiss is the number of single MIG fetches expected for every
	// getter call that misses the cache for a MIG in the failed zone.
	wantGetsPerMiss int
}

func migListingErrorTestCases() []migListingErrorTestCase {
	return []migListingErrorTestCase{
		{
			// Generic errors keep the single MIG fetch fallback: the MIG might
			// still be retrievable even though listing the zone failed.
			name:            "generic error",
			listErr:         errFetchMigs,
			wantErr:         errFetchMig,
			wantGetsPerMiss: 1,
		},
		{
			// Rate limit errors apply to the whole zone: the single MIG fetch
			// would fail the same way and only consume more quota.
			name:            "rate limit error",
			listErr:         errRateLimited,
			wantErr:         errRateLimited,
			wantGetsPerMiss: 0,
		},
	}
}

func TestMigInfoGettersDoNotRepeatFailedMigListing(t *testing.T) {
	for _, tc := range migListingErrorTestCases() {
		for _, getter := range migInfoGetters() {
			t.Run(tc.name+"/"+getter.name, func(t *testing.T) {
				ctx := context.Background()
				cache := NewGceCache().WithMigs(map[GceRef]Mig{
					mig1.GceRef(): mig1,
					mig2.GceRef(): mig2,
				})
				counter, client := newCountingGceClient(
					func(string) ([]*gce.InstanceGroupManager, error) { return nil, tc.listErr },
					fetchMigFail,
				)
				provider := NewCachingMigInfoProvider(cache, NewMigLister(cache), client, mig1.GceRef().Project, 1, 0, false, false)

				// All zones fail to list: every getter lists each zone only once.
				assert.ErrorIs(t, getter.get(ctx, provider, mig1.GceRef()), tc.wantErr)
				assert.ErrorIs(t, getter.get(ctx, provider, mig2.GceRef()), tc.wantErr)
				assert.ErrorIs(t, getter.get(ctx, provider, mig1.GceRef()), tc.wantErr)

				assert.Equal(t, 1, counter.listCalls(mig1.GceRef().Zone))
				assert.Equal(t, 1, counter.listCalls(mig2.GceRef().Zone))
				assert.Equal(t, 3*tc.wantGetsPerMiss, counter.totalGetCalls())

				// Next loop: listing errors are invalidated, so listing is retried once.
				cache.InvalidateMigListingErrors()
				getter.invalidateAll(cache)

				assert.ErrorIs(t, getter.get(ctx, provider, mig1.GceRef()), tc.wantErr)
				assert.Equal(t, 2, counter.listCalls(mig1.GceRef().Zone))
				assert.Equal(t, 2, counter.listCalls(mig2.GceRef().Zone))
				assert.Equal(t, 4*tc.wantGetsPerMiss, counter.totalGetCalls())
			})
		}
	}
}

func TestMigInfoGettersDoNotRepeatMigListingForFailedZone(t *testing.T) {
	igm2 := &gce.InstanceGroupManager{
		Name:                        mig2.GceRef().Name,
		BaseInstanceName:            "mig2-base",
		InstanceTemplate:            "https://www.googleapis.com/compute/v1/projects/myprojid/global/instanceTemplates/tmpl-2",
		TargetSize:                  3,
		ListManagedInstancesResults: "PAGINATED",
		Status:                      &gce.InstanceGroupManagerStatus{IsStable: true},
	}

	for _, tc := range migListingErrorTestCases() {
		for _, getter := range migInfoGetters() {
			t.Run(tc.name+"/"+getter.name, func(t *testing.T) {
				ctx := context.Background()
				cache := NewGceCache().WithMigs(map[GceRef]Mig{
					mig1.GceRef(): mig1,
					mig2.GceRef(): mig2,
				})
				counter, client := newCountingGceClient(
					func(zone string) ([]*gce.InstanceGroupManager, error) {
						if zone == mig1.GceRef().Zone {
							return nil, tc.listErr
						}
						return []*gce.InstanceGroupManager{igm2}, nil
					},
					fetchMigFail,
				)
				provider := NewCachingMigInfoProvider(cache, NewMigLister(cache), client, mig1.GceRef().Project, 1, 0, false, false)

				// mig1's zone fails to list: repeated getters don't re-list any zone.
				assert.ErrorIs(t, getter.get(ctx, provider, mig1.GceRef()), tc.wantErr)
				assert.ErrorIs(t, getter.get(ctx, provider, mig1.GceRef()), tc.wantErr)

				assert.Equal(t, 1, counter.listCalls(mig1.GceRef().Zone))
				assert.Equal(t, 1, counter.listCalls(mig2.GceRef().Zone))
				assert.Equal(t, 2*tc.wantGetsPerMiss, counter.getCalls(mig1.GceRef()))

				// mig2 in the healthy zone is served from the listing cache.
				assert.NoError(t, getter.get(ctx, provider, mig2.GceRef()))
				assert.Equal(t, 1, counter.listCalls(mig1.GceRef().Zone))
				assert.Equal(t, 1, counter.listCalls(mig2.GceRef().Zone))
				assert.Equal(t, 0, counter.getCalls(mig2.GceRef()))
			})
		}
	}
}

func TestMigInfoGettersDoNotRelistFailedZoneAfterSingleCacheInvalidation(t *testing.T) {
	for _, tc := range migListingErrorTestCases() {
		for _, getter := range migInfoGetters() {
			t.Run(tc.name+"/"+getter.name, func(t *testing.T) {
				ctx := context.Background()
				cache := NewGceCache().WithMigs(map[GceRef]Mig{
					mig1.GceRef(): mig1,
					mig2.GceRef(): mig2,
				})
				// mig1's zone fails to list; mig2's zone lists fine but no longer
				// contains mig2 (e.g. the MIG was deleted).
				counter, client := newCountingGceClient(
					func(zone string) ([]*gce.InstanceGroupManager, error) {
						if zone == mig1.GceRef().Zone {
							return nil, tc.listErr
						}
						return nil, nil
					},
					fetchMigFail,
				)
				provider := NewCachingMigInfoProvider(cache, NewMigLister(cache), client, mig1.GceRef().Project, 1, 0, false, false)

				// First miss on mig2 lists both zones, then falls back to fetching mig2.
				assert.ErrorIs(t, getter.get(ctx, provider, mig2.GceRef()), errFetchMig)
				assert.Equal(t, 1, counter.listCalls(mig1.GceRef().Zone))
				assert.Equal(t, 1, counter.listCalls(mig2.GceRef().Zone))
				assert.Equal(t, 1, counter.getCalls(mig2.GceRef()))

				// If a single cache is invalidated (making the cache cold without
				// clearing listing errors), the next miss re-lists only the healthy
				// zone; the failed zone is skipped until InvalidateMigListingErrors().
				getter.invalidateAll(cache)
				assert.ErrorIs(t, getter.get(ctx, provider, mig2.GceRef()), errFetchMig)
				assert.Equal(t, 1, counter.listCalls(mig1.GceRef().Zone))
				assert.Equal(t, 2, counter.listCalls(mig2.GceRef().Zone))
				assert.Equal(t, 2, counter.getCalls(mig2.GceRef()))

				// mig1 in the failed zone doesn't trigger any listing either.
				assert.ErrorIs(t, getter.get(ctx, provider, mig1.GceRef()), tc.wantErr)
				assert.Equal(t, 1, counter.listCalls(mig1.GceRef().Zone))
				assert.Equal(t, 2, counter.listCalls(mig2.GceRef().Zone))
				assert.Equal(t, tc.wantGetsPerMiss, counter.getCalls(mig1.GceRef()))
			})
		}
	}
}

func TestIsRateLimitError(t *testing.T) {
	testCases := []struct {
		name string
		err  error
		want bool
	}{
		{
			name: "nil",
			err:  nil,
		},
		{
			name: "non-googleapi error",
			err:  errFetchMigs,
		},
		{
			name: "403 rateLimitExceeded",
			err:  errRateLimited,
			want: true,
		},
		{
			name: "403 rateLimitExceeded without ErrorInfo details",
			err: &googleapi.Error{
				Code:   http.StatusForbidden,
				Errors: []googleapi.ErrorItem{{Reason: "rateLimitExceeded"}},
			},
			want: true,
		},
		{
			name: "403 userRateLimitExceeded",
			err: &googleapi.Error{
				Code:   http.StatusForbidden,
				Errors: []googleapi.ErrorItem{{Reason: "userRateLimitExceeded"}},
			},
			want: true,
		},
		{
			name: "403 RATE_LIMIT_EXCEEDED ErrorInfo without legacy errors",
			err: &googleapi.Error{
				Code: http.StatusForbidden,
				Details: []interface{}{
					map[string]interface{}{
						"@type":  "type.googleapis.com/google.rpc.ErrorInfo",
						"reason": "RATE_LIMIT_EXCEEDED",
						"domain": "googleapis.com",
					},
				},
			},
			want: true,
		},
		{
			name: "403 without rate limit reason",
			err: &googleapi.Error{
				Code:   http.StatusForbidden,
				Errors: []googleapi.ErrorItem{{Reason: "forbidden"}},
				Details: []interface{}{
					map[string]interface{}{
						"@type":  "type.googleapis.com/google.rpc.ErrorInfo",
						"reason": "IAM_PERMISSION_DENIED",
						"domain": "compute.googleapis.com",
					},
				},
			},
		},
		{
			name: "403 without reasons",
			err:  &googleapi.Error{Code: http.StatusForbidden},
		},
		{
			name: "429",
			err:  &googleapi.Error{Code: http.StatusTooManyRequests},
			want: true,
		},
		{
			name: "wrapped 429",
			err:  fmt.Errorf("listing failed: %w", &googleapi.Error{Code: http.StatusTooManyRequests}),
			want: true,
		},
		{
			name: "404",
			err:  &googleapi.Error{Code: http.StatusNotFound},
		},
		{
			name: "500",
			err:  &googleapi.Error{Code: http.StatusInternalServerError},
		},
		{
			name: "500 with rateLimitExceeded reason",
			err: &googleapi.Error{
				Code:   http.StatusInternalServerError,
				Errors: []googleapi.ErrorItem{{Reason: "rateLimitExceeded"}},
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, isRateLimitError(tc.err))
		})
	}
}

func TestMigInfoProviderFallbackGate(t *testing.T) {
	ctx := context.Background()
	mig1Ref := GceRef{Project: "project", Zone: "us-test1", Name: "mig1"}
	mig2Ref := GceRef{Project: "project", Zone: "us-test1", Name: "mig2"}
	mig3Ref := GceRef{Project: "project", Zone: "us-test1", Name: "mig3"}
	migOtherZoneRef := GceRef{Project: "project", Zone: "us-test2", Name: "mig-z2"}

	mig1 := &gceMig{gceRef: mig1Ref}
	mig2 := &gceMig{gceRef: mig2Ref}
	mig3 := &gceMig{gceRef: mig3Ref}
	migOtherZone := &gceMig{gceRef: migOtherZoneRef}

	instance1 := GceInstance{
		Instance:  cloudprovider.Instance{Id: "gce://project/us-test1/mig1-basename-abcd"},
		Igm:       mig1Ref,
		NumericId: 1,
	}
	instance2 := GceInstance{
		Instance:  cloudprovider.Instance{Id: "gce://project/us-test1/mig2-basename-efgh"},
		Igm:       mig2Ref,
		NumericId: 2,
	}
	instance3 := GceInstance{
		Instance:  cloudprovider.Instance{Id: "gce://project/us-test1/mig3-basename-ijkl"},
		Igm:       mig3Ref,
		NumericId: 3,
	}
	instanceOtherZone := GceInstance{
		Instance:  cloudprovider.Instance{Id: "gce://project/us-test2/mig-z2-base-mnop"},
		Igm:       migOtherZoneRef,
		NumericId: 4,
	}

	instance1Ref, err := GceRefFromProviderId(instance1.Id)
	assert.NoError(t, err)
	instance2Ref, err := GceRefFromProviderId(instance2.Id)
	assert.NoError(t, err)
	instance3Ref, err := GceRefFromProviderId(instance3.Id)
	assert.NoError(t, err)
	instanceOtherZoneRef, err := GceRefFromProviderId(instanceOtherZone.Id)
	assert.NoError(t, err)

	cache := NewGceCache().WithMigs(map[GceRef]Mig{
		mig1Ref: mig1,
		mig2Ref: mig2,
	})

	fetchMigCalls := make(map[GceRef]int)
	mig2Failing := true

	client := &mockAutoscalingGceClient{
		fetchMigs: fetchMigsConst(nil),
		fetchMig: func(ref GceRef) (*gce.InstanceGroupManager, error) {
			fetchMigCalls[ref]++
			switch ref {
			case mig1Ref:
				return &gce.InstanceGroupManager{
					BaseInstanceName: "mig1-basename",
					Name:             mig1Ref.Name,
				}, nil
			case mig2Ref:
				if mig2Failing {
					return nil, fmt.Errorf("simulated fetch error for mig2")
				}
				return &gce.InstanceGroupManager{
					BaseInstanceName: "mig2-basename",
					Name:             mig2Ref.Name,
				}, nil
			case mig3Ref:
				return &gce.InstanceGroupManager{
					BaseInstanceName: "mig3-basename",
					Name:             mig3Ref.Name,
				}, nil
			case migOtherZoneRef:
				return &gce.InstanceGroupManager{
					BaseInstanceName: "mig-z2-base",
					Name:             migOtherZoneRef.Name,
				}, nil
			default:
				return nil, fmt.Errorf("unknown mig")
			}
		},
		fetchMigInstances: func(ref GceRef) ([]GceInstance, error) {
			switch ref {
			case mig1Ref:
				return []GceInstance{instance1}, nil
			case mig2Ref:
				if mig2Failing {
					return []GceInstance{}, nil
				}
				return []GceInstance{instance2}, nil
			case mig3Ref:
				return []GceInstance{instance3}, nil
			case migOtherZoneRef:
				return []GceInstance{instanceOtherZone}, nil
			default:
				return nil, nil
			}
		},
	}

	migLister := NewMigLister(cache)
	provider := NewCachingMigInfoProvider(cache, migLister, client, "project", 1, 0*time.Second, false, false)

	// 1. First lookup for instance1 triggers fallback because mig1-basename is not in cache.
	gotMig1, err := provider.GetMigForInstance(ctx, instance1Ref)
	assert.NoError(t, err)
	assert.Equal(t, mig1, gotMig1)
	assert.Equal(t, 1, fetchMigCalls[mig1Ref])
	assert.Equal(t, 1, fetchMigCalls[mig2Ref])

	// 2. Second lookup for instance2 misses fast path and skips fallback because gate is set.
	gotMig2, err := provider.GetMigForInstance(ctx, instance2Ref)
	assert.NoError(t, err)
	assert.Nil(t, gotMig2)
	assert.Equal(t, 1, fetchMigCalls[mig2Ref])

	// 3. Registering a MIG in another zone only resets that zone's gate, not us-test1.
	cache.RegisterMig(ctx, migOtherZone)
	gotMigOtherZone, err := provider.GetMigForInstance(ctx, instanceOtherZoneRef)
	assert.NoError(t, err)
	assert.Equal(t, migOtherZone, gotMigOtherZone)
	assert.Equal(t, 1, fetchMigCalls[migOtherZoneRef])
	// Verify us-test1's gate actually remained closed by re-querying instance2Ref.
	gotMig2StillGated, err := provider.GetMigForInstance(ctx, instance2Ref)
	assert.NoError(t, err)
	assert.Nil(t, gotMig2StillGated)
	assert.Equal(t, 1, fetchMigCalls[mig2Ref])

	// 4. Per-loop refresh (InvalidateAllMigInstances) resets the fallback gate and only
	// retries MIGs still missing basenames (mig2, not already-cached mig1).
	cache.InvalidateAllMigInstances(ctx)
	gotMig2Again, err := provider.GetMigForInstance(ctx, instance2Ref)
	assert.NoError(t, err)
	assert.Nil(t, gotMig2Again)
	assert.Equal(t, 1, fetchMigCalls[mig1Ref])
	assert.Equal(t, 2, fetchMigCalls[mig2Ref])

	// 5. Registering a new MIG in us-test1 resets us-test1's gate so its basename is discovered immediately.
	cache.RegisterMig(ctx, mig3)
	gotMig3, err := provider.GetMigForInstance(ctx, instance3Ref)
	assert.NoError(t, err)
	assert.Equal(t, mig3, gotMig3)
	assert.Equal(t, 1, fetchMigCalls[mig1Ref])
	assert.Equal(t, 3, fetchMigCalls[mig2Ref])
	assert.Equal(t, 1, fetchMigCalls[mig3Ref])

	// 6. RegenerateMigInstancesCache also resets the fallback gate.
	err = provider.RegenerateMigInstancesCache(ctx)
	assert.NoError(t, err)
	gotMig2AfterRegen, err := provider.GetMigForInstance(ctx, instance2Ref)
	assert.NoError(t, err)
	assert.Nil(t, gotMig2AfterRegen)
	assert.Equal(t, 1, fetchMigCalls[mig1Ref])
	assert.Equal(t, 4, fetchMigCalls[mig2Ref])
	assert.Equal(t, 1, fetchMigCalls[mig3Ref])

	// 7. Once mig2's transient error clears on the next loop, mig2 resolves instance2.
	mig2Failing = false
	cache.InvalidateAllMigInstances(ctx)
	gotMig2Recovered, err := provider.GetMigForInstance(ctx, instance2Ref)
	assert.NoError(t, err)
	assert.Equal(t, mig2, gotMig2Recovered)
	assert.Equal(t, 1, fetchMigCalls[mig1Ref])
	assert.Equal(t, 5, fetchMigCalls[mig2Ref])
	assert.Equal(t, 1, fetchMigCalls[mig3Ref])
}

func TestFindMigByBasenameInCache(t *testing.T) {
	migShort := &gceMig{gceRef: GceRef{Project: "project", Zone: "us-test1", Name: "mig-short"}}
	migLong := &gceMig{gceRef: GceRef{Project: "project", Zone: "us-test1", Name: "mig-long"}}

	cache := NewGceCache().
		WithMigs(map[GceRef]Mig{
			migShort.GceRef(): migShort,
			migLong.GceRef():  migLong,
		}).
		WithMigBaseName(map[GceRef]string{
			migShort.GceRef(): "pool",
			migLong.GceRef():  "pool-gpu",
		})
	provider := NewCachingMigInfoProvider(cache, NewMigLister(cache), &mockAutoscalingGceClient{}, "project", 1, 0, false, false).(*cachingMigInfoProvider)

	testCases := []struct {
		name         string
		instanceName string
		wantRef      GceRef
		wantFound    bool
	}{
		{
			name:         "longest prefix wins",
			instanceName: "pool-gpu-abcd",
			wantRef:      migLong.GceRef(),
			wantFound:    true,
		},
		{
			name:         "shorter prefix matches when longer does not",
			instanceName: "pool-abcd",
			wantRef:      migShort.GceRef(),
			wantFound:    true,
		},
		{
			name:         "hyphen boundary prevents partial token match",
			instanceName: "pool2-abcd",
			wantFound:    false,
		},
		{
			name:         "no hyphen in instance name",
			instanceName: "standalone",
			wantFound:    false,
		},
		{
			name:         "exact basename without hyphen suffix does not match",
			instanceName: "pool",
			wantFound:    false,
		},
		{
			name:         "leading hyphen does not match empty basename",
			instanceName: "-abcd",
			wantFound:    false,
		},
		{
			name:         "trailing hyphen matches basename",
			instanceName: "pool-",
			wantRef:      migShort.GceRef(),
			wantFound:    true,
		},
		{
			name:         "empty instance name",
			instanceName: "",
			wantFound:    false,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			gotRef, found := provider.findMigByBasenameInCache(GceRef{
				Project: "project",
				Zone:    "us-test1",
				Name:    tc.instanceName,
			})
			assert.Equal(t, tc.wantFound, found)
			assert.Equal(t, tc.wantRef, gotRef)
		})
	}
}

type filteringMigLister struct {
	cache        *GceCache
	blocked      map[GceRef]bool
	handleCalls  int
	getMigsCalls int
}

func (l *filteringMigLister) GetMigs() []Mig {
	l.getMigsCalls++
	var res []Mig
	for _, m := range l.cache.GetMigs() {
		if !l.blocked[m.GceRef()] {
			res = append(res, m)
		}
	}
	return res
}

func (l *filteringMigLister) HandleMigIssue(_ GceRef, _ error) {
	l.handleCalls++
}

type checkingFilteringMigLister struct {
	filteringMigLister
	hasMigCalls int
}

func (l *checkingFilteringMigLister) HasMig(migRef GceRef) bool {
	l.hasMigCalls++
	if l.blocked[migRef] {
		return false
	}
	_, found := l.cache.GetMig(migRef)
	return found
}

func TestGetMigForInstanceRespectsMigLister(t *testing.T) {
	ctx := context.Background()
	blockedRef := GceRef{Project: "project", Zone: "us-test1", Name: "mig-blocked"}
	liveRef := GceRef{Project: "project", Zone: "us-test1", Name: "mig-live"}
	blockedLongRef := GceRef{Project: "project", Zone: "us-test1", Name: "mig-blocked-long"}
	liveShortRef := GceRef{Project: "project", Zone: "us-test1", Name: "mig-live-short"}
	blockedMig := &gceMig{gceRef: blockedRef}
	liveMig := &gceMig{gceRef: liveRef}
	liveShortMig := &gceMig{gceRef: liveShortRef}

	instBlockedOnly := GceRef{Project: "project", Zone: "us-test1", Name: "only-blocked-abcd"}
	instShared := GceInstance{
		Instance: cloudprovider.Instance{Id: "gce://project/us-test1/shared-base-efgh"},
		Igm:      liveRef,
	}
	instSharedRef, err := GceRefFromProviderId(instShared.Id)
	assert.NoError(t, err)
	instFallthrough := GceInstance{
		Instance: cloudprovider.Instance{Id: "gce://project/us-test1/pool-gpu-ijkl"},
		Igm:      liveShortRef,
	}
	instFallthroughRef, err := GceRefFromProviderId(instFallthrough.Id)
	assert.NoError(t, err)

	for _, withChecker := range []bool{false, true} {
		name := "MigLister without MigChecker"
		if withChecker {
			name = "MigLister with MigChecker"
		}
		t.Run(name, func(t *testing.T) {
			cache := NewGceCache().WithMigs(map[GceRef]Mig{
				blockedRef:     blockedMig,
				liveRef:        liveMig,
				blockedLongRef: &gceMig{gceRef: blockedLongRef},
				liveShortRef:   liveShortMig,
			})
			// Insert blockedRef first under shared basename so it precedes liveRef.
			cache.SetMigBasename(blockedRef, "shared-base")
			cache.SetMigBasename(liveRef, "shared-base")
			// Longer prefix is blocked while shorter prefix is listed.
			cache.SetMigBasename(blockedLongRef, "pool-gpu")
			cache.SetMigBasename(liveShortRef, "pool")

			blockedOnlyRef := GceRef{Project: "project", Zone: "us-test1", Name: "mig-blocked-only"}
			cache.RegisterMig(ctx, &gceMig{gceRef: blockedOnlyRef})
			cache.SetMigBasename(blockedOnlyRef, "only-blocked")
			blockedUncachedRef := GceRef{Project: "project", Zone: "us-test1", Name: "mig-blocked-uncached"}
			cache.RegisterMig(ctx, &gceMig{gceRef: blockedUncachedRef})

			blocked := map[GceRef]bool{blockedRef: true, blockedOnlyRef: true, blockedLongRef: true, blockedUncachedRef: true}
			var lister MigLister
			var baseLister *filteringMigLister
			var checkerLister *checkingFilteringMigLister
			if withChecker {
				checkerLister = &checkingFilteringMigLister{
					filteringMigLister: filteringMigLister{cache: cache, blocked: blocked},
				}
				baseLister = &checkerLister.filteringMigLister
				lister = checkerLister
			} else {
				baseLister = &filteringMigLister{cache: cache, blocked: blocked}
				lister = baseLister
			}

			var fetchInstancesCalls []GceRef
			client := &mockAutoscalingGceClient{
				fetchMig: func(ref GceRef) (*gce.InstanceGroupManager, error) {
					return nil, fmt.Errorf("unexpected FetchMig for blocked mig %v", ref)
				},
				fetchMigInstances: func(ref GceRef) ([]GceInstance, error) {
					fetchInstancesCalls = append(fetchInstancesCalls, ref)
					if ref == liveRef {
						return []GceInstance{instShared}, nil
					}
					if ref == liveShortRef {
						return []GceInstance{instFallthrough}, nil
					}
					return nil, fmt.Errorf("unexpected fetch for blocked mig %v", ref)
				},
			}
			provider := NewCachingMigInfoProvider(cache, lister, client, "project", 1, 0, false, false)

			// Blocked-only MIG must not be matched or fetched, and uncached blocked MIG must not be fetched during fallback.
			got, err := provider.GetMigForInstance(ctx, instBlockedOnly)
			assert.NoError(t, err)
			assert.Nil(t, got)
			assert.Empty(t, fetchInstancesCalls)

			// Steady-state miss on an unrelated instance invokes 0 GetMigs() calls even without MigChecker (lazy snapshot).
			baseLister.getMigsCalls = 0
			got, err = provider.GetMigForInstance(ctx, GceRef{Project: "project", Zone: "us-test1", Name: "unrelated-node-1234"})
			assert.NoError(t, err)
			assert.Nil(t, got)
			assert.Equal(t, 0, baseLister.getMigsCalls)

			// In steady state (gate closed), MigChecker avoids GetMigs() completely and
			// non-MigChecker snapshots GetMigs() at most once per lookup across candidates.
			baseLister.getMigsCalls = 0
			got, err = provider.GetMigForInstance(ctx, instSharedRef)
			assert.NoError(t, err)
			assert.Equal(t, liveMig, got)
			assert.Equal(t, []GceRef{liveRef}, fetchInstancesCalls)
			if withChecker {
				assert.Equal(t, 0, baseLister.getMigsCalls)
				assert.GreaterOrEqual(t, checkerLister.hasMigCalls, 2)
			} else {
				assert.Equal(t, 1, baseLister.getMigsCalls)
			}

			// Blocked longer prefix ("pool-gpu") falls through to listed shorter prefix ("pool").
			baseLister.getMigsCalls = 0
			got, err = provider.GetMigForInstance(ctx, instFallthroughRef)
			assert.NoError(t, err)
			assert.Equal(t, liveShortMig, got)
			assert.Equal(t, []GceRef{liveRef, liveShortRef}, fetchInstancesCalls)
			if withChecker {
				assert.Equal(t, 0, baseLister.getMigsCalls)
			} else {
				assert.Equal(t, 1, baseLister.getMigsCalls)
			}
		})
	}
}

func TestEvictStaleMigBasenames(t *testing.T) {
	ctx := context.Background()

	t.Run("fillMigInfoCache evicts absent MIGs only in cleanly listed zones", func(t *testing.T) {
		liveA := &gceMig{gceRef: GceRef{Project: "project", Zone: "zone-a", Name: "live-a"}}
		deletedA := &gceMig{gceRef: GceRef{Project: "project", Zone: "zone-a", Name: "deleted-a"}}
		liveOtherProjA := &gceMig{gceRef: GceRef{Project: "other-project", Zone: "zone-a", Name: "live-other-proj-a"}}
		deletedOtherProjA := &gceMig{gceRef: GceRef{Project: "other-project", Zone: "zone-a", Name: "other-proj-a"}}
		failedZoneB := &gceMig{gceRef: GceRef{Project: "project", Zone: "zone-b", Name: "mig-b"}}

		for _, multiProject := range []bool{false, true} {
			t.Run(fmt.Sprintf("multiProject=%v", multiProject), func(t *testing.T) {
				cache := NewGceCache().
					WithMigs(map[GceRef]Mig{
						liveA.GceRef():             liveA,
						deletedA.GceRef():          deletedA,
						liveOtherProjA.GceRef():    liveOtherProjA,
						deletedOtherProjA.GceRef(): deletedOtherProjA,
						failedZoneB.GceRef():       failedZoneB,
					}).
					WithMigBaseName(map[GceRef]string{
						liveA.GceRef():             "live-base",
						deletedA.GceRef():          "deleted-base",
						liveOtherProjA.GceRef():    "live-other-proj-base",
						deletedOtherProjA.GceRef(): "other-proj-base",
						failedZoneB.GceRef():       "zone-b-base",
					})
				// Close zone-a gate to verify eviction does not reopen it.
				assert.True(t, cache.tryStartMigBasenameFallback("project", "zone-a"))

				client := &mockAutoscalingGceClient{
					fetchMigs: func(zone string) ([]*gce.InstanceGroupManager, error) {
						if zone == "zone-b" {
							// Return partial MIGs alongside error to verify failed zones are ignored.
							return []*gce.InstanceGroupManager{{
								Name:             failedZoneB.GceRef().Name,
								BaseInstanceName: "corrupted-partial-base",
							}}, errFetchMigs
						}
						return []*gce.InstanceGroupManager{
							{
								Name:             liveA.GceRef().Name,
								BaseInstanceName: "live-base",
								SelfLink:         "https://www.googleapis.com/compute/v1/projects/project/zones/zone-a/instanceGroupManagers/live-a",
							},
							{
								Name:             liveOtherProjA.GceRef().Name,
								BaseInstanceName: "live-other-proj-base",
								SelfLink:         "https://www.googleapis.com/compute/v1/projects/other-project/zones/zone-a/instanceGroupManagers/live-other-proj-a",
							},
						}, nil
					},
				}
				provider := NewCachingMigInfoProvider(cache, NewMigLister(cache), client, "project", 1, 0, false, multiProject).(*cachingMigInfoProvider)
				assert.NoError(t, provider.fillMigInfoCache(ctx))

				// Live MIGs in clean zone stay cached (including live cross-project MIG).
				_, found := cache.GetMigBasename(liveA.GceRef())
				assert.True(t, found)
				_, found = cache.GetMigBasename(liveOtherProjA.GceRef())
				assert.True(t, found)

				// Absent MIG in clean zone is evicted without reopening fallback gate.
				_, found = cache.GetMigBasename(deletedA.GceRef())
				assert.False(t, found)
				assert.Empty(t, cache.GetMigsByBasename("project", "zone-a", "deleted-base"))
				assert.False(t, cache.tryStartMigBasenameFallback("project", "zone-a"))

				// MIG in failed zone is NOT evicted and partial data did not overwrite its basename.
				baseB, found := cache.GetMigBasename(failedZoneB.GceRef())
				assert.True(t, found)
				assert.Equal(t, "zone-b-base", baseB)

				// Absent other-project MIG is evicted only when multiProjectCachingEnabled is true.
				_, found = cache.GetMigBasename(deletedOtherProjA.GceRef())
				assert.Equal(t, !multiProject, found)
			})
		}
	})

	t.Run("fillMigInfoCache with cancelled context does not evict cached basenames", func(t *testing.T) {
		migA := &gceMig{gceRef: GceRef{Project: "project", Zone: "zone-a", Name: "mig-a"}}
		migB := &gceMig{gceRef: GceRef{Project: "project", Zone: "zone-b", Name: "mig-b"}}
		cache := NewGceCache().
			WithMigs(map[GceRef]Mig{
				migA.GceRef(): migA,
				migB.GceRef(): migB,
			}).
			WithMigBaseName(map[GceRef]string{
				migA.GceRef(): "base-a",
				migB.GceRef(): "base-b",
			})
		assert.True(t, cache.tryStartMigBasenameFallback("project", "zone-a"))
		assert.True(t, cache.tryStartMigBasenameFallback("project", "zone-b"))

		var fetchMigsCalls atomic.Int32
		client := &mockAutoscalingGceClient{
			fetchMigs: func(string) ([]*gce.InstanceGroupManager, error) {
				fetchMigsCalls.Add(1)
				return nil, nil
			},
		}
		provider := NewCachingMigInfoProvider(cache, NewMigLister(cache), client, "project", 1, 0, false, false).(*cachingMigInfoProvider)

		cancelledCtx, cancel := context.WithCancel(context.Background())
		cancel()

		assert.NoError(t, provider.fillMigInfoCache(cancelledCtx))
		assert.Equal(t, int32(0), fetchMigsCalls.Load())

		baseA, found := cache.GetMigBasename(migA.GceRef())
		assert.True(t, found)
		assert.Equal(t, "base-a", baseA)
		baseB, found := cache.GetMigBasename(migB.GceRef())
		assert.True(t, found)
		assert.Equal(t, "base-b", baseB)
		assert.Equal(t, []GceRef{migA.GceRef()}, cache.GetMigsByBasename("project", "zone-a", "base-a"))
		assert.Equal(t, []GceRef{migB.GceRef()}, cache.GetMigsByBasename("project", "zone-b", "base-b"))
		assert.False(t, cache.tryStartMigBasenameFallback("project", "zone-a"))
		assert.False(t, cache.tryStartMigBasenameFallback("project", "zone-b"))
	})

	t.Run("fillMigInfoCache preserves basenames on pre-existing listing errors and all-zones failure, and re-indexes updated basenames", func(t *testing.T) {
		liveA := &gceMig{gceRef: GceRef{Project: "project", Zone: "zone-a", Name: "live-a"}}
		deletedA := &gceMig{gceRef: GceRef{Project: "project", Zone: "zone-a", Name: "deleted-a"}}
		preFailedB := &gceMig{gceRef: GceRef{Project: "project", Zone: "zone-b", Name: "mig-b"}}
		cache := NewGceCache().
			WithMigs(map[GceRef]Mig{
				liveA.GceRef():      liveA,
				deletedA.GceRef():   deletedA,
				preFailedB.GceRef(): preFailedB,
			}).
			WithMigBaseName(map[GceRef]string{
				liveA.GceRef():      "old-base-a",
				deletedA.GceRef():   "deleted-base-a",
				preFailedB.GceRef(): "base-b",
			})
		cache.SetMigListingError("zone-b", errFetchMigs)

		var listedZones []string
		client := &mockAutoscalingGceClient{
			fetchMigs: func(zone string) ([]*gce.InstanceGroupManager, error) {
				listedZones = append(listedZones, zone)
				return []*gce.InstanceGroupManager{{
					Name:             liveA.GceRef().Name,
					BaseInstanceName: "new-base-a",
				}}, nil
			},
		}
		provider := NewCachingMigInfoProvider(cache, NewMigLister(cache), client, "project", 1, 0, false, false).(*cachingMigInfoProvider)
		assert.NoError(t, provider.fillMigInfoCache(ctx))
		assert.Equal(t, []string{"zone-a"}, listedZones)

		// Pre-failed zone-b basename is preserved; zone-a deleted MIG evicted and live MIG re-indexed.
		baseB, found := cache.GetMigBasename(preFailedB.GceRef())
		assert.True(t, found)
		assert.Equal(t, "base-b", baseB)
		_, found = cache.GetMigBasename(deletedA.GceRef())
		assert.False(t, found)
		assert.Empty(t, cache.GetMigsByBasename("project", "zone-a", "old-base-a"))
		assert.Equal(t, []GceRef{liveA.GceRef()}, cache.GetMigsByBasename("project", "zone-a", "new-base-a"))

		// All zones failing returns an error and preserves all remaining cached basenames.
		cache.SetMigListingError("zone-a", errFetchMigs)
		assert.Error(t, provider.fillMigInfoCache(ctx))
		baseA, found := cache.GetMigBasename(liveA.GceRef())
		assert.True(t, found)
		assert.Equal(t, "new-base-a", baseA)
		baseB, found = cache.GetMigBasename(preFailedB.GceRef())
		assert.True(t, found)
		assert.Equal(t, "base-b", baseB)
	})

	t.Run("fillMigInfoCache skips eviction for zone with malformed SelfLink in multi-project mode", func(t *testing.T) {
		liveA := &gceMig{gceRef: GceRef{Project: "project", Zone: "zone-a", Name: "live-a"}}
		otherProjA := &gceMig{gceRef: GceRef{Project: "other-project", Zone: "zone-a", Name: "other-proj-a"}}
		deletedB := &gceMig{gceRef: GceRef{Project: "project", Zone: "zone-b", Name: "deleted-b"}}

		cache := NewGceCache().
			WithMigs(map[GceRef]Mig{
				liveA.GceRef():      liveA,
				otherProjA.GceRef(): otherProjA,
				deletedB.GceRef():   deletedB,
			}).
			WithMigBaseName(map[GceRef]string{
				liveA.GceRef():      "live-a-base",
				otherProjA.GceRef(): "other-proj-base",
				deletedB.GceRef():   "deleted-b-base",
			})

		client := &mockAutoscalingGceClient{
			fetchMigs: func(zone string) ([]*gce.InstanceGroupManager, error) {
				if zone == "zone-a" {
					return []*gce.InstanceGroupManager{{
						Name:             liveA.GceRef().Name,
						BaseInstanceName: "live-a-base",
						SelfLink:         "malformed-self-link-without-project",
					}}, nil
				}
				return []*gce.InstanceGroupManager{}, nil
			},
		}
		provider := NewCachingMigInfoProvider(cache, NewMigLister(cache), client, "project", 1, 0, false, true).(*cachingMigInfoProvider)
		assert.NoError(t, provider.fillMigInfoCache(ctx))

		// Zone A had a SelfLink parse error so otherProjA is NOT evicted.
		_, found := cache.GetMigBasename(otherProjA.GceRef())
		assert.True(t, found)
		// Zone B listed cleanly so deletedB IS evicted.
		_, found = cache.GetMigBasename(deletedB.GceRef())
		assert.False(t, found)
	})

	t.Run("fillMigInstances 404 evicts basename without reopening fallback gate", func(t *testing.T) {
		deletedRef := GceRef{Project: "project", Zone: "us-test1", Name: "deleted-mig"}
		deletedMig := &gceMig{gceRef: deletedRef}
		cache := NewGceCache().
			WithMigs(map[GceRef]Mig{deletedRef: deletedMig}).
			WithMigBaseName(map[GceRef]string{deletedRef: "deleted-base"})

		fetchInstancesCalls := 0
		fetchMigCalls := 0
		err404 := &googleapi.Error{Code: http.StatusNotFound, Message: "not found"}
		client := &mockAutoscalingGceClient{
			fetchMigs: fetchMigsConst(nil),
			fetchMig: func(GceRef) (*gce.InstanceGroupManager, error) {
				fetchMigCalls++
				return nil, caerrors.NewAutoscalerError(caerrors.NodeGroupDoesNotExistError, "not found")
			},
			fetchMigInstances: func(GceRef) ([]GceInstance, error) {
				fetchInstancesCalls++
				return nil, err404
			},
		}
		provider := NewCachingMigInfoProvider(cache, NewMigLister(cache), client, "project", 1, 0, false, false)

		// First lookup hits stale basename, gets 404 from FetchMigInstances, and evicts basename.
		got, err := provider.GetMigForInstance(ctx, GceRef{Project: "project", Zone: "us-test1", Name: "deleted-base-aaaa"})
		assert.ErrorIs(t, err, err404)
		assert.Nil(t, got)
		assert.Equal(t, 1, fetchInstancesCalls)
		_, found := cache.GetMigBasename(deletedRef)
		assert.False(t, found)

		// Subsequent stale-node lookups in the same loop return (nil, nil) with 0 GCE calls.
		got, err = provider.GetMigForInstance(ctx, GceRef{Project: "project", Zone: "us-test1", Name: "deleted-base-bbbb"})
		assert.NoError(t, err)
		assert.Nil(t, got)
		assert.Equal(t, 1, fetchInstancesCalls)
		assert.Equal(t, 0, fetchMigCalls)
	})

	t.Run("fillSingleMigInfo NodeGroupDoesNotExistError evicts basename without reopening gate", func(t *testing.T) {
		deletedRef := GceRef{Project: "project", Zone: "us-test1", Name: "deleted-mig"}
		deletedMig := &gceMig{gceRef: deletedRef}
		cache := NewGceCache().
			WithMigs(map[GceRef]Mig{deletedRef: deletedMig}).
			WithMigBaseName(map[GceRef]string{deletedRef: "deleted-base"})
		assert.True(t, cache.tryStartMigBasenameFallback("project", "us-test1"))

		errNotFound := caerrors.NewAutoscalerError(caerrors.NodeGroupDoesNotExistError, "not found")
		client := &mockAutoscalingGceClient{
			fetchMig: func(GceRef) (*gce.InstanceGroupManager, error) {
				return nil, errNotFound
			},
		}
		provider := NewCachingMigInfoProvider(cache, NewMigLister(cache), client, "project", 1, 0, false, false)

		err := provider.RefreshMigInfo(ctx, deletedRef)
		assert.ErrorIs(t, err, errNotFound)
		_, found := cache.GetMigBasename(deletedRef)
		assert.False(t, found)
		assert.Empty(t, cache.GetMigsByBasename("project", "us-test1", "deleted-base"))
		assert.False(t, cache.tryStartMigBasenameFallback("project", "us-test1"))
	})

	t.Run("transient non-404 errors preserve cached basenames in fillMigInstances and fillSingleMigInfo", func(t *testing.T) {
		migRef := GceRef{Project: "project", Zone: "us-test1", Name: "live-mig"}
		mig := &gceMig{gceRef: migRef}
		cache := NewGceCache().
			WithMigs(map[GceRef]Mig{migRef: mig}).
			WithMigBaseName(map[GceRef]string{migRef: "live-base"})

		err500 := &googleapi.Error{Code: http.StatusInternalServerError, Message: "backend error"}
		client := &mockAutoscalingGceClient{
			fetchMig: func(GceRef) (*gce.InstanceGroupManager, error) {
				return nil, err500
			},
			fetchMigInstances: func(GceRef) ([]GceInstance, error) {
				return nil, err500
			},
		}
		provider := NewCachingMigInfoProvider(cache, NewMigLister(cache), client, "project", 1, 0, false, false)

		_, err := provider.GetMigForInstance(ctx, GceRef{Project: "project", Zone: "us-test1", Name: "live-base-1234"})
		assert.ErrorIs(t, err, err500)
		base, found := cache.GetMigBasename(migRef)
		assert.True(t, found)
		assert.Equal(t, "live-base", base)
		assert.Equal(t, []GceRef{migRef}, cache.GetMigsByBasename("project", "us-test1", "live-base"))

		err = provider.RefreshMigInfo(ctx, migRef)
		assert.ErrorIs(t, err, err500)
		base, found = cache.GetMigBasename(migRef)
		assert.True(t, found)
		assert.Equal(t, "live-base", base)
		assert.Equal(t, []GceRef{migRef}, cache.GetMigsByBasename("project", "us-test1", "live-base"))
	})

	t.Run("RegenerateMigInstancesCache with bulk listing evicts absent MIG basenames and resets gate", func(t *testing.T) {
		liveRef := GceRef{Project: "project", Zone: "us-test1", Name: "live-mig"}
		deletedRef := GceRef{Project: "project", Zone: "us-test1", Name: "deleted-mig"}
		cache := NewGceCache().
			WithMigs(map[GceRef]Mig{
				liveRef:    &gceMig{gceRef: liveRef},
				deletedRef: &gceMig{gceRef: deletedRef},
			}).
			WithMigBaseName(map[GceRef]string{
				liveRef:    "live-base",
				deletedRef: "deleted-base",
			})
		assert.True(t, cache.tryStartMigBasenameFallback("project", "us-test1"))

		client := &mockAutoscalingGceClient{
			fetchMigs: func(string) ([]*gce.InstanceGroupManager, error) {
				return []*gce.InstanceGroupManager{{
					Name:             liveRef.Name,
					BaseInstanceName: "live-base",
				}}, nil
			},
			fetchAllInstances: func(project, zone, filter string) ([]GceInstance, error) {
				return nil, nil
			},
			fetchMigInstances: func(ref GceRef) ([]GceInstance, error) {
				return nil, nil
			},
		}
		provider := NewCachingMigInfoProvider(cache, NewMigLister(cache), client, "project", 1, 0, true, false)

		assert.NoError(t, provider.RegenerateMigInstancesCache(ctx))
		_, found := cache.GetMigBasename(liveRef)
		assert.True(t, found)
		_, found = cache.GetMigBasename(deletedRef)
		assert.False(t, found)
		assert.Empty(t, cache.GetMigsByBasename("project", "us-test1", "deleted-base"))
		assert.True(t, cache.tryStartMigBasenameFallback("project", "us-test1"))
	})
}

func TestIsNotFoundError(t *testing.T) {
	testCases := []struct {
		name string
		err  error
		want bool
	}{
		{
			name: "nil error",
			err:  nil,
			want: false,
		},
		{
			name: "generic error",
			err:  fmt.Errorf("something failed"),
			want: false,
		},
		{
			name: "direct HTTP 404 googleapi error",
			err:  &googleapi.Error{Code: http.StatusNotFound, Message: "not found"},
			want: true,
		},
		{
			name: "wrapped HTTP 404 googleapi error",
			err:  fmt.Errorf("fetch failed: %w", &googleapi.Error{Code: http.StatusNotFound, Message: "not found"}),
			want: true,
		},
		{
			name: "non-404 googleapi error",
			err:  &googleapi.Error{Code: http.StatusInternalServerError, Message: "internal error"},
			want: false,
		},
		{
			name: "rate limit googleapi error",
			err:  errRateLimited,
			want: false,
		},
		{
			name: "direct NodeGroupDoesNotExistError",
			err:  caerrors.NewAutoscalerError(caerrors.NodeGroupDoesNotExistError, "missing"),
			want: true,
		},
		{
			name: "wrapped NodeGroupDoesNotExistError",
			err:  fmt.Errorf("wrapped: %w", caerrors.NewAutoscalerError(caerrors.NodeGroupDoesNotExistError, "missing")),
			want: true,
		},
		{
			name: "other AutoscalerError type",
			err:  caerrors.NewAutoscalerError(caerrors.CloudProviderError, "other error"),
			want: false,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, isNotFoundError(tc.err))
		})
	}
}

func TestShorterCachedBasenameDoesNotShadowUncachedLongerBasename(t *testing.T) {
	ctx := context.Background()
	migShortRef := GceRef{Project: "project", Zone: "us-test1", Name: "mig-short"}
	migLongRef := GceRef{Project: "project", Zone: "us-test1", Name: "mig-long"}
	migShort := &gceMig{gceRef: migShortRef}
	migLong := &gceMig{gceRef: migLongRef}

	instLong := GceInstance{
		Instance: cloudprovider.Instance{Id: "gce://project/us-test1/pool-gpu-abcd"},
		Igm:      migLongRef,
	}
	instLongRef, err := GceRefFromProviderId(instLong.Id)
	assert.NoError(t, err)

	cache := NewGceCache().
		WithMigs(map[GceRef]Mig{migShortRef: migShort}).
		WithMigBaseName(map[GceRef]string{migShortRef: "pool"}).
		WithMigInfoCacheWarm()

	// Close the fallback gate as in steady state before registering the new MIG.
	assert.True(t, cache.tryStartMigBasenameFallback("project", "us-test1"))

	fetchMigCalls := 0
	client := &mockAutoscalingGceClient{
		fetchMigs: fetchMigsConst(nil),
		fetchMig: func(ref GceRef) (*gce.InstanceGroupManager, error) {
			fetchMigCalls++
			if ref == migLongRef {
				return &gce.InstanceGroupManager{Name: migLongRef.Name, BaseInstanceName: "pool-gpu"}, nil
			}
			return nil, fmt.Errorf("unexpected FetchMig for %v", ref)
		},
		fetchMigInstances: func(ref GceRef) ([]GceInstance, error) {
			if ref == migLongRef {
				return []GceInstance{instLong}, nil
			}
			return []GceInstance{}, nil
		},
	}
	provider := NewCachingMigInfoProvider(cache, NewMigLister(cache), client, "project", 1, 0, false, false)

	// Registering migLong opens the zone gate; lookup for "pool-gpu-abcd" must populate
	// migLong BEFORE matching "pool", avoiding shadowing and unknown-MIG poisoning.
	cache.RegisterMig(ctx, migLong)
	got, err := provider.GetMigForInstance(ctx, instLongRef)
	assert.NoError(t, err)
	assert.Equal(t, migLong, got)
	assert.False(t, cache.IsMigUnknownForInstance(ctx, instLongRef))
	assert.Equal(t, 1, fetchMigCalls)

	// Steady-state miss does zero FetchMig calls.
	got, err = provider.GetMigForInstance(ctx, GceRef{Project: "project", Zone: "us-test1", Name: "unrelated-node-1234"})
	assert.NoError(t, err)
	assert.Nil(t, got)
	assert.Equal(t, 1, fetchMigCalls)
}

func TestMigBasenameFallbackReliability(t *testing.T) {
	t.Run("cancelled context aborts before FetchMig and resets gate", func(t *testing.T) {
		migShortRef := GceRef{Project: "project", Zone: "us-test1", Name: "mig-short"}
		migLongRef := GceRef{Project: "project", Zone: "us-test1", Name: "mig-long"}
		migShort := &gceMig{gceRef: migShortRef}
		migLong := &gceMig{gceRef: migLongRef}

		instLong := GceInstance{
			Instance: cloudprovider.Instance{Id: "gce://project/us-test1/pool-gpu-abcd"},
			Igm:      migLongRef,
		}
		instLongRef, err := GceRefFromProviderId(instLong.Id)
		assert.NoError(t, err)

		cache := NewGceCache().
			WithMigs(map[GceRef]Mig{migShortRef: migShort, migLongRef: migLong}).
			WithMigBaseName(map[GceRef]string{migShortRef: "pool"}).
			WithMigInfoCacheWarm()

		lister := &filteringMigLister{cache: cache}
		fetchMigCalls := 0
		client := &mockAutoscalingGceClient{
			fetchMigs: fetchMigsConst(nil),
			fetchMig: func(ref GceRef) (*gce.InstanceGroupManager, error) {
				fetchMigCalls++
				return &gce.InstanceGroupManager{Name: ref.Name, BaseInstanceName: "pool-gpu"}, nil
			},
			fetchMigInstances: fetchMigInstancesConst([]GceInstance{instLong}),
		}
		provider := NewCachingMigInfoProvider(cache, lister, client, "project", 1, 0, false, false)

		cancelledCtx, cancel := context.WithCancel(context.Background())
		cancel()

		got, err := provider.GetMigForInstance(cancelledCtx, instLongRef)
		assert.ErrorIs(t, err, context.Canceled)
		assert.Nil(t, got)
		assert.Equal(t, 0, fetchMigCalls)
		assert.Equal(t, 0, lister.handleCalls)
		assert.False(t, cache.IsMigUnknownForInstance(context.Background(), instLongRef))

		// Gate was reset so a healthy caller succeeds immediately.
		got, err = provider.GetMigForInstance(context.Background(), instLongRef)
		assert.NoError(t, err)
		assert.Equal(t, migLong, got)
		assert.Equal(t, 1, fetchMigCalls)
	})

	t.Run("cancellation during final successful FetchMig returns ctx.Err and resets gate", func(t *testing.T) {
		migRef := GceRef{Project: "project", Zone: "us-test1", Name: "mig-only"}
		cache := NewGceCache().
			WithMigs(map[GceRef]Mig{migRef: &gceMig{gceRef: migRef}}).
			WithMigInfoCacheWarm()

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		client := &mockAutoscalingGceClient{
			fetchMigs: fetchMigsConst(nil),
			fetchMig: func(ref GceRef) (*gce.InstanceGroupManager, error) {
				cancel()
				return &gce.InstanceGroupManager{Name: ref.Name, BaseInstanceName: "only-base"}, nil
			},
			fetchMigInstances: func(ref GceRef) ([]GceInstance, error) {
				t.Errorf("unexpected FetchMigInstances(%v)", ref)
				return nil, nil
			},
		}
		provider := NewCachingMigInfoProvider(cache, NewMigLister(cache), client, "project", 1, 0, false, false)

		got, err := provider.GetMigForInstance(ctx, GceRef{Project: "project", Zone: "us-test1", Name: "only-base-1234"})
		assert.ErrorIs(t, err, context.Canceled)
		assert.Nil(t, got)
		// Basename was still cached, and gate was reset due to cancellation.
		base, found := cache.GetMigBasename(migRef)
		assert.True(t, found)
		assert.Equal(t, "only-base", base)
		assert.True(t, cache.tryStartMigBasenameFallback("project", "us-test1"))
	})

	t.Run("mid-fallback context cancellation stops remaining MIGs and resets gate", func(t *testing.T) {
		for _, firstCallSucceeds := range []bool{false, true} {
			name := "cancel on failed first FetchMig"
			if firstCallSucceeds {
				name = "cancel after succeeded first FetchMig before second"
			}
			t.Run(name, func(t *testing.T) {
				migARef := GceRef{Project: "project", Zone: "us-test1", Name: "mig-a"}
				migBRef := GceRef{Project: "project", Zone: "us-test1", Name: "mig-b"}
				migA := &gceMig{gceRef: migARef}
				migB := &gceMig{gceRef: migBRef}
				cache := NewGceCache().WithMigs(map[GceRef]Mig{migARef: migA, migBRef: migB})

				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				fetchMigCalls := 0
				client := &mockAutoscalingGceClient{
					fetchMigs: fetchMigsConst(nil),
					fetchMig: func(ref GceRef) (*gce.InstanceGroupManager, error) {
						fetchMigCalls++
						if fetchMigCalls == 1 {
							cancel()
							if firstCallSucceeds {
								return &gce.InstanceGroupManager{Name: ref.Name, BaseInstanceName: "pool"}, nil
							}
							return nil, context.Canceled
						}
						return &gce.InstanceGroupManager{Name: ref.Name, BaseInstanceName: "pool-gpu"}, nil
					},
				}
				provider := NewCachingMigInfoProvider(cache, NewMigLister(cache), client, "project", 1, 0, false, false)

				instRef := GceRef{Project: "project", Zone: "us-test1", Name: "pool-gpu-1234"}
				got, err := provider.GetMigForInstance(ctx, instRef)
				assert.ErrorIs(t, err, context.Canceled)
				assert.Nil(t, got)
				assert.Equal(t, 1, fetchMigCalls, "should stop immediately after ctx cancellation without fetching second MIG")
				assert.False(t, cache.IsMigUnknownForInstance(context.Background(), instRef))

				// Next healthy caller retries because gate was reset.
				assert.True(t, cache.tryStartMigBasenameFallback("project", "us-test1"))
			})
		}
	})

	t.Run("mid-fallback rate limit records zone error and short-circuits remaining MIGs", func(t *testing.T) {
		migARef := GceRef{Project: "project", Zone: "us-test1", Name: "mig-a"}
		migBRef := GceRef{Project: "project", Zone: "us-test1", Name: "mig-b"}
		migCRef := GceRef{Project: "project", Zone: "us-test1", Name: "mig-c"}
		cache := NewGceCache().WithMigs(map[GceRef]Mig{
			migARef: &gceMig{gceRef: migARef},
			migBRef: &gceMig{gceRef: migBRef},
			migCRef: &gceMig{gceRef: migCRef},
		})

		lister := &filteringMigLister{cache: cache}
		fetchMigCalls := 0
		client := &mockAutoscalingGceClient{
			fetchMigs: fetchMigsConst(nil),
			fetchMig: func(GceRef) (*gce.InstanceGroupManager, error) {
				fetchMigCalls++
				return nil, errRateLimited
			},
		}
		provider := NewCachingMigInfoProvider(cache, lister, client, "project", 1, 0, false, false)

		got, err := provider.GetMigForInstance(context.Background(), GceRef{Project: "project", Zone: "us-test1", Name: "unknown-1234"})
		assert.NoError(t, err)
		assert.Nil(t, got)
		assert.Equal(t, 1, fetchMigCalls, "first rate limit error should stop remaining FetchMig calls in that zone")
		assert.Equal(t, 1, lister.handleCalls, "rate-limit break must prevent HandleMigIssue on remaining MIGs")
		assert.ErrorIs(t, cache.GetMigListingError("us-test1"), errRateLimited)
		assert.False(t, cache.tryStartMigBasenameFallback("project", "us-test1"), "rate-limit break keeps fallback gate closed")

		// Subsequent RefreshMigInfo in the same zone is short-circuited by migListingErrors with 0 FetchMig calls.
		err = provider.RefreshMigInfo(context.Background(), migBRef)
		assert.ErrorIs(t, err, errRateLimited)
		assert.Equal(t, 1, fetchMigCalls)
	})

	t.Run("same-zone cross-project isolation in populateMissingBasenames and rate-limit recording", func(t *testing.T) {
		proj1Ref := GceRef{Project: "project1", Zone: "us-test1", Name: "mig-p1"}
		proj2Ref := GceRef{Project: "project2", Zone: "us-test1", Name: "mig-p2"}
		proj1Mig := &gceMig{gceRef: proj1Ref}
		proj2Mig := &gceMig{gceRef: proj2Ref}
		inst1 := GceInstance{
			Instance: cloudprovider.Instance{Id: "gce://project1/us-test1/p1-base-1234"},
			Igm:      proj1Ref,
		}
		inst1Ref, err := GceRefFromProviderId(inst1.Id)
		assert.NoError(t, err)

		cache := NewGceCache().WithMigs(map[GceRef]Mig{
			proj1Ref: proj1Mig,
			proj2Ref: proj2Mig,
		}).WithMigInfoCacheWarm()

		var fetched []GceRef
		client := &mockAutoscalingGceClient{
			fetchMigs: fetchMigsConst(nil),
			fetchMig: func(ref GceRef) (*gce.InstanceGroupManager, error) {
				fetched = append(fetched, ref)
				if ref == proj2Ref {
					return nil, errRateLimited
				}
				return &gce.InstanceGroupManager{Name: ref.Name, BaseInstanceName: "p1-base"}, nil
			},
			fetchMigInstances: fetchMigInstancesConst([]GceInstance{inst1}),
		}
		provider := NewCachingMigInfoProvider(cache, NewMigLister(cache), client, "project1", 1, 0, false, true)

		// Lookup in project1 only fetches project1 MIGs and leaves project2's gate untouched.
		got, err := provider.GetMigForInstance(context.Background(), inst1Ref)
		assert.NoError(t, err)
		assert.Equal(t, proj1Mig, got)
		assert.Equal(t, []GceRef{proj1Ref}, fetched)
		assert.True(t, cache.tryStartMigBasenameFallback("project2", "us-test1"))

		// Rate limit on foreign project2 in multi-project mode does not poison zone-level migListingErrors for project1.
		err = provider.RefreshMigInfo(context.Background(), proj2Ref)
		assert.ErrorIs(t, err, errRateLimited)
		assert.Nil(t, cache.GetMigListingError("us-test1"))

		// Rate limit on default project1 in multi-project mode DOES record migListingErrors for project1,
		// short-circuits subsequent project1 fetches, and does NOT short-circuit foreign project2 fetches.
		fetched = nil
		client.fetchMig = func(ref GceRef) (*gce.InstanceGroupManager, error) {
			fetched = append(fetched, ref)
			if ref == proj1Ref {
				return nil, errRateLimited
			}
			return &gce.InstanceGroupManager{Name: ref.Name, BaseInstanceName: "p2-base"}, nil
		}
		err = provider.RefreshMigInfo(context.Background(), proj1Ref)
		assert.ErrorIs(t, err, errRateLimited)
		assert.ErrorIs(t, cache.GetMigListingError("us-test1"), errRateLimited)
		// Default project1 IS short-circuited without an extra FetchMig call.
		err = provider.RefreshMigInfo(context.Background(), proj1Ref)
		assert.ErrorIs(t, err, errRateLimited)
		// Foreign project2 is NOT short-circuited by project1's rate limit.
		err = provider.RefreshMigInfo(context.Background(), proj2Ref)
		assert.NoError(t, err)
		assert.Equal(t, []GceRef{proj1Ref, proj2Ref}, fetched)
	})

	t.Run("incomplete fallback avoids unknown-MIG poisoning across refresh, while 404 still marks unknown", func(t *testing.T) {
		err500 := &googleapi.Error{Code: http.StatusInternalServerError, Message: "backend error"}
		err404 := caerrors.NewAutoscalerError(caerrors.NodeGroupDoesNotExistError, "mig not found")

		testCases := []struct {
			name            string
			project         string
			multiProject    bool
			fetchErr        error
			wantUnknownMark bool
			wantRecover     bool
		}{
			{
				name:            "single-project 429",
				project:         "project1",
				multiProject:    false,
				fetchErr:        errRateLimited,
				wantUnknownMark: false,
				wantRecover:     true,
			},
			{
				name:            "foreign-project 429 in multi-project mode",
				project:         "project2",
				multiProject:    true,
				fetchErr:        errRateLimited,
				wantUnknownMark: false,
				wantRecover:     true,
			},
			{
				name:            "transient 500 error in single-project mode",
				project:         "project1",
				multiProject:    false,
				fetchErr:        err500,
				wantUnknownMark: false,
				wantRecover:     true,
			},
			{
				name:            "permanent 404 error allows unknown-MIG marking",
				project:         "project1",
				multiProject:    false,
				fetchErr:        err404,
				wantUnknownMark: true,
				wantRecover:     false,
			},
		}

		for _, tc := range testCases {
			t.Run(tc.name, func(t *testing.T) {
				migShortRef := GceRef{Project: tc.project, Zone: "us-test1", Name: "mig-short"}
				migLongRef := GceRef{Project: tc.project, Zone: "us-test1", Name: "mig-long"}
				migShort := &gceMig{gceRef: migShortRef}
				migLong := &gceMig{gceRef: migLongRef}

				instLong := GceInstance{
					Instance: cloudprovider.Instance{Id: fmt.Sprintf("gce://%s/us-test1/pool-gpu-abcd", tc.project)},
					Igm:      migLongRef,
				}
				instLongRef, err := GceRefFromProviderId(instLong.Id)
				assert.NoError(t, err)

				cache := NewGceCache().
					WithMigs(map[GceRef]Mig{migShortRef: migShort, migLongRef: migLong}).
					WithMigBaseName(map[GceRef]string{migShortRef: "pool"}).
					WithMigInfoCacheWarm()

				failing := true
				client := &mockAutoscalingGceClient{
					fetchMigs: fetchMigsConst(nil),
					fetchMig: func(ref GceRef) (*gce.InstanceGroupManager, error) {
						if failing {
							return nil, tc.fetchErr
						}
						return &gce.InstanceGroupManager{Name: ref.Name, BaseInstanceName: "pool-gpu"}, nil
					},
					fetchMigInstances: func(ref GceRef) ([]GceInstance, error) {
						if ref == migLongRef {
							return []GceInstance{instLong}, nil
						}
						return []GceInstance{}, nil
					},
				}
				provider := NewCachingMigInfoProvider(cache, NewMigLister(cache), client, "project1", 1, 0, false, tc.multiProject)

				got, err := provider.GetMigForInstance(context.Background(), instLongRef)
				assert.NoError(t, err)
				assert.Nil(t, got)
				assert.Equal(t, tc.wantUnknownMark, cache.IsMigUnknownForInstance(context.Background(), instLongRef))

				// Repeat lookup in same loop hits non-empty instances cache branch.
				got, err = provider.GetMigForInstance(context.Background(), instLongRef)
				assert.NoError(t, err)
				assert.Nil(t, got)
				assert.Equal(t, tc.wantUnknownMark, cache.IsMigUnknownForInstance(context.Background(), instLongRef))

				if tc.wantRecover {
					failing = false
					cache.InvalidateAllMigInstances(context.Background())
					cache.InvalidateMigListingErrors()
					got, err = provider.GetMigForInstance(context.Background(), instLongRef)
					assert.NoError(t, err)
					assert.Equal(t, migLong, got)
				}
			})
		}
	})

	t.Run("cold-cache FetchAllMigs rate limit breaks fallback with zero FetchMig calls and no unknown poisoning", func(t *testing.T) {
		migShortRef := GceRef{Project: "project", Zone: "us-test1", Name: "mig-short"}
		migLongRef := GceRef{Project: "project", Zone: "us-test1", Name: "mig-long"}
		migExtraRef := GceRef{Project: "project", Zone: "us-test1", Name: "mig-extra"}
		cache := NewGceCache().
			WithMigs(map[GceRef]Mig{
				migShortRef: &gceMig{gceRef: migShortRef},
				migLongRef:  &gceMig{gceRef: migLongRef},
				migExtraRef: &gceMig{gceRef: migExtraRef},
			}).
			WithMigBaseName(map[GceRef]string{migShortRef: "pool"})

		lister := &filteringMigLister{cache: cache}
		fetchMigsCalls := 0
		fetchMigCalls := 0
		client := &mockAutoscalingGceClient{
			fetchMigs: func(string) ([]*gce.InstanceGroupManager, error) {
				fetchMigsCalls++
				return nil, errRateLimited
			},
			fetchMig: func(GceRef) (*gce.InstanceGroupManager, error) {
				fetchMigCalls++
				return nil, fmt.Errorf("unexpected FetchMig when zone listing already rate-limited")
			},
			fetchMigInstances: fetchMigInstancesConst([]GceInstance{}),
		}
		provider := NewCachingMigInfoProvider(cache, lister, client, "project", 1, 0, false, false)

		instRef := GceRef{Project: "project", Zone: "us-test1", Name: "pool-gpu-1234"}
		got, err := provider.GetMigForInstance(context.Background(), instRef)
		assert.NoError(t, err)
		assert.Nil(t, got)
		assert.Equal(t, 1, fetchMigsCalls)
		assert.Equal(t, 0, fetchMigCalls)
		assert.Equal(t, 1, lister.handleCalls)
		assert.False(t, cache.IsMigUnknownForInstance(context.Background(), instRef))
		assert.False(t, cache.tryStartMigBasenameFallback("project", "us-test1"))
		base, found := cache.GetMigBasename(migShortRef)
		assert.True(t, found)
		assert.Equal(t, "pool", base)
	})

	t.Run("degraded zone does not block healthy zone lookup", func(t *testing.T) {
		degradedRef := GceRef{Project: "project", Zone: "zone-bad", Name: "mig-bad"}
		healthyRef := GceRef{Project: "project", Zone: "zone-good", Name: "mig-good"}
		healthyMig := &gceMig{gceRef: healthyRef}
		instGood := GceInstance{
			Instance: cloudprovider.Instance{Id: "gce://project/zone-good/good-base-1234"},
			Igm:      healthyRef,
		}
		instGoodRef, err := GceRefFromProviderId(instGood.Id)
		assert.NoError(t, err)

		cache := NewGceCache().
			WithMigs(map[GceRef]Mig{
				degradedRef: &gceMig{gceRef: degradedRef},
				healthyRef:  healthyMig,
			}).
			WithMigInfoCacheWarm()
		cache.SetMigListingError("zone-bad", errRateLimited)

		var fetched []GceRef
		client := &mockAutoscalingGceClient{
			fetchMigs: fetchMigsConst(nil),
			fetchMig: func(ref GceRef) (*gce.InstanceGroupManager, error) {
				fetched = append(fetched, ref)
				if ref == healthyRef {
					return &gce.InstanceGroupManager{Name: ref.Name, BaseInstanceName: "good-base"}, nil
				}
				return nil, fmt.Errorf("unexpected FetchMig for degraded zone %v", ref)
			},
			fetchMigInstances: fetchMigInstancesConst([]GceInstance{instGood}),
		}
		provider := NewCachingMigInfoProvider(cache, NewMigLister(cache), client, "project", 1, 0, false, false)

		got, err := provider.GetMigForInstance(context.Background(), instGoodRef)
		assert.NoError(t, err)
		assert.Equal(t, healthyMig, got)
		assert.Equal(t, []GceRef{healthyRef}, fetched)
	})
}

func TestMigInfoProviderConcurrency(t *testing.T) {
	ctx := context.Background()
	migARef := GceRef{Project: "project", Zone: "us-test1", Name: "mig-a"}
	migBRef := GceRef{Project: "project", Zone: "us-test1", Name: "mig-b"}
	migA := &gceMig{gceRef: migARef}
	migB := &gceMig{gceRef: migBRef}
	instA := GceInstance{
		Instance: cloudprovider.Instance{Id: "gce://project/us-test1/base-a-1234"},
		Igm:      migARef,
	}
	instARef, err := GceRefFromProviderId(instA.Id)
	assert.NoError(t, err)

	igmA := &gce.InstanceGroupManager{
		Name:             migARef.Name,
		BaseInstanceName: "base-a",
		TargetSize:       1,
		Status:           &gce.InstanceGroupManagerStatus{IsStable: true},
		CurrentActions:   &gce.InstanceGroupManagerActionsSummary{},
	}
	igmB := &gce.InstanceGroupManager{
		Name:             migBRef.Name,
		BaseInstanceName: "base-b",
		Status:           &gce.InstanceGroupManagerStatus{IsStable: true},
		CurrentActions:   &gce.InstanceGroupManagerActionsSummary{},
	}

	cache := NewGceCache().WithMigs(map[GceRef]Mig{migARef: migA, migBRef: migB})
	client := &mockAutoscalingGceClient{
		fetchMigs: func(zone string) ([]*gce.InstanceGroupManager, error) {
			return []*gce.InstanceGroupManager{igmA, igmB}, nil
		},
		fetchMig: func(ref GceRef) (*gce.InstanceGroupManager, error) {
			if ref == migARef {
				return igmA, nil
			}
			return igmB, nil
		},
		fetchMigInstances: func(ref GceRef) ([]GceInstance, error) {
			if ref == migARef {
				return []GceInstance{instA}, nil
			}
			return nil, nil
		},
		fetchAllInstances: func(project, zone, filter string) ([]GceInstance, error) {
			return []GceInstance{instA}, nil
		},
	}
	provider := NewCachingMigInfoProvider(cache, NewMigLister(cache), client, "project", 2, 0, true, false)

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for j := 0; j < 25; j++ {
				switch id % 4 {
				case 0:
					_, _ = provider.GetMigForInstance(ctx, instARef)
				case 1:
					_ = provider.RegenerateMigInstancesCache(ctx)
				case 2:
					_, _ = provider.GetMigBasename(ctx, migARef)
					_ = provider.RefreshMigInfo(ctx, migBRef)
				case 3:
					cache.UnregisterMig(ctx, migB)
					cache.RegisterMig(ctx, migB)
					cache.DropMigBasenamesForUnregisteredMigs()
				}
			}
		}(i)
	}
	wg.Wait()
}
