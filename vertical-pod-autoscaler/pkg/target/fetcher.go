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

package target

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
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

	vpa_types "k8s.io/autoscaler/vertical-pod-autoscaler/pkg/apis/autoscaling.k8s.io/v1"
)

const (
	discoveryResetPeriod time.Duration = 5 * time.Minute
)

// VpaTargetSelectorFetcher gets a labelSelector used to gather Pods controlled by the given VPA.
type VpaTargetSelectorFetcher interface {
	// Fetch returns a labelSelector used to gather Pods controlled by the given VPA.
	// If error is nil, the returned labelSelector is not nil.
	Fetch(ctx context.Context, vpa *vpa_types.VerticalPodAutoscaler) (labels.Selector, error)
}

// VpaTargetSelectorWithStringFetcher is an optional interface implemented by
// VpaTargetSelectorFetcher implementations that also return the canonical
// selector.String() representation to avoid repeated selector formatting.
type VpaTargetSelectorWithStringFetcher interface {
	FetchWithString(ctx context.Context, vpa *vpa_types.VerticalPodAutoscaler) (labels.Selector, string, error)
}

type wellKnownController string

const (
	daemonSet             wellKnownController = "DaemonSet"
	deployment            wellKnownController = "Deployment"
	replicaSet            wellKnownController = "ReplicaSet"
	statefulSet           wellKnownController = "StatefulSet"
	replicationController wellKnownController = "ReplicationController"
	job                   wellKnownController = "Job"
	cronJob               wellKnownController = "CronJob"
)

// NewVpaTargetSelectorFetcher returns new instance of VpaTargetSelectorFetcher
func NewVpaTargetSelectorFetcher(config *rest.Config, kubeClient kube_client.Interface, factory informers.SharedInformerFactory, stopCh <-chan struct{}) VpaTargetSelectorFetcher {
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
	return &vpaTargetSelectorFetcher{
		scaleNamespacer: scaleNamespacer,
		mapper:          mapper,
		informersMap:    informersMap,
		selectorCache:   make(map[selectorCacheKey]selectorCacheEntry),
	}
}

const maxSelectorCacheEntries = 8192

type selectorCacheKey struct {
	kind      wellKnownController
	namespace string
	name      string
}

type selectorLabelKV struct {
	k string
	v string
}

type selectorCacheEntry struct {
	uid             types.UID
	resourceVersion string
	isNilSelector   bool
	matchLabels     []selectorLabelKV
	matchExprs      []metav1.LabelSelectorRequirement
	selector        labels.Selector
	selectorStr     string
}

func (e *selectorCacheEntry) matchesSelector(
	isNil bool,
	matchLabels map[string]string,
	matchExprs []metav1.LabelSelectorRequirement,
) bool {
	if e.isNilSelector != isNil || len(e.matchLabels) != len(matchLabels) || len(e.matchExprs) != len(matchExprs) {
		return false
	}
	for _, kv := range e.matchLabels {
		v, ok := matchLabels[kv.k]
		if !ok || v != kv.v {
			return false
		}
	}
	for i := range e.matchExprs {
		a, b := &e.matchExprs[i], &matchExprs[i]
		if a.Key != b.Key || a.Operator != b.Operator || !slices.Equal(a.Values, b.Values) {
			return false
		}
	}
	return true
}

func snapshotSelectorEntry(
	uid types.UID,
	rv string,
	isNil bool,
	matchLabels map[string]string,
	matchExprs []metav1.LabelSelectorRequirement,
	sel labels.Selector,
	selStr string,
) selectorCacheEntry {
	entry := selectorCacheEntry{
		uid:             uid,
		resourceVersion: rv,
		isNilSelector:   isNil,
		selector:        sel,
		selectorStr:     selStr,
	}
	// When ResourceVersion is populated, (uid, rv) uniquely versions the object
	// so we avoid retaining any selector snapshot slices.
	if rv != "" || isNil {
		return entry
	}
	if len(matchLabels) > 0 {
		kvs := make([]selectorLabelKV, 0, len(matchLabels))
		for k, v := range matchLabels {
			kvs = append(kvs, selectorLabelKV{k: k, v: v})
		}
		entry.matchLabels = kvs
	}
	if len(matchExprs) > 0 {
		exprs := make([]metav1.LabelSelectorRequirement, len(matchExprs))
		for i := range matchExprs {
			exprs[i] = metav1.LabelSelectorRequirement{
				Key:      matchExprs[i].Key,
				Operator: matchExprs[i].Operator,
				Values:   slices.Clone(matchExprs[i].Values),
			}
		}
		entry.matchExprs = exprs
	}
	return entry
}

// vpaTargetSelectorFetcher implements VpaTargetSelectorFetcher interface
// by querying API server for the controller pointed by VPA's targetRef
type vpaTargetSelectorFetcher struct {
	scaleNamespacer scale.ScalesGetter
	mapper          apimeta.RESTMapper
	informersMap    map[wellKnownController]cache.SharedIndexInformer

	selectorCacheMu sync.RWMutex
	selectorCache   map[selectorCacheKey]selectorCacheEntry
}

func (f *vpaTargetSelectorFetcher) Fetch(ctx context.Context, vpa *vpa_types.VerticalPodAutoscaler) (labels.Selector, error) {
	selector, _, err := f.FetchWithString(ctx, vpa)
	return selector, err
}

func (f *vpaTargetSelectorFetcher) FetchWithString(ctx context.Context, vpa *vpa_types.VerticalPodAutoscaler) (labels.Selector, string, error) {
	if vpa.Spec.TargetRef == nil {
		return nil, "", errors.New("targetRef not defined. If this is a v1beta1 object, switch to v1")
	}
	kind := wellKnownController(vpa.Spec.TargetRef.Kind)
	informer, exists := f.informersMap[kind]
	if exists {
		return f.getCachedLabelSelector(informer, kind, vpa.Spec.TargetRef.Kind, vpa.Namespace, vpa.Spec.TargetRef.Name)
	}

	// not on a list of known controllers, use scale sub-resource
	// TODO: cache response
	groupVersion, err := schema.ParseGroupVersion(vpa.Spec.TargetRef.APIVersion)
	if err != nil {
		return nil, "", err
	}
	groupKind := schema.GroupKind{
		Group: groupVersion.Group,
		Kind:  vpa.Spec.TargetRef.Kind,
	}

	selector, err := f.getLabelSelectorFromResource(ctx, groupKind, vpa.Namespace, vpa.Spec.TargetRef.Name)
	if err != nil {
		return nil, "", fmt.Errorf("unhandled targetRef %s / %s / %s, last error %v",
			vpa.Spec.TargetRef.APIVersion, vpa.Spec.TargetRef.Kind, vpa.Spec.TargetRef.Name, err)
	}
	if selector == nil {
		return nil, "", nil
	}
	return selector, selector.String(), nil
}

func (f *vpaTargetSelectorFetcher) evictCachedSelector(key selectorCacheKey) {
	f.selectorCacheMu.RLock()
	_, present := f.selectorCache[key]
	f.selectorCacheMu.RUnlock()
	if !present {
		return
	}
	f.selectorCacheMu.Lock()
	delete(f.selectorCache, key)
	f.selectorCacheMu.Unlock()
}

func (f *vpaTargetSelectorFetcher) getCachedLabelSelector(
	informer cache.SharedIndexInformer,
	kind wellKnownController,
	kindStr, namespace, name string,
) (labels.Selector, string, error) {
	cacheKey := selectorCacheKey{kind: kind, namespace: namespace, name: name}
	obj, exists, err := informer.GetStore().GetByKey(namespace + "/" + name)
	if err != nil {
		f.evictCachedSelector(cacheKey)
		return nil, "", err
	}
	if !exists {
		f.evictCachedSelector(cacheKey)
		return nil, "", fmt.Errorf("%s %s/%s does not exist", kindStr, namespace, name)
	}

	var (
		uid         types.UID
		rv          string
		labelSel    *metav1.LabelSelector
		fromMap     bool
		isNil       bool
		matchLabels map[string]string
		matchExprs  []metav1.LabelSelectorRequirement
	)
	switch apiObj := obj.(type) {
	case *appsv1.DaemonSet:
		uid, rv, labelSel = apiObj.UID, apiObj.ResourceVersion, apiObj.Spec.Selector
	case *appsv1.Deployment:
		uid, rv, labelSel = apiObj.UID, apiObj.ResourceVersion, apiObj.Spec.Selector
	case *appsv1.StatefulSet:
		uid, rv, labelSel = apiObj.UID, apiObj.ResourceVersion, apiObj.Spec.Selector
	case *appsv1.ReplicaSet:
		uid, rv, labelSel = apiObj.UID, apiObj.ResourceVersion, apiObj.Spec.Selector
	case *batchv1.Job:
		uid, rv, labelSel = apiObj.UID, apiObj.ResourceVersion, apiObj.Spec.Selector
	case *batchv1.CronJob:
		uid, rv = apiObj.UID, apiObj.ResourceVersion
		fromMap = true
		matchLabels = apiObj.Spec.JobTemplate.Spec.Template.Labels
		isNil = len(matchLabels) == 0
	case *corev1.ReplicationController:
		uid, rv = apiObj.UID, apiObj.ResourceVersion
		fromMap = true
		matchLabels = apiObj.Spec.Selector
		isNil = len(matchLabels) == 0
	default:
		return nil, "", errors.New("don't know how to read label selector")
	}
	if !fromMap {
		if labelSel == nil {
			isNil = true
		} else {
			matchLabels = labelSel.MatchLabels
			matchExprs = labelSel.MatchExpressions
		}
	}

	f.selectorCacheMu.RLock()
	entry, ok := f.selectorCache[cacheKey]
	f.selectorCacheMu.RUnlock()
	if ok && entry.uid == uid {
		if rv != "" {
			if entry.resourceVersion == rv {
				return entry.selector, entry.selectorStr, nil
			}
		} else if entry.resourceVersion == "" && entry.matchesSelector(isNil, matchLabels, matchExprs) {
			return entry.selector, entry.selectorStr, nil
		}
	}

	var sel labels.Selector
	if fromMap {
		sel, err = metav1.LabelSelectorAsSelector(metav1.SetAsLabelSelector(matchLabels))
	} else {
		sel, err = metav1.LabelSelectorAsSelector(labelSel)
	}
	if err != nil {
		f.evictCachedSelector(cacheKey)
		return nil, "", err
	}
	selStr := sel.String()
	newEntry := snapshotSelectorEntry(uid, rv, isNil, matchLabels, matchExprs, sel, selStr)
	f.selectorCacheMu.Lock()
	if f.selectorCache == nil {
		f.selectorCache = make(map[selectorCacheKey]selectorCacheEntry)
	} else if len(f.selectorCache) >= maxSelectorCacheEntries {
		clear(f.selectorCache)
	}
	f.selectorCache[cacheKey] = newEntry
	f.selectorCacheMu.Unlock()
	return sel, selStr, nil
}

func (f *vpaTargetSelectorFetcher) getLabelSelectorFromResource(
	ctx context.Context, groupKind schema.GroupKind, namespace, name string,
) (labels.Selector, error) {
	mappings, err := f.mapper.RESTMappings(groupKind)
	if err != nil {
		return nil, err
	}

	var lastError error
	for _, mapping := range mappings {
		groupResource := mapping.Resource.GroupResource()
		scale, err := f.scaleNamespacer.Scales(namespace).Get(ctx, groupResource, name, metav1.GetOptions{})
		if err == nil {
			if scale.Status.Selector == "" {
				return nil, fmt.Errorf("resource %s/%s has an empty selector for scale sub-resource", namespace, name)
			}
			selector, err := labels.Parse(scale.Status.Selector)
			if err != nil {
				return nil, err
			}
			return selector, nil
		}
		lastError = err
	}

	// nothing found, apparently the resource does support scale (or we lack RBAC)
	return nil, lastError
}
