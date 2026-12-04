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

package oom

import (
	"strings"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/client-go/tools/cache"
	"k8s.io/klog/v2"

	"k8s.io/autoscaler/vertical-pod-autoscaler/pkg/recommender/model"
	resourcehelpers "k8s.io/autoscaler/vertical-pod-autoscaler/pkg/utils/resources"
)

const maxObservedOomsCapacity = 5000

// OomInfo contains data of the OOM event occurrence
type OomInfo struct {
	Timestamp   time.Time
	Memory      model.ResourceAmount
	ContainerID model.ContainerID
}

// Observer can observe pod resource update and collect OOM events.
type Observer interface {
	GetObservedOomsChannel() chan OomInfo
	OnEvent(*corev1.Event)
	cache.ResourceEventHandler
}

// OOMDrainer is an optional interface implemented by Observer implementations
// that support draining observed OOM events directly without allocating a
// fixed-size channel buffer upfront.
type OOMDrainer interface {
	DrainObservedOoms(fn func(OomInfo))
}

// observer can observe pod resource update and collect OOM events.
// Events are buffered in a dynamically grown bounded ring queue (capped at
// maxObservedOomsCapacity with blocking backpressure) so an idle observer
// retains 0 B instead of a pre-allocated 5000-element channel (~400 KiB).
// Calling GetObservedOomsChannel lazily materializes a 5000-element channel
// and flushes any buffered events in FIFO order without spawning goroutines.
type observer struct {
	mu                  sync.Mutex
	notFull             *sync.Cond
	buf                 []OomInfo
	head                int
	count               int
	observedOomsChannel chan OomInfo
}

// NewObserver returns new instance of the observer.
func NewObserver() *observer {
	o := &observer{}
	o.notFull = sync.NewCond(&o.mu)
	return o
}

func (o *observer) push(info OomInfo) {
	o.mu.Lock()
	for o.observedOomsChannel == nil && o.count >= maxObservedOomsCapacity {
		if o.notFull == nil {
			o.notFull = sync.NewCond(&o.mu)
		}
		o.notFull.Wait()
	}
	if ch := o.observedOomsChannel; ch != nil {
		o.mu.Unlock()
		ch <- info
		return
	}
	if o.count == len(o.buf) {
		newCap := len(o.buf) * 2
		if newCap == 0 {
			newCap = 8
		} else if newCap > maxObservedOomsCapacity {
			newCap = maxObservedOomsCapacity
		}
		next := make([]OomInfo, newCap)
		if o.count > 0 {
			n := copy(next, o.buf[o.head:])
			if n < o.count {
				copy(next[n:], o.buf[:o.count-n])
			}
		}
		o.buf = next
		o.head = 0
	}
	o.buf[(o.head+o.count)%len(o.buf)] = info
	o.count++
	o.mu.Unlock()
}

// DrainObservedOoms drains all currently buffered OOM events in FIFO order and
// releases the temporary ring backing array once drained.
func (o *observer) DrainObservedOoms(fn func(OomInfo)) {
	o.mu.Lock()
	if ch := o.observedOomsChannel; ch != nil {
		o.mu.Unlock()
		for {
			select {
			case info := <-ch:
				fn(info)
			default:
				return
			}
		}
	}
	if o.count == 0 {
		o.mu.Unlock()
		return
	}
	buf := o.buf
	head := o.head
	count := o.count
	o.buf = nil
	o.head = 0
	o.count = 0
	if o.notFull != nil {
		o.notFull.Broadcast()
	}
	o.mu.Unlock()

	n := len(buf)
	for i := range count {
		fn(buf[(head+i)%n])
	}
}

func (o *observer) GetObservedOomsChannel() chan OomInfo {
	o.mu.Lock()
	if o.observedOomsChannel == nil {
		ch := make(chan OomInfo, maxObservedOomsCapacity)
		if o.count > 0 {
			n := len(o.buf)
			for i := 0; i < o.count; i++ {
				ch <- o.buf[(o.head+i)%n]
			}
			o.buf = nil
			o.head = 0
			o.count = 0
		}
		o.observedOomsChannel = ch
		if o.notFull != nil {
			o.notFull.Broadcast()
		}
	}
	ch := o.observedOomsChannel
	o.mu.Unlock()
	return ch
}

func parseEvictionEvent(event *corev1.Event) []OomInfo {
	if event.Reason != "Evicted" ||
		event.InvolvedObject.Kind != "Pod" {
		return []OomInfo{}
	}
	extractArray := func(annotationsKey string) []string {
		str, found := event.Annotations[annotationsKey]
		if !found {
			return []string{}
		}
		return strings.Split(str, ",")
	}
	offendingContainers := extractArray("offending_containers")
	offendingContainersUsage := extractArray("offending_containers_usage")
	starvedResource := extractArray("starved_resource")
	if len(offendingContainers) != len(offendingContainersUsage) ||
		len(offendingContainers) != len(starvedResource) {
		return []OomInfo{}
	}

	result := make([]OomInfo, 0, len(offendingContainers))

	for i, container := range offendingContainers {
		if starvedResource[i] != "memory" {
			continue
		}
		memory, err := resource.ParseQuantity(offendingContainersUsage[i])
		if err != nil {
			klog.ErrorS(err, "Cannot parse resource quantity in eviction", "event", offendingContainersUsage[i])
			continue
		}
		oomInfo := OomInfo{
			Timestamp: event.CreationTimestamp.UTC(),
			Memory:    model.ResourceAmount(memory.Value()),
			ContainerID: model.ContainerID{
				PodID: model.PodID{
					Namespace: event.InvolvedObject.Namespace,
					PodName:   event.InvolvedObject.Name,
				},
				ContainerName: container,
			},
		}
		result = append(result, oomInfo)
	}
	return result
}

// OnEvent inspects k8s eviction events and translates them to OomInfo.
func (o *observer) OnEvent(event *corev1.Event) {
	klog.V(1).InfoS("OOM Observer processing event", "event", event)
	for _, oomInfo := range parseEvictionEvent(event) {
		o.push(oomInfo)
	}
}

func findStatus(name string, containerStatuses []corev1.ContainerStatus) *corev1.ContainerStatus {
	for _, containerStatus := range containerStatuses {
		if containerStatus.Name == name {
			return &containerStatus
		}
	}
	return nil
}

// OnAdd is Noop
func (*observer) OnAdd(obj any, isInInitialList bool) {}

// OnUpdate inspects if the update contains oom information and
// passess it to the ObservedOomsChannel
func (o *observer) OnUpdate(oldObj, newObj any) {
	oldPod, ok := oldObj.(*corev1.Pod)
	if !ok {
		klog.ErrorS(nil, "OOM observer received invalid oldObj", "oldObj", oldObj)
	}
	newPod, ok := newObj.(*corev1.Pod)
	if !ok {
		klog.ErrorS(nil, "OOM observer received invalid newObj", "newObj", newObj)
	}

	for _, containerStatus := range newPod.Status.ContainerStatuses {
		oldStatus := findStatus(containerStatus.Name, oldPod.Status.ContainerStatuses)
		if oldStatus == nil {
			continue
		}

		restartCountIncreased := containerStatus.RestartCount > oldStatus.RestartCount

		// Check if container changes state from non-Terminated to Terminated
		// with OOMKilled reason. Also if container fails too fast, it may
		// skip Running state and change state directly to Terminated
		// (from Terminated or Waiting) with increased RestartCount.
		// We check for this case as well.
		isNewOOM := containerStatus.State.Terminated != nil &&
			containerStatus.State.Terminated.Reason == "OOMKilled" &&
			(oldStatus.State.Terminated == nil || restartCountIncreased)

		// If controller restarts container, it may skip
		// Terminated state and change directly from Running
		// to Running with increased RestartCount. In this
		// case we check LastTerminationState. We require the
		// old state to be Running, not just non-Terminated,
		// to avoid double-counting on a Waiting -> Running
		// transition after CrashLoopBackOff.
		isPreviousOOM := containerStatus.State.Running != nil &&
			oldStatus.State.Running != nil &&
			restartCountIncreased &&
			containerStatus.LastTerminationState.Terminated != nil &&
			containerStatus.LastTerminationState.Terminated.Reason == "OOMKilled"

		if !isNewOOM && !isPreviousOOM {
			continue
		}

		var oomState *corev1.ContainerStateTerminated
		// For isNewOOM the OOM happened during the transition to the current
		// terminated state, so the resources in effect are those of newPod.
		// For isPreviousOOM the OOM happened in the previous container instance
		// (before the restart observed in this update), whose resources are
		// reflected in oldPod.
		var oomPod *corev1.Pod
		if isNewOOM {
			oomState = containerStatus.State.Terminated
			oomPod = newPod
		} else {
			oomState = containerStatus.LastTerminationState.Terminated
			oomPod = oldPod
		}

		var memory resource.Quantity
		requests, _ := resourcehelpers.ContainerRequestsAndLimits(containerStatus.Name, oomPod)
		if requests != nil {
			memory = requests[corev1.ResourceMemory]
		}
		oomInfo := OomInfo{
			Timestamp: oomState.FinishedAt.UTC(),
			Memory:    model.ResourceAmount(memory.Value()),
			ContainerID: model.ContainerID{
				PodID: model.PodID{
					Namespace: newPod.Namespace,
					PodName:   newPod.Name,
				},
				ContainerName: containerStatus.Name,
			},
		}
		o.push(oomInfo)
	}
}

// OnDelete is Noop
func (*observer) OnDelete(obj any) {}
