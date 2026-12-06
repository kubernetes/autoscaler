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
	"time"

	appsv1 "k8s.io/api/apps/v1"
	autoscalingv1 "k8s.io/api/autoscaling/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/discovery"
	cacheddiscovery "k8s.io/client-go/discovery/cached/memory"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/informers"
	kube_client "k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/restmapper"
	"k8s.io/client-go/scale"
	"k8s.io/client-go/tools/cache"
	klog "k8s.io/klog/v2"
)

type wellKnownController string

const (
	cronJob               wellKnownController = "CronJob"
	daemonSet             wellKnownController = "DaemonSet"
	deployment            wellKnownController = "Deployment"
	node                  wellKnownController = "Node"
	job                   wellKnownController = "Job"
	replicaSet            wellKnownController = "ReplicaSet"
	replicationController wellKnownController = "ReplicationController"
	statefulSet           wellKnownController = "StatefulSet"
)

const (
	discoveryResetPeriod time.Duration = 5 * time.Minute
)

// ErrNodeInvalidOwner is thrown when a Pod is owned by a Node.
var ErrNodeInvalidOwner = errors.New("node is not a valid owner")

// ControllerKey identifies a controller.
type ControllerKey struct {
	Namespace string
	Kind      string
	Name      string
}

// ControllerKeyWithAPIVersion identifies a controller and API it's defined in.
type ControllerKeyWithAPIVersion struct {
	ControllerKey
	ApiVersion string
}

// ControllerFetcher is responsible for finding the topmost well-known or scalable controller
type ControllerFetcher interface {
	// FindTopMostWellKnownOrScalable returns topmost well-known or scalable controller. Error is returned if controller cannot be found.
	FindTopMostWellKnownOrScalable(ctx context.Context, controller *ControllerKeyWithAPIVersion) (*ControllerKeyWithAPIVersion, error)
}

// ValueControllerFetcher is an optional stateless extension of ControllerFetcher
// that passes and returns ControllerKeyWithAPIVersion by value to eliminate
// per-lookup pointer heap allocations.
type ValueControllerFetcher interface {
	FindTopMostWellKnownOrScalableValue(ctx context.Context, controller ControllerKeyWithAPIVersion) (ControllerKeyWithAPIVersion, bool, error)
}

type controllerFetcher struct {
	scaleNamespacer              scale.ScalesGetter
	mapper                       apimeta.RESTMapper
	informersMap                 map[wellKnownController]cache.SharedIndexInformer
	scaleSubresourceCacheStorage controllerCacheStorage
}

func (f *controllerFetcher) periodicallyRefreshCache(ctx context.Context, period time.Duration) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(period):
			keysToRefresh := f.scaleSubresourceCacheStorage.GetKeysToRefresh()
			klog.V(5).InfoS("Starting to refresh entries in controllerFetchers scaleSubresourceCacheStorage")
			for _, item := range keysToRefresh {
				scale, err := f.scaleNamespacer.Scales(item.namespace).Get(context.TODO(), item.groupResource, item.name, metav1.GetOptions{})
				f.scaleSubresourceCacheStorage.Refresh(item.namespace, item.groupResource, item.name, scale, err)
			}
			klog.V(5).InfoS("Finished refreshing entries in controllerFetchers scaleSubresourceCacheStorage", "refreshed", len(keysToRefresh))
			f.scaleSubresourceCacheStorage.RemoveExpired()
		}
	}
}

func (f *controllerFetcher) Start(ctx context.Context, loopPeriod time.Duration) {
	go f.periodicallyRefreshCache(ctx, loopPeriod)
}

// NewControllerFetcher returns a new instance of controllerFetcher
func NewControllerFetcher(config *rest.Config, kubeClient kube_client.Interface, factory informers.SharedInformerFactory, betweenRefreshes, lifeTime time.Duration, jitterFactor float64, stopCh <-chan struct{}) *controllerFetcher {
	discoveryClient, err := discovery.NewDiscoveryClientForConfig(config)
	if err != nil {
		klog.ErrorS(err, "Could not create discoveryClient")
		klog.FlushAndExit(klog.ExitFlushTimeout, 1)
	}
	resolver := scale.NewDiscoveryScaleKindResolver(discoveryClient)
	restClient := kubeClient.CoreV1().RESTClient()
	cachedDiscoveryClient := cacheddiscovery.NewMemCacheClient(discoveryClient)
	mapper := restmapper.NewDeferredDiscoveryRESTMapper(cachedDiscoveryClient)
	go wait.Until(func() {
		mapper.Reset()
	}, discoveryResetPeriod, stopCh)

	informersMap := map[wellKnownController]cache.SharedIndexInformer{
		daemonSet:             factory.Apps().V1().DaemonSets().Informer(),
		deployment:            factory.Apps().V1().Deployments().Informer(),
		replicaSet:            factory.Apps().V1().ReplicaSets().Informer(),
		statefulSet:           factory.Apps().V1().StatefulSets().Informer(),
		replicationController: factory.Core().V1().ReplicationControllers().Informer(),
		job:                   factory.Batch().V1().Jobs().Informer(),
		cronJob:               factory.Batch().V1().CronJobs().Informer(),
	}

	scaleNamespacer := scale.New(restClient, mapper, dynamic.LegacyAPIPathResolverFunc, resolver)
	return &controllerFetcher{
		scaleNamespacer:              scaleNamespacer,
		mapper:                       mapper,
		informersMap:                 informersMap,
		scaleSubresourceCacheStorage: newControllerCacheStorage(betweenRefreshes, lifeTime, jitterFactor),
	}
}

func getOwnerControllerValue(owners []metav1.OwnerReference, namespace string) (ControllerKeyWithAPIVersion, bool) {
	for i := range owners {
		owner := &owners[i]
		if owner.Controller != nil && *owner.Controller {
			return ControllerKeyWithAPIVersion{
				ControllerKey: ControllerKey{
					Namespace: namespace,
					Kind:      owner.Kind,
					Name:      owner.Name,
				},
				ApiVersion: owner.APIVersion,
			}, true
		}
	}
	return ControllerKeyWithAPIVersion{}, false
}

func getParentOfWellKnownControllerValue(informer cache.SharedIndexInformer, controllerKey ControllerKeyWithAPIVersion) (ControllerKeyWithAPIVersion, bool, error) {
	namespace := controllerKey.Namespace
	name := controllerKey.Name
	kind := controllerKey.Kind

	obj, exists, err := informer.GetStore().GetByKey(namespace + "/" + name)
	if err != nil {
		return ControllerKeyWithAPIVersion{}, false, err
	}
	if !exists {
		return ControllerKeyWithAPIVersion{}, false, fmt.Errorf("%s %s/%s does not exist", kind, namespace, name)
	}
	switch apiObj := obj.(type) {
	case (*appsv1.DaemonSet):
		owner, found := getOwnerControllerValue(apiObj.OwnerReferences, namespace)
		return owner, found, nil
	case (*appsv1.Deployment):
		owner, found := getOwnerControllerValue(apiObj.OwnerReferences, namespace)
		return owner, found, nil
	case (*appsv1.StatefulSet):
		owner, found := getOwnerControllerValue(apiObj.OwnerReferences, namespace)
		return owner, found, nil
	case (*appsv1.ReplicaSet):
		owner, found := getOwnerControllerValue(apiObj.OwnerReferences, namespace)
		return owner, found, nil
	case (*batchv1.Job):
		owner, found := getOwnerControllerValue(apiObj.OwnerReferences, namespace)
		return owner, found, nil
	case (*batchv1.CronJob):
		owner, found := getOwnerControllerValue(apiObj.OwnerReferences, namespace)
		return owner, found, nil
	case (*corev1.ReplicationController):
		owner, found := getOwnerControllerValue(apiObj.OwnerReferences, namespace)
		return owner, found, nil
	}

	return ControllerKeyWithAPIVersion{}, false, errors.New("don't know how to read owner controller")
}

func (f *controllerFetcher) getParentOfControllerValue(ctx context.Context, controllerKey ControllerKeyWithAPIVersion) (ControllerKeyWithAPIVersion, bool, error) {
	kind := wellKnownController(controllerKey.Kind)
	informer, exists := f.informersMap[kind]
	if exists {
		return getParentOfWellKnownControllerValue(informer, controllerKey)
	}

	groupKind, err := controllerKey.groupKind()
	if err != nil {
		return ControllerKeyWithAPIVersion{}, false, err
	}

	owner, found, err := f.getOwnerForScaleResourceValue(ctx, groupKind, controllerKey.Namespace, controllerKey.Name)
	if apierrors.IsNotFound(err) {
		return ControllerKeyWithAPIVersion{}, false, nil
	}
	if err != nil {
		return ControllerKeyWithAPIVersion{}, false, fmt.Errorf("unhandled targetRef %s / %s / %s, last error %w",
			controllerKey.ApiVersion, controllerKey.Kind, controllerKey.Name, err)
	}

	return owner, found, nil
}

func (c ControllerKeyWithAPIVersion) groupKind() (schema.GroupKind, error) {
	// TODO: cache response
	groupVersion, err := schema.ParseGroupVersion(c.ApiVersion)
	if err != nil {
		return schema.GroupKind{}, err
	}

	groupKind := schema.GroupKind{
		Group: groupVersion.Group,
		Kind:  c.Kind,
	}

	return groupKind, nil
}

func (f *controllerFetcher) isWellKnownValue(key ControllerKeyWithAPIVersion) bool {
	kind := wellKnownController(key.Kind)
	_, exists := f.informersMap[kind]
	return exists
}

func (f *controllerFetcher) getScaleForResource(ctx context.Context, namespace string, groupResource schema.GroupResource, name string) (controller *autoscalingv1.Scale, err error) {
	if ok, scale, err := f.scaleSubresourceCacheStorage.Get(namespace, groupResource, name); ok {
		return scale, err
	}
	scale, err := f.scaleNamespacer.Scales(namespace).Get(ctx, groupResource, name, metav1.GetOptions{})
	f.scaleSubresourceCacheStorage.Insert(namespace, groupResource, name, scale, err)
	return scale, err
}

func (f *controllerFetcher) isWellKnownOrScalableValue(ctx context.Context, key ControllerKeyWithAPIVersion) bool {
	if f.isWellKnownValue(key) {
		return true
	}

	// if not well known check if it supports scaling
	groupKind, err := key.groupKind()
	if err != nil {
		klog.ErrorS(err, "Could not find groupKind", "object", klog.KRef(key.Namespace, key.Name))
		return false
	}

	if wellKnownController(groupKind.Kind) == node {
		return false
	}

	mappings, err := f.mapper.RESTMappings(groupKind)
	if err != nil {
		klog.ErrorS(err, "Could not find mappings", "groupKind", groupKind, "object", klog.KRef(key.Namespace, key.Name))
		return false
	}

	for _, mapping := range mappings {
		groupResource := mapping.Resource.GroupResource()
		scale, err := f.getScaleForResource(ctx, key.Namespace, groupResource, key.Name)
		if err == nil && scale != nil {
			return true
		}
	}
	return false
}

func (f *controllerFetcher) getOwnerForScaleResourceValue(ctx context.Context, groupKind schema.GroupKind, namespace, name string) (ControllerKeyWithAPIVersion, bool, error) {
	if wellKnownController(groupKind.Kind) == node {
		// Some pods specify nodes as their owners. This causes performance problems
		// in big clusters when VPA tries to get all nodes. We know nodes aren't
		// valid controllers so we can skip trying to fetch them.
		return ControllerKeyWithAPIVersion{}, false, ErrNodeInvalidOwner
	}
	mappings, err := f.mapper.RESTMappings(groupKind)
	if err != nil {
		return ControllerKeyWithAPIVersion{}, false, err
	}
	var lastError error
	for _, mapping := range mappings {
		groupResource := mapping.Resource.GroupResource()
		scale, err := f.getScaleForResource(ctx, namespace, groupResource, name)
		if err == nil {
			owner, found := getOwnerControllerValue(scale.OwnerReferences, namespace)
			return owner, found, nil
		}
		lastError = err
	}

	// nothing found, apparently the resource doesn't support scale (or we lack RBAC)
	return ControllerKeyWithAPIVersion{}, false, lastError
}

func (f *controllerFetcher) FindTopMostWellKnownOrScalableValue(ctx context.Context, key ControllerKeyWithAPIVersion) (ControllerKeyWithAPIVersion, bool, error) {
	var topMostWellKnownOrScalable ControllerKeyWithAPIVersion
	hasTopMost := false

	if f.isWellKnownOrScalableValue(ctx, key) {
		topMostWellKnownOrScalable = key
		hasTopMost = true
	}

	firstKey := key
	var secondKey ControllerKeyWithAPIVersion
	depth := 0
	var visited map[ControllerKeyWithAPIVersion]struct{}
	for {
		owner, hasOwner, err := f.getParentOfControllerValue(ctx, key)
		if err != nil {
			return ControllerKeyWithAPIVersion{}, false, err
		}

		if !hasOwner {
			return topMostWellKnownOrScalable, hasTopMost, nil
		}

		if f.isWellKnownOrScalableValue(ctx, owner) {
			topMostWellKnownOrScalable = owner
			hasTopMost = true
		}

		if visited != nil {
			if _, alreadyVisited := visited[owner]; alreadyVisited {
				return ControllerKeyWithAPIVersion{}, false, errors.New("cycle detected in ownership chain")
			}
			visited[key] = struct{}{}
		} else {
			switch depth {
			case 0:
				if owner == firstKey {
					return ControllerKeyWithAPIVersion{}, false, errors.New("cycle detected in ownership chain")
				}
			case 1:
				if owner == firstKey {
					return ControllerKeyWithAPIVersion{}, false, errors.New("cycle detected in ownership chain")
				}
				secondKey = key
			default:
				if owner == firstKey || owner == secondKey {
					return ControllerKeyWithAPIVersion{}, false, errors.New("cycle detected in ownership chain")
				}
				visited = make(map[ControllerKeyWithAPIVersion]struct{}, 4)
				visited[firstKey] = struct{}{}
				visited[secondKey] = struct{}{}
				visited[key] = struct{}{}
			}
		}
		depth++

		key = owner
	}
}

func (f *controllerFetcher) FindTopMostWellKnownOrScalable(ctx context.Context, key *ControllerKeyWithAPIVersion) (*ControllerKeyWithAPIVersion, error) {
	if key == nil {
		return nil, nil
	}
	top, found, err := f.FindTopMostWellKnownOrScalableValue(ctx, *key)
	if err != nil || !found {
		return nil, err
	}
	if top == *key {
		return key, nil
	}
	return &top, nil
}
