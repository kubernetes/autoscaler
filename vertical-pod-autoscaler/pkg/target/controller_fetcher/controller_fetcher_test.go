/*
Copyright 2019 The Kubernetes Authors.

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

package controllerfetcher

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	autoscalingv1 "k8s.io/api/autoscaling/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	utilcache "k8s.io/apimachinery/pkg/util/cache"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/restmapper"
	scalefake "k8s.io/client-go/scale/fake"
	core "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/cache"
	clocktesting "k8s.io/utils/clock/testing"
)

const (
	testNamespace             = "test-namespace"
	testDeployment            = "test-deployment"
	testReplicaSet            = "test-rs"
	testStatefulSet           = "test-statefulset"
	testDaemonSet             = "test-daemonset"
	testCronJob               = "test-cronjob"
	testJob                   = "test-job"
	testReplicationController = "test-rc"
)

var (
	wellKnownControllers = []wellKnownController{daemonSet, deployment, replicaSet, statefulSet, replicationController, job, cronJob}
	trueVar              = true
)

// simpleControllerFetcher builds isolated informer stores and fake clients for
// testing well-known controllers and resources with or without scale support.
func simpleControllerFetcher() *controllerFetcher {
	f := controllerFetcher{}
	f.kubeClient = fake.NewClientset()
	f.informersMap = make(map[wellKnownController]cache.SharedIndexInformer)
	f.scaleSubresourceCacheStorage = newControllerCacheStorage(time.Second, time.Minute, 0.1)
	f.ownerLookupFailures = utilcache.NewLRUExpireCache(1000)
	versioned := map[string][]metav1.APIResource{
		"Foo": {
			{Kind: "NotScalingResource", Name: "iCanNotScale", Group: "foo"},
			{Kind: "ScalingResource", Name: "iCanScale", Group: "foo"},
		},
	}
	fakeMapper := []*restmapper.APIGroupResources{
		{
			Group: metav1.APIGroup{
				Name:     "Foo",
				Versions: []metav1.GroupVersionForDiscovery{{GroupVersion: "Foo", Version: "Foo"}},
			},
			VersionedResources: versioned,
		},
	}
	mapper := restmapper.NewDiscoveryRESTMapper(fakeMapper)
	f.mapper = mapper

	scaleNamespacer := &scalefake.FakeScaleClient{}
	f.scaleNamespacer = scaleNamespacer

	// return not found if it tries to find the scale subresource on iCanNotScale
	scaleNamespacer.AddReactor("get", "iCanNotScale", func(action core.Action) (handled bool, ret runtime.Object, err error) {
		groupResource := schema.GroupResource{}
		err = apierrors.NewNotFound(groupResource, "Foo")
		return true, nil, err
	})

	// resource that can scale
	scaleNamespacer.AddReactor("get", "iCanScale", func(action core.Action) (handled bool, ret runtime.Object, err error) {
		ret = &autoscalingv1.Scale{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "Scaler",
				Namespace: "foo",
			},
			Spec: autoscalingv1.ScaleSpec{
				Replicas: 5,
			},
			Status: autoscalingv1.ScaleStatus{
				Replicas: 5,
			},
		}
		return true, ret, nil
	})

	for _, kind := range wellKnownControllers {
		f.informersMap[kind] = cache.NewSharedIndexInformer(
			&cache.ListWatch{},
			nil,
			time.Duration(-1),
			cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc})
	}
	return &f
}

func addController(t *testing.T, controller *controllerFetcher, obj runtime.Object) {
	kind := wellKnownController(obj.GetObjectKind().GroupVersionKind().Kind)
	_, ok := controller.informersMap[kind]
	if ok {
		err := controller.informersMap[kind].GetStore().Add(obj)
		assert.NoError(t, err)
	}
}

// TestControllerFetcher checks ownership traversal, unsupported owners and cycles.
func TestControllerFetcher(t *testing.T) {
	type testCase struct {
		name          string
		key           *ControllerKeyWithAPIVersion
		objects       []runtime.Object
		expectedKey   *ControllerKeyWithAPIVersion
		expectedError error
	}
	for _, tc := range []testCase{
		{
			name:          "nils",
			key:           nil,
			expectedKey:   nil,
			expectedError: nil,
		},
		{
			name: "deployment doesn't exist",
			key: &ControllerKeyWithAPIVersion{ControllerKey: ControllerKey{
				Name: testDeployment, Kind: "Deployment", Namespace: testNamespace}},
			expectedKey:   nil,
			expectedError: apierrors.NewNotFound(schema.GroupResource{Group: "apps", Resource: "deployments"}, testDeployment),
		},
		{
			name: "deployment no parent",
			key: &ControllerKeyWithAPIVersion{ControllerKey: ControllerKey{
				Name: testDeployment, Kind: "Deployment", Namespace: testNamespace}},
			objects: []runtime.Object{&appsv1.Deployment{
				TypeMeta: metav1.TypeMeta{
					Kind: "Deployment",
				},
				ObjectMeta: metav1.ObjectMeta{
					Name:      testDeployment,
					Namespace: testNamespace,
				},
			}},
			expectedKey: &ControllerKeyWithAPIVersion{ControllerKey: ControllerKey{
				Name: testDeployment, Kind: "Deployment", Namespace: testNamespace}}, // Deployment has no parent
			expectedError: nil,
		},
		{
			name: "deployment with parent",
			key: &ControllerKeyWithAPIVersion{ControllerKey: ControllerKey{
				Name: testReplicaSet, Kind: "ReplicaSet", Namespace: testNamespace}},
			objects: []runtime.Object{&appsv1.Deployment{
				TypeMeta: metav1.TypeMeta{
					Kind: "Deployment",
				},
				ObjectMeta: metav1.ObjectMeta{
					Name:      testDeployment,
					Namespace: testNamespace,
				},
			}, &appsv1.ReplicaSet{
				TypeMeta: metav1.TypeMeta{
					Kind: "ReplicaSet",
				},
				ObjectMeta: metav1.ObjectMeta{
					Name:      testReplicaSet,
					Namespace: testNamespace,
					OwnerReferences: []metav1.OwnerReference{
						{
							Controller: &trueVar,
							Kind:       "Deployment",
							Name:       testDeployment,
						},
					},
				},
			}},
			expectedKey: &ControllerKeyWithAPIVersion{ControllerKey: ControllerKey{
				Name: testDeployment, Kind: "Deployment", Namespace: testNamespace}}, // Deployment has no parent
			expectedError: nil,
		},
		{
			name: "StatefulSet",
			key: &ControllerKeyWithAPIVersion{ControllerKey: ControllerKey{
				Name: testStatefulSet, Kind: "StatefulSet", Namespace: testNamespace}},
			objects: []runtime.Object{&appsv1.StatefulSet{
				TypeMeta: metav1.TypeMeta{
					Kind: "StatefulSet",
				},
				ObjectMeta: metav1.ObjectMeta{
					Name:      testStatefulSet,
					Namespace: testNamespace,
				},
			}},
			expectedKey: &ControllerKeyWithAPIVersion{ControllerKey: ControllerKey{
				Name: testStatefulSet, Kind: "StatefulSet", Namespace: testNamespace}}, // StatefulSet has no parent
			expectedError: nil,
		},
		{
			name: "DaemonSet",
			key: &ControllerKeyWithAPIVersion{ControllerKey: ControllerKey{
				Name: testDaemonSet, Kind: "DaemonSet", Namespace: testNamespace}},
			objects: []runtime.Object{&appsv1.DaemonSet{
				TypeMeta: metav1.TypeMeta{
					Kind: "DaemonSet",
				},
				ObjectMeta: metav1.ObjectMeta{
					Name:      testDaemonSet,
					Namespace: testNamespace,
				},
			}},
			expectedKey: &ControllerKeyWithAPIVersion{ControllerKey: ControllerKey{
				Name: testDaemonSet, Kind: "DaemonSet", Namespace: testNamespace}}, // DaemonSet has no parent
			expectedError: nil,
		},
		{
			name: "CronJob",
			key: &ControllerKeyWithAPIVersion{ControllerKey: ControllerKey{
				Name: testJob, Kind: "Job", Namespace: testNamespace}},
			objects: []runtime.Object{&batchv1.Job{
				TypeMeta: metav1.TypeMeta{
					Kind: "Job",
				},
				ObjectMeta: metav1.ObjectMeta{
					Name:      testJob,
					Namespace: testNamespace,
					OwnerReferences: []metav1.OwnerReference{
						{
							Controller: &trueVar,
							Kind:       "CronJob",
							Name:       testCronJob,
						},
					},
				},
			}, &batchv1.CronJob{
				TypeMeta: metav1.TypeMeta{
					Kind: "CronJob",
				},
				ObjectMeta: metav1.ObjectMeta{
					Name:      testCronJob,
					Namespace: testNamespace,
				},
			}},
			expectedKey: &ControllerKeyWithAPIVersion{ControllerKey: ControllerKey{
				Name: testCronJob, Kind: "CronJob", Namespace: testNamespace}}, // CronJob has no parent
			expectedError: nil,
		},
		{
			name: "CronJob no parent",
			key: &ControllerKeyWithAPIVersion{ControllerKey: ControllerKey{
				Name: testCronJob, Kind: "CronJob", Namespace: testNamespace}},
			objects: []runtime.Object{&batchv1.CronJob{
				TypeMeta: metav1.TypeMeta{
					Kind: "CronJob",
				},
				ObjectMeta: metav1.ObjectMeta{
					Name:      testCronJob,
					Namespace: testNamespace,
				},
			}},
			expectedKey: &ControllerKeyWithAPIVersion{ControllerKey: ControllerKey{
				Name: testCronJob, Kind: "CronJob", Namespace: testNamespace}}, // CronJob has no parent
			expectedError: nil,
		},
		{
			name: "rc no parent",
			key: &ControllerKeyWithAPIVersion{ControllerKey: ControllerKey{
				Name: testReplicationController, Kind: "ReplicationController", Namespace: testNamespace}},
			objects: []runtime.Object{&corev1.ReplicationController{
				TypeMeta: metav1.TypeMeta{
					Kind: "ReplicationController",
				},
				ObjectMeta: metav1.ObjectMeta{
					Name:      testReplicationController,
					Namespace: testNamespace,
				},
			}},
			expectedKey: &ControllerKeyWithAPIVersion{ControllerKey: ControllerKey{
				Name: testReplicationController, Kind: "ReplicationController", Namespace: testNamespace}}, // ReplicationController has no parent
			expectedError: nil,
		},
		{
			name: "deployment cycle in ownership",
			key: &ControllerKeyWithAPIVersion{ControllerKey: ControllerKey{
				Name: testDeployment, Kind: "Deployment", Namespace: testNamespace}},
			objects: []runtime.Object{&appsv1.Deployment{
				TypeMeta: metav1.TypeMeta{
					Kind: "Deployment",
				},
				ObjectMeta: metav1.ObjectMeta{
					Name:      testDeployment,
					Namespace: testNamespace,
					// Deployment points to itself
					OwnerReferences: []metav1.OwnerReference{
						{
							Controller: &trueVar,
							Kind:       "Deployment",
							Name:       testDeployment,
						},
					},
				},
			}},
			expectedKey:   nil,
			expectedError: errors.New("cycle detected in ownership chain"),
		},
		{
			name: "deployment, parent with no scale subresource",
			key: &ControllerKeyWithAPIVersion{ControllerKey: ControllerKey{
				Name: testDeployment, Kind: "Deployment", Namespace: testNamespace}},
			objects: []runtime.Object{&appsv1.Deployment{
				TypeMeta: metav1.TypeMeta{
					Kind: "Deployment",
				},
				ObjectMeta: metav1.ObjectMeta{
					Name:      testDeployment,
					Namespace: testNamespace,
					// Parent that does not support scale subresource and is not well known
					OwnerReferences: []metav1.OwnerReference{
						{
							APIVersion: "Foo/Foo",
							Controller: &trueVar,
							Kind:       "NotScalingResource",
							Name:       "iCanNotScale",
						},
					},
				},
			}},
			expectedKey: &ControllerKeyWithAPIVersion{ControllerKey: ControllerKey{
				Name: testDeployment, Kind: "Deployment", Namespace: testNamespace}}, // Parent does not support scale subresource so should return itself
			expectedError: nil,
		},
		{
			name: "deployment, parent not well known with scale subresource",
			key: &ControllerKeyWithAPIVersion{ControllerKey: ControllerKey{
				Name: testDeployment, Kind: "Deployment", Namespace: testNamespace}},
			objects: []runtime.Object{&appsv1.Deployment{
				TypeMeta: metav1.TypeMeta{
					Kind: "Deployment",
				},
				ObjectMeta: metav1.ObjectMeta{
					Name:      testDeployment,
					Namespace: testNamespace,
					// Parent that support scale subresource and is not well known
					OwnerReferences: []metav1.OwnerReference{
						{
							APIVersion: "Foo/Foo",
							Controller: &trueVar,
							Kind:       "ScalingResource",
							Name:       "iCanScale",
						},
					},
				},
			}},
			expectedKey: &ControllerKeyWithAPIVersion{ControllerKey: ControllerKey{
				Name: "iCanScale", Kind: "ScalingResource", Namespace: testNamespace}, ApiVersion: "Foo/Foo"}, // Parent supports scale subresource so it is returned
			expectedError: nil,
		},
		{
			name: "pod, parent is node",
			key: &ControllerKeyWithAPIVersion{ControllerKey: ControllerKey{
				Name: testDeployment, Kind: "Deployment", Namespace: testNamespace}},
			objects: []runtime.Object{&appsv1.Deployment{
				TypeMeta: metav1.TypeMeta{
					Kind: "Deployment",
				},
				ObjectMeta: metav1.ObjectMeta{
					Name:      testDeployment,
					Namespace: testNamespace,
					// Parent is a node
					OwnerReferences: []metav1.OwnerReference{
						{
							APIVersion: "v1",
							Controller: &trueVar,
							Kind:       "Node",
							Name:       "node",
						},
					},
				},
			}},
			expectedKey:   nil,
			expectedError: fmt.Errorf("unhandled targetRef v1 / Node / node, last error %w", ErrNodeInvalidOwner),
		},
		{
			name: "custom resource with no scale subresource",
			key: &ControllerKeyWithAPIVersion{
				ApiVersion: "Foo/Foo", ControllerKey: ControllerKey{
					Name: "iCanNotScale", Kind: "NotScalingResource", Namespace: testNamespace},
			},
			objects:       []runtime.Object{},
			expectedKey:   nil, // Pod owner does not support scale subresource so should return nil"
			expectedError: nil,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := simpleControllerFetcher()
			for _, obj := range tc.objects {
				addController(t, f, obj)
			}
			topMostWellKnownOrScalableController, err := f.FindTopMostWellKnownOrScalable(context.Background(), tc.key)
			if tc.expectedKey == nil {
				assert.Nil(t, topMostWellKnownOrScalableController)
			} else {
				assert.Equal(t, tc.expectedKey, topMostWellKnownOrScalableController)
			}
			if tc.expectedError == nil {
				assert.Nil(t, err)
			} else {
				assert.Equal(t, tc.expectedError, err)
			}
		})
	}
}

// TestWellKnownControllerCacheLookup verifies that each supported kind uses a
// cache hit locally and recovers a miss with one correctly addressed API read.
func TestWellKnownControllerCacheLookup(t *testing.T) {
	meta := metav1.ObjectMeta{Name: "controller", Namespace: testNamespace, UID: "owner-uid"}
	for _, tc := range []struct {
		kind       wellKnownController
		apiVersion string
		resource   string
		object     runtime.Object
	}{
		{daemonSet, "apps/v1", "daemonsets", &appsv1.DaemonSet{ObjectMeta: meta}},
		{deployment, "apps/v1", "deployments", &appsv1.Deployment{ObjectMeta: meta}},
		{statefulSet, "apps/v1", "statefulsets", &appsv1.StatefulSet{ObjectMeta: meta}},
		{replicaSet, "apps/v1", "replicasets", &appsv1.ReplicaSet{ObjectMeta: meta}},
		{job, "batch/v1", "jobs", &batchv1.Job{ObjectMeta: meta}},
		{cronJob, "batch/v1", "cronjobs", &batchv1.CronJob{ObjectMeta: meta}},
		{replicationController, "v1", "replicationcontrollers", &corev1.ReplicationController{ObjectMeta: meta}},
		{deployment, "extensions/v1beta1", "deployments", &appsv1.Deployment{ObjectMeta: meta}},
		{daemonSet, "extensions/v1beta1", "daemonsets", &appsv1.DaemonSet{ObjectMeta: meta}},
		{replicaSet, "extensions/v1beta1", "replicasets", &appsv1.ReplicaSet{ObjectMeta: meta}},
	} {
		for _, cached := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/%s/cached=%t", tc.kind, tc.apiVersion, cached), func(t *testing.T) {
				client := fake.NewClientset(tc.object)
				f := simpleControllerFetcher()
				f.kubeClient = client
				store := f.informersMap[tc.kind].GetStore()
				if cached {
					require.NoError(t, store.Add(tc.object))
				}
				key := &ControllerKeyWithAPIVersion{
					ControllerKey: ControllerKey{Namespace: meta.Namespace, Name: meta.Name, Kind: string(tc.kind)},
					ApiVersion:    tc.apiVersion,
					UID:           meta.UID,
				}
				parent, err := f.FindTopMostWellKnownOrScalable(context.Background(), key)
				require.NoError(t, err)
				require.Equal(t, key, parent)
				if cached {
					require.Empty(t, client.Actions())
				} else {
					actions := client.Actions()
					require.Len(t, actions, 1)
					require.True(t, actions[0].Matches("get", tc.resource))
					require.Equal(t, meta.Namespace, actions[0].GetNamespace())
					require.Equal(t, meta.Name, actions[0].(core.GetAction).GetName())
					require.Empty(t, store.List(), "fallback must not populate the informer")
				}
			})
		}
	}
}

// TestJobControllerOwnershipChain verifies Job-to-CronJob resolution with lag at
// either informer and rejects deleted or replaced owners at both ownership hops.
func TestJobControllerOwnershipChain(t *testing.T) {
	for _, tc := range []struct {
		name       string
		cachedJob  bool
		cachedCron bool
		mismatch   wellKnownController
		deleted    wellKnownController
	}{
		{name: "both owners cached", cachedJob: true, cachedCron: true},
		{name: "Job cache lags", cachedCron: true},
		{name: "CronJob cache lags", cachedJob: true},
		{name: "both caches lag"},
		{name: "replaced Job in API", cachedCron: true, mismatch: job},
		{name: "replaced CronJob in API", cachedJob: true, mismatch: cronJob},
		{name: "replaced Job in cache", cachedJob: true, cachedCron: true, mismatch: job},
		{name: "replaced CronJob in cache", cachedJob: true, cachedCron: true, mismatch: cronJob},
		{name: "deleted Job", cachedCron: true, deleted: job},
		{name: "deleted CronJob", cachedJob: true, deleted: cronJob},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cron := &batchv1.CronJob{ObjectMeta: metav1.ObjectMeta{
				Namespace: testNamespace, Name: testCronJob, UID: "cron-uid",
			}}
			jobObj := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{
				Namespace: testNamespace, Name: testJob, UID: "job-uid",
				OwnerReferences: []metav1.OwnerReference{{APIVersion: "batch/v1", Kind: "CronJob",
					Name: cron.Name, UID: cron.UID, Controller: &trueVar}},
			}}
			key := &ControllerKeyWithAPIVersion{
				ControllerKey: ControllerKey{Namespace: testNamespace, Kind: "Job", Name: testJob},
				ApiVersion:    "batch/v1", UID: jobObj.UID,
			}
			client := fake.NewClientset(jobObj, cron)
			f := simpleControllerFetcher()
			f.kubeClient = client
			if tc.mismatch == job {
				jobObj.UID = "replacement-uid"
			}
			if tc.mismatch == cronJob {
				cron.UID = "replacement-uid"
			}
			for kind, obj := range map[wellKnownController]runtime.Object{job: jobObj, cronJob: cron} {
				cached := kind == job && tc.cachedJob || kind == cronJob && tc.cachedCron
				// Both stores contain the replacement; an old owner reference
				// must be rejected even after checking the API.
				meta, err := apimeta.Accessor(obj)
				require.NoError(t, err)
				resource := "jobs"
				if kind == cronJob {
					resource = "cronjobs"
				}
				require.NoError(t, client.Tracker().Update(batchv1.SchemeGroupVersion.WithResource(resource), obj, meta.GetNamespace()))
				if cached {
					require.NoError(t, f.informersMap[kind].GetStore().Add(obj))
				}
			}
			if tc.deleted != "" {
				resource, name := "jobs", testJob
				if tc.deleted == cronJob {
					resource, name = "cronjobs", testCronJob
				}
				require.NoError(t, client.Tracker().Delete(batchv1.SchemeGroupVersion.WithResource(resource), testNamespace, name))
			}
			parent, err := f.FindTopMostWellKnownOrScalable(context.Background(), key)
			if tc.deleted != "" {
				require.True(t, apierrors.IsNotFound(err), "expected deletion error, got %v", err)
				require.Nil(t, parent)
				require.Len(t, client.Actions(), 1)
				return
			}
			if tc.mismatch != "" {
				require.ErrorContains(t, err, "has UID \"replacement-uid\", expected")
				require.Nil(t, parent)
				require.Len(t, client.Actions(), 1, "a mismatched UID must be checked once against the API")
				return
			}
			require.NoError(t, err)
			require.Equal(t, &ControllerKeyWithAPIVersion{
				ControllerKey: ControllerKey{Namespace: testNamespace, Kind: "CronJob", Name: testCronJob},
				ApiVersion:    "batch/v1", UID: cron.UID,
			}, parent)
			wantGets := 0
			if !tc.cachedJob {
				wantGets++
			}
			if !tc.cachedCron {
				wantGets++
			}
			require.Len(t, client.Actions(), wantGets)
		})
	}
}

// TestWellKnownControllerCacheIdentity distinguishes stale object identity from
// stale metadata. Only a missing entry or a different expected UID warrants a GET.
func TestWellKnownControllerCacheIdentity(t *testing.T) {
	for _, kind := range []wellKnownController{job, cronJob} {
		for _, tc := range []struct {
			name      string
			cachedUID types.UID
			ownerUID  types.UID
			apiUID    types.UID
			wantGet   bool
			wantError string
		}{
			{name: "old cache entry with current owner in API", cachedUID: "old-uid", ownerUID: "current-uid", apiUID: "current-uid", wantGet: true},
			{name: "replacement in cache and API", cachedUID: "current-uid", ownerUID: "old-uid", apiUID: "current-uid", wantGet: true, wantError: "has UID"},
			{name: "different cached owner deleted from API", cachedUID: "old-uid", ownerUID: "current-uid", wantGet: true, wantError: "not found"},
			{name: "matching UID with newer metadata in API", cachedUID: "current-uid", ownerUID: "current-uid", apiUID: "current-uid"},
			{name: "matching UID with replacement in API", cachedUID: "old-uid", ownerUID: "old-uid", apiUID: "current-uid"},
			{name: "matching UID with deleted owner in API", cachedUID: "old-uid", ownerUID: "old-uid"},
			{name: "target reference without UID", cachedUID: "old-uid", apiUID: "current-uid"},
		} {
			t.Run(string(kind)+"/"+tc.name, func(t *testing.T) {
				meta := metav1.ObjectMeta{
					Namespace: testNamespace,
					Name:      "controller",
					UID:       tc.cachedUID,
					OwnerReferences: []metav1.OwnerReference{
						{
							APIVersion: "batch/v1",
							Kind:       "CronJob",
							Name:       "cached-parent",
							UID:        "cached-parent-uid",
							Controller: new(true),
						},
					},
				}
				var cached runtime.Object = &batchv1.Job{ObjectMeta: meta}
				resource := "jobs"
				if kind == cronJob {
					cached = &batchv1.CronJob{ObjectMeta: meta}
					resource = "cronjobs"
				}
				client := fake.NewClientset()
				if tc.apiUID != "" {
					live := cached.DeepCopyObject()
					liveMeta, err := apimeta.Accessor(live)
					require.NoError(t, err)
					liveMeta.SetUID(tc.apiUID)
					liveMeta.GetOwnerReferences()[0].Name = "api-parent"
					require.NoError(t, client.Tracker().Create(batchv1.SchemeGroupVersion.WithResource(resource), live, testNamespace))
				}
				f := simpleControllerFetcher()
				f.kubeClient = client
				store := f.informersMap[kind].GetStore()
				require.NoError(t, store.Add(cached))
				cachedBeforeLookup := cached.DeepCopyObject()
				parent, err := f.getParentOfController(context.Background(), ControllerKeyWithAPIVersion{
					ControllerKey: ControllerKey{Namespace: meta.Namespace, Name: meta.Name, Kind: string(kind)},
					ApiVersion:    "batch/v1",
					UID:           tc.ownerUID,
				})
				if tc.wantError != "" {
					require.ErrorContains(t, err, tc.wantError)
					require.Nil(t, parent)
				} else {
					require.NoError(t, err)
					require.NotNil(t, parent)
					wantParent := "cached-parent"
					if tc.wantGet {
						wantParent = "api-parent"
					}
					require.Equal(t, wantParent, parent.Name)
				}
				if tc.wantGet {
					require.Len(t, client.Actions(), 1)
					action := client.Actions()[0]
					require.True(t, action.Matches("get", resource))
					require.Equal(t, meta.Namespace, action.GetNamespace())
					require.Equal(t, meta.Name, action.(core.GetAction).GetName())
				} else {
					require.Empty(t, client.Actions())
				}
				require.Equal(t, []any{cached}, store.List(), "fallback must not replace the cached object")
				require.Equal(t, cachedBeforeLookup, cached)
			})
		}
	}
}

// TestScaleControllerOwnerUID permits omitted or matching UIDs and rejects
// same-name replacements returned by a scale subresource.
func TestScaleControllerOwnerUID(t *testing.T) {
	for _, uid := range []types.UID{"", "scale-uid", "deleted-uid"} {
		t.Run(string(uid), func(t *testing.T) {
			f := simpleControllerFetcher()
			f.scaleNamespacer.(*scalefake.FakeScaleClient).PrependReactor("get", "iCanScale", func(core.Action) (bool, runtime.Object, error) {
				return true, &autoscalingv1.Scale{ObjectMeta: metav1.ObjectMeta{UID: "scale-uid"}}, nil
			})
			key := &ControllerKeyWithAPIVersion{
				ControllerKey: ControllerKey{Namespace: testNamespace, Kind: "ScalingResource", Name: "iCanScale"},
				ApiVersion:    "Foo/Foo", UID: uid,
			}
			for range 2 {
				parent, err := f.FindTopMostWellKnownOrScalable(context.Background(), key)
				if uid == "deleted-uid" {
					require.ErrorContains(t, err, "has UID \"scale-uid\", expected \"deleted-uid\"")
					require.Nil(t, parent)
					continue
				}
				require.NoError(t, err)
				require.Equal(t, key, parent)
			}
			require.Len(t, f.scaleNamespacer.(*scalefake.FakeScaleClient).Actions(), 1)
		})
	}
}

// TestWellKnownControllerAPIErrors verifies that fallback preserves API failures
// and cancellation without retrying or returning a successful parent lookup.
func TestWellKnownControllerAPIErrors(t *testing.T) {
	for _, kind := range []wellKnownController{job, cronJob} {
		resource := "jobs"
		if kind == cronJob {
			resource = "cronjobs"
		}
		gr := schema.GroupResource{Group: "batch", Resource: resource}
		for _, apiErr := range []error{
			apierrors.NewNotFound(gr, "deleted-owner"),
			apierrors.NewForbidden(gr, "owner", errors.New("denied")),
			apierrors.NewInternalError(errors.New("API unavailable")),
			apierrors.NewTimeoutError("request timed out", 1),
			context.Canceled,
		} {
			for _, cached := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/cached=%t/%s", kind, cached, apiErr), func(t *testing.T) {
					client := fake.NewClientset()
					client.PrependReactor("get", resource, func(core.Action) (bool, runtime.Object, error) {
						return true, nil, apiErr
					})
					f := simpleControllerFetcher()
					f.kubeClient = client
					if cached {
						meta := metav1.ObjectMeta{Namespace: testNamespace, Name: "owner", UID: "old-uid"}
						var obj runtime.Object = &batchv1.Job{ObjectMeta: meta}
						if kind == cronJob {
							obj = &batchv1.CronJob{ObjectMeta: meta}
						}
						require.NoError(t, f.informersMap[kind].GetStore().Add(obj))
					}
					for range 2 {
						parent, err := f.FindTopMostWellKnownOrScalable(context.Background(), &ControllerKeyWithAPIVersion{
							ControllerKey: ControllerKey{Namespace: testNamespace, Kind: string(kind), Name: "owner"},
							ApiVersion:    "batch/v1",
							UID:           "current-uid",
						})
						require.ErrorIs(t, err, apiErr)
						require.Nil(t, parent)
					}
					wantGets := 2
					if apierrors.IsNotFound(apiErr) {
						wantGets = 1
					}
					require.Len(t, client.Actions(), wantGets, "only NotFound responses should be cached")
				})
			}
		}
	}
}

func TestControllerKindInAnotherAPIGroup(t *testing.T) {
	for _, tc := range []struct {
		kind     string
		group    string
		resource string
		object   runtime.Object
	}{
		{"Job", "batch.volcano.sh", "jobs", &batchv1.Job{}},
		{"StatefulSet", "apps.kruise.io", "statefulsets", &appsv1.StatefulSet{}},
	} {
		for _, cached := range []bool{false, true} {
			for _, scalable := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/cached=%t/scalable=%t", tc.group, cached, scalable), func(t *testing.T) {
					f := simpleControllerFetcher()
					key := &ControllerKeyWithAPIVersion{
						ControllerKey: ControllerKey{Namespace: testNamespace, Kind: tc.kind, Name: "owner"},
						ApiVersion:    tc.group + "/v1",
						UID:           "owner-uid",
					}
					if cached {
						obj := tc.object.DeepCopyObject()
						meta, err := apimeta.Accessor(obj)
						require.NoError(t, err)
						meta.SetNamespace(key.Namespace)
						meta.SetName(key.Name)
						meta.SetUID(key.UID)
						require.NoError(t, f.informersMap[wellKnownController(tc.kind)].GetStore().Add(obj))
					}
					gv := schema.GroupVersion{Group: tc.group, Version: "v1"}
					mapper := apimeta.NewDefaultRESTMapper([]schema.GroupVersion{gv})
					mapper.Add(gv.WithKind(tc.kind), apimeta.RESTScopeNamespace)
					f.mapper = mapper
					scaleClient := f.scaleNamespacer.(*scalefake.FakeScaleClient)
					scaleClient.PrependReactor("get", tc.resource, func(core.Action) (bool, runtime.Object, error) {
						if !scalable {
							return true, nil, apierrors.NewNotFound(gv.WithResource(tc.resource).GroupResource(), key.Name)
						}
						return true, &autoscalingv1.Scale{ObjectMeta: metav1.ObjectMeta{UID: key.UID}}, nil
					})
					for range 3 {
						parent, err := f.FindTopMostWellKnownOrScalable(context.Background(), key)
						require.NoError(t, err)
						if scalable {
							require.Equal(t, key, parent)
						} else {
							require.Nil(t, parent)
						}
					}
					require.Empty(t, f.kubeClient.(*fake.Clientset).Actions(), "custom kinds must never read the built-in API")
					require.Len(t, scaleClient.Actions(), 1, "scale results, including NotFound, must remain cached")
					require.Equal(t, gv.WithResource(tc.resource).GroupResource(), scaleClient.Actions()[0].GetResource().GroupResource())
				})
			}
		}
	}
}

func TestScaleControllerRefreshesStaleUID(t *testing.T) {
	gr := schema.GroupResource{Group: "Foo", Resource: "iCanScale"}
	for _, tc := range []struct {
		name      string
		uid       types.UID
		liveUID   types.UID
		apiErr    error
		wantError string
		wantGets  int
	}{
		{name: "recreated resource", uid: "new-uid", liveUID: "new-uid", wantGets: 1},
		{name: "matching cache", uid: "old-uid"},
		{name: "target reference without UID"},
		{name: "live UID mismatch", uid: "new-uid", liveUID: "other-uid", wantError: "has UID", wantGets: 1},
		{name: "deleted resource", uid: "new-uid", apiErr: apierrors.NewNotFound(gr, "owner"), wantGets: 1},
		{name: "forbidden", uid: "new-uid", apiErr: apierrors.NewForbidden(gr, "owner", errors.New("denied")), wantError: "forbidden", wantGets: 1},
		{name: "canceled", uid: "new-uid", apiErr: context.Canceled, wantError: "canceled", wantGets: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := simpleControllerFetcher()
			key := &ControllerKeyWithAPIVersion{
				ControllerKey: ControllerKey{Namespace: testNamespace, Kind: "ScalingResource", Name: "owner"},
				ApiVersion:    "Foo/Foo",
				UID:           tc.uid,
			}
			old := &autoscalingv1.Scale{ObjectMeta: metav1.ObjectMeta{UID: "old-uid"}}
			f.scaleSubresourceCacheStorage.Insert(key.Namespace, gr, key.Name, old, nil)
			scaleClient := f.scaleNamespacer.(*scalefake.FakeScaleClient)
			scaleClient.PrependReactor("get", gr.Resource, func(core.Action) (bool, runtime.Object, error) {
				if tc.apiErr != nil {
					return true, nil, tc.apiErr
				}
				return true, &autoscalingv1.Scale{ObjectMeta: metav1.ObjectMeta{UID: tc.liveUID}}, nil
			})
			for range 2 {
				parent, err := f.FindTopMostWellKnownOrScalable(context.Background(), key)
				if tc.wantError != "" {
					require.ErrorContains(t, err, tc.wantError)
					require.Nil(t, parent)
					if tc.apiErr != nil {
						require.ErrorIs(t, err, tc.apiErr)
					}
					continue
				}
				require.NoError(t, err)
				if apierrors.IsNotFound(tc.apiErr) {
					require.Nil(t, parent)
				} else {
					require.Equal(t, key, parent)
				}
			}
			require.Len(t, scaleClient.Actions(), tc.wantGets)
			if tc.wantGets > 0 {
				action := scaleClient.Actions()[0]
				require.Equal(t, key.Namespace, action.GetNamespace())
				require.Equal(t, gr, action.GetResource().GroupResource())
				require.Equal(t, key.Name, action.(core.GetAction).GetName())
				ok, cached, cachedErr := f.scaleSubresourceCacheStorage.Get(key.Namespace, gr, key.Name)
				require.True(t, ok)
				if tc.apiErr == context.Canceled {
					require.NoError(t, cachedErr)
					require.Equal(t, old, cached)
				} else {
					require.Equal(t, tc.apiErr, cachedErr)
				}
				if tc.apiErr == nil {
					require.Equal(t, tc.liveUID, cached.UID)
				}
			}
			require.Equal(t, types.UID("old-uid"), old.UID, "refresh must not mutate the old cached object")
		})
	}
}

func TestControllerRecreatedWithNewUID(t *testing.T) {
	t.Run("stale Job owner", func(t *testing.T) {
		f := simpleControllerFetcher()
		key := ControllerKeyWithAPIVersion{
			ControllerKey: ControllerKey{Namespace: testNamespace, Kind: "Job", Name: "owner"},
			ApiVersion:    "batch/v1", UID: "old",
		}
		obj := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Namespace: key.Namespace, Name: key.Name, UID: "new"}}
		require.NoError(t, f.informersMap[job].GetStore().Add(obj))
		client := fake.NewClientset(obj)
		f.kubeClient = client
		for range 3 {
			_, err := f.getParentOfController(t.Context(), key)
			require.ErrorContains(t, err, "has UID")
		}
		key.UID = obj.UID
		_, err := f.getParentOfController(t.Context(), key)
		require.NoError(t, err)
		require.Len(t, client.Actions(), 1)
	})

	t.Run("cached scale NotFound", func(t *testing.T) {
		f := simpleControllerFetcher()
		gr := schema.GroupResource{Group: "Foo", Resource: "iCanScale"}
		key := ControllerKeyWithAPIVersion{
			ControllerKey: ControllerKey{Namespace: testNamespace, Kind: "ScalingResource", Name: "owner"},
			ApiVersion:    "Foo/Foo", UID: "old",
		}
		client := f.scaleNamespacer.(*scalefake.FakeScaleClient)
		deleted := true
		cancel := false
		client.PrependReactor("get", gr.Resource, func(core.Action) (bool, runtime.Object, error) {
			if cancel {
				return true, nil, context.Canceled
			}
			if deleted {
				return true, nil, apierrors.NewNotFound(gr, key.Name)
			}
			return true, &autoscalingv1.Scale{ObjectMeta: metav1.ObjectMeta{UID: "new"}}, nil
		})
		for range 2 {
			parent, err := f.FindTopMostWellKnownOrScalable(t.Context(), &key)
			require.NoError(t, err)
			require.Nil(t, parent)
		}
		require.Len(t, client.Actions(), 1)
		deleted = false
		old := key
		key.UID = "new"
		cancel = true
		_, err := f.FindTopMostWellKnownOrScalable(t.Context(), &key)
		require.ErrorIs(t, err, context.Canceled)
		cancel = false
		for range 2 {
			parent, err := f.FindTopMostWellKnownOrScalable(t.Context(), &key)
			require.NoError(t, err)
			require.Equal(t, &key, parent)
		}
		parent, err := f.FindTopMostWellKnownOrScalable(t.Context(), &old)
		require.NoError(t, err)
		require.Nil(t, parent)
		require.Len(t, client.Actions(), 3)
	})
}

func TestNonScalableOwnerMisses(t *testing.T) {
	f := simpleControllerFetcher()
	f.scaleSubresourceCacheStorage = newControllerCacheStorage(10*time.Minute, time.Hour, 0)
	clock := clocktesting.NewFakeClock(time.Now())
	f.ownerLookupFailures = utilcache.NewLRUExpireCacheWithClock(1000, clock)
	client := f.scaleNamespacer.(*scalefake.FakeScaleClient)
	key := ControllerKeyWithAPIVersion{
		ControllerKey: ControllerKey{Namespace: testNamespace, Kind: "NotScalingResource", Name: "owner"},
		ApiVersion:    "Foo/Foo", UID: "old",
	}
	for _, uid := range []types.UID{"old", "old", "", "new", "old", "new"} {
		key.UID = uid
		parent, err := f.FindTopMostWellKnownOrScalable(t.Context(), &key)
		require.NoError(t, err)
		require.Nil(t, parent)
	}
	require.Len(t, client.Actions(), 2)
	clock.Step(time.Minute)
	_, err := f.FindTopMostWellKnownOrScalable(t.Context(), &key)
	require.NoError(t, err)
	require.Len(t, client.Actions(), 2)
	clock.Step(10 * time.Minute)
	_, err = f.FindTopMostWellKnownOrScalable(t.Context(), &key)
	require.NoError(t, err)
	require.Len(t, client.Actions(), 3)
}

func TestWellKnownControllerNotFoundCache(t *testing.T) {
	for _, recovery := range []string{"informer arrival", "new UID", "expiry"} {
		t.Run(recovery, func(t *testing.T) {
			f := simpleControllerFetcher()
			clock := clocktesting.NewFakeClock(time.Now())
			f.ownerLookupFailures = utilcache.NewLRUExpireCacheWithClock(1000, clock)
			key := ControllerKeyWithAPIVersion{
				ControllerKey: ControllerKey{Namespace: testNamespace, Kind: "Job", Name: "owner"},
				ApiVersion:    "batch/v1",
				UID:           "owner-uid",
			}
			client := f.kubeClient.(*fake.Clientset)
			for range 3 {
				parent, err := f.getParentOfController(context.Background(), key)
				require.True(t, apierrors.IsNotFound(err), "expected NotFound, got %v", err)
				require.Nil(t, parent)
			}
			require.Len(t, client.Actions(), 1, "repeated misses should share a short-lived NotFound result")
			obj := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Namespace: key.Namespace, Name: key.Name, UID: key.UID}}
			wantGets := 2
			switch recovery {
			case "informer arrival":
				require.NoError(t, f.informersMap[job].GetStore().Add(obj))
				wantGets = 1
			case "new UID":
				key.UID = "new-uid"
				obj.UID = key.UID
			case "expiry":
				clock.Step(ownerLookupFailureTTL + time.Second)
			default:
				t.Fatalf("unknown recovery scenario %q", recovery)
			}
			require.NoError(t, client.Tracker().Create(batchv1.SchemeGroupVersion.WithResource("jobs"), obj, key.Namespace))
			parent, err := f.getParentOfController(context.Background(), key)
			require.NoError(t, err)
			require.Nil(t, parent)
			require.Len(t, client.Actions(), wantGets)
		})
	}
}

func TestTargetRefKindOnlyLookup(t *testing.T) {
	deploy := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Namespace: testNamespace, Name: testDeployment, UID: "deploy-uid"},
	}

	for _, apiVersion := range []string{"v1", "", "apps/v1", "extensions/v1beta1"} {
		t.Run("targetRef/"+apiVersion, func(t *testing.T) {
			f := simpleControllerFetcher()
			require.NoError(t, f.informersMap[deployment].GetStore().Add(deploy))

			key := &ControllerKeyWithAPIVersion{
				ControllerKey: ControllerKey{Namespace: testNamespace, Kind: "Deployment", Name: testDeployment},
				ApiVersion:    apiVersion,
			}
			require.True(t, f.isWellKnown(key))

			parent, err := f.FindTopMostWellKnownOrScalable(context.Background(), key)
			require.NoError(t, err)
			require.Equal(t, key, parent)
			require.Empty(t, f.scaleNamespacer.(*scalefake.FakeScaleClient).Actions())
		})
	}

	for _, tc := range []struct {
		name       string
		kind       string
		apiVersion string
		wantKnown  bool
	}{
		{name: "Deployment ownerRef in apps/v1", kind: "Deployment", apiVersion: "apps/v1", wantKnown: true},
		{name: "Deployment ownerRef in v1", kind: "Deployment", apiVersion: "v1", wantKnown: false},
		{name: "ReplicationController ownerRef with empty apiVersion", kind: "ReplicationController", apiVersion: "", wantKnown: false},
		{name: "ReplicationController ownerRef in v1", kind: "ReplicationController", apiVersion: "v1", wantKnown: true},
	} {
		t.Run("ownerRef/"+tc.name, func(t *testing.T) {
			f := simpleControllerFetcher()
			key := &ControllerKeyWithAPIVersion{
				ControllerKey: ControllerKey{Namespace: testNamespace, Kind: tc.kind, Name: "owner"},
				ApiVersion:    tc.apiVersion,
				UID:           "owner-uid",
			}
			require.Equal(t, tc.wantKnown, f.isWellKnown(key))
		})
	}
}

type trackingRESTMapper struct {
	apimeta.RESTMapper
	calls          int
	onRESTMappings func(calls int)
}

func (m *trackingRESTMapper) RESTMappings(gk schema.GroupKind, versions ...string) ([]*apimeta.RESTMapping, error) {
	m.calls++
	if m.onRESTMappings != nil {
		m.onRESTMappings(m.calls)
	}
	return m.RESTMapper.RESTMappings(gk, versions...)
}

func TestScaleControllerSingleLookupClassification(t *testing.T) {
	gr := schema.GroupResource{Group: "Foo", Resource: "iCanScale"}

	t.Run("deleted owner not revived by concurrent refresh", func(t *testing.T) {
		f := simpleControllerFetcher()
		key := &ControllerKeyWithAPIVersion{
			ControllerKey: ControllerKey{Namespace: testNamespace, Kind: "ScalingResource", Name: "owner"},
			ApiVersion:    "Foo/Foo",
			UID:           "deleted-uid",
		}
		f.scaleSubresourceCacheStorage.Insert(key.Namespace, gr, key.Name, &autoscalingv1.Scale{
			ObjectMeta: metav1.ObjectMeta{UID: "old-uid"},
		}, nil)

		scaleClient := f.scaleNamespacer.(*scalefake.FakeScaleClient)
		scaleClient.PrependReactor("get", gr.Resource, func(core.Action) (bool, runtime.Object, error) {
			return true, nil, apierrors.NewNotFound(gr, key.Name)
		})

		mapper := &trackingRESTMapper{
			RESTMapper: f.mapper,
			onRESTMappings: func(calls int) {
				if calls > 1 {
					// Simulate an in-flight periodic refresh writing a replacement UID before a second read.
					f.scaleSubresourceCacheStorage.Refresh(key.Namespace, gr, key.Name, &autoscalingv1.Scale{
						ObjectMeta: metav1.ObjectMeta{UID: "replacement-uid"},
					}, nil)
				}
			},
		}
		f.mapper = mapper

		parent, err := f.FindTopMostWellKnownOrScalable(context.Background(), key)
		require.NoError(t, err)
		require.Nil(t, parent)
		require.Equal(t, 1, mapper.calls)
		require.Len(t, scaleClient.Actions(), 1)
	})

	t.Run("matching owner classified from single lookup", func(t *testing.T) {
		f := simpleControllerFetcher()
		key := &ControllerKeyWithAPIVersion{
			ControllerKey: ControllerKey{Namespace: testNamespace, Kind: "ScalingResource", Name: "owner"},
			ApiVersion:    "Foo/Foo",
			UID:           "current-uid",
		}
		f.scaleSubresourceCacheStorage.Insert(key.Namespace, gr, key.Name, &autoscalingv1.Scale{
			ObjectMeta: metav1.ObjectMeta{UID: "current-uid"},
		}, nil)

		mapper := &trackingRESTMapper{RESTMapper: f.mapper}
		f.mapper = mapper

		parent, err := f.FindTopMostWellKnownOrScalable(context.Background(), key)
		require.NoError(t, err)
		require.Equal(t, key, parent)
		require.Equal(t, 1, mapper.calls)
		require.Empty(t, f.scaleNamespacer.(*scalefake.FakeScaleClient).Actions())
	})
}
func TestScaleLookupFailureBeforeMissingMapping(t *testing.T) {
	f := simpleControllerFetcher()
	gv := schema.GroupVersion{Group: "Foo", Version: "Foo"}
	mapper := apimeta.NewDefaultRESTMapper([]schema.GroupVersion{gv})
	mapper.AddSpecific(gv.WithKind("ScalingResource"), gv.WithResource("iCanNotScale"), gv.WithResource("other"), apimeta.RESTScopeNamespace)
	f.mapper = apimeta.MultiRESTMapper{f.mapper, mapper}
	key := &ControllerKeyWithAPIVersion{
		ControllerKey: ControllerKey{Namespace: testNamespace, Kind: "ScalingResource", Name: "owner"},
		ApiVersion:    "Foo/Foo", UID: "current",
	}
	client := f.scaleNamespacer.(*scalefake.FakeScaleClient)
	failure := apierrors.NewTimeoutError("unavailable", 1)
	client.PrependReactor("get", "iCanScale", func(core.Action) (bool, runtime.Object, error) {
		return true, nil, failure
	})
	for range 2 {
		_, err := f.FindTopMostWellKnownOrScalable(t.Context(), key)
		require.ErrorIs(t, err, failure)
	}
	require.Len(t, client.Actions(), 3)
}
