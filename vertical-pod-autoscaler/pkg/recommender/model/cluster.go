/*
Copyright 2017 The Kubernetes Authors.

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

package model

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"strings"
	"sync"
	"time"
	"unsafe"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/klog/v2"

	vpa_types "k8s.io/autoscaler/vertical-pod-autoscaler/pkg/apis/autoscaling.k8s.io/v1"
	controllerfetcher "k8s.io/autoscaler/vertical-pod-autoscaler/pkg/target/controller_fetcher"
	vpa_utils "k8s.io/autoscaler/vertical-pod-autoscaler/pkg/utils/vpa"
)

const (
	// RecommendationMissingMaxDuration is maximum time that we accept the recommendation can be missing.
	RecommendationMissingMaxDuration = 30 * time.Minute
)

// ClusterState holds all runtime information about the cluster required for the
// VPA operations, i.e. configuration of resources (pods, containers,
// VPA objects), aggregated utilization of compute resources (CPU, memory) and
// events (container OOMs).
// All input to the VPA Recommender algorithm lives in this structure.
type ClusterState interface {
	StateMapSize() int
	AddOrUpdatePod(podID PodID, newLabels labels.Set, phase corev1.PodPhase)
	SetInitContainers(podID PodID, initContainers []string) error
	GetInitContainers(podID PodID) []string
	GetContainer(containerID ContainerID) *ContainerState
	DeletePod(podID PodID)
	AddOrUpdateContainer(containerID ContainerID, request Resources) error
	AddSample(sample *ContainerUsageSampleWithKey) error
	RecordOOM(containerID ContainerID, timestamp time.Time, requestedMemory ResourceAmount) error
	AddOrUpdateVpa(apiObject *vpa_types.VerticalPodAutoscaler, selector labels.Selector) error
	DeleteVpa(vpaID VpaID) error
	MakeAggregateStateKey(pod *PodState, containerName string) AggregateStateKey
	RateLimitedGarbageCollectAggregateCollectionStates(ctx context.Context, now time.Time, controllerFetcher controllerfetcher.ControllerFetcher)
	RecordRecommendation(vpa *Vpa, now time.Time) error
	RecordRecommendationForID(vpaID VpaID, hasRecommendation bool, now time.Time) error
	GetMatchingPods(vpa *Vpa) []PodID
	GetControllerForPodUnderVPA(ctx context.Context, pod *PodState, controllerFetcher controllerfetcher.ControllerFetcher) *controllerfetcher.ControllerKeyWithAPIVersion
	GetControllingVPA(pod *PodState) *Vpa
	VPAs() map[VpaID]*Vpa
	SetObservedVPAs([]*vpa_types.VerticalPodAutoscaler)
	ObservedVPAs() []*vpa_types.VerticalPodAutoscaler
	Pods() map[PodID]*PodState
}

type clusterState struct {
	// Pods in the cluster.
	pods map[PodID]*PodState
	// VPA objects in the cluster.
	vpas map[VpaID]*Vpa
	// VPAs indexed by namespace for O(V_ns) pod/aggregation matching.
	vpasByNamespace map[string][]*Vpa
	// Cached canonical selector.String() per VPA to skip re-formatting on LoadVPAs ticks.
	vpaSelectorStrs map[VpaID]string
	// VPA objects in the cluster that have no recommendation mapped to the first
	// time we've noticed the recommendation missing or last time we logged
	// a warning about it.
	// TODO consider switching to a sync.Map for emptyVPAs
	emptyVPAs map[VpaID]time.Time
	// Observed VPAs. Used to check if there are updates needed.
	observedVPAs []*vpa_types.VerticalPodAutoscaler

	// All container aggregations where the usage samples are stored.
	aggregateStateMap map[aggregateStateKey]*AggregateContainerState
	// Map with all label sets used by the aggregations.
	labelSetMap labelSetMap
	// Interned canonical labelSetKey values for zero-alloc lookup from []byte buffers.
	canonicalLabelKeys map[labelSetKey]labelSetKey
	// Sparse out-of-line maps populated only for pods with init containers or non-standard phases.
	initContainers map[*PodState][]string
	extraPhases    map[*PodState]corev1.PodPhase

	lastAggregateContainerStateGC time.Time
	gcInterval                    time.Duration
	gcGeneration                  uint64
	podSyncGen                    uint64
	vpasIndexedCount              int
	lastCheckpointHeads           int
	lastCheckpointNodes           int
	hasLazyPods                   bool

	// Mutex to protect concurrent access to maps
	mutex sync.RWMutex
}

// StateMapSize is the number of pods being tracked by the VPA
func (cluster *clusterState) StateMapSize() int {
	return len(cluster.aggregateStateMap)
}

// AggregateStateKey determines the set of containers for which the usage samples
// are kept aggregated in the model.
type AggregateStateKey interface {
	Namespace() string
	ContainerName() string
	Labels() labels.Labels
}

// String representation of the labels.LabelSet. This is the value returned by
// labelSet.String(). As opposed to the LabelSet object, it can be used as a map key.
type labelSetKey string

// Map of label sets keyed by their string representation.
type labelSetMap map[labelSetKey]labels.Set

// AggregateContainerStatesMap is a map from AggregateStateKey to AggregateContainerState.
type aggregateContainerStatesMap map[AggregateStateKey]*AggregateContainerState

// podBlock1 co-allocates a PodState with inline storage for 1 container in an
// exact 192 B Go size-class heap object (96 B PodState + 16 B name + 80 B ContainerState).
type podBlock1 struct {
	pod         PodState
	inlineNames [1]string
	inline      [1]ContainerState
}

// podBlock2 co-allocates a PodState with inline storage for 2 containers in an
// exact 288 B Go size-class heap object (96 B PodState + 32 B names + 160 B ContainerStates).
type podBlock2 struct {
	pod         PodState
	inlineNames [2]string
	inline      [2]ContainerState
}

const (
	podInlineCountMask uint8 = 0x03 // bits 0..1: inline container count (0..2)
	podInlineCapShift  uint8 = 2    // bits 2..3: 0=none, 1=podBlock1, 2=podBlock2
	podInlineCapMask   uint8 = 0x03 << podInlineCapShift
	podDeletedBit      uint8 = 1 << 4 // bit 4: pod removed via DeletePod
	podLazyBit         uint8 = 1 << 5 // bit 5: inline containers not yet spilled to Containers map
)

const (
	podPhaseNone      uint8 = 0
	podPhasePending   uint8 = 1
	podPhaseRunning   uint8 = 2
	podPhaseSucceeded uint8 = 3
	podPhaseFailed    uint8 = 4
	podPhaseUnknown   uint8 = 5
	podPhaseExtra     uint8 = 255
)

func encodePodPhase(phase corev1.PodPhase) (uint8, bool) {
	switch phase {
	case "":
		return podPhaseNone, true
	case corev1.PodPending:
		return podPhasePending, true
	case corev1.PodRunning:
		return podPhaseRunning, true
	case corev1.PodSucceeded:
		return podPhaseSucceeded, true
	case corev1.PodFailed:
		return podPhaseFailed, true
	case corev1.PodPhase("Unknown"):
		return podPhaseUnknown, true
	default:
		return podPhaseExtra, false
	}
}

func decodePodPhase(code uint8) corev1.PodPhase {
	switch code {
	case podPhasePending:
		return corev1.PodPending
	case podPhaseRunning:
		return corev1.PodRunning
	case podPhaseSucceeded:
		return corev1.PodSucceeded
	case podPhaseFailed:
		return corev1.PodFailed
	case podPhaseUnknown:
		return corev1.PodPhase("Unknown")
	default:
		return ""
	}
}

func hashUIDRV(uid types.UID, rv string) uint64 {
	const (
		offset64 uint64 = 14695981039346656037
		prime64  uint64 = 1099511628211
	)
	h := offset64
	for i := 0; i < len(uid); i++ {
		h ^= uint64(uid[i])
		h *= prime64
	}
	h ^= 0xff
	h *= prime64
	for i := 0; i < len(rv); i++ {
		h ^= uint64(rv[i])
		h *= prime64
	}
	return h
}

// PodState holds runtime information about a single Pod.
type PodState struct {
	// Pointer-bearing fields grouped first to minimize Go GC ptrdata (64 B).
	// Containers that belong to the Pod, keyed by the container name.
	// May be nil while podLazyBit is set; materialized on demand by Pods()
	// or when a pod grows beyond its inline container capacity.
	Containers map[string]*ContainerState
	// Unchanged-pod fast-path cache for immutable informer *corev1.Pod snapshots.
	// Cleared on unseen/delete and on non-streaming mutations so removed pods are never pinned.
	lastPod *corev1.Pod
	cluster *clusterState
	// Set of labels attached to the Pod.
	labelSetKey labelSetKey
	// Unique id of the Pod.
	ID PodID

	// Pure-scalar tail (24 B, total struct size 96 B exact; skipped by GC scan).
	lastUIDRVHash       uint64
	lastSeenSync        uint32
	lastStatusCount     uint16
	lastInitStatusCount uint16
	labelGen            uint16
	lastSourceCounts    [4]uint8
	phaseCode           uint8
	inlineMeta          uint8
}

// Phase returns the lifecycle phase of the Pod.
func (pod *PodState) Phase() corev1.PodPhase {
	if pod.phaseCode == podPhaseExtra && pod.cluster != nil {
		return pod.cluster.extraPhases[pod]
	}
	return decodePodPhase(pod.phaseCode)
}

func (pod *PodState) setPhase(phase corev1.PodPhase) {
	code, standard := encodePodPhase(phase)
	if standard {
		if pod.phaseCode == podPhaseExtra && pod.cluster != nil {
			delete(pod.cluster.extraPhases, pod)
		}
		pod.phaseCode = code
		return
	}
	pod.phaseCode = podPhaseExtra
	if pod.cluster != nil {
		if pod.cluster.extraPhases == nil {
			pod.cluster.extraPhases = make(map[*PodState]corev1.PodPhase)
		}
		pod.cluster.extraPhases[pod] = phase
	}
}

func (pod *PodState) isContainersLazy() bool {
	return pod.inlineMeta&podLazyBit != 0
}

func (pod *PodState) setContainersLazy(lazy bool) {
	if lazy {
		pod.inlineMeta |= podLazyBit
	} else {
		pod.inlineMeta &^= podLazyBit
	}
}

func (pod *PodState) inlineCount() int {
	return int(pod.inlineMeta & podInlineCountMask)
}

func (pod *PodState) setInlineCount(n int) {
	pod.inlineMeta = (pod.inlineMeta &^ podInlineCountMask) | (uint8(n) & podInlineCountMask)
}

func (pod *PodState) inlineCap() int {
	return int((pod.inlineMeta & podInlineCapMask) >> podInlineCapShift)
}

func (pod *PodState) isDeleted() bool {
	return pod.inlineMeta&podDeletedBit != 0
}

func (pod *PodState) setDeleted() {
	pod.inlineMeta |= podDeletedBit
}

// inlineStorage returns the co-allocated inline container slices for pods
// constructed inside podBlock1 or podBlock2 (where pod is field 0 at offset 0).
func (pod *PodState) inlineStorage() ([]string, []ContainerState) {
	switch pod.inlineCap() {
	case 1:
		b := (*podBlock1)(unsafe.Pointer(pod))
		return b.inlineNames[:], b.inline[:]
	case 2:
		b := (*podBlock2)(unsafe.Pointer(pod))
		return b.inlineNames[:], b.inline[:]
	default:
		return nil, nil
	}
}

func (pod *PodState) bumpLabelGen() {
	pod.labelGen++
	if pod.labelGen == 0 {
		pod.forEachContainer(func(_ string, c *ContainerState) {
			c.cachedAgg = nil
		})
	}
}

func (pod *PodState) containerCount() int {
	if pod.isContainersLazy() {
		return pod.inlineCount()
	}
	return len(pod.Containers)
}

func (pod *PodState) getContainer(name string) (*ContainerState, bool) {
	if pod.isContainersLazy() {
		names, containers := pod.inlineStorage()
		n := pod.inlineCount()
		for i := range n {
			if names[i] == name {
				return &containers[i], true
			}
		}
		return nil, false
	}
	c, ok := pod.Containers[name]
	return c, ok
}

func (pod *PodState) forEachContainer(fn func(name string, container *ContainerState)) {
	if pod.isContainersLazy() {
		names, containers := pod.inlineStorage()
		n := pod.inlineCount()
		for i := range n {
			fn(names[i], &containers[i])
		}
		return
	}
	for name, c := range pod.Containers {
		fn(name, c)
	}
}

func (pod *PodState) containerNameOf(target *ContainerState) (string, bool) {
	if names, containers := pod.inlineStorage(); containers != nil {
		n := pod.inlineCount()
		for i := range n {
			if &containers[i] == target {
				return names[i], true
			}
		}
	}
	for name, c := range pod.Containers {
		if c == target {
			return name, true
		}
	}
	return "", false
}

func (pod *PodState) materializeContainers() {
	if !pod.isContainersLazy() {
		return
	}
	n := pod.inlineCount()
	m := make(map[string]*ContainerState, n)
	if names, containers := pod.inlineStorage(); containers != nil {
		for i := range n {
			m[names[i]] = &containers[i]
		}
	}
	pod.Containers = m
	pod.setContainersLazy(false)
}

// PodSyncer is an optional interface implemented by *clusterState to support
// zero-allocation streaming pod synchronization from LoadPods without altering
// the exported ClusterState interface.
type PodSyncer interface {
	BeginPodSync() uint64
	SyncPodStart(syncGen uint64, pod *corev1.Pod) (podState *PodState, exists bool, unchanged bool, lastCounts [4]uint16)
	SyncPodUpsert(syncGen uint64, podState *PodState, pod *corev1.Pod) *PodState
	SyncPodContainer(podState *PodState, containerName string, request Resources)
	SyncPodFinish(podState *PodState, pod *corev1.Pod, sourceCounts [4]uint32)
	CollectUnseenPods(syncGen uint64, dst []PodID) []PodID
}

// NewClusterState returns a new clusterState with no pods.
func NewClusterState(gcInterval time.Duration) *clusterState {
	return &clusterState{
		pods:                          make(map[PodID]*PodState),
		vpas:                          make(map[VpaID]*Vpa),
		vpasByNamespace:               make(map[string][]*Vpa),
		vpaSelectorStrs:               make(map[VpaID]string),
		emptyVPAs:                     make(map[VpaID]time.Time),
		aggregateStateMap:             make(map[aggregateStateKey]*AggregateContainerState),
		labelSetMap:                   make(labelSetMap),
		canonicalLabelKeys:            make(map[labelSetKey]labelSetKey),
		lastAggregateContainerStateGC: time.Unix(0, 0),
		gcInterval:                    gcInterval,
	}
}

// EnsurePodCapacity pre-sizes cluster.pods and cluster.aggregateStateMap on cold start
// to avoid repeated rehashing.
func (cluster *clusterState) EnsurePodCapacity(n int) {
	if len(cluster.pods) == 0 && n > 0 {
		cluster.pods = make(map[PodID]*PodState, n)
	}
	if len(cluster.aggregateStateMap) == 0 && n > 0 {
		cluster.aggregateStateMap = make(map[aggregateStateKey]*AggregateContainerState, n)
	}
}

// PodCount returns the number of tracked pods without materializing lazy
// PodState.Containers maps.
func (cluster *clusterState) PodCount() int {
	return len(cluster.pods)
}

func (cluster *clusterState) podLabels(pod *PodState) labels.Set {
	if pod.labelSetKey == "" {
		return nil
	}
	return cluster.labelSetMap[pod.labelSetKey]
}

func (cluster *clusterState) vpasForNamespace(namespace string) []*Vpa {
	if cluster.vpasIndexedCount == len(cluster.vpas) {
		return cluster.vpasByNamespace[namespace]
	}
	var out []*Vpa
	for _, vpa := range cluster.vpas {
		if vpa.ID.Namespace == namespace {
			out = append(out, vpa)
		}
	}
	return out
}

// MatchesVPALabels returns true if any VPA in namespace matches podLabels.
func (cluster *clusterState) MatchesVPALabels(namespace string, podLabels labels.Set) bool {
	for _, vpa := range cluster.vpasForNamespace(namespace) {
		if vpa.PodSelector != nil && vpa.PodSelector.Matches(podLabels) {
			return true
		}
	}
	return false
}

// ContainerUsageSampleWithKey holds a ContainerUsageSample together with the
// ID of the container it belongs to.
type ContainerUsageSampleWithKey struct {
	ContainerUsageSample
	Container ContainerID
}

func (cluster *clusterState) podLabelsEqual(pod *PodState, newLabels labels.Set) bool {
	if pod.labelSetKey == "" {
		return len(newLabels) == 0
	}
	existing, ok := cluster.labelSetMap[pod.labelSetKey]
	if !ok {
		return false
	}
	return maps.Equal(existing, newLabels)
}

// AddOrUpdatePod updates the state of the pod with a given PodID, if it is
// present in the cluster object. Otherwise a new pod is created and added to
// the Cluster object.
// If the labels of the pod have changed, it updates the links between the containers
// and the aggregations.
func (cluster *clusterState) AddOrUpdatePod(podID PodID, newLabels labels.Set, phase corev1.PodPhase) {
	pod, podExists := cluster.pods[podID]
	if podExists {
		pod.lastPod = nil
		if cluster.podLabelsEqual(pod, newLabels) {
			pod.setPhase(phase)
			return
		}
	} else {
		pod = newPod(podID, cluster)
		cluster.pods[podID] = pod
	}

	newlabelSetKey := cluster.getLabelSetKey(newLabels)
	if podExists && pod.labelSetKey != newlabelSetKey {
		// This Pod is already counted in the old VPA, remove the link.
		cluster.removePodFromItsVpa(pod)
	}
	if !podExists || pod.labelSetKey != newlabelSetKey {
		pod.labelSetKey = newlabelSetKey
		pod.bumpLabelGen()
		// Set the links between the containers and aggregations based on the current pod labels.
		pod.forEachContainer(func(containerName string, container *ContainerState) {
			agg := cluster.findOrCreateAggregateContainerStateForPod(pod, containerName)
			container.bindClusterAggregator(pod, agg, cluster.gcGeneration)
		})

		cluster.addPodToItsVpa(pod)
	}
	pod.setPhase(phase)
}

// SetInitContainers sets the names of init containers that belong to the pod.
// Requires the pod to be added to the clusterState first. Otherwise an error is
// returned.
func (cluster *clusterState) SetInitContainers(podID PodID, initContainers []string) error {
	pod, podExists := cluster.pods[podID]
	if !podExists || pod == nil {
		return NewKeyError(podID)
	}
	pod.lastPod = nil
	if len(initContainers) == 0 {
		delete(cluster.initContainers, pod)
		return nil
	}
	if cluster.initContainers == nil {
		cluster.initContainers = make(map[*PodState][]string)
	}
	cluster.initContainers[pod] = initContainers
	return nil
}

// GetInitContainers returns the slice of init container names for podID, or nil if none.
func (cluster *clusterState) GetInitContainers(podID PodID) []string {
	if len(cluster.initContainers) == 0 {
		return nil
	}
	pod := cluster.pods[podID]
	if pod == nil {
		return nil
	}
	return cluster.initContainers[pod]
}

// BeginPodSync advances the streaming pod-sync generation counter.
func (cluster *clusterState) BeginPodSync() uint64 {
	cluster.podSyncGen++
	if uint32(cluster.podSyncGen) == 0 {
		cluster.podSyncGen++
		for _, pod := range cluster.pods {
			if pod != nil {
				pod.lastSeenSync = 0
			}
		}
	}
	return cluster.podSyncGen
}

// SyncPodStart looks up pod in cluster.pods, marks it seen for syncGen, and
// checks whether the informer *corev1.Pod snapshot is unchanged since the last
// streaming sync.
func (cluster *clusterState) SyncPodStart(syncGen uint64, pod *corev1.Pod) (podState *PodState, exists, unchanged bool, counts [4]uint16) {
	podID := PodID{Namespace: pod.Namespace, PodName: pod.Name}
	podState, exists = cluster.pods[podID]
	if !exists {
		return nil, false, false, [4]uint16{}
	}
	podState.lastSeenSync = uint32(syncGen)
	if pod.UID != "" && pod.ResourceVersion != "" &&
		podState.lastPod == pod &&
		podState.lastUIDRVHash == hashUIDRV(pod.UID, pod.ResourceVersion) &&
		podState.Phase() == pod.Status.Phase &&
		len(pod.Spec.Containers) == podState.containerCount() &&
		len(pod.Status.ContainerStatuses) == int(podState.lastStatusCount) &&
		len(pod.Spec.InitContainers) == len(cluster.initContainers[podState]) &&
		len(pod.Status.InitContainerStatuses) == int(podState.lastInitStatusCount) {
		return podState, true, true, [4]uint16{
			uint16(podState.lastSourceCounts[0]),
			uint16(podState.lastSourceCounts[1]),
			uint16(podState.lastSourceCounts[2]),
			uint16(podState.lastSourceCounts[3]),
		}
	}
	return podState, true, false, [4]uint16{}
}

// SyncPodUpsert updates or inserts podState using the already-looked-up pointer.
func (cluster *clusterState) SyncPodUpsert(syncGen uint64, podState *PodState, pod *corev1.Pod) *PodState {
	newLabels := labels.Set(pod.Labels)
	podExists := podState != nil
	if podExists {
		if cluster.podLabelsEqual(podState, newLabels) {
			podState.setPhase(pod.Status.Phase)
			return podState
		}
	} else {
		podID := PodID{Namespace: pod.Namespace, PodName: pod.Name}
		podState = cluster.newPodForStreaming(podID, syncGen, len(pod.Spec.Containers))
		cluster.pods[podID] = podState
	}

	newlabelSetKey := cluster.getLabelSetKey(newLabels)
	if podExists && podState.labelSetKey != newlabelSetKey {
		// This Pod is already counted in the old VPA, remove the link.
		cluster.removePodFromItsVpa(podState)
	}
	if !podExists || podState.labelSetKey != newlabelSetKey {
		podState.labelSetKey = newlabelSetKey
		podState.bumpLabelGen()
		// Set the links between the containers and aggregations based on the current pod labels.
		podState.forEachContainer(func(containerName string, container *ContainerState) {
			agg := cluster.findOrCreateAggregateContainerStateForPod(podState, containerName)
			container.bindClusterAggregator(podState, agg, cluster.gcGeneration)
		})

		cluster.addPodToItsVpa(podState)
	}
	podState.setPhase(pod.Status.Phase)
	return podState
}

// SyncPodContainer updates or inserts containerName directly on podState.
func (cluster *clusterState) SyncPodContainer(podState *PodState, containerName string, request Resources) {
	if podState.isContainersLazy() {
		names, containers := podState.inlineStorage()
		n := podState.inlineCount()
		for i := range n {
			if names[i] == containerName {
				containers[i].Request = request
				return
			}
		}
		if n < len(containers) {
			agg := cluster.findOrCreateAggregateContainerStateForPod(podState, containerName)
			names[n] = containerName
			slot := uint8(1)
			if podState.inlineCap() == 2 {
				slot = uint8(2 + n)
			}
			containers[n].initClusterContainerState(request, podState, agg, cluster.gcGeneration, slot)
			podState.setInlineCount(n + 1)
			return
		}
		// Pod grew beyond its inline container capacity: spill to map without relocating inline entries.
		podState.materializeContainers()
	}
	if container, containerExists := podState.Containers[containerName]; !containerExists {
		agg := cluster.findOrCreateAggregateContainerStateForPod(podState, containerName)
		c := &ContainerState{}
		c.initClusterContainerState(request, podState, agg, cluster.gcGeneration, 0)
		podState.Containers[containerName] = c
	} else {
		container.Request = request
	}
}

// SyncPodFinish synchronizes InitContainers without allocating when unchanged
// and updates the unchanged-pod fast-path metadata.
func (cluster *clusterState) SyncPodFinish(podState *PodState, pod *corev1.Pod, sourceCounts [4]uint32) {
	initContainers := pod.Spec.InitContainers
	if len(initContainers) == 0 {
		delete(cluster.initContainers, podState)
	} else {
		prev := cluster.initContainers[podState]
		same := len(prev) == len(initContainers)
		if same {
			for i := range initContainers {
				if prev[i] != initContainers[i].Name {
					same = false
					break
				}
			}
		}
		if !same {
			names := make([]string, len(initContainers))
			for i := range initContainers {
				names[i] = initContainers[i].Name
			}
			if cluster.initContainers == nil {
				cluster.initContainers = make(map[*PodState][]string)
			}
			cluster.initContainers[podState] = names
		}
	}
	if pod.UID != "" && pod.ResourceVersion != "" &&
		len(pod.Status.ContainerStatuses) <= math.MaxUint16 &&
		len(pod.Status.InitContainerStatuses) <= math.MaxUint16 &&
		sourceCounts[0] <= math.MaxUint8 &&
		sourceCounts[1] <= math.MaxUint8 &&
		sourceCounts[2] <= math.MaxUint8 &&
		sourceCounts[3] <= math.MaxUint8 {
		podState.lastPod = pod
		podState.lastUIDRVHash = hashUIDRV(pod.UID, pod.ResourceVersion)
		podState.lastStatusCount = uint16(len(pod.Status.ContainerStatuses))
		podState.lastInitStatusCount = uint16(len(pod.Status.InitContainerStatuses))
		podState.lastSourceCounts = [4]uint8{
			uint8(sourceCounts[0]),
			uint8(sourceCounts[1]),
			uint8(sourceCounts[2]),
			uint8(sourceCounts[3]),
		}
	} else {
		podState.lastPod = nil
	}
}

// CollectUnseenPods records pods not seen during syncGen into dst[:0] and
// clears their cached pod pointers so removed pods are not retained.
func (cluster *clusterState) CollectUnseenPods(syncGen uint64, dst []PodID) []PodID {
	clear(dst)
	dst = dst[:0]
	wantSync := uint32(syncGen)
	for podID, pod := range cluster.pods {
		if pod.lastSeenSync != wantSync {
			pod.lastPod = nil
			dst = append(dst, podID)
		}
	}
	return dst
}

// addPodToItsVpa increases the count of Pods associated with a VPA object.
func (cluster *clusterState) addPodToItsVpa(pod *PodState) {
	vpas := cluster.vpasForNamespace(pod.ID.Namespace)
	if len(vpas) == 0 {
		return
	}
	podLabels := cluster.podLabels(pod)
	for _, vpa := range vpas {
		if vpa_utils.PodLabelsMatchVPA(pod.ID.Namespace, podLabels, vpa.ID.Namespace, vpa.PodSelector) {
			vpa.PodCount++
		}
	}
}

// removePodFromItsVpa decreases the count of Pods associated with a VPA object.
func (cluster *clusterState) removePodFromItsVpa(pod *PodState) {
	vpas := cluster.vpasForNamespace(pod.ID.Namespace)
	if len(vpas) == 0 {
		return
	}
	podLabels := cluster.podLabels(pod)
	for _, vpa := range vpas {
		if vpa_utils.PodLabelsMatchVPA(pod.ID.Namespace, podLabels, vpa.ID.Namespace, vpa.PodSelector) {
			vpa.PodCount--
		}
	}
}

// GetContainer returns the ContainerState object for a given ContainerID or
// null if it's not present in the model.
func (cluster *clusterState) GetContainer(containerID ContainerID) *ContainerState {
	pod, podExists := cluster.pods[containerID.PodID]
	if podExists && pod != nil {
		container, containerExists := pod.getContainer(containerID.ContainerName)
		if containerExists {
			return container
		}
	}
	return nil
}

// DeletePod removes an existing pod from the cluster.
func (cluster *clusterState) DeletePod(podID PodID) {
	pod, found := cluster.pods[podID]
	if found {
		pod.setDeleted()
		pod.lastPod = nil
		delete(cluster.initContainers, pod)
		delete(cluster.extraPhases, pod)
		cluster.removePodFromItsVpa(pod)
	}
	delete(cluster.pods, podID)
}

// AddOrUpdateContainer creates a new container with the given ContainerID and
// adds it to the parent pod in the clusterState object, if not yet present.
// Requires the pod to be added to the clusterState first. Otherwise an error is
// returned.
func (cluster *clusterState) AddOrUpdateContainer(containerID ContainerID, request Resources) error {
	pod, podExists := cluster.pods[containerID.PodID]
	if !podExists {
		return NewKeyError(containerID.PodID)
	}
	pod.lastPod = nil
	if pod.isContainersLazy() {
		pod.materializeContainers()
	}
	if container, containerExists := pod.Containers[containerID.ContainerName]; !containerExists {
		agg := cluster.findOrCreateAggregateContainerStateForPod(pod, containerID.ContainerName)
		c := &ContainerState{}
		c.initClusterContainerState(request, pod, agg, cluster.gcGeneration, 0)
		pod.Containers[containerID.ContainerName] = c
	} else {
		// Container aleady exists. Possibly update the request.
		container.Request = request
	}
	return nil
}

var errSampleDiscarded = errors.New("sample discarded (invalid or out of order)")

// RealTimeMetricsFeeder is an optional interface implemented by *clusterState
// to ingest per-container metrics snapshots without allocating intermediate
// ContainerUsageSampleWithKey slices or repeating pod/container map lookups.
type RealTimeMetricsFeeder interface {
	AddContainerMetrics(id ContainerID, snapshotTime time.Time, usage Resources, memorySaveMode bool, lastPod *PodState) (pod *PodState, added int, dropped int)
}

// StreamingMetricsFeeder is an optional interface implemented by *clusterState
// to ingest per-container CPU and memory usage samples directly without
// allocating intermediate ContainerMetricsSnapshot structs or model.Resources maps.
type StreamingMetricsFeeder interface {
	AddContainerMetricsCPUMem(id ContainerID, snapshotTime time.Time, cpuUsage, memUsage ResourceAmount, memorySaveMode bool, lastPod *PodState) (pod *PodState, added int, dropped int)
}

// AddSample adds a new usage sample to the proper container in the clusterState
// object. Requires the container as well as the parent pod to be added to the
// clusterState first. Otherwise an error is returned.
func (cluster *clusterState) AddSample(sample *ContainerUsageSampleWithKey) error {
	pod, podExists := cluster.pods[sample.Container.PodID]
	if !podExists {
		return NewKeyError(sample.Container.PodID)
	}
	containerState, containerExists := pod.getContainer(sample.Container.ContainerName)
	if !containerExists {
		return NewKeyError(sample.Container)
	}
	if !containerState.AddSample(&sample.ContainerUsageSample) {
		return errSampleDiscarded
	}
	return nil
}

//go:noinline
func logMissingContainerMetrics(id ContainerID, snapshotTime time.Time, usage Resources, err error) {
	for resource, amount := range usage {
		sample := &ContainerUsageSampleWithKey{
			Container: id,
			ContainerUsageSample: ContainerUsageSample{
				MeasureStart: snapshotTime,
				Resource:     resource,
				Usage:        amount,
			},
		}
		klog.V(0).InfoS("Error adding metric sample", "sample", sample, "error", err)
	}
}

//go:noinline
func logDiscardedContainerSample(id ContainerID, snapshotTime time.Time, resource ResourceName, amount ResourceAmount) {
	sample := &ContainerUsageSampleWithKey{
		Container: id,
		ContainerUsageSample: ContainerUsageSample{
			MeasureStart: snapshotTime,
			Resource:     resource,
			Usage:        amount,
		},
	}
	klog.V(0).InfoS("Error adding metric sample", "sample", sample, "error", errSampleDiscarded)
}

// AddContainerMetrics ingests all usage samples for a single container snapshot
// in one pod/container lookup, reusing lastPod when adjacent snapshots belong
// to the same pod and avoiding intermediate ContainerUsageSampleWithKey allocs.
func (cluster *clusterState) AddContainerMetrics(
	id ContainerID,
	snapshotTime time.Time,
	usage Resources,
	memorySaveMode bool,
	lastPod *PodState,
) (pod *PodState, added int, dropped int) {
	if len(usage) == 0 {
		return lastPod, 0, 0
	}
	if lastPod != nil && lastPod.ID == id.PodID {
		pod = lastPod
	} else {
		var exists bool
		pod, exists = cluster.pods[id.PodID]
		if !exists || pod == nil {
			if memorySaveMode {
				return lastPod, 0, 0
			}
			logMissingContainerMetrics(id, snapshotTime, usage, NewKeyError(id.PodID))
			return lastPod, 0, len(usage)
		}
	}

	if initContainers := cluster.initContainers[pod]; len(initContainers) > 0 && slices.Contains(initContainers, id.ContainerName) {
		if klog.V(3).Enabled() {
			klog.V(3).InfoS("Skipping metric samples for init container", "pod", klog.KRef(id.Namespace, id.PodName), "container", id.ContainerName)
		}
		return pod, 0, len(usage)
	}

	containerState, containerExists := pod.getContainer(id.ContainerName)
	if !containerExists {
		if memorySaveMode {
			return pod, 0, 0
		}
		logMissingContainerMetrics(id, snapshotTime, usage, NewKeyError(id))
		return pod, 0, len(usage)
	}

	cpuUsage, hasCPU := usage[ResourceCPU]
	memUsage, hasMem := usage[ResourceMemory]
	knownCount := 0
	if hasCPU {
		knownCount++
	}
	if hasMem {
		knownCount++
	}
	if hasCPU || hasMem {
		cpuAdded, memAdded := containerState.addCPUAndMemorySamples(snapshotTime, hasCPU, cpuUsage, hasMem, memUsage)
		if hasCPU {
			if cpuAdded {
				added++
			} else {
				logDiscardedContainerSample(id, snapshotTime, ResourceCPU, cpuUsage)
				dropped++
			}
		}
		if hasMem {
			if memAdded {
				added++
			} else {
				logDiscardedContainerSample(id, snapshotTime, ResourceMemory, memUsage)
				dropped++
			}
		}
	}
	if knownCount < len(usage) {
		for resource, amount := range usage {
			if resource == ResourceCPU || resource == ResourceMemory {
				continue
			}
			logDiscardedContainerSample(id, snapshotTime, resource, amount)
			dropped++
		}
	}
	return pod, added, dropped
}

//go:noinline
func logMissingContainerCPUMem(id ContainerID, snapshotTime time.Time, cpuUsage, memUsage ResourceAmount, err error) {
	logSample := func(res ResourceName, amount ResourceAmount) {
		sample := &ContainerUsageSampleWithKey{
			Container: id,
			ContainerUsageSample: ContainerUsageSample{
				MeasureStart: snapshotTime,
				Resource:     res,
				Usage:        amount,
			},
		}
		klog.V(0).InfoS("Error adding metric sample", "sample", sample, "error", err)
	}
	logSample(ResourceCPU, cpuUsage)
	logSample(ResourceMemory, memUsage)
}

// AddContainerMetricsCPUMem ingests CPU and memory usage samples for a single
// container in one pod/container lookup, reusing lastPod when adjacent
// containers belong to the same pod and performing zero heap allocations on the
// happy path.
func (cluster *clusterState) AddContainerMetricsCPUMem(
	id ContainerID,
	snapshotTime time.Time,
	cpuUsage, memUsage ResourceAmount,
	memorySaveMode bool,
	lastPod *PodState,
) (pod *PodState, added int, dropped int) {
	if lastPod != nil && lastPod.ID == id.PodID {
		pod = lastPod
	} else {
		var exists bool
		pod, exists = cluster.pods[id.PodID]
		if !exists || pod == nil {
			if memorySaveMode {
				return lastPod, 0, 0
			}
			logMissingContainerCPUMem(id, snapshotTime, cpuUsage, memUsage, NewKeyError(id.PodID))
			return lastPod, 0, 2
		}
	}

	if initContainers := cluster.initContainers[pod]; len(initContainers) > 0 && slices.Contains(initContainers, id.ContainerName) {
		if klog.V(3).Enabled() {
			klog.V(3).InfoS("Skipping metric samples for init container", "pod", klog.KRef(id.Namespace, id.PodName), "container", id.ContainerName)
		}
		return pod, 0, 2
	}

	containerState, containerExists := pod.getContainer(id.ContainerName)
	if !containerExists {
		if memorySaveMode {
			return pod, 0, 0
		}
		logMissingContainerCPUMem(id, snapshotTime, cpuUsage, memUsage, NewKeyError(id))
		return pod, 0, 2
	}

	cpuAdded, memAdded := containerState.addCPUAndMemorySamples(snapshotTime, true, cpuUsage, true, memUsage)
	if cpuAdded {
		added++
	} else {
		logDiscardedContainerSample(id, snapshotTime, ResourceCPU, cpuUsage)
		dropped++
	}
	if memAdded {
		added++
	} else {
		logDiscardedContainerSample(id, snapshotTime, ResourceMemory, memUsage)
		dropped++
	}
	return pod, added, dropped
}

// RecordOOM adds info regarding OOM event in the model as an artificial memory sample.
func (cluster *clusterState) RecordOOM(containerID ContainerID, timestamp time.Time, requestedMemory ResourceAmount) error {
	pod, podExists := cluster.pods[containerID.PodID]
	if !podExists {
		return NewKeyError(containerID.PodID)
	}
	containerState, containerExists := pod.getContainer(containerID.ContainerName)
	if !containerExists {
		return NewKeyError(containerID.ContainerName)
	}
	err := containerState.RecordOOM(timestamp, requestedMemory)
	if err != nil {
		return fmt.Errorf("error while recording OOM for %v, Reason: %v", containerID, err)
	}
	return nil
}

// AddOrUpdateVpa adds a new VPA with a given ID to the clusterState if it
// didn't yet exist. If the VPA already existed but had a different pod
// selector, the pod selector is updated. Updates the links between the VPA and
// all aggregations it matches.
func (cluster *clusterState) AddOrUpdateVpa(apiObject *vpa_types.VerticalPodAutoscaler, selector labels.Selector) error {
	var selectorStr string
	if selector != nil {
		selectorStr = selector.String()
	}
	return cluster.AddOrUpdateVpaWithSelectorString(apiObject, selector, selectorStr)
}

// AddOrUpdateVpaWithSelectorString updates or inserts a VPA using a precomputed
// selector.String() value to avoid re-formatting unchanged selectors on every LoadVPAs tick.
func (cluster *clusterState) AddOrUpdateVpaWithSelectorString(apiObject *vpa_types.VerticalPodAutoscaler, selector labels.Selector, selectorStr string) error {
	vpaID := VpaID{Namespace: apiObject.Namespace, VpaName: apiObject.Name}
	annotationsMap := apiObject.Annotations
	var recProvidedStatus corev1.ConditionStatus
	for i := range apiObject.Status.Conditions {
		if apiObject.Status.Conditions[i].Type == vpa_types.RecommendationProvided {
			recProvidedStatus = apiObject.Status.Conditions[i].Status
		}
	}
	var currentRecommendation *vpa_types.RecommendedPodResources
	if recProvidedStatus == corev1.ConditionTrue {
		currentRecommendation = apiObject.Status.Recommendation
	}

	vpa, vpaExists := cluster.vpas[vpaID]
	if vpaExists {
		prevSelectorStr, hasPrev := cluster.vpaSelectorStrs[vpaID]
		if !hasPrev && vpa.PodSelector != nil {
			prevSelectorStr = vpa.PodSelector.String()
		}
		if prevSelectorStr != selectorStr {
			// Pod selector was changed. Delete the VPA object and recreate
			// it with the new selector.
			if err := cluster.DeleteVpa(vpaID); err != nil {
				return err
			}
			vpaExists = false
		}
	}
	if !vpaExists {
		vpa = NewVpa(vpaID, selector, apiObject.CreationTimestamp.Time)
		cluster.vpas[vpaID] = vpa
		cluster.vpasByNamespace[vpaID.Namespace] = append(cluster.vpasByNamespace[vpaID.Namespace], vpa)
		cluster.vpasIndexedCount++
		cluster.vpaSelectorStrs[vpaID] = selectorStr
		if vpa.PodSelector != nil {
			for aggregationKey, aggregation := range cluster.aggregateStateMap {
				if aggregationKey.namespace != vpa.ID.Namespace {
					continue
				}
				vpa.useInternalAggregationIfMatching(aggregationKey, aggregation, cluster.labelSetMap[aggregationKey.labelSetKey])
			}
		}
		vpa.PodCount = len(cluster.GetMatchingPods(vpa))
	}
	vpa.TargetRef = apiObject.Spec.TargetRef
	vpa.Annotations = annotationsMap
	vpa.SetConditionsFromAPI(apiObject.Status.Conditions)
	vpa.SetRecommendationDirect(currentRecommendation)
	vpa.SetUpdateMode(apiObject.Spec.UpdatePolicy)
	vpa.SetResourcePolicy(apiObject.Spec.ResourcePolicy)
	vpa.SetAPIVersion(apiObject.GetObjectKind().GroupVersionKind().Version)
	vpa.Generation = apiObject.Generation
	return nil
}

// DeleteVpa removes a VPA with the given ID from the clusterState.
func (cluster *clusterState) DeleteVpa(vpaID VpaID) error {
	vpa, vpaExists := cluster.vpas[vpaID]
	if !vpaExists {
		return NewKeyError(vpaID)
	}
	vpa.forEachAggregation(func(_ string, state *AggregateContainerState) {
		state.MarkNotAutoscaled()
	})
	delete(cluster.vpas, vpaID)
	delete(cluster.vpaSelectorStrs, vpaID)
	if nsVPAs := cluster.vpasByNamespace[vpaID.Namespace]; len(nsVPAs) > 0 {
		for i, candidate := range nsVPAs {
			if candidate == vpa {
				last := len(nsVPAs) - 1
				nsVPAs[i] = nsVPAs[last]
				nsVPAs[last] = nil
				nsVPAs = nsVPAs[:last]
				if len(nsVPAs) == 0 {
					delete(cluster.vpasByNamespace, vpaID.Namespace)
				} else {
					cluster.vpasByNamespace[vpaID.Namespace] = nsVPAs
				}
				cluster.vpasIndexedCount--
				break
			}
		}
	}
	cluster.mutex.Lock()
	defer cluster.mutex.Unlock()
	delete(cluster.emptyVPAs, vpaID)
	return nil
}

func (cluster *clusterState) VPAs() map[VpaID]*Vpa {
	return cluster.vpas
}

func (cluster *clusterState) Pods() map[PodID]*PodState {
	if cluster.hasLazyPods {
		for _, pod := range cluster.pods {
			if pod != nil && pod.isContainersLazy() {
				pod.materializeContainers()
			}
		}
		cluster.hasLazyPods = false
	}
	return cluster.pods
}

func (cluster *clusterState) SetObservedVPAs(observedVPAs []*vpa_types.VerticalPodAutoscaler) {
	cluster.observedVPAs = observedVPAs
}

func (cluster *clusterState) ObservedVPAs() []*vpa_types.VerticalPodAutoscaler {
	return cluster.observedVPAs
}

func newPod(id PodID, cluster *clusterState) *PodState {
	return &PodState{
		ID:         id,
		Containers: make(map[string]*ContainerState),
		cluster:    cluster,
	}
}

func (cluster *clusterState) newPodForStreaming(id PodID, syncGen uint64, containerCap int) *PodState {
	if containerCap <= 1 {
		block := &podBlock1{
			pod: PodState{
				ID:           id,
				cluster:      cluster,
				lastSeenSync: uint32(syncGen),
				inlineMeta:   (1 << podInlineCapShift) | podLazyBit,
			},
		}
		cluster.hasLazyPods = true
		return &block.pod
	}
	if containerCap == 2 {
		block := &podBlock2{
			pod: PodState{
				ID:           id,
				cluster:      cluster,
				lastSeenSync: uint32(syncGen),
				inlineMeta:   (2 << podInlineCapShift) | podLazyBit,
			},
		}
		cluster.hasLazyPods = true
		return &block.pod
	}
	return &PodState{
		ID:           id,
		Containers:   make(map[string]*ContainerState, containerCap),
		cluster:      cluster,
		lastSeenSync: uint32(syncGen),
	}
}

type labelKV struct {
	k string
	v string
}

func labelKVByteAt(p labelKV, i int) byte {
	if i < len(p.k) {
		return p.k[i]
	}
	if i == len(p.k) {
		return '='
	}
	return p.v[i-len(p.k)-1]
}

// compareLabelKV compares two (key, value) pairs identically to
// strings.Compare(a.k+"="+a.v, b.k+"="+b.v) without allocating.
func compareLabelKV(a, b labelKV) int {
	minK := min(len(a.k), len(b.k))
	if a.k[:minK] != b.k[:minK] {
		if a.k[:minK] < b.k[:minK] {
			return -1
		}
		return 1
	}
	if len(a.k) == len(b.k) {
		return strings.Compare(a.v, b.v)
	}
	if len(a.k) < len(b.k) && b.k[len(a.k)] != '=' {
		if '=' < b.k[len(a.k)] {
			return -1
		}
		return 1
	}
	if len(b.k) < len(a.k) && a.k[len(b.k)] != '=' {
		if a.k[len(b.k)] < '=' {
			return -1
		}
		return 1
	}
	lenA := len(a.k) + 1 + len(a.v)
	lenB := len(b.k) + 1 + len(b.v)
	minLen := min(lenA, lenB)
	for i := minK; i < minLen; i++ {
		ca := labelKVByteAt(a, i)
		cb := labelKVByteAt(b, i)
		if ca != cb {
			if ca < cb {
				return -1
			}
			return 1
		}
	}
	if lenA < lenB {
		return -1
	}
	if lenA > lenB {
		return 1
	}
	return 0
}

// getLabelSetKey puts the given labelSet in the global labelSet map and returns a
// canonical labelSetKey so pods sharing labels reuse the same string header with
// zero heap allocations on cache hits.
func (cluster *clusterState) getLabelSetKey(labelSet labels.Set) labelSetKey {
	n := len(labelSet)
	if n == 0 {
		if existing, ok := cluster.labelSetMap[""]; ok {
			if !maps.Equal(existing, labelSet) {
				cluster.labelSetMap[""] = labelSet
			}
			return ""
		}
		cluster.labelSetMap[""] = labelSet
		return ""
	}
	var stackBuf [256]byte
	var buf []byte
	if n == 1 {
		for k, v := range labelSet {
			totalLen := len(k) + 1 + len(v)
			if totalLen <= len(stackBuf) {
				buf = stackBuf[:0]
			} else {
				buf = make([]byte, 0, totalLen)
			}
			buf = append(buf, k...)
			buf = append(buf, '=')
			buf = append(buf, v...)
		}
	} else {
		var pairsBuf [16]labelKV
		var pairs []labelKV
		if n <= len(pairsBuf) {
			pairs = pairsBuf[:0]
		} else {
			pairs = make([]labelKV, 0, n)
		}
		totalLen := n - 1
		for k, v := range labelSet {
			pairs = append(pairs, labelKV{k: k, v: v})
			totalLen += len(k) + 1 + len(v)
		}
		if n <= 16 {
			for i := 1; i < len(pairs); i++ {
				cur := pairs[i]
				j := i - 1
				for j >= 0 && compareLabelKV(cur, pairs[j]) < 0 {
					pairs[j+1] = pairs[j]
					j--
				}
				pairs[j+1] = cur
			}
		} else {
			slices.SortFunc(pairs, compareLabelKV)
		}
		if totalLen <= len(stackBuf) {
			buf = stackBuf[:0]
		} else {
			buf = make([]byte, 0, totalLen)
		}
		for i, p := range pairs {
			if i > 0 {
				buf = append(buf, ',')
			}
			buf = append(buf, p.k...)
			buf = append(buf, '=')
			buf = append(buf, p.v...)
		}
	}
	if canonicalKey, ok := cluster.canonicalLabelKeys[labelSetKey(buf)]; ok {
		if !maps.Equal(cluster.labelSetMap[canonicalKey], labelSet) {
			cluster.labelSetMap[canonicalKey] = labelSet
		}
		return canonicalKey
	}
	k := labelSetKey(buf)
	if cluster.canonicalLabelKeys == nil {
		cluster.canonicalLabelKeys = make(map[labelSetKey]labelSetKey)
	}
	cluster.canonicalLabelKeys[k] = k
	cluster.labelSetMap[k] = labelSet
	return k
}

func (cluster *clusterState) makeConcreteAggregateStateKey(pod *PodState, containerName string) aggregateStateKey {
	return aggregateStateKey{
		namespace:     pod.ID.Namespace,
		containerName: containerName,
		labelSetKey:   pod.labelSetKey,
		labelSetMap:   &cluster.labelSetMap,
	}
}

// MakeAggregateStateKey returns the AggregateStateKey that should be used
// to aggregate usage samples from a container with the given name in a given pod.
func (cluster *clusterState) MakeAggregateStateKey(pod *PodState, containerName string) AggregateStateKey {
	return cluster.makeConcreteAggregateStateKey(pod, containerName)
}

// aggregateStateKeyForContainerID returns the AggregateStateKey for the ContainerID.
// The pod with the corresponding PodID must already be present in the clusterState.
func (cluster *clusterState) aggregateStateKeyForContainerID(containerID ContainerID) AggregateStateKey {
	pod, podExists := cluster.pods[containerID.PodID]
	if !podExists {
		panic(fmt.Sprintf("Pod not present in the ClusterState: %s/%s", containerID.Namespace, containerID.PodName))
	}
	return cluster.MakeAggregateStateKey(pod, containerID.ContainerName)
}

// findOrCreateAggregateContainerState returns (possibly newly created) AggregateContainerState
// that should be used to aggregate usage samples from container with a given ID.
// The pod with the corresponding PodID must already be present in the clusterState.
func (cluster *clusterState) findOrCreateAggregateContainerState(containerID ContainerID) *AggregateContainerState {
	pod, podExists := cluster.pods[containerID.PodID]
	if !podExists {
		panic(fmt.Sprintf("Pod not present in the ClusterState: %s/%s", containerID.Namespace, containerID.PodName))
	}
	return cluster.findOrCreateAggregateContainerStateForPod(pod, containerID.ContainerName)
}

func (cluster *clusterState) findOrCreateAggregateContainerStateForPod(pod *PodState, containerName string) *AggregateContainerState {
	key := cluster.makeConcreteAggregateStateKey(pod, containerName)
	aggregateContainerState, aggregateStateExists := cluster.aggregateStateMap[key]
	if !aggregateStateExists {
		aggregateContainerState = NewAggregateContainerState()
		cluster.aggregateStateMap[key] = aggregateContainerState
		// Link the new aggregation to the existing VPAs in the same namespace.
		vpas := cluster.vpasForNamespace(key.namespace)
		if len(vpas) > 0 {
			podLabels := cluster.podLabels(pod)
			for _, vpa := range vpas {
				vpa.useInternalAggregationIfMatching(key, aggregateContainerState, podLabels)
			}
		}
	}
	return aggregateContainerState
}

func (cluster *clusterState) sweepOrphanedLabelSets() {
	if len(cluster.labelSetMap) == 0 {
		return
	}
	referenced := make(map[labelSetKey]struct{}, len(cluster.labelSetMap))
	for _, pod := range cluster.pods {
		if pod != nil {
			referenced[pod.labelSetKey] = struct{}{}
		}
	}
	for key := range cluster.aggregateStateMap {
		referenced[key.labelSetKey] = struct{}{}
	}
	for _, vpa := range cluster.vpas {
		for i := range vpa.internalAggEntries {
			referenced[vpa.internalAggEntries[i].key.labelSetKey] = struct{}{}
		}
		for aggKey := range vpa.aggregateContainerStates {
			if k, ok := aggKey.(aggregateStateKey); ok && k.labelSetMap == &cluster.labelSetMap {
				referenced[k.labelSetKey] = struct{}{}
			}
		}
	}
	for k := range cluster.labelSetMap {
		if _, alive := referenced[k]; !alive {
			delete(cluster.labelSetMap, k)
			delete(cluster.canonicalLabelKeys, k)
		}
	}
}

func (cluster *clusterState) invalidateAllContainerAggCaches() {
	for _, pod := range cluster.pods {
		if pod == nil {
			continue
		}
		pod.forEachContainer(func(_ string, c *ContainerState) {
			c.cachedAgg = nil
		})
	}
}

// garbageCollectAggregateCollectionStates removes obsolete AggregateCollectionStates from the clusterState.
// AggregateCollectionState is obsolete in following situations:
// 1) It has no samples and there are no more contributive pods - a pod is contributive in any of following situations:
//
//	a) It is in an active state - i.e. not PodSucceeded nor PodFailed.
//	b) Its associated controller (e.g. Deployment) still exists.
//
// 2) The last sample is too old to give meaningful recommendation (>8 days),
// 3) There are no samples and the aggregate state was created >8 days ago.
func (cluster *clusterState) garbageCollectAggregateCollectionStates(ctx context.Context, now time.Time, controllerFetcher controllerfetcher.ControllerFetcher) {
	klog.V(1).InfoS("Garbage collection of AggregateCollectionStates triggered")
	var keysToDelete []aggregateStateKey
	var emptyCandidates []aggregateStateKey
	for key, aggregateContainerState := range cluster.aggregateStateMap {
		if aggregateContainerState.isEmpty() {
			emptyCandidates = append(emptyCandidates, key)
		} else if aggregateContainerState.isExpired(now) {
			keysToDelete = append(keysToDelete, key)
			klog.V(1).InfoS("Removing expired AggregateCollectionState", "key", key)
		}
	}
	if len(emptyCandidates) > 0 {
		contributiveKeys := cluster.getContributiveAggregateStateKeys(ctx, controllerFetcher)
		for _, key := range emptyCandidates {
			if _, isKeyContributive := contributiveKeys[key]; !isKeyContributive {
				keysToDelete = append(keysToDelete, key)
				klog.V(1).InfoS("Removing empty and not contributive AggregateCollectionState", "key", key)
				continue
			}
			if aggregateContainerState := cluster.aggregateStateMap[key]; aggregateContainerState != nil && aggregateContainerState.isExpired(now) {
				keysToDelete = append(keysToDelete, key)
				klog.V(1).InfoS("Removing expired AggregateCollectionState", "key", key)
			}
		}
	}
	if len(keysToDelete) > 0 {
		cluster.gcGeneration++
		if uint16(cluster.gcGeneration) == 0 {
			cluster.invalidateAllContainerAggCaches()
		}
		for _, key := range keysToDelete {
			delete(cluster.aggregateStateMap, key)
			for _, vpa := range cluster.vpasForNamespace(key.namespace) {
				vpa.deleteInternalAggregation(key)
			}
		}
	}
	cluster.sweepOrphanedLabelSets()
}

// RateLimitedGarbageCollectAggregateCollectionStates removes obsolete AggregateCollectionStates from the clusterState.
// It performs clean up only if more than `gcInterval` passed since the last time it performed a cleanup.
// AggregateCollectionState is obsolete in following situations:
// 1) It has no samples and there are no more contributive pods - a pod is contributive in any of following situations:
//
//	a) It is in an active state - i.e. not PodSucceeded nor PodFailed.
//	b) Its associated controller (e.g. Deployment) still exists.
//
// 2) The last sample is too old to give meaningful recommendation (>8 days),
// 3) There are no samples and the aggregate state was created >8 days ago.
func (cluster *clusterState) RateLimitedGarbageCollectAggregateCollectionStates(ctx context.Context, now time.Time, controllerFetcher controllerfetcher.ControllerFetcher) {
	if now.Sub(cluster.lastAggregateContainerStateGC) < cluster.gcInterval {
		return
	}
	cluster.garbageCollectAggregateCollectionStates(ctx, now, controllerFetcher)
	cluster.lastAggregateContainerStateGC = now
}

func (cluster *clusterState) getContributiveAggregateStateKeys(ctx context.Context, controllerFetcher controllerfetcher.ControllerFetcher) map[aggregateStateKey]struct{} {
	contributiveKeys := make(map[aggregateStateKey]struct{}, len(cluster.aggregateStateMap))
	for _, pod := range cluster.pods {
		// Pod is considered contributive in any of following situations:
		// 1) It is in active state - i.e. not PodSucceeded nor PodFailed.
		// 2) Its associated controller (e.g. Deployment) still exists.
		phase := pod.Phase()
		podActive := phase != corev1.PodSucceeded && phase != corev1.PodFailed
		if podActive || cluster.GetControllerForPodUnderVPA(ctx, pod, controllerFetcher) != nil {
			pod.forEachContainer(func(container string, _ *ContainerState) {
				contributiveKeys[cluster.makeConcreteAggregateStateKey(pod, container)] = struct{}{}
			})
		}
	}
	return contributiveKeys
}

type checkpointActiveNode struct {
	container *ContainerState
	next      int32
}

// CheckpointPodIndex is a read-only transient index of containers whose memory
// aggregation window has not ended, built once per StoreCheckpoints pass using
// pointer-keyed flat-slab linked lists (zero retained heap after StoreCheckpoints).
type CheckpointPodIndex struct {
	labelSetMap *labelSetMap
	heads       map[*AggregateContainerState]int32
	nodes       []checkpointActiveNode
}

// Reset clears pointer references held by idx while retaining map and slice
// capacity for reuse on subsequent StoreCheckpoints passes.
func (idx *CheckpointPodIndex) Reset() {
	if idx == nil {
		return
	}
	if idx.heads != nil {
		clear(idx.heads)
	}
	if len(idx.nodes) > 0 {
		clear(idx.nodes)
		idx.nodes = idx.nodes[:0]
	}
	idx.labelSetMap = nil
}

// CheckpointPodIndexer is an optional interface implemented by *clusterState
// to accelerate checkpoint peak subtraction without modifying ClusterState.
type CheckpointPodIndexer interface {
	BuildCheckpointPodIndex(now time.Time) *CheckpointPodIndex
	ForEachMatchingActiveContainerForVPA(vpa *Vpa, now time.Time, stateMap ContainerNameToAggregateStateMap, fn func(*AggregateContainerState, *ContainerState))
}

// CheckpointPodIndexerInto is an optional interface implemented by *clusterState
// to reuse caller-owned CheckpointPodIndex backing storage across rounds.
type CheckpointPodIndexerInto interface {
	BuildCheckpointPodIndexInto(now time.Time, dst *CheckpointPodIndex) *CheckpointPodIndex
}

// BuildCheckpointPodIndex builds a transient read-only index of active containers
// (now.Before(container.WindowEnd)) keyed by live *AggregateContainerState pointer.
func (cluster *clusterState) BuildCheckpointPodIndex(now time.Time) *CheckpointPodIndex {
	return cluster.BuildCheckpointPodIndexInto(now, nil)
}

// BuildCheckpointPodIndexInto populates dst (if non-nil) or allocates a new
// CheckpointPodIndex, clearing and reusing dst's existing map and slice capacity.
func (cluster *clusterState) BuildCheckpointPodIndexInto(now time.Time, dst *CheckpointPodIndex) *CheckpointPodIndex {
	var heads map[*AggregateContainerState]int32
	var nodes []checkpointActiveNode
	if dst != nil {
		if dst.heads != nil {
			clear(dst.heads)
			heads = dst.heads
		}
		if len(dst.nodes) > 0 {
			// Clear pointer slots so deleted ContainerState objects are not retained.
			clear(dst.nodes)
		}
		nodes = dst.nodes[:0]
	}
	gcGen := uint16(cluster.gcGeneration)

	addActive := func(pod *PodState, containerName string, container *ContainerState) {
		if !container.IsBeforeWindowEnd(now) {
			return
		}
		var liveAgg *AggregateContainerState
		if container.cachedAgg != nil &&
			container.resolvePod() == pod &&
			!pod.isDeleted() &&
			container.cachedGen == gcGen &&
			container.cachedLabelGen == pod.labelGen {
			liveAgg = container.cachedAgg
		} else {
			liveAgg = cluster.aggregateStateMap[cluster.makeConcreteAggregateStateKey(pod, containerName)]
		}
		if liveAgg == nil {
			return
		}
		if heads == nil {
			headsHint := cluster.lastCheckpointHeads
			if headsHint <= 0 || headsHint > len(cluster.aggregateStateMap) {
				headsHint = len(cluster.aggregateStateMap)
			}
			heads = make(map[*AggregateContainerState]int32, headsHint)
			if cap(nodes) == 0 {
				nodesHint := cluster.lastCheckpointNodes
				if nodesHint <= 0 {
					nodesHint = len(cluster.pods)
				}
				nodes = make([]checkpointActiveNode, 0, nodesHint)
			}
		}
		head, exists := heads[liveAgg]
		if !exists {
			head = -1
		}
		idx := int32(len(nodes))
		nodes = append(nodes, checkpointActiveNode{container: container, next: head})
		heads[liveAgg] = idx
	}

	for _, pod := range cluster.pods {
		if pod.isContainersLazy() {
			names, containers := pod.inlineStorage()
			n := pod.inlineCount()
			for i := range n {
				addActive(pod, names[i], &containers[i])
			}
		} else {
			for containerName, container := range pod.Containers {
				addActive(pod, containerName, container)
			}
		}
	}
	cluster.lastCheckpointHeads = len(heads)
	cluster.lastCheckpointNodes = len(nodes)
	if dst == nil {
		return &CheckpointPodIndex{
			labelSetMap: &cluster.labelSetMap,
			heads:       heads,
			nodes:       nodes,
		}
	}
	dst.labelSetMap = &cluster.labelSetMap
	dst.heads = heads
	dst.nodes = nodes
	return dst
}

// ForEachMatchingActiveContainer invokes fn for each indexed active container whose
// aggregation key belongs to vpa and appears in stateMap.
func (idx *CheckpointPodIndex) ForEachMatchingActiveContainer(vpa *Vpa, stateMap ContainerNameToAggregateStateMap, fn func(*AggregateContainerState, *ContainerState)) {
	if idx == nil || len(idx.heads) == 0 || vpa.aggregationCount() == 0 || len(stateMap) == 0 {
		return
	}
	visit := func(containerName string, liveAgg *AggregateContainerState) {
		if liveAgg == nil {
			return
		}
		state, exists := stateMap[containerName]
		if !exists {
			return
		}
		head, found := idx.heads[liveAgg]
		if !found {
			return
		}
		for nodeIdx := head; nodeIdx >= 0; nodeIdx = idx.nodes[nodeIdx].next {
			fn(state, idx.nodes[nodeIdx].container)
		}
	}
	for i := range vpa.internalAggEntries {
		e := &vpa.internalAggEntries[i]
		visit(e.key.containerName, e.state)
	}
	for aggKey, liveAgg := range vpa.aggregateContainerStates {
		k, ok := aggKey.(aggregateStateKey)
		if !ok || k.labelSetMap != idx.labelSetMap {
			continue
		}
		visit(k.containerName, liveAgg)
	}
}

// ForEachMatchingActiveContainerForVPA scans cluster pods once for a single VPA
// without boxing AggregateStateKey values.
func (cluster *clusterState) ForEachMatchingActiveContainerForVPA(vpa *Vpa, now time.Time, stateMap ContainerNameToAggregateStateMap, fn func(*AggregateContainerState, *ContainerState)) {
	aggCount := vpa.aggregationCount()
	if aggCount == 0 || len(stateMap) == 0 {
		return
	}
	expectedAggs := make(map[*AggregateContainerState]*AggregateContainerState, aggCount)
	for i := range vpa.internalAggEntries {
		e := &vpa.internalAggEntries[i]
		if e.state == nil {
			continue
		}
		if state, exists := stateMap[e.key.containerName]; exists {
			expectedAggs[e.state] = state
		}
	}
	for aggKey, liveAgg := range vpa.aggregateContainerStates {
		if liveAgg == nil {
			continue
		}
		k, ok := aggKey.(aggregateStateKey)
		if !ok || k.labelSetMap != &cluster.labelSetMap {
			continue
		}
		if state, exists := stateMap[k.containerName]; exists {
			expectedAggs[liveAgg] = state
		}
	}
	if len(expectedAggs) == 0 {
		return
	}
	gcGen := uint16(cluster.gcGeneration)
	for _, pod := range cluster.pods {
		if pod.ID.Namespace != vpa.ID.Namespace {
			continue
		}
		pod.forEachContainer(func(containerName string, container *ContainerState) {
			if !container.IsBeforeWindowEnd(now) {
				return
			}
			var liveAgg *AggregateContainerState
			if container.cachedAgg != nil &&
				container.resolvePod() == pod &&
				!pod.isDeleted() &&
				container.cachedGen == gcGen &&
				container.cachedLabelGen == pod.labelGen {
				liveAgg = container.cachedAgg
			} else {
				liveAgg = cluster.aggregateStateMap[cluster.makeConcreteAggregateStateKey(pod, containerName)]
			}
			if liveAgg == nil {
				return
			}
			if state, exists := expectedAggs[liveAgg]; exists {
				fn(state, container)
			}
		})
	}
}

// RecordRecommendation marks the state of recommendation in the cluster. We
// keep track of empty recommendations and log information about them
// periodically.
func (cluster *clusterState) RecordRecommendation(vpa *Vpa, now time.Time) error {
	return cluster.RecordRecommendationForID(vpa.ID, vpa.HasRecommendation(), now)
}

// RecordRecommendationForID records recommendation presence for vpaID using a
// pre-computed hasRecommendation flag. In steady state when hasRecommendation is
// true and emptyVPAs does not contain vpaID, it takes only a shared read lock.
func (cluster *clusterState) RecordRecommendationForID(vpaID VpaID, hasRecommendation bool, now time.Time) error {
	if hasRecommendation {
		cluster.mutex.RLock()
		absent := len(cluster.emptyVPAs) == 0
		if !absent {
			_, present := cluster.emptyVPAs[vpaID]
			absent = !present
		}
		cluster.mutex.RUnlock()
		if absent {
			return nil
		}
		cluster.mutex.Lock()
		delete(cluster.emptyVPAs, vpaID)
		cluster.mutex.Unlock()
		return nil
	}
	cluster.mutex.Lock()
	defer cluster.mutex.Unlock()
	lastLogged, ok := cluster.emptyVPAs[vpaID]
	if !ok {
		cluster.emptyVPAs[vpaID] = now
	} else if lastLogged.Add(RecommendationMissingMaxDuration).Before(now) {
		cluster.emptyVPAs[vpaID] = now
		return fmt.Errorf("VPA %s/%s is missing recommendation for more than %v", vpaID.Namespace, vpaID.VpaName, RecommendationMissingMaxDuration)
	}
	return nil
}

// GetMatchingPods returns a list of currently active pods that match the
// given VPA. Traverses through all pods in the cluster - use sparingly.
func (cluster *clusterState) GetMatchingPods(vpa *Vpa) []PodID {
	matchingPods := []PodID{}
	if vpa.PodSelector == nil {
		return matchingPods
	}
	for podID, pod := range cluster.pods {
		if podID.Namespace != vpa.ID.Namespace {
			continue
		}
		if vpa.PodSelector.Matches(cluster.podLabels(pod)) {
			matchingPods = append(matchingPods, podID)
		}
	}
	return matchingPods
}

// GetControllerForPodUnderVPA returns controller associated with given Pod. Returns nil if Pod is not controlled by a VPA object.
func (cluster *clusterState) GetControllerForPodUnderVPA(ctx context.Context, pod *PodState, controllerFetcher controllerfetcher.ControllerFetcher) *controllerfetcher.ControllerKeyWithAPIVersion {
	controllingVPA := cluster.GetControllingVPA(pod)
	if controllingVPA != nil {
		controller := &controllerfetcher.ControllerKeyWithAPIVersion{
			ControllerKey: controllerfetcher.ControllerKey{
				Namespace: controllingVPA.ID.Namespace,
				Kind:      controllingVPA.TargetRef.Kind,
				Name:      controllingVPA.TargetRef.Name,
			},
			ApiVersion: controllingVPA.TargetRef.APIVersion,
		}
		topLevelController, _ := controllerFetcher.FindTopMostWellKnownOrScalable(ctx, controller)
		return topLevelController
	}
	return nil
}

// GetControllingVPA returns a VPA object controlling given Pod.
func (cluster *clusterState) GetControllingVPA(pod *PodState) *Vpa {
	vpas := cluster.vpasForNamespace(pod.ID.Namespace)
	if len(vpas) == 0 {
		return nil
	}
	podLabels := cluster.podLabels(pod)
	for _, vpa := range vpas {
		if vpa_utils.PodLabelsMatchVPA(pod.ID.Namespace, podLabels, vpa.ID.Namespace, vpa.PodSelector) {
			return vpa
		}
	}
	return nil
}

// Implementation of the AggregateStateKey interface. It can be used as a map key.
type aggregateStateKey struct {
	namespace     string
	containerName string
	labelSetKey   labelSetKey
	// Pointer to the global map from labelSetKey to labels.Set.
	// Note: a pointer is used so that two copies of the same key are equal.
	labelSetMap *labelSetMap
}

// Namespace returns the namespace for the aggregateStateKey.
func (k aggregateStateKey) Namespace() string {
	return k.namespace
}

// ContainerName returns the name of the container for the aggregateStateKey.
func (k aggregateStateKey) ContainerName() string {
	return k.containerName
}

// Labels returns the set of labels for the aggregateStateKey.
func (k aggregateStateKey) Labels() labels.Labels {
	if k.labelSetMap == nil {
		return labels.Set{}
	}
	return (*k.labelSetMap)[k.labelSetKey]
}
