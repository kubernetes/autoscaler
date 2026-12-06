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

package input

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/apimachinery/pkg/watch"
	kube_client "k8s.io/client-go/kubernetes"
	listersv1 "k8s.io/client-go/listers/core/v1"
	"k8s.io/client-go/tools/cache"
	"k8s.io/klog/v2"

	vpa_types "k8s.io/autoscaler/vertical-pod-autoscaler/pkg/apis/autoscaling.k8s.io/v1"
	vpa_api "k8s.io/autoscaler/vertical-pod-autoscaler/pkg/client/clientset/versioned/typed/autoscaling.k8s.io/v1"
	vpa_lister "k8s.io/autoscaler/vertical-pod-autoscaler/pkg/client/listers/autoscaling.k8s.io/v1"
	"k8s.io/autoscaler/vertical-pod-autoscaler/pkg/recommender/input/history"
	"k8s.io/autoscaler/vertical-pod-autoscaler/pkg/recommender/input/metrics"
	"k8s.io/autoscaler/vertical-pod-autoscaler/pkg/recommender/input/oom"
	"k8s.io/autoscaler/vertical-pod-autoscaler/pkg/recommender/input/spec"
	"k8s.io/autoscaler/vertical-pod-autoscaler/pkg/recommender/model"
	"k8s.io/autoscaler/vertical-pod-autoscaler/pkg/target"
	controllerfetcher "k8s.io/autoscaler/vertical-pod-autoscaler/pkg/target/controller_fetcher"
	"k8s.io/autoscaler/vertical-pod-autoscaler/pkg/utils/client"
	metrics_recommender "k8s.io/autoscaler/vertical-pod-autoscaler/pkg/utils/metrics/recommender"
	metrics_resources "k8s.io/autoscaler/vertical-pod-autoscaler/pkg/utils/metrics/resources"
	resourcehelpers "k8s.io/autoscaler/vertical-pod-autoscaler/pkg/utils/resources"
)

const (
	evictionWatchRetryWait    = 10 * time.Second
	evictionWatchJitterFactor = 0.5
	// DefaultRecommenderName recommender name explicitly (and so implicitly specify that the default recommender should handle them)
	DefaultRecommenderName = "default"
)

var nothingSelectorStr = labels.Nothing().String()

type podSyncer interface {
	BeginPodSync() uint64
	SyncPodStart(syncGen uint64, pod *corev1.Pod) (podState *model.PodState, exists, unchanged bool, counts [4]uint16)
	SyncPodUpsert(syncGen uint64, podState *model.PodState, pod *corev1.Pod) *model.PodState
	SyncPodContainer(podState *model.PodState, containerName string, request model.Resources)
	SyncPodFinish(podState *model.PodState, pod *corev1.Pod, counts [4]uint32)
	CollectUnseenPods(syncGen uint64, dst []model.PodID) []model.PodID
}

type streamingMetricsFeeder interface {
	AddContainerMetricsCPUMem(id model.ContainerID, snapshotTime time.Time, cpuUsage, memUsage model.ResourceAmount, memorySaveMode bool, hint *model.PodState) (*model.PodState, int, int)
}

type realTimeMetricsFeeder interface {
	AddContainerMetrics(id model.ContainerID, snapshotTime time.Time, usage model.Resources, memorySaveMode bool, hint *model.PodState) (*model.PodState, int, int)
}

type selectorWithStringFetcher interface {
	FetchWithString(ctx context.Context, vpa *vpa_types.VerticalPodAutoscaler) (labels.Selector, string, error)
}

// ClusterStateFeeder can update state of clusterState object.
type ClusterStateFeeder interface {
	// InitFromHistoryProvider loads historical pod spec into clusterState.
	InitFromHistoryProvider(historyProvider history.HistoryProvider)

	// InitFromCheckpoints loads historical checkpoints into clusterState.
	InitFromCheckpoints(ctx context.Context)

	// LoadVPAs updates clusterState with current state of VPAs.
	LoadVPAs(ctx context.Context)

	// LoadPods updates clusterState with current specification of Pods and their Containers.
	LoadPods()

	// LoadRealTimeMetrics updates clusterState with current usage metrics of containers.
	LoadRealTimeMetrics(ctx context.Context)

	// DeleteRemovedPods deletes pods that were identified as removed in the last LoadPods call.
	DeleteRemovedPods()

	// GarbageCollectCheckpoints removes historical checkpoints that don't have a matching VPA.
	GarbageCollectCheckpoints(ctx context.Context) error
}

// ClusterStateFeederFactory makes instances of ClusterStateFeeder.
type ClusterStateFeederFactory struct {
	ClusterState        model.ClusterState
	MetricsClient       metrics.MetricsClient
	VpaCheckpointClient vpa_api.VerticalPodAutoscalerCheckpointsGetter
	VpaCheckpointLister vpa_lister.VerticalPodAutoscalerCheckpointLister
	VpaLister           vpa_lister.VerticalPodAutoscalerLister
	PodLister           listersv1.PodLister
	OOMObserver         oom.Observer
	SelectorFetcher     target.VpaTargetSelectorFetcher
	MemorySaveMode      bool
	ControllerFetcher   controllerfetcher.ControllerFetcher
	RecommenderName     string
	IgnoredNamespaces   []string
	VpaObjectNamespace  string
	podsToDelete        []model.PodID
}

// Make creates new ClusterStateFeeder with internal data providers, based on kube client.
func (m ClusterStateFeederFactory) Make() *clusterStateFeeder {
	f := &clusterStateFeeder{
		metricsClient:       m.MetricsClient,
		vpaCheckpointClient: m.VpaCheckpointClient,
		vpaCheckpointLister: m.VpaCheckpointLister,
		vpaLister:           m.VpaLister,
		clusterState:        m.ClusterState,
		specClient:          spec.NewSpecClient(m.PodLister),
		selectorFetcher:     m.SelectorFetcher,
		memorySaveMode:      m.MemorySaveMode,
		controllerFetcher:   m.ControllerFetcher,
		recommenderName:     m.RecommenderName,
		ignoredNamespaces:   m.IgnoredNamespaces,
		vpaObjectNamespace:  m.VpaObjectNamespace,
		podsToDelete:        m.podsToDelete,
	}
	if d, ok := m.OOMObserver.(oom.OOMDrainer); ok {
		f.oomDrainer = d
	} else if m.OOMObserver != nil {
		f.oomChan = m.OOMObserver.GetObservedOomsChannel()
	}
	return f
}

// WatchEvictionEventsWithRetries watches new Events with reason=Evicted and passes them to the observer.
func WatchEvictionEventsWithRetries(ctx context.Context, kubeClient kube_client.Interface, observer oom.Observer, namespace string) {
	go func() {
		options := metav1.ListOptions{
			FieldSelector: "reason=Evicted",
		}

		watchEvictionEventsOnce := func() {
			watchInterface, err := kubeClient.CoreV1().Events(namespace).Watch(ctx, options)
			if err != nil {
				klog.ErrorS(err, "Cannot initialize watching events")
				return
			}
			defer watchInterface.Stop()
			watchEvictionEvents(watchInterface.ResultChan(), observer)
		}
		for {
			select {
			case <-ctx.Done():
				return
			default:
				watchEvictionEventsOnce()
				// Wait between attempts, retrying too often breaks API server.
				waitTime := wait.Jitter(evictionWatchRetryWait, evictionWatchJitterFactor)
				klog.V(1).InfoS("An attempt to watch eviction events finished", "waitTime", waitTime)
				select {
				case <-ctx.Done():
					return
				case <-time.After(waitTime):
				}
			}
		}
	}()
}

func watchEvictionEvents(evictedEventChan <-chan watch.Event, observer oom.Observer) {
	for {
		evictedEvent, ok := <-evictedEventChan
		if !ok {
			klog.V(3).InfoS("Eviction event chan closed")
			return
		}
		if evictedEvent.Type == watch.Added {
			evictedEvent, ok := evictedEvent.Object.(*corev1.Event)
			if !ok {
				continue
			}
			observer.OnEvent(evictedEvent)
		}
	}
}

// Creates clients watching pods: PodLister (listing only not terminated pods).
func newPodClients(kubeClient kube_client.Interface, resourceEventHandler cache.ResourceEventHandler, namespace string, stopCh <-chan struct{}) listersv1.PodLister {
	// We are interested in pods which are Running or Unknown (in case the pod is
	// running but there are some transient errors we don't want to delete it from
	// our model).
	// We don't want to watch Pending pods because they didn't generate any usage
	// yet.
	// Succeeded and Failed failed pods don't generate any usage anymore but we
	// don't necessarily want to immediately delete them.
	selector := fields.ParseSelectorOrDie("status.phase!=" + string(corev1.PodPending))
	podListWatch := cache.NewListWatchFromClient(kubeClient.CoreV1().RESTClient(), "pods", namespace, selector)
	informerOptions := cache.InformerOptions{
		ObjectType:    &corev1.Pod{},
		ListerWatcher: podListWatch,
		Handler:       resourceEventHandler,
		ResyncPeriod:  time.Hour,
		Indexers:      cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc},
		Transform:     client.StripManagedFields,
	}

	store, controller := cache.NewInformerWithOptions(informerOptions)
	indexer, ok := store.(cache.Indexer)
	if !ok {
		klog.ErrorS(nil, "Expected Indexer, but got a Store that does not implement Indexer")
		klog.FlushAndExit(klog.ExitFlushTimeout, 1)
	}
	podLister := listersv1.NewPodLister(indexer)
	go controller.Run(stopCh)
	if !cache.WaitForCacheSync(stopCh, controller.HasSynced) {
		klog.ErrorS(nil, "Failed to sync Pod cache during initialization")
	}
	return podLister
}

// NewPodListerAndOOMObserver creates pair of pod lister and OOM observer.
func NewPodListerAndOOMObserver(ctx context.Context, kubeClient kube_client.Interface, namespace string, stopCh <-chan struct{}) (listersv1.PodLister, oom.Observer) {
	oomObserver := oom.NewObserver()
	podLister := newPodClients(kubeClient, oomObserver, namespace, stopCh)
	WatchEvictionEventsWithRetries(ctx, kubeClient, oomObserver, namespace)
	return podLister, oomObserver
}

type clusterStateFeeder struct {
	specClient          spec.SpecClient
	metricsClient       metrics.MetricsClient
	oomChan             <-chan oom.OomInfo
	oomDrainer          oom.OOMDrainer
	vpaCheckpointClient vpa_api.VerticalPodAutoscalerCheckpointsGetter
	vpaCheckpointLister vpa_lister.VerticalPodAutoscalerCheckpointLister
	vpaLister           vpa_lister.VerticalPodAutoscalerLister
	clusterState        model.ClusterState
	selectorFetcher     target.VpaTargetSelectorFetcher
	memorySaveMode      bool
	controllerFetcher   controllerfetcher.ControllerFetcher
	recommenderName     string
	ignoredNamespaces   []string
	vpaObjectNamespace  string
	podsToDelete        []model.PodID
	vpaKeysScratch      map[model.VpaID]struct{}
}

func (feeder *clusterStateFeeder) InitFromHistoryProvider(historyProvider history.HistoryProvider) {
	klog.V(3).InfoS("Initializing VPA from history provider")
	clusterHistory, err := historyProvider.GetClusterHistory()
	if err != nil {
		klog.ErrorS(err, "Cannot get cluster history")
	}
	for podID, podHistory := range clusterHistory {
		klog.V(4).InfoS("Adding pod with labels", "pod", podID, "labels", podHistory.LastLabels)
		feeder.clusterState.AddOrUpdatePod(podID, podHistory.LastLabels, corev1.PodUnknown) //nolint:staticcheck
		for containerName, sampleList := range podHistory.Samples {
			containerID := model.ContainerID{
				PodID:         podID,
				ContainerName: containerName,
			}
			if err = feeder.clusterState.AddOrUpdateContainer(containerID, nil); err != nil {
				klog.V(0).InfoS("Failed to add container", "container", containerID, "error", err)
			}
			klog.V(4).InfoS("Adding samples for container", "sampleCount", len(sampleList), "container", containerID)
			for _, sample := range sampleList {
				if err := feeder.clusterState.AddSample(
					&model.ContainerUsageSampleWithKey{
						ContainerUsageSample: sample,
						Container:            containerID,
					}); err != nil {
					klog.V(0).InfoS("Failed to add sample", "sample", sample, "error", err)
				}
			}
		}
	}
}

func (feeder *clusterStateFeeder) InitFromCheckpoints(ctx context.Context) {
	klog.V(3).InfoS("Initializing VPA from checkpoints")
	feeder.LoadVPAs(ctx)

	checkpointList, err := feeder.vpaCheckpointLister.List(labels.Everything())
	if err != nil {
		klog.ErrorS(err, "Cannot list VPA checkpoints")
	}
	klog.V(3).InfoS("Fetching VPA checkpoints", "count", len(checkpointList))

	vpas := feeder.clusterState.VPAs()
	v3Enabled := klog.V(3).Enabled()
	v4Enabled := klog.V(4).Enabled()
	for _, checkpoint := range checkpointList {
		vpaID := model.VpaID{Namespace: checkpoint.Namespace, VpaName: checkpoint.Spec.VPAObjectName}
		vpa, found := vpas[vpaID]
		if !found {
			if v4Enabled {
				klog.V(4).InfoS("Skipping loading checkpoint: VPA not tracked by this recommender", "checkpoint", klog.KObj(checkpoint), "vpa", klog.KRef(vpaID.Namespace, vpaID.VpaName), "recommenderName", feeder.recommenderName)
			}
			continue
		}
		if v3Enabled {
			klog.V(3).InfoS("Loading checkpoint for VPA", "checkpoint", klog.KObj(checkpoint), "vpa", klog.KRef(vpaID.Namespace, vpaID.VpaName), "container", checkpoint.Spec.ContainerName)
		}
		cs := model.NewAggregateContainerState()
		if err := cs.LoadFromCheckpoint(&checkpoint.Status); err != nil {
			klog.ErrorS(err, "Failed loading checkpoint", "checkpoint", klog.KObj(checkpoint), "vpa", klog.KRef(vpaID.Namespace, vpaID.VpaName))
			continue
		}
		vpa.ContainersInitialAggregateState[checkpoint.Spec.ContainerName] = cs
	}
}

func (feeder *clusterStateFeeder) GarbageCollectCheckpoints(ctx context.Context) error {
	klog.V(3).InfoS("Starting garbage collection of checkpoints")

	allVpaResources, err := feeder.vpaLister.List(labels.Everything())
	if err != nil {
		return fmt.Errorf("failed to list VPAs: %w", err)
	}
	allVPAKeys := make(map[model.VpaID]bool, len(allVpaResources))
	for _, vpa := range allVpaResources {
		vpaID := model.VpaID{
			Namespace: vpa.Namespace,
			VpaName:   vpa.Name,
		}
		allVPAKeys[vpaID] = true
	}

	checkpointList, err := feeder.vpaCheckpointLister.List(labels.Everything())
	if err != nil {
		return fmt.Errorf("failed to list VPA checkpoints: %w", err)
	}

	var errs error
	v3Enabled := klog.V(3).Enabled()
	for _, checkpoint := range checkpointList {
		// Skip the checkpoint if any of the following conditions are true:
		// 1. `vpaObjectNamespace` is set and doesn't match the checkpoint's namespace.
		// 2. `ignoredNamespaces` is set and contains the checkpoint's namespace.
		if feeder.shouldIgnoreNamespace(checkpoint.Namespace) {
			if v3Enabled {
				klog.V(3).InfoS("Skipping checkpoint; its namespace does not meet cleanup criteria", "checkpoint", klog.KObj(checkpoint), "vpaObjectNamespace", feeder.vpaObjectNamespace, "ignoredNamespaces", feeder.ignoredNamespaces)
			}
			continue
		}
		vpaID := model.VpaID{Namespace: checkpoint.Namespace, VpaName: checkpoint.Spec.VPAObjectName}
		if !allVPAKeys[vpaID] {
			if err := feeder.vpaCheckpointClient.VerticalPodAutoscalerCheckpoints(checkpoint.Namespace).Delete(ctx, checkpoint.Name, metav1.DeleteOptions{}); err != nil {
				errs = errors.Join(errs, fmt.Errorf("orphaned VPA checkpoint cleanup - failed to delete checkpoint %s: %w", klog.KObj(checkpoint), err))
				continue
			}
			if v3Enabled {
				klog.V(3).InfoS("Orphaned VPA checkpoint cleanup - deleting", "checkpoint", klog.KObj(checkpoint))
			}
		}
	}
	return errs
}

func (feeder *clusterStateFeeder) shouldIgnoreNamespace(namespace string) bool {
	// 1. `vpaObjectNamespace` is set but doesn't match the current namespace.
	if feeder.vpaObjectNamespace != "" && namespace != feeder.vpaObjectNamespace {
		return true
	}
	// 2. `ignoredNamespaces` is set, and the current namespace is in the list.
	if len(feeder.ignoredNamespaces) > 0 && slices.Contains(feeder.ignoredNamespaces, namespace) {
		return true
	}
	return false
}

func implicitDefaultRecommender(selectors []*vpa_types.VerticalPodAutoscalerRecommenderSelector) bool {
	return len(selectors) == 0
}

func selectsRecommender(selectors []*vpa_types.VerticalPodAutoscalerRecommenderSelector, name *string) bool {
	for _, s := range selectors {
		if s.Name == *name {
			return true
		}
	}
	return false
}

// Filter VPA objects whose specified recommender names are not default.
// Uses lazy copy-on-filter: when every VPA in allVpaCRDs is retained, returns
// allVpaCRDs directly with zero allocations; when any VPA is excluded, copies
// retained entries into a fresh slice without mutating allVpaCRDs.
func filterVPAs(feeder *clusterStateFeeder, allVpaCRDs []*vpa_types.VerticalPodAutoscaler) []*vpa_types.VerticalPodAutoscaler {
	klog.V(3).InfoS("Start selecting the vpaCRDs.")
	if len(allVpaCRDs) == 0 {
		return nil
	}
	v6Enabled := klog.V(6).Enabled()
	var vpaCRDs []*vpa_types.VerticalPodAutoscaler
	for i, vpaCRD := range allVpaCRDs {
		keep := true
		if feeder.recommenderName == DefaultRecommenderName {
			if !implicitDefaultRecommender(vpaCRD.Spec.Recommenders) && !selectsRecommender(vpaCRD.Spec.Recommenders, &feeder.recommenderName) {
				if v6Enabled {
					klog.V(6).InfoS("Ignoring vpaCRD as current recommender's name doesn't appear among its recommenders", "vpaCRD", klog.KObj(vpaCRD), "recommenderName", feeder.recommenderName)
				}
				keep = false
			}
		} else {
			if implicitDefaultRecommender(vpaCRD.Spec.Recommenders) {
				if v6Enabled {
					klog.V(6).InfoS("Ignoring vpaCRD as recommender doesn't process CRDs implicitly destined to default recommender", "vpaCRD", klog.KObj(vpaCRD), "recommenderName", feeder.recommenderName, "defaultRecommenderName", DefaultRecommenderName)
				}
				keep = false
			} else if !selectsRecommender(vpaCRD.Spec.Recommenders, &feeder.recommenderName) {
				if v6Enabled {
					klog.V(6).InfoS("Ignoring vpaCRD as current recommender's name doesn't appear among its recommenders", "vpaCRD", klog.KObj(vpaCRD), "recommenderName", feeder.recommenderName)
				}
				keep = false
			}
		}

		if keep && feeder.shouldIgnoreNamespace(vpaCRD.Namespace) {
			if v6Enabled {
				klog.V(6).InfoS("Ignoring vpaCRD as this namespace is ignored", "vpaCRD", klog.KObj(vpaCRD))
			}
			keep = false
		}

		if !keep {
			if vpaCRDs == nil {
				vpaCRDs = make([]*vpa_types.VerticalPodAutoscaler, i, len(allVpaCRDs)-1)
				copy(vpaCRDs, allVpaCRDs[:i])
			}
			continue
		}
		if vpaCRDs != nil {
			vpaCRDs = append(vpaCRDs, vpaCRD)
		}
	}
	if vpaCRDs == nil {
		return allVpaCRDs
	}
	return vpaCRDs
}

// LoadVPAs fetches VPA objects and loads them into the cluster state.
func (feeder *clusterStateFeeder) LoadVPAs(ctx context.Context) {
	// List VPA API objects.
	allVpaCRDs, err := feeder.vpaLister.List(labels.Everything())
	if err != nil {
		klog.ErrorS(err, "Cannot list VPAs")
		return
	}

	// Filter out VPAs that specified recommenders with names not equal to "default"
	vpaCRDs := filterVPAs(feeder, allVpaCRDs)

	klog.V(3).InfoS("Fetching VPAs", "count", len(vpaCRDs))
	// Add or update existing VPAs in the model.
	vpaKeys := feeder.vpaKeysScratch
	if vpaKeys == nil {
		vpaKeys = make(map[model.VpaID]struct{}, len(vpaCRDs))
		feeder.vpaKeysScratch = vpaKeys
	} else {
		clear(vpaKeys)
	}
	defer clear(vpaKeys)

	vpaUpdaterWithStr, hasUpdaterWithStr := feeder.clusterState.(interface {
		AddOrUpdateVpaWithSelectorString(*vpa_types.VerticalPodAutoscaler, labels.Selector, string) error
	})
	vpasMap := feeder.clusterState.VPAs()
	v4Enabled := klog.V(4).Enabled()
	for _, vpaCRD := range vpaCRDs {
		vpaID := model.VpaID{
			Namespace: vpaCRD.Namespace,
			VpaName:   vpaCRD.Name,
		}

		selector, selectorStr, hasSelectorStr, conditions := feeder.getSelector(ctx, vpaCRD)
		if v4Enabled {
			s := selectorStr
			if !hasSelectorStr && selector != nil {
				s = selector.String()
			}
			klog.V(4).InfoS("Using selector", "selector", s, "vpa", klog.KObj(vpaCRD))
		}

		var addErr error
		if hasUpdaterWithStr && hasSelectorStr {
			addErr = vpaUpdaterWithStr.AddOrUpdateVpaWithSelectorString(vpaCRD, selector, selectorStr)
		} else {
			addErr = feeder.clusterState.AddOrUpdateVpa(vpaCRD, selector)
		}
		if addErr == nil {
			// Successfully added VPA to the model.
			vpaKeys[vpaID] = struct{}{}

			vpa := vpasMap[vpaID]
			if vpa == nil {
				vpa = feeder.clusterState.VPAs()[vpaID]
			}
			if vpa != nil {
				for _, condition := range conditions {
					if condition.delete {
						vpa.DeleteCondition(condition.conditionType)
					} else {
						vpa.SetCondition(condition.conditionType, true, "", condition.message)
					}
				}
			}
		}
	}
	// Delete non-existent VPAs from the model.
	for vpaID := range feeder.clusterState.VPAs() {
		if _, exists := vpaKeys[vpaID]; !exists {
			klog.V(3).InfoS("Deleting VPA", "vpa", klog.KRef(vpaID.Namespace, vpaID.VpaName))
			if err := feeder.clusterState.DeleteVpa(vpaID); err != nil {
				klog.ErrorS(err, "Deleting VPA failed", "vpa", klog.KRef(vpaID.Namespace, vpaID.VpaName))
			}
		}
	}
	feeder.clusterState.SetObservedVPAs(vpaCRDs)
}

// LoadPods loads pod into the cluster state.
func (feeder *clusterStateFeeder) LoadPods() {
	if streamer, ok := feeder.specClient.(spec.PodSpecStreamer); ok {
		if syncer, ok := feeder.clusterState.(podSyncer); ok {
			feeder.loadPodsStreaming(streamer, syncer)
			return
		}
	}
	podSpecs, err := feeder.specClient.GetPodSpecs()
	if err != nil {
		klog.ErrorS(err, "Cannot get SimplePodSpecs, skipping LoadPods cycle")
		return
	}
	pods := make(map[model.PodID]*spec.BasicPodSpec, len(podSpecs))
	for _, podSpec := range podSpecs {
		pods[podSpec.ID] = podSpec
	}
	clear(feeder.podsToDelete)
	feeder.podsToDelete = feeder.podsToDelete[:0]
	for key := range feeder.clusterState.Pods() {
		// The pods aren't deleted from the clusterState while loading pods since OomInfo from these removed containers
		// may still need to be processed. We delete these pods after the OomInfo is processed.
		if _, exists := pods[key]; !exists {
			feeder.podsToDelete = append(feeder.podsToDelete, key)
		}
	}
	for _, pod := range pods {
		if feeder.memorySaveMode && !feeder.matchesVPA(pod) {
			continue
		}
		feeder.clusterState.AddOrUpdatePod(pod.ID, pod.PodLabels, pod.Phase)
		for i := range pod.Containers {
			container := &pod.Containers[i]
			if err = feeder.clusterState.AddOrUpdateContainer(container.ID, container.Request); err != nil {
				klog.V(0).InfoS("Failed to add container", "container", container.ID, "error", err)
			}
		}
		var initContainerNames []string
		if len(pod.InitContainers) > 0 {
			initContainerNames = make([]string, len(pod.InitContainers))
			for i := range pod.InitContainers {
				initContainerNames[i] = pod.InitContainers[i].ID.ContainerName
			}
		}
		if err = feeder.clusterState.SetInitContainers(pod.ID, initContainerNames); err != nil {
			klog.V(0).InfoS("Failed to set init containers", "pod", klog.KRef(pod.ID.Namespace, pod.ID.PodName), "error", err)
		}
	}
}

func (feeder *clusterStateFeeder) loadPodsStreaming(streamer spec.PodSpecStreamer, syncer podSyncer) {
	pods, err := streamer.ListPods()
	if err != nil {
		klog.ErrorS(err, "Cannot get SimplePodSpecs, skipping LoadPods cycle")
		return
	}
	if !feeder.memorySaveMode && len(pods) > 0 {
		if capHint, ok := syncer.(interface{ EnsurePodCapacity(int) }); ok {
			capHint.EnsurePodCapacity(len(pods))
		}
	}
	syncGen := syncer.BeginPodSync()
	var roundCounts metrics_resources.SourceCounts
	var podCounts metrics_resources.SourceCounts
	for _, pod := range pods {
		podState, exists, unchanged, lastCounts := syncer.SyncPodStart(syncGen, pod)
		if feeder.memorySaveMode && !feeder.matchesVPALabels(pod.Namespace, labels.Set(pod.Labels)) {
			continue
		}
		if unchanged {
			for i := range lastCounts {
				roundCounts[i] += uint32(lastCounts[i])
			}
			continue
		}
		if !exists {
			podState = nil
		}
		podState = syncer.SyncPodUpsert(syncGen, podState, pod)
		podCounts = metrics_resources.SourceCounts{}
		for i := range pod.Spec.Containers {
			c := &pod.Spec.Containers[i]
			req := streamer.ExtractContainerResources(pod, c, i, false, &podCounts)
			syncer.SyncPodContainer(podState, c.Name, req)
		}
		for i := range pod.Spec.InitContainers {
			resourcehelpers.RecordInitContainerResourceSource(pod, &pod.Spec.InitContainers[i], i, &podCounts)
		}
		syncer.SyncPodFinish(podState, pod, [4]uint32(podCounts))
		roundCounts.Add(podCounts)
	}
	roundCounts.Flush()
	feeder.podsToDelete = syncer.CollectUnseenPods(syncGen, feeder.podsToDelete)
}

// DeleteRemovedPods deletes pods that were identified as removed in the last LoadPods call.
func (feeder *clusterStateFeeder) DeleteRemovedPods() {
	v3Enabled := klog.V(3).Enabled()
	for _, key := range feeder.podsToDelete {
		if v3Enabled {
			klog.V(3).InfoS("Deleting Pod", "pod", klog.KRef(key.Namespace, key.PodName))
		}
		feeder.clusterState.DeletePod(key)
	}
	clear(feeder.podsToDelete)
	feeder.podsToDelete = feeder.podsToDelete[:0]
}

func (feeder *clusterStateFeeder) recordObservedOOM(oomInfo oom.OomInfo) {
	if klog.V(3).Enabled() {
		klog.V(3).InfoS("OOM detected", "oomInfo", oomInfo)
	}
	if err := feeder.clusterState.RecordOOM(oomInfo.ContainerID, oomInfo.Timestamp, oomInfo.Memory); err != nil {
		klog.V(0).InfoS("Failed to record OOM", "oomInfo", oomInfo, "error", err)
	}
}

func (feeder *clusterStateFeeder) LoadRealTimeMetrics(ctx context.Context) {
	sampleCount := 0
	droppedSampleCount := 0
	containerCount := 0

	if streamer, ok := feeder.metricsClient.(metrics.MetricsStreamer); ok {
		if streamFeeder, ok := feeder.clusterState.(streamingMetricsFeeder); ok {
			var cachedPod *model.PodState
			var err error
			containerCount, err = streamer.StreamContainersMetrics(ctx, func(id model.ContainerID, snapshotTime time.Time, cpuUsage, memUsage model.ResourceAmount) {
				var added, dropped int
				cachedPod, added, dropped = streamFeeder.AddContainerMetricsCPUMem(
					id,
					snapshotTime,
					cpuUsage,
					memUsage,
					feeder.memorySaveMode,
					cachedPod,
				)
				sampleCount += added
				droppedSampleCount += dropped
			})
			if err != nil {
				klog.ErrorS(err, "Cannot get ContainerMetricsSnapshot from MetricsClient")
			}
			goto doneMetrics
		}
	}

	{
		containersMetrics, err := feeder.metricsClient.GetContainersMetrics(ctx)
		if err != nil {
			klog.ErrorS(err, "Cannot get ContainerMetricsSnapshot from MetricsClient")
		}
		containerCount = len(containersMetrics)
		if metricsFeeder, ok := feeder.clusterState.(realTimeMetricsFeeder); ok {
			var cachedPod *model.PodState
			for _, containerMetrics := range containersMetrics {
				var added, dropped int
				cachedPod, added, dropped = metricsFeeder.AddContainerMetrics(
					containerMetrics.ID,
					containerMetrics.SnapshotTime,
					containerMetrics.Usage,
					feeder.memorySaveMode,
					cachedPod,
				)
				sampleCount += added
				droppedSampleCount += dropped
			}
		} else {
			for _, containerMetrics := range containersMetrics {
				// Container metrics are fetched for all pods, however, not all pod states are tracked in memory saver mode.
				if pod, exists := feeder.clusterState.Pods()[containerMetrics.ID.PodID]; exists && pod != nil &&
					slices.Contains(pod.InitContainers, containerMetrics.ID.ContainerName) {
					if klog.V(3).Enabled() {
						klog.V(3).InfoS("Skipping metric samples for init container", "pod", klog.KRef(containerMetrics.ID.Namespace, containerMetrics.ID.PodName), "container", containerMetrics.ID.ContainerName)
					}
					droppedSampleCount += len(containerMetrics.Usage)
					continue
				}
				for _, sample := range newContainerUsageSamplesWithKey(containerMetrics) {
					if err := feeder.clusterState.AddSample(sample); err != nil {
						// Not all pod states are tracked in memory saver mode.
						if _, isKeyError := err.(model.KeyError); isKeyError && feeder.memorySaveMode {
							continue
						}
						klog.V(0).InfoS("Error adding metric sample", "sample", sample, "error", err)
						droppedSampleCount++
					} else {
						sampleCount++
					}
				}
			}
		}
	}

doneMetrics:
	if klog.V(3).Enabled() {
		klog.V(3).InfoS("ClusterSpec fed with ContainerUsageSamples", "sampleCount", sampleCount, "containerCount", containerCount, "droppedSampleCount", droppedSampleCount)
	}
	if feeder.oomDrainer != nil {
		feeder.oomDrainer.DrainObservedOoms(feeder.recordObservedOOM)
	} else {
	Loop:
		for {
			select {
			case oomInfo := <-feeder.oomChan:
				feeder.recordObservedOOM(oomInfo)
			default:
				break Loop
			}
		}
	}
	metrics_recommender.RecordAggregateContainerStatesCount(feeder.clusterState.StateMapSize())
}

func (feeder *clusterStateFeeder) matchesVPA(pod *spec.BasicPodSpec) bool {
	return feeder.matchesVPALabels(pod.ID.Namespace, labels.Set(pod.PodLabels))
}

func (feeder *clusterStateFeeder) matchesVPALabels(namespace string, podLabels labels.Set) bool {
	if matcher, ok := feeder.clusterState.(interface {
		MatchesVPALabels(string, labels.Set) bool
	}); ok {
		return matcher.MatchesVPALabels(namespace, podLabels)
	}
	for vpaKey, vpa := range feeder.clusterState.VPAs() {
		if vpaKey.Namespace == namespace && vpa.PodSelector.Matches(podLabels) {
			return true
		}
	}
	return false
}

func newContainerUsageSamplesWithKey(metrics *metrics.ContainerMetricsSnapshot) []*model.ContainerUsageSampleWithKey {
	samples := make([]*model.ContainerUsageSampleWithKey, 0, len(metrics.Usage))

	for metricName, resourceAmount := range metrics.Usage {
		sample := &model.ContainerUsageSampleWithKey{
			Container: metrics.ID,
			ContainerUsageSample: model.ContainerUsageSample{
				MeasureStart: metrics.SnapshotTime,
				Resource:     metricName,
				Usage:        resourceAmount,
			},
		}
		samples = append(samples, sample)
	}
	return samples
}

type condition struct {
	conditionType vpa_types.VerticalPodAutoscalerConditionType
	delete        bool
	message       string
}

//go:noinline
func findTopMostControllerPtr(ctx context.Context, fetcher controllerfetcher.ControllerFetcher, k controllerfetcher.ControllerKeyWithAPIVersion) (controllerfetcher.ControllerKeyWithAPIVersion, bool, error) {
	topPtr, err := fetcher.FindTopMostWellKnownOrScalable(ctx, &k)
	if err != nil || topPtr == nil {
		return controllerfetcher.ControllerKeyWithAPIVersion{}, false, err
	}
	return *topPtr, true, nil
}

func (feeder *clusterStateFeeder) validateTargetRef(ctx context.Context, vpa *vpa_types.VerticalPodAutoscaler) (bool, condition) {
	if vpa.Spec.TargetRef == nil {
		return false, condition{}
	}

	k := controllerfetcher.ControllerKeyWithAPIVersion{
		ControllerKey: controllerfetcher.ControllerKey{
			Namespace: vpa.Namespace,
			Kind:      vpa.Spec.TargetRef.Kind,
			Name:      vpa.Spec.TargetRef.Name,
		},
		ApiVersion: vpa.Spec.TargetRef.APIVersion,
	}
	var (
		top   controllerfetcher.ControllerKeyWithAPIVersion
		found bool
		err   error
	)
	if vf, ok := feeder.controllerFetcher.(interface {
		FindTopMostWellKnownOrScalableValue(context.Context, controllerfetcher.ControllerKeyWithAPIVersion) (controllerfetcher.ControllerKeyWithAPIVersion, bool, error)
	}); ok {
		top, found, err = vf.FindTopMostWellKnownOrScalableValue(ctx, k)
	} else {
		top, found, err = findTopMostControllerPtr(ctx, feeder.controllerFetcher, k)
	}
	if err != nil {
		target := fmt.Sprintf("%s.%s/%s", vpa.Spec.TargetRef.APIVersion, vpa.Spec.TargetRef.Kind, vpa.Spec.TargetRef.Name)
		return false, condition{conditionType: vpa_types.ConfigUnsupported, delete: false, message: fmt.Sprintf("Error checking if target %s is a topmost well-known or scalable controller: %s", target, err)}
	}
	if !found {
		target := fmt.Sprintf("%s.%s/%s", vpa.Spec.TargetRef.APIVersion, vpa.Spec.TargetRef.Kind, vpa.Spec.TargetRef.Name)
		return false, condition{conditionType: vpa_types.ConfigUnsupported, delete: false, message: fmt.Sprintf("Unknown error during checking if target %s is a topmost well-known or scalable controller", target)}
	}
	if top != k {
		target := fmt.Sprintf("%s.%s/%s", vpa.Spec.TargetRef.APIVersion, vpa.Spec.TargetRef.Kind, vpa.Spec.TargetRef.Name)
		return false, condition{conditionType: vpa_types.ConfigUnsupported, delete: false, message: fmt.Sprintf("The target %s has a parent controller but it should point to a topmost well-known or scalable controller", target)}
	}
	return true, condition{}
}

func (feeder *clusterStateFeeder) getSelector(ctx context.Context, vpa *vpa_types.VerticalPodAutoscaler) (labels.Selector, string, bool, [2]condition) {
	var (
		selector       labels.Selector
		selectorStr    string
		hasSelectorStr bool
		fetchErr       error
	)
	if strFetcher, ok := feeder.selectorFetcher.(selectorWithStringFetcher); ok {
		selector, selectorStr, fetchErr = strFetcher.FetchWithString(ctx, vpa)
		hasSelectorStr = fetchErr == nil && selector != nil
	} else {
		selector, fetchErr = feeder.selectorFetcher.Fetch(ctx, vpa)
	}
	if selector != nil {
		validTargetRef, unsupportedCondition := feeder.validateTargetRef(ctx, vpa)
		if !validTargetRef {
			return labels.Nothing(), nothingSelectorStr, true, [2]condition{
				unsupportedCondition,
				{conditionType: vpa_types.ConfigDeprecated, delete: true},
			}
		}
		return selector, selectorStr, hasSelectorStr, [2]condition{
			{conditionType: vpa_types.ConfigUnsupported, delete: true},
			{conditionType: vpa_types.ConfigDeprecated, delete: true},
		}
	}
	msg := "Cannot read targetRef"
	if fetchErr != nil {
		klog.ErrorS(fetchErr, "Cannot get target selector from VPA's targetRef")
		msg = fmt.Sprintf("Cannot read targetRef. Reason: %s", fetchErr.Error())
	}
	return labels.Nothing(), nothingSelectorStr, true, [2]condition{
		{conditionType: vpa_types.ConfigUnsupported, delete: false, message: msg},
		{conditionType: vpa_types.ConfigDeprecated, delete: true},
	}
}
