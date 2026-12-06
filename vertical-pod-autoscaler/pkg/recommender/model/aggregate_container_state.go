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

// VPA collects CPU and memory usage measurements from all containers running in
// the cluster and aggregates them in memory in structures called
// AggregateContainerState.
// During aggregation the usage samples are grouped together by the key called
// AggregateStateKey and stored in structures such as histograms of CPU and
// memory usage, that are parts of the AggregateContainerState.
//
// The AggregateStateKey consists of the container name, the namespace and the
// set of labels on the pod the container belongs to. In other words, whenever
// two samples come from containers with the same name, in the same namespace
// and with the same pod labels, they end up in the same histogram.
//
// Recall that VPA produces one recommendation for all containers with a given
// name and namespace, having pod labels that match a given selector. Therefore
// for each VPA object and container name the recommender has to take all
// matching AggregateContainerStates and further aggregate them together, in
// order to obtain the final aggregation that is the input to the recommender
// function.

package model

import (
	"encoding/json"
	"fmt"
	"strconv"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/klog/v2"

	vpa_types "k8s.io/autoscaler/vertical-pod-autoscaler/pkg/apis/autoscaling.k8s.io/v1"
	"k8s.io/autoscaler/vertical-pod-autoscaler/pkg/features"
	"k8s.io/autoscaler/vertical-pod-autoscaler/pkg/recommender/util"
)

// ContainerNameToAggregateStateMap maps a container name to AggregateContainerState
// that aggregates state of containers with that name.
type ContainerNameToAggregateStateMap map[string]*AggregateContainerState

const (
	// SupportedCheckpointVersion is the tag of the supported version of serialized checkpoints.
	// Version id should be incremented on every non incompatible change, i.e. if the new
	// version of the recommender binary can't initialize from the old checkpoint format or the
	// previous version of the recommender binary can't initialize from the new checkpoint format.
	SupportedCheckpointVersion = "v3"
)

var (
	// DefaultControlledResources is a default value of Spec.ResourcePolicy.ContainerPolicies[].ControlledResources.
	DefaultControlledResources = []ResourceName{ResourceCPU, ResourceMemory}
	// defaultScalingModeAuto is a shared read-only default value to avoid
	// per-call heap allocations in UpdateFromPolicy.
	defaultScalingModeAuto = vpa_types.ContainerScalingModeAuto
)

// ContainerStateAggregator is an interface for objects that consume and
// aggregate container usage samples.
type ContainerStateAggregator interface {
	// AddSample aggregates a single usage sample.
	AddSample(sample *ContainerUsageSample)
	// SubtractSample removes a single usage sample. The subtracted sample
	// should be equal to some sample that was aggregated with AddSample()
	// in the past.
	SubtractSample(sample *ContainerUsageSample)
	// GetLastRecommendation returns last recommendation calculated for this
	// aggregator.
	GetLastRecommendation() corev1.ResourceList
	// NeedsRecommendation returns true if this aggregator should have
	// a recommendation calculated.
	NeedsRecommendation() bool
	// GetUpdateMode returns the update mode of VPA controlling this aggregator,
	// nil if aggregator is not autoscaled.
	GetUpdateMode() *vpa_types.UpdateMode
	// GetOOMBumpUpRatio returns the OOM bump up ratio for this container
	GetOOMBumpUpRatio() float64
	// GetOOMMinBumpUp returns the minimum OOM bump up value for this container
	GetOOMMinBumpUp() float64
	// GetMemoryAggregationIntervalDuration returns the memory aggregation interval for this container.
	GetMemoryAggregationIntervalDuration() time.Duration
}

// AggregateContainerState holds input signals aggregated from a set of containers.
// It can be used as an input to compute the recommendation.
// The CPU and memory distributions use decaying histograms by default
// (see NewAggregateContainerState()).
// Implements ContainerStateAggregator interface.
type AggregateContainerState struct {
	// Pointer-bearing fields are grouped at the start of the struct to minimize
	// Go GC pointer bitmap scan length (ptrdata).
	// AggregateCPUUsage is a distribution of all CPU samples.
	AggregateCPUUsage util.Histogram
	// AggregateMemoryPeaks is a distribution of memory peaks from all containers:
	// each container should add one peak per memory aggregation interval (e.g. once every 24h).
	AggregateMemoryPeaks util.Histogram
	// Note: first/last sample timestamps as well as the sample count are based only on CPU samples.
	FirstSampleStart time.Time
	LastSampleStart  time.Time
	CreationTime     time.Time

	// Following fields are needed to correctly report quality metrics
	// for VPA. When we record a new sample in an AggregateContainerState
	// we want to know if it needs recommendation, if the recommendation
	// is present and if the automatic updates are on (are we able to
	// apply the recommendation to the pods).
	lastRecommendation  corev1.ResourceList
	UpdateMode          *vpa_types.UpdateMode
	ScalingMode         *vpa_types.ContainerScalingMode
	ControlledResources *[]ResourceName

	// Pure-scalar tail (no pointers; skipped by GC pointer scanning).
	TotalSamplesCount                 int
	OOMBumpUpRatio                    float64
	OOMMinBumpUp                      float64
	MemoryAggregationIntervalDuration time.Duration
	MemoryAggregationIntervalCount    int64
	mutex                             sync.Mutex
	IsUnderVPA                        bool
}

// GetLastRecommendation returns last recorded recommendation in a thread-safe manner.
func (a *AggregateContainerState) GetLastRecommendation() corev1.ResourceList {
	a.mutex.Lock()
	rec := a.lastRecommendation
	a.mutex.Unlock()
	return rec
}

// SetLastRecommendation sets the last recorded recommendation in a thread-safe manner.
func (a *AggregateContainerState) SetLastRecommendation(recommendation corev1.ResourceList) {
	a.mutex.Lock()
	a.lastRecommendation = recommendation
	a.mutex.Unlock()
}

// SwapLastRecommendation sets the last recorded recommendation and returns the
// previous recommendation under a single mutex acquisition.
func (a *AggregateContainerState) SwapLastRecommendation(recommendation corev1.ResourceList) corev1.ResourceList {
	a.mutex.Lock()
	prev := a.lastRecommendation
	a.lastRecommendation = recommendation
	a.mutex.Unlock()
	return prev
}

// NeedsRecommendation returns true if the state should have recommendation calculated.
func (a *AggregateContainerState) NeedsRecommendation() bool {
	return a.IsUnderVPA && a.ScalingMode != nil && *a.ScalingMode != vpa_types.ContainerScalingModeOff
}

// GetUpdateMode returns the update mode of VPA controlling this aggregator,
// nil if aggregator is not autoscaled.
func (a *AggregateContainerState) GetUpdateMode() *vpa_types.UpdateMode {
	return a.UpdateMode
}

// GetScalingMode returns the container scaling mode of the container
// represented byt his aggregator, nil if aggregator is not autoscaled.
func (a *AggregateContainerState) GetScalingMode() *vpa_types.ContainerScalingMode {
	return a.ScalingMode
}

// GetControlledResources returns the list of resources controlled by VPA controlling this aggregator.
// Returns default if not set.
func (a *AggregateContainerState) GetControlledResources() []ResourceName {
	if a.ControlledResources != nil {
		return *a.ControlledResources
	}
	return DefaultControlledResources
}

// GetOOMBumpUpRatio returns the ratio by which to increase the memory recommendation in case of OOM
func (a *AggregateContainerState) GetOOMBumpUpRatio() float64 {
	return a.OOMBumpUpRatio
}

// GetOOMMinBumpUp returns the minimum absolute increase in memory recommendation in case of OOM
func (a *AggregateContainerState) GetOOMMinBumpUp() float64 {
	return a.OOMMinBumpUp
}

// GetMemoryAggregationIntervalDuration returns the memory aggregation interval for this container state.
func (a *AggregateContainerState) GetMemoryAggregationIntervalDuration() time.Duration {
	return a.MemoryAggregationIntervalDuration
}

// MarkNotAutoscaled registers that this container state is not controlled by
// a VPA object.
func (a *AggregateContainerState) MarkNotAutoscaled() {
	a.IsUnderVPA = false
	a.SetLastRecommendation(nil)
	a.UpdateMode = nil
	a.ScalingMode = nil
	a.ControlledResources = nil
}

// MergeContainerState merges two AggregateContainerStates.
func (a *AggregateContainerState) MergeContainerState(other *AggregateContainerState) {
	a.AggregateCPUUsage.Merge(other.AggregateCPUUsage)
	a.AggregateMemoryPeaks.Merge(other.AggregateMemoryPeaks)

	if a.FirstSampleStart.IsZero() ||
		(!other.FirstSampleStart.IsZero() && other.FirstSampleStart.Before(a.FirstSampleStart)) {
		a.FirstSampleStart = other.FirstSampleStart
	}
	if other.LastSampleStart.After(a.LastSampleStart) {
		a.LastSampleStart = other.LastSampleStart
	}
	a.TotalSamplesCount += other.TotalSamplesCount
}

// aggregateContainerStateBlock co-allocates an AggregateContainerState with
// its two decaying histograms in a single 352 B heap object (ptrdata 296 B),
// avoiding two separate histogram heap allocations per live container state
// while preserving the exact *decayingHistogram interface concrete types.
type aggregateContainerStateBlock struct {
	cpu   util.DecayingHistogramStorage
	mem   util.DecayingHistogramStorage
	state AggregateContainerState
}

// NewAggregateContainerState returns a new, empty AggregateContainerState.
func NewAggregateContainerState() *AggregateContainerState {
	config := GetAggregationsConfig()
	block := &aggregateContainerStateBlock{
		state: AggregateContainerState{
			CreationTime:                      time.Now(),
			OOMBumpUpRatio:                    config.OOMBumpUpRatio,
			OOMMinBumpUp:                      config.OOMMinBumpUp,
			MemoryAggregationIntervalDuration: config.MemoryAggregationIntervalDuration,
			MemoryAggregationIntervalCount:    config.MemoryAggregationIntervalCount,
		},
	}
	block.state.AggregateCPUUsage = block.cpu.Init(config.CPUHistogramOptions, config.CPUHistogramDecayHalfLife)
	block.state.AggregateMemoryPeaks = block.mem.Init(config.MemoryHistogramOptions, config.MemoryHistogramDecayHalfLife)
	return &block.state
}

// AddSample aggregates a single usage sample.
func (a *AggregateContainerState) AddSample(sample *ContainerUsageSample) {
	switch sample.Resource {
	case ResourceCPU:
		a.addCPUSample(sample)
	case ResourceMemory:
		a.AggregateMemoryPeaks.AddSample(BytesFromMemoryAmount(sample.Usage), 1.0, sample.MeasureStart)
	default:
		panic(fmt.Sprintf("AddSample doesn't support resource '%s'", sample.Resource))
	}
}

// SubtractSample removes a single usage sample from an aggregation.
// The subtracted sample should be equal to some sample that was aggregated with
// AddSample() in the past.
// Only memory samples can be subtracted at the moment. Support for CPU could be
// added if necessary.
func (a *AggregateContainerState) SubtractSample(sample *ContainerUsageSample) {
	switch sample.Resource {
	case ResourceMemory:
		a.AggregateMemoryPeaks.SubtractSample(BytesFromMemoryAmount(sample.Usage), 1.0, sample.MeasureStart)
	default:
		panic(fmt.Sprintf("SubtractSample doesn't support resource '%s'", sample.Resource))
	}
}

func (a *AggregateContainerState) addCPUSample(sample *ContainerUsageSample) {
	cpuUsageCores := CoresFromCPUAmount(sample.Usage)
	a.AggregateCPUUsage.AddSample(
		cpuUsageCores, minSampleWeight, sample.MeasureStart)
	if sample.MeasureStart.After(a.LastSampleStart) {
		a.LastSampleStart = sample.MeasureStart
	}
	if a.FirstSampleStart.IsZero() || sample.MeasureStart.Before(a.FirstSampleStart) {
		a.FirstSampleStart = sample.MeasureStart
	}
	a.TotalSamplesCount++
}

// SaveToCheckpoint serializes AggregateContainerState as VerticalPodAutoscalerCheckpointStatus.
// The serialization may result in loss of precission of the histograms.
func (a *AggregateContainerState) SaveToCheckpoint() (*vpa_types.VerticalPodAutoscalerCheckpointStatus, error) {
	memory, err := a.AggregateMemoryPeaks.SaveToChekpoint()
	if err != nil {
		return nil, err
	}
	cpu, err := a.AggregateCPUUsage.SaveToChekpoint()
	if err != nil {
		return nil, err
	}
	return &vpa_types.VerticalPodAutoscalerCheckpointStatus{
		LastUpdateTime:    metav1.NewTime(time.Now()),
		FirstSampleStart:  metav1.NewTime(a.FirstSampleStart),
		LastSampleStart:   metav1.NewTime(a.LastSampleStart),
		TotalSamplesCount: a.TotalSamplesCount,
		MemoryHistogram:   *memory,
		CPUHistogram:      *cpu,
		Version:           SupportedCheckpointVersion,
	}, nil
}

// AppendCheckpointPatchJSON appends an RFC 6902 JSON patch replacing /status with
// the serialized VerticalPodAutoscalerCheckpointStatus directly into dst, avoiding
// intermediate HistogramCheckpoint map allocations when histograms implement
// util.CheckpointJSONAppender.
func (a *AggregateContainerState) AppendCheckpointPatchJSON(dst []byte, lastUpdateTime time.Time) ([]byte, error) {
	dst = append(dst, `[{"op":"replace","path":"/status","value":{"lastUpdateTime":`...)
	dst = appendCheckpointTimeJSON(dst, lastUpdateTime)
	dst = append(dst, `,"version":"`+SupportedCheckpointVersion+`","cpuHistogram":`...)
	var err error
	dst, err = appendHistogramCheckpointJSON(dst, a.AggregateCPUUsage)
	if err != nil {
		return nil, err
	}
	dst = append(dst, `,"memoryHistogram":`...)
	dst, err = appendHistogramCheckpointJSON(dst, a.AggregateMemoryPeaks)
	if err != nil {
		return nil, err
	}
	dst = append(dst, `,"firstSampleStart":`...)
	dst = appendCheckpointTimeJSON(dst, a.FirstSampleStart)
	dst = append(dst, `,"lastSampleStart":`...)
	dst = appendCheckpointTimeJSON(dst, a.LastSampleStart)
	if a.TotalSamplesCount != 0 {
		dst = append(dst, `,"totalSamplesCount":`...)
		dst = strconv.AppendInt(dst, int64(a.TotalSamplesCount), 10)
	}
	dst = append(dst, `}}]`...)
	return dst, nil
}

func appendHistogramCheckpointJSON(dst []byte, h util.Histogram) ([]byte, error) {
	if appender, ok := h.(util.CheckpointJSONAppender); ok {
		return appender.AppendCheckpointJSON(dst)
	}
	cp, err := h.SaveToChekpoint()
	if err != nil {
		return nil, err
	}
	b, err := json.Marshal(cp)
	if err != nil {
		return nil, err
	}
	return append(dst, b...), nil
}

func appendCheckpointTimeJSON(dst []byte, t time.Time) []byte {
	if t.IsZero() {
		return append(dst, "null"...)
	}
	dst = append(dst, '"')
	dst = t.UTC().AppendFormat(dst, time.RFC3339)
	return append(dst, '"')
}

// LoadFromCheckpoint deserializes data from VerticalPodAutoscalerCheckpointStatus
// into the AggregateContainerState.
func (a *AggregateContainerState) LoadFromCheckpoint(checkpoint *vpa_types.VerticalPodAutoscalerCheckpointStatus) error {
	if checkpoint.Version != SupportedCheckpointVersion {
		return fmt.Errorf("unsupported checkpoint version %s", checkpoint.Version)
	}
	a.TotalSamplesCount = checkpoint.TotalSamplesCount
	a.FirstSampleStart = checkpoint.FirstSampleStart.Time
	a.LastSampleStart = checkpoint.LastSampleStart.Time
	err := a.AggregateMemoryPeaks.LoadFromCheckpoint(&checkpoint.MemoryHistogram)
	if err != nil {
		return err
	}
	err = a.AggregateCPUUsage.LoadFromCheckpoint(&checkpoint.CPUHistogram)
	if err != nil {
		return err
	}
	return nil
}

func (a *AggregateContainerState) isExpired(now time.Time) bool {
	if a.isEmpty() {
		return now.Sub(a.CreationTime) >= a.getMemoryAggregationWindowLength()
	}
	return now.Sub(a.LastSampleStart) >= a.getMemoryAggregationWindowLength()
}

func (a *AggregateContainerState) isEmpty() bool {
	return a.TotalSamplesCount == 0
}

func (*AggregateContainerState) convertQuantityToFloat64(quantity *resource.Quantity) float64 {
	if quantity == nil {
		return 0.0
	}
	return float64(quantity.MilliValue()) / 1000.0
}

// getMemoryAggregationWindowLength returns the total length of the memory usage history aggregated by VPA.
func (a *AggregateContainerState) getMemoryAggregationWindowLength() time.Duration {
	return a.MemoryAggregationIntervalDuration * time.Duration(a.MemoryAggregationIntervalCount)
}

// UpdateFromPolicy updates container state scaling mode and controlled resources based on resource
// policy of the VPA object.
func (a *AggregateContainerState) UpdateFromPolicy(resourcePolicy *vpa_types.ContainerResourcePolicy) {
	// ContainerScalingModeAuto is the default scaling mode
	a.ScalingMode = &defaultScalingModeAuto
	if resourcePolicy != nil && resourcePolicy.Mode != nil {
		a.ScalingMode = resourcePolicy.Mode
	}
	a.ControlledResources = &DefaultControlledResources
	if resourcePolicy != nil && resourcePolicy.ControlledResources != nil {
		a.ControlledResources = ResourceNamesApiToModel(*resourcePolicy.ControlledResources)
	}

	// Per VPA components - feature flag "PerVPAConfig" must be enabled
	if resourcePolicy != nil {
		if resourcePolicy.OOMBumpUpRatio != nil {
			if features.Enabled(features.PerVPAConfig) {
				a.OOMBumpUpRatio = a.convertQuantityToFloat64(resourcePolicy.OOMBumpUpRatio)
			} else {
				klog.InfoS("oomBumpUpRatio is set but PerVPAConfig feature gate is disabled, falling back to default value")
			}
		}

		if resourcePolicy.OOMMinBumpUp != nil {
			if features.Enabled(features.PerVPAConfig) {
				a.OOMMinBumpUp = a.convertQuantityToFloat64(resourcePolicy.OOMMinBumpUp)
			} else {
				klog.InfoS("oomMinBumpUp is set but PerVPAConfig feature gate is disabled, falling back to default value")
			}
		}

		if resourcePolicy.MemoryAggregationIntervalSeconds != nil {
			if features.Enabled(features.PerVPAConfig) {
				a.MemoryAggregationIntervalDuration = time.Second * time.Duration(*resourcePolicy.MemoryAggregationIntervalSeconds)
			} else {
				klog.InfoS("memoryAggregationIntervalSeconds is set but %s feature gate is disabled, falling back to default value", features.PerVPAConfig)
			}
		}

		if resourcePolicy.MemoryAggregationIntervalCount != nil {
			if features.Enabled(features.PerVPAConfig) {
				a.MemoryAggregationIntervalCount = *resourcePolicy.MemoryAggregationIntervalCount
			} else {
				klog.InfoS("memoryAggregationIntervalCount is set but %s feature gate is disabled, falling back to default value", features.PerVPAConfig)
			}
		}
	}
}

// AggregateStateByContainerName takes a set of AggregateContainerStates and merge them
// grouping by the container name. The result is a map from the container name to the aggregation
// from all input containers with the given name.
func AggregateStateByContainerName[M ~map[K]*AggregateContainerState, K interface {
	comparable
	ContainerName() string
}](aggregateContainerStateMap M) ContainerNameToAggregateStateMap {
	containerNameToAggregateStateMap := make(ContainerNameToAggregateStateMap)
	for aggregationKey, aggregation := range aggregateContainerStateMap {
		containerName := aggregationKey.ContainerName()
		aggregateContainerState, isInitialized := containerNameToAggregateStateMap[containerName]
		if !isInitialized {
			aggregateContainerState = NewAggregateContainerState()
			containerNameToAggregateStateMap[containerName] = aggregateContainerState
		}
		aggregateContainerState.MergeContainerState(aggregation)
	}
	return containerNameToAggregateStateMap
}

// ContainerStateAggregatorProxy is a wrapper for ContainerStateAggregator
// that creates ContainerStateAgregator for container if it is no longer
// present in the cluster state.
type ContainerStateAggregatorProxy struct {
	containerID    ContainerID
	cluster        *clusterState
	cachedPod      *PodState
	cachedAgg      *AggregateContainerState
	cachedLabelKey labelSetKey
	cachedGen      uint64
}

// NewContainerStateAggregatorProxy creates a ContainerStateAggregatorProxy
// pointing to the cluster state.
func NewContainerStateAggregatorProxy(cluster *clusterState, containerID ContainerID) ContainerStateAggregator {
	return &ContainerStateAggregatorProxy{
		containerID: containerID,
		cluster:     cluster,
	}
}

func (p *ContainerStateAggregatorProxy) resolve() *AggregateContainerState {
	if p.cachedAgg != nil &&
		p.cachedPod != nil &&
		!p.cachedPod.isDeleted() &&
		p.cachedPod.labelSetKey == p.cachedLabelKey &&
		p.cachedGen == p.cluster.gcGeneration {
		return p.cachedAgg
	}
	pod, podExists := p.cluster.pods[p.containerID.PodID]
	if !podExists {
		panic(fmt.Sprintf("Pod not present in the ClusterState: %s/%s", p.containerID.Namespace, p.containerID.PodName))
	}
	agg := p.cluster.findOrCreateAggregateContainerStateForPod(pod, p.containerID.ContainerName)
	p.cachedPod = pod
	p.cachedAgg = agg
	p.cachedLabelKey = pod.labelSetKey
	p.cachedGen = p.cluster.gcGeneration
	return agg
}

// AddSample adds a container sample to the aggregator.
func (p *ContainerStateAggregatorProxy) AddSample(sample *ContainerUsageSample) {
	p.resolve().AddSample(sample)
}

// SubtractSample subtracts a container sample from the aggregator.
func (p *ContainerStateAggregatorProxy) SubtractSample(sample *ContainerUsageSample) {
	p.resolve().SubtractSample(sample)
}

// GetLastRecommendation returns last recorded recommendation.
func (p *ContainerStateAggregatorProxy) GetLastRecommendation() corev1.ResourceList {
	return p.resolve().GetLastRecommendation()
}

// NeedsRecommendation returns true if the aggregator should have recommendation calculated.
func (p *ContainerStateAggregatorProxy) NeedsRecommendation() bool {
	return p.resolve().NeedsRecommendation()
}

// GetUpdateMode returns update mode of VPA controlling the aggregator.
func (p *ContainerStateAggregatorProxy) GetUpdateMode() *vpa_types.UpdateMode {
	return p.resolve().GetUpdateMode()
}

// GetScalingMode returns scaling mode of container represented by the aggregator.
func (p *ContainerStateAggregatorProxy) GetScalingMode() *vpa_types.ContainerScalingMode {
	return p.resolve().GetScalingMode()
}

// GetOOMMinBumpUp returns the minimum amount to bump up resources when OOM is detected.
// This implementation returns 0 to satisfy the interface requirement.
func (p *ContainerStateAggregatorProxy) GetOOMMinBumpUp() float64 {
	return p.resolve().GetOOMMinBumpUp()
}

// GetOOMBumpUpRatio returns the ratio to increase resources when OOM is detected.
// This implementation returns 0 to satisfy the interface requirement.
func (p *ContainerStateAggregatorProxy) GetOOMBumpUpRatio() float64 {
	return p.resolve().GetOOMBumpUpRatio()
}

// GetMemoryAggregationIntervalDuration returns the memory aggregation interval from the underlying aggregate container state.
func (p *ContainerStateAggregatorProxy) GetMemoryAggregationIntervalDuration() time.Duration {
	return p.resolve().GetMemoryAggregationIntervalDuration()
}
