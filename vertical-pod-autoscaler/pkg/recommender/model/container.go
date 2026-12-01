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
	"errors"
	"fmt"
	"time"
	"unsafe"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/klog/v2"

	vpa_types "k8s.io/autoscaler/vertical-pod-autoscaler/pkg/apis/autoscaling.k8s.io/v1"
	metrics_quality "k8s.io/autoscaler/vertical-pod-autoscaler/pkg/utils/metrics/quality"
)

// ContainerUsageSample is a measure of resource usage of a container over some
// interval.
type ContainerUsageSample struct {
	// Start of the measurement interval.
	MeasureStart time.Time
	// Average CPU usage in cores or memory usage in bytes.
	Usage ResourceAmount
	// Which resource is this sample for.
	Resource ResourceName
}

const (
	timeSetBit   uint32 = 1 << 31
	timeSlotBit  uint32 = 1 << 30
	timeNsecMask uint32 = timeSlotBit - 1
)

// extAggregator boxes an optional external ContainerStateAggregator interface
// (or parent PodState for rare >2-container heap-allocated cluster containers)
// behind a single pointer so inline cluster ContainerState structs stay at 80 B.
type extAggregator struct {
	a   ContainerStateAggregator
	pod *PodState
}

// ContainerState stores information about a single container instance.
// Each ContainerState has a pointer to the aggregation that is used for
// aggregating its usage samples.
// It holds the recent history of CPU and memory utilization.
//
//	Note: samples are added to intervals based on their start timestamps.
type ContainerState struct {
	// Pointer-bearing fields grouped first to minimize Go GC ptrdata (24 B).
	// Current request.
	Request Resources
	// Optional external aggregator (nil for inline cluster-owned containers) or
	// parent PodState cache for rare heap-allocated >2-container cluster containers.
	aggregator *extAggregator
	// Embedded cluster-owned aggregator cache (avoids 96 B ContainerStateAggregatorProxy).
	cachedAgg *AggregateContainerState

	// Pure-scalar tail (56 B, total struct size 80 B exact; skipped by GC scan).
	// Max memory usage observed in the current aggregation interval.
	memoryPeak ResourceAmount
	// Max memory usage estimated from an OOM event in the current aggregation interval.
	oomPeak ResourceAmount
	// Start of the latest memory/CPU samples and end of the current memory aggregation
	// interval stored as (sec, setBit|slotBit|nsec) to preserve exact nanosecond
	// precision and distinguish time.Unix(0, 0) from zero time.Time{}.
	// Bit 30 of lastMemSampleNsecAndSet and lastCPUSampleNsecAndSet encodes the
	// 2-bit inline slot index (0=heap, 1=podBlock1[0], 2=podBlock2[0], 3=podBlock2[1]).
	lastMemSampleSec        int64
	lastCPUSampleSec        int64
	windowEndSec            int64
	lastMemSampleNsecAndSet uint32
	lastCPUSampleNsecAndSet uint32
	windowEndNsecAndSet     uint32
	cachedGen               uint16
	cachedLabelGen          uint16
}

// NewContainerState returns a new ContainerState.
func NewContainerState(request Resources, aggregator ContainerStateAggregator) *ContainerState {
	var ext *extAggregator
	if aggregator != nil {
		ext = &extAggregator{a: aggregator}
	}
	return &ContainerState{
		Request:    request,
		aggregator: ext,
	}
}

func (container *ContainerState) inlineSlot() uint8 {
	return uint8(((container.lastMemSampleNsecAndSet >> 30) & 1) | (((container.lastCPUSampleNsecAndSet >> 30) & 1) << 1))
}

func (container *ContainerState) setInlineSlot(slot uint8) {
	if slot&1 != 0 {
		container.lastMemSampleNsecAndSet |= timeSlotBit
	} else {
		container.lastMemSampleNsecAndSet &^= timeSlotBit
	}
	if slot&2 != 0 {
		container.lastCPUSampleNsecAndSet |= timeSlotBit
	} else {
		container.lastCPUSampleNsecAndSet &^= timeSlotBit
	}
}

func (container *ContainerState) resolvePod() *PodState {
	switch container.inlineSlot() {
	case 1:
		return (*PodState)(unsafe.Add(unsafe.Pointer(container), -int(unsafe.Offsetof(podBlock1{}.inline))))
	case 2:
		return (*PodState)(unsafe.Add(unsafe.Pointer(container), -int(unsafe.Offsetof(podBlock2{}.inline))))
	case 3:
		return (*PodState)(unsafe.Add(unsafe.Pointer(container), -int(unsafe.Offsetof(podBlock2{}.inline)+unsafe.Sizeof(ContainerState{}))))
	default:
		if container.aggregator != nil {
			return container.aggregator.pod
		}
		return nil
	}
}

func (container *ContainerState) initClusterContainerState(request Resources, pod *PodState, agg *AggregateContainerState, gcGen uint64, inlineSlot uint8) {
	container.Request = request
	container.cachedAgg = agg
	container.cachedGen = uint16(gcGen)
	container.cachedLabelGen = pod.labelGen
	container.setInlineSlot(inlineSlot)
	if inlineSlot != 0 {
		container.aggregator = nil
		return
	}
	if container.aggregator == nil {
		container.aggregator = &extAggregator{pod: pod}
	} else {
		container.aggregator.a = nil
		container.aggregator.pod = pod
	}
}

func (container *ContainerState) bindClusterAggregator(pod *PodState, agg *AggregateContainerState, gcGen uint64) {
	container.cachedAgg = agg
	container.cachedGen = uint16(gcGen)
	container.cachedLabelGen = pod.labelGen
	if container.inlineSlot() != 0 {
		container.aggregator = nil
		return
	}
	if container.aggregator == nil {
		container.aggregator = &extAggregator{pod: pod}
	} else {
		container.aggregator.a = nil
		container.aggregator.pod = pod
	}
}

func packTime(ts time.Time, prevNsecAndSet uint32) (int64, uint32) {
	slotBit := prevNsecAndSet & timeSlotBit
	if ts.IsZero() {
		return 0, slotBit
	}
	return ts.Unix(), timeSetBit | slotBit | (uint32(ts.Nanosecond()) & timeNsecMask)
}

func unpackTime(sec int64, nsecAndSet uint32) time.Time {
	if nsecAndSet&timeSetBit == 0 {
		return time.Time{}
	}
	return time.Unix(sec, int64(nsecAndSet&timeNsecMask)).UTC()
}

func isBeforePackedTime(ts time.Time, sec int64, nsecAndSet uint32) bool {
	if nsecAndSet&timeSetBit == 0 {
		return ts.Before(time.Time{})
	}
	s := ts.Unix()
	if s != sec {
		return s < sec
	}
	return uint32(ts.Nanosecond()) < (nsecAndSet & timeNsecMask)
}

func isAfterPackedTime(ts time.Time, sec int64, nsecAndSet uint32) bool {
	if nsecAndSet&timeSetBit == 0 {
		return ts.After(time.Time{})
	}
	s := ts.Unix()
	if s != sec {
		return s > sec
	}
	return uint32(ts.Nanosecond()) > (nsecAndSet & timeNsecMask)
}

func (container *ContainerState) hasLastMemorySample() bool {
	return container.lastMemSampleNsecAndSet&timeSetBit != 0
}

func (container *ContainerState) setLastMemorySampleStart(ts time.Time) {
	container.lastMemSampleSec, container.lastMemSampleNsecAndSet = packTime(ts, container.lastMemSampleNsecAndSet)
}

func (container *ContainerState) lastMemorySampleStart() time.Time {
	return unpackTime(container.lastMemSampleSec, container.lastMemSampleNsecAndSet)
}

func (container *ContainerState) isBeforeLastMemorySample(ts time.Time) bool {
	return isBeforePackedTime(ts, container.lastMemSampleSec, container.lastMemSampleNsecAndSet)
}

func (container *ContainerState) setLastCPUSampleStart(ts time.Time) {
	container.lastCPUSampleSec, container.lastCPUSampleNsecAndSet = packTime(ts, container.lastCPUSampleNsecAndSet)
}

// LastCPUSampleStart returns the start time of the latest aggregated CPU usage sample.
func (container *ContainerState) LastCPUSampleStart() time.Time {
	return unpackTime(container.lastCPUSampleSec, container.lastCPUSampleNsecAndSet)
}

func (container *ContainerState) isAfterLastCPUSample(ts time.Time) bool {
	return isAfterPackedTime(ts, container.lastCPUSampleSec, container.lastCPUSampleNsecAndSet)
}

func (container *ContainerState) hasWindowEnd() bool {
	return container.windowEndNsecAndSet&timeSetBit != 0
}

func (container *ContainerState) setWindowEnd(ts time.Time) {
	container.windowEndSec, container.windowEndNsecAndSet = packTime(ts, container.windowEndNsecAndSet)
}

// WindowEnd returns the exclusive end time of the current memory aggregation interval.
func (container *ContainerState) WindowEnd() time.Time {
	return unpackTime(container.windowEndSec, container.windowEndNsecAndSet)
}

// IsBeforeWindowEnd reports whether ts is strictly before WindowEnd without allocating or constructing time.Time.
func (container *ContainerState) IsBeforeWindowEnd(ts time.Time) bool {
	return isBeforePackedTime(ts, container.windowEndSec, container.windowEndNsecAndSet)
}

func (sample *ContainerUsageSample) isValid(expectedResource ResourceName) bool {
	return sample.Usage >= 0 && sample.Resource == expectedResource
}

func (container *ContainerState) resolveConcreteAggregator() *AggregateContainerState {
	if container.aggregator != nil && container.aggregator.a != nil {
		switch a := container.aggregator.a.(type) {
		case *ContainerStateAggregatorProxy:
			return a.resolve()
		case *AggregateContainerState:
			return a
		default:
			return nil
		}
	}
	pod := container.resolvePod()
	if pod == nil || pod.cluster == nil {
		return nil
	}
	cluster := pod.cluster
	if container.cachedAgg != nil &&
		!pod.isDeleted() &&
		container.cachedLabelGen == pod.labelGen &&
		container.cachedGen == uint16(cluster.gcGeneration) {
		return container.cachedAgg
	}
	return container.resolveClusterAggregatorSlow(pod, cluster)
}

//go:noinline
func (container *ContainerState) resolveClusterAggregatorSlow(pod *PodState, cluster *clusterState) *AggregateContainerState {
	livePod, podExists := cluster.pods[pod.ID]
	if !podExists {
		panic(fmt.Sprintf("Pod not present in the ClusterState: %s/%s", pod.ID.Namespace, pod.ID.PodName))
	}
	containerName, found := pod.containerNameOf(container)
	if !found && livePod != pod {
		containerName, found = livePod.containerNameOf(container)
	}
	if !found {
		panic(fmt.Sprintf("Container not present in PodState: %s/%s", pod.ID.Namespace, pod.ID.PodName))
	}
	agg := cluster.findOrCreateAggregateContainerStateForPod(livePod, containerName)
	if livePod == pod {
		container.cachedAgg = agg
		container.cachedGen = uint16(cluster.gcGeneration)
		container.cachedLabelGen = livePod.labelGen
	}
	return agg
}

func observeQualityMetricsResolved(usageValue float64, isOOM bool, resource corev1.ResourceName, updateMode *vpa_types.UpdateMode, lastRecommendation corev1.ResourceList) {
	if lastRecommendation == nil {
		metrics_quality.ObserveQualityMetricsRecommendationMissing(usageValue, isOOM, resource, updateMode)
		return
	}
	recommendation := lastRecommendation[resource]
	if recommendation.IsZero() {
		metrics_quality.ObserveQualityMetricsRecommendationMissing(usageValue, isOOM, resource, updateMode)
		return
	}
	var recommendationValue float64
	switch resource {
	case corev1.ResourceCPU:
		recommendationValue = float64(recommendation.MilliValue()) / 1000.0
	case corev1.ResourceMemory:
		recommendationValue = float64(recommendation.Value())
	default:
		klog.V(0).InfoS("Unknown resource", "resource", resource)
		return
	}
	metrics_quality.ObserveQualityMetrics(usageValue, recommendationValue, isOOM, resource, updateMode)
}

func (container *ContainerState) addValidCPUSampleWithAgg(measureStart time.Time, cpuUsage ResourceAmount, agg *AggregateContainerState, needsRec bool, updateMode *vpa_types.UpdateMode, lastRec corev1.ResourceList) {
	cpuUsageCores := CoresFromCPUAmount(cpuUsage)
	if needsRec {
		observeQualityMetricsResolved(cpuUsageCores, false, corev1.ResourceCPU, updateMode, lastRec)
	}
	agg.AggregateCPUUsage.AddSample(cpuUsageCores, minSampleWeight, measureStart)
	if measureStart.After(agg.LastSampleStart) {
		agg.LastSampleStart = measureStart
	}
	if agg.FirstSampleStart.IsZero() || measureStart.Before(agg.FirstSampleStart) {
		agg.FirstSampleStart = measureStart
	}
	agg.TotalSamplesCount++
	container.setLastCPUSampleStart(measureStart)
}

func (container *ContainerState) addValidMemorySampleWithAgg(ts time.Time, usage ResourceAmount, isOOM bool, agg *AggregateContainerState, needsRec bool, updateMode *vpa_types.UpdateMode, lastRec corev1.ResourceList) {
	container.setLastMemorySampleStart(ts)
	if !container.hasWindowEnd() { // This is the first sample.
		container.setWindowEnd(ts)
	}

	// Each container aggregates one peak per aggregation interval. If the timestamp of the
	// current sample is earlier than the end of the current interval (WindowEnd) and is larger
	// than the current peak, the peak is updated in the aggregation by subtracting the old value
	// and adding the new value.
	addNewPeak := false
	if container.IsBeforeWindowEnd(ts) {
		oldMaxMem := container.GetMaxMemoryPeak()
		if oldMaxMem != 0 && usage > oldMaxMem {
			// Remove the old peak without interface-escaping a temporary ContainerUsageSample.
			agg.AggregateMemoryPeaks.SubtractSample(BytesFromMemoryAmount(oldMaxMem), 1.0, container.WindowEnd())
			addNewPeak = true
		}
	} else {
		// Shift the memory aggregation window to the next interval.
		memoryAggregationIntervalDuration := agg.MemoryAggregationIntervalDuration
		windowEnd := container.WindowEnd()
		shift := ts.Sub(windowEnd).Truncate(memoryAggregationIntervalDuration) + memoryAggregationIntervalDuration
		container.setWindowEnd(windowEnd.Add(shift))
		container.memoryPeak = 0
		container.oomPeak = 0
		addNewPeak = true
	}
	memBytes := BytesFromMemoryAmount(usage)
	if needsRec {
		observeQualityMetricsResolved(memBytes, isOOM, corev1.ResourceMemory, updateMode, lastRec)
	}
	if addNewPeak {
		agg.AggregateMemoryPeaks.AddSample(memBytes, 1.0, container.WindowEnd())
		if isOOM {
			container.oomPeak = usage
		} else {
			container.memoryPeak = usage
		}
	}
}

// addCPUAndMemorySamples processes CPU and/or memory usage samples for a single
// container in one pass, resolving the concrete aggregator and reading the last
// recommendation at most once across both resources.
func (container *ContainerState) addCPUAndMemorySamples(
	measureStart time.Time,
	hasCPU bool, cpuUsage ResourceAmount,
	hasMem bool, memUsage ResourceAmount,
) (cpuAdded, memAdded bool) {
	cpuValid := hasCPU && cpuUsage >= 0 && container.isAfterLastCPUSample(measureStart)
	memValid := hasMem && memUsage >= 0 && !container.isBeforeLastMemorySample(measureStart)
	if !cpuValid && !memValid {
		return false, false
	}
	agg := container.resolveConcreteAggregator()
	if agg == nil {
		if cpuValid {
			s := ContainerUsageSample{MeasureStart: measureStart, Usage: cpuUsage, Resource: ResourceCPU}
			cpuAdded = container.addCPUSample(&s)
		}
		if memValid {
			s := ContainerUsageSample{MeasureStart: measureStart, Usage: memUsage, Resource: ResourceMemory}
			memAdded = container.addMemorySample(&s, false)
		}
		return cpuAdded, memAdded
	}
	needsRec := agg.NeedsRecommendation()
	var updateMode *vpa_types.UpdateMode
	var lastRec corev1.ResourceList
	if needsRec {
		updateMode = agg.UpdateMode
		lastRec = agg.GetLastRecommendation()
	}
	if cpuValid {
		container.addValidCPUSampleWithAgg(measureStart, cpuUsage, agg, needsRec, updateMode, lastRec)
		cpuAdded = true
	}
	if memValid {
		container.addValidMemorySampleWithAgg(measureStart, memUsage, false, agg, needsRec, updateMode, lastRec)
		memAdded = true
	}
	return cpuAdded, memAdded
}

func (container *ContainerState) addCPUSample(sample *ContainerUsageSample) bool {
	// Order should not matter for the histogram, other than deduplication.
	if !sample.isValid(ResourceCPU) || !container.isAfterLastCPUSample(sample.MeasureStart) {
		return false // Discard invalid, duplicate or out-of-order samples.
	}
	if agg := container.resolveConcreteAggregator(); agg != nil {
		needsRec := agg.NeedsRecommendation()
		var updateMode *vpa_types.UpdateMode
		var lastRec corev1.ResourceList
		if needsRec {
			updateMode = agg.UpdateMode
			lastRec = agg.GetLastRecommendation()
		}
		container.addValidCPUSampleWithAgg(sample.MeasureStart, sample.Usage, agg, needsRec, updateMode, lastRec)
		return true
	}
	container.observeQualityMetrics(sample.Usage, false, corev1.ResourceCPU)
	container.aggregator.a.AddSample(sample)
	container.setLastCPUSampleStart(sample.MeasureStart)
	return true
}

func (container *ContainerState) observeQualityMetrics(usage ResourceAmount, isOOM bool, resource corev1.ResourceName) {
	if !container.aggregator.a.NeedsRecommendation() {
		return
	}
	updateMode := container.aggregator.a.GetUpdateMode()
	var usageValue float64
	switch resource {
	case corev1.ResourceCPU:
		usageValue = CoresFromCPUAmount(usage)
	case corev1.ResourceMemory:
		usageValue = BytesFromMemoryAmount(usage)
	default:
		klog.V(0).InfoS("Unknown resource", "resource", resource)
		return
	}
	observeQualityMetricsResolved(usageValue, isOOM, resource, updateMode, container.aggregator.a.GetLastRecommendation())
}

// GetMaxMemoryPeak returns maximum memory usage in the sample, possibly estimated from OOM
func (container *ContainerState) GetMaxMemoryPeak() ResourceAmount {
	return ResourceAmountMax(container.memoryPeak, container.oomPeak)
}

// GetOOMBumpUpRatio returns the ratio to increase resources when OOM is detected.
// It delegates to the aggregator's implementation.
func (container *ContainerState) GetOOMBumpUpRatio() float64 {
	if agg := container.resolveConcreteAggregator(); agg != nil {
		return agg.GetOOMBumpUpRatio()
	}
	return container.aggregator.a.GetOOMBumpUpRatio()
}

// GetOOMMinBumpUp returns the minimum amount to bump up resources when OOM is detected.
// It delegates to the aggregator's implementation.
func (container *ContainerState) GetOOMMinBumpUp() float64 {
	if agg := container.resolveConcreteAggregator(); agg != nil {
		return agg.GetOOMMinBumpUp()
	}
	return container.aggregator.a.GetOOMMinBumpUp()
}

// GetMemoryAggregationIntervalDuration returns the memory aggregation interval for this container.
// It delegates to the aggregator's implementation.
func (container *ContainerState) GetMemoryAggregationIntervalDuration() time.Duration {
	if agg := container.resolveConcreteAggregator(); agg != nil {
		return agg.GetMemoryAggregationIntervalDuration()
	}
	return container.aggregator.a.GetMemoryAggregationIntervalDuration()
}

func (container *ContainerState) addMemorySample(sample *ContainerUsageSample, isOOM bool) bool {
	ts := sample.MeasureStart
	// We always process OOM samples.
	if !sample.isValid(ResourceMemory) ||
		(!isOOM && container.isBeforeLastMemorySample(ts)) {
		return false // Discard invalid or outdated samples.
	}
	if agg := container.resolveConcreteAggregator(); agg != nil {
		needsRec := agg.NeedsRecommendation()
		var updateMode *vpa_types.UpdateMode
		var lastRec corev1.ResourceList
		if needsRec {
			updateMode = agg.UpdateMode
			lastRec = agg.GetLastRecommendation()
		}
		container.addValidMemorySampleWithAgg(ts, sample.Usage, isOOM, agg, needsRec, updateMode, lastRec)
		return true
	}
	container.setLastMemorySampleStart(ts)
	if !container.hasWindowEnd() { // This is the first sample.
		container.setWindowEnd(ts)
	}

	// Each container aggregates one peak per aggregation interval. If the timestamp of the
	// current sample is earlier than the end of the current interval (WindowEnd) and is larger
	// than the current peak, the peak is updated in the aggregation by subtracting the old value
	// and adding the new value.
	addNewPeak := false
	if container.IsBeforeWindowEnd(ts) {
		oldMaxMem := container.GetMaxMemoryPeak()
		if oldMaxMem != 0 && sample.Usage > oldMaxMem {
			// Remove the old peak.
			oldPeak := ContainerUsageSample{
				MeasureStart: container.WindowEnd(),
				Usage:        oldMaxMem,
				Resource:     ResourceMemory,
			}
			container.aggregator.a.SubtractSample(&oldPeak)
			addNewPeak = true
		}
	} else {
		// Shift the memory aggregation window to the next interval.
		memoryAggregationIntervalDuration := container.GetMemoryAggregationIntervalDuration()
		windowEnd := container.WindowEnd()
		shift := ts.Sub(windowEnd).Truncate(memoryAggregationIntervalDuration) + memoryAggregationIntervalDuration
		container.setWindowEnd(windowEnd.Add(shift))
		container.memoryPeak = 0
		container.oomPeak = 0
		addNewPeak = true
	}
	container.observeQualityMetrics(sample.Usage, isOOM, corev1.ResourceMemory)
	if addNewPeak {
		newPeak := ContainerUsageSample{
			MeasureStart: container.WindowEnd(),
			Usage:        sample.Usage,
			Resource:     ResourceMemory,
		}
		container.aggregator.a.AddSample(&newPeak)
		if isOOM {
			container.oomPeak = sample.Usage
		} else {
			container.memoryPeak = sample.Usage
		}
	}
	return true
}

// RecordOOM adds info regarding OOM event in the model as an artificial memory sample.
func (container *ContainerState) RecordOOM(timestamp time.Time, requestedMemory ResourceAmount) error {
	if agg := container.resolveConcreteAggregator(); agg != nil {
		// Discard OOMs that are too old to be relevant. The reference point is the
		// most recently observed memory sample, not WindowEnd: WindowEnd is the end
		// of the current aggregation interval and can sit up to a full interval ahead
		// of the latest real sample, so using it here would wrongly drop a fresh OOM
		// that landed just before an interval boundary (kubernetes/autoscaler#8548).
		if container.hasLastMemorySample() &&
			timestamp.Before(container.lastMemorySampleStart().Add(-1*agg.MemoryAggregationIntervalDuration)) {
			return fmt.Errorf("OOM event will be discarded - it is too old (%v)", timestamp)
		}
		// Get max of the request and the recent usage-based memory peak.
		// Omitting oomPeak here to protect against recommendation running too high on subsequent OOMs.
		memoryUsed := ResourceAmountMax(requestedMemory, container.memoryPeak)
		memoryNeeded := ResourceAmountMax(memoryUsed+MemoryAmountFromBytes(agg.OOMMinBumpUp),
			ScaleResource(memoryUsed, agg.OOMBumpUpRatio))
		if memoryNeeded < 0 {
			return errors.New("adding OOM sample failed")
		}
		needsRec := agg.NeedsRecommendation()
		var updateMode *vpa_types.UpdateMode
		var lastRec corev1.ResourceList
		if needsRec {
			updateMode = agg.UpdateMode
			lastRec = agg.GetLastRecommendation()
		}
		container.addValidMemorySampleWithAgg(timestamp, memoryNeeded, true, agg, needsRec, updateMode, lastRec)
		return nil
	}
	// Discard OOMs that are too old to be relevant. The reference point is the
	// most recently observed memory sample, not WindowEnd: WindowEnd is the end
	// of the current aggregation interval and can sit up to a full interval ahead
	// of the latest real sample, so using it here would wrongly drop a fresh OOM
	// that landed just before an interval boundary (kubernetes/autoscaler#8548).
	if container.hasLastMemorySample() &&
		timestamp.Before(container.lastMemorySampleStart().Add(-1*container.GetMemoryAggregationIntervalDuration())) {
		return fmt.Errorf("OOM event will be discarded - it is too old (%v)", timestamp)
	}
	// Get max of the request and the recent usage-based memory peak.
	// Omitting oomPeak here to protect against recommendation running too high on subsequent OOMs.
	memoryUsed := ResourceAmountMax(requestedMemory, container.memoryPeak)
	memoryNeeded := ResourceAmountMax(memoryUsed+MemoryAmountFromBytes(container.GetOOMMinBumpUp()),
		ScaleResource(memoryUsed, container.GetOOMBumpUpRatio()))

	oomMemorySample := ContainerUsageSample{
		MeasureStart: timestamp,
		Usage:        memoryNeeded,
		Resource:     ResourceMemory,
	}
	if !container.addMemorySample(&oomMemorySample, true) {
		return errors.New("adding OOM sample failed")
	}
	return nil
}

// AddSample adds a usage sample to the given ContainerState. Requires samples
// for a single resource to be passed in chronological order (i.e. in order of
// growing MeasureStart). Invalid samples (out of order or measure out of legal
// range) are discarded. Returns true if the sample was aggregated, false if it
// was discarded.
// Note: usage samples don't hold their end timestamp / duration. They are
// implicitly assumed to be disjoint when aggregating.
func (container *ContainerState) AddSample(sample *ContainerUsageSample) bool {
	switch sample.Resource {
	case ResourceCPU:
		return container.addCPUSample(sample)
	case ResourceMemory:
		return container.addMemorySample(sample, false)
	default:
		return false
	}
}
