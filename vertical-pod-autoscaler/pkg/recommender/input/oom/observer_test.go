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
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/serializer"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"

	"k8s.io/autoscaler/vertical-pod-autoscaler/pkg/recommender/model"
)

var scheme = runtime.NewScheme()
var codecs = serializer.NewCodecFactory(scheme)

func init() {
	utilruntime.Must(corev1.AddToScheme(scheme))
}

// podYamlHeader is the common metadata/spec prefix for all pod fixtures in
// this file. Every YAML below appends only the containerStatus fields that
// distinguish the scenario.
const podYamlHeader = `
apiVersion: v1
kind: Pod
metadata:
  name: Pod1
  namespace: mockNamespace
spec:
  containers:
  - name: Name11
    resources:
      requests:
        memory: "1024"
status:
  containerStatuses:
  - name: Name11
`

const (
	runningPodYaml = podYamlHeader

	oomPodYaml = podYamlHeader + `
    state:
      terminated:
        finishedAt: 2018-02-23T13:38:48Z
        reason: OOMKilled
`

	runningBeforeOOMRestartYaml = podYamlHeader + `
    restartCount: 0
    state:
      running:
        startedAt: 2018-02-23T13:00:00Z
`

	runningAfterOOMRestartYaml = podYamlHeader + `
    restartCount: 1
    state:
      running:
        startedAt: 2018-02-23T13:38:50Z
    lastState:
      terminated:
        finishedAt: 2018-02-23T13:38:48Z
        reason: OOMKilled
`

	runningAfterNonOOMRestartYaml = podYamlHeader + `
    restartCount: 1
    state:
      running:
        startedAt: 2018-02-23T13:38:50Z
    lastState:
      terminated:
        finishedAt: 2018-02-23T13:38:48Z
        reason: Error
`

	terminatedBeforeFastRestartYaml = podYamlHeader + `
    restartCount: 0
    state:
      terminated:
        finishedAt: 2018-02-23T13:00:00Z
        reason: Error
`

	terminatedAfterFastRestartYaml = podYamlHeader + `
    restartCount: 1
    state:
      terminated:
        finishedAt: 2018-02-23T13:38:48Z
        reason: OOMKilled
`

	terminatedNonOOMYaml = podYamlHeader + `
    state:
      terminated:
        finishedAt: 2018-02-23T13:38:48Z
        reason: Error
`

	terminatedNoReasonYaml = podYamlHeader + `
    state:
      terminated:
        finishedAt: 2018-02-23T13:38:48Z
`

	waitingCrashLoopOOMYaml = podYamlHeader + `
    restartCount: 3
    state:
      waiting:
        reason: CrashLoopBackOff
    lastState:
      terminated:
        finishedAt: 2018-02-23T13:38:48Z
        reason: OOMKilled
`

	runningAfterCrashLoopYaml = podYamlHeader + `
    restartCount: 4
    state:
      running:
        startedAt: 2018-02-23T13:40:00Z
    lastState:
      terminated:
        finishedAt: 2018-02-23T13:38:48Z
        reason: OOMKilled
`
)

func mustNewPod(t *testing.T, yaml string) *corev1.Pod {
	t.Helper()
	decode := codecs.UniversalDeserializer().Decode
	obj, _, err := decode([]byte(yaml), nil, nil)
	if err != nil {
		t.Fatalf("failed to parse pod YAML: %v", err)
	}
	return obj.(*corev1.Pod)
}

func newEvent(yaml string) (*corev1.Event, error) {
	decode := codecs.UniversalDeserializer().Decode
	obj, _, err := decode([]byte(yaml), nil, nil)
	if err != nil {
		return nil, err
	}
	return obj.(*corev1.Event), nil
}

func TestOOMObserverOnUpdate(t *testing.T) {
	timestamp, err := time.Parse(time.RFC3339, "2018-02-23T13:38:48Z")
	assert.NoError(t, err)

	containerID := model.ContainerID{
		ContainerName: "Name11",
		PodID: model.PodID{
			Namespace: "mockNamespace",
			PodName:   "Pod1",
		},
	}
	wantOOM := func(memory int64) *OomInfo {
		return &OomInfo{
			ContainerID: containerID,
			Memory:      model.ResourceAmount(memory),
			Timestamp:   timestamp,
		}
	}
	setContainerStatusMemory := func(quantity string) func(*corev1.Pod) {
		return func(pod *corev1.Pod) {
			pod.Status.ContainerStatuses[0].Resources = &corev1.ResourceRequirements{
				Requests: corev1.ResourceList{
					corev1.ResourceMemory: resource.MustParse(quantity),
				},
			}
		}
	}

	testCases := []struct {
		desc        string
		oldPodYaml  string
		newPodYaml  string
		mutateOld   func(*corev1.Pod)
		mutateNew   func(*corev1.Pod)
		wantOOMInfo *OomInfo // nil => expect no OOM event
	}{
		{
			desc:        "Running -> Terminated OOMKilled records a new OOM",
			oldPodYaml:  runningPodYaml,
			newPodYaml:  oomPodYaml,
			wantOOMInfo: wantOOM(1024),
		},
		{
			desc:       "isNewOOM reads zero memory when new pod has no requests",
			oldPodYaml: runningPodYaml,
			newPodYaml: oomPodYaml,
			mutateNew: func(pod *corev1.Pod) {
				pod.Spec.Containers[0].Resources.Requests = nil
				pod.Status.ContainerStatuses[0].Resources = nil
			},
			wantOOMInfo: wantOOM(0),
		},
		{
			desc:        "isNewOOM prefers containerStatus.resources over spec.resources",
			oldPodYaml:  runningPodYaml,
			newPodYaml:  oomPodYaml,
			mutateNew:   setContainerStatusMemory("2048"),
			wantOOMInfo: wantOOM(2048),
		},
		{
			desc:        "Running -> Running with OOM lastState records a previous OOM",
			oldPodYaml:  runningBeforeOOMRestartYaml,
			newPodYaml:  runningAfterOOMRestartYaml,
			wantOOMInfo: wantOOM(1024),
		},
		{
			desc:        "isPreviousOOM reads resources from oldPod, not newPod",
			oldPodYaml:  runningBeforeOOMRestartYaml,
			newPodYaml:  runningAfterOOMRestartYaml,
			mutateOld:   setContainerStatusMemory("2048"),
			mutateNew:   setContainerStatusMemory("4096"),
			wantOOMInfo: wantOOM(2048),
		},
		{
			desc:        "Terminated non-OOM -> Terminated OOMKilled with restart records a new OOM",
			oldPodYaml:  terminatedBeforeFastRestartYaml,
			newPodYaml:  terminatedAfterFastRestartYaml,
			wantOOMInfo: wantOOM(1024),
		},
		{
			desc:       "Running -> Terminated with non-OOM reason is ignored",
			oldPodYaml: runningPodYaml,
			newPodYaml: terminatedNonOOMYaml,
		},
		{
			desc:       "Running -> Running with non-OOM lastState is ignored",
			oldPodYaml: runningPodYaml,
			newPodYaml: runningAfterNonOOMRestartYaml,
		},
		{
			desc:       "Waiting(CrashLoopBackOff) -> Running with OOM lastState is not double-counted",
			oldPodYaml: waitingCrashLoopOOMYaml,
			newPodYaml: runningAfterCrashLoopYaml,
		},
		{
			desc:       "Informer relist emitting identical Running state is not double-counted",
			oldPodYaml: runningAfterOOMRestartYaml,
			newPodYaml: runningAfterOOMRestartYaml,
		},
		{
			desc:       "Terminated -> Terminated OOMKilled without restart is ignored",
			oldPodYaml: terminatedNoReasonYaml,
			newPodYaml: oomPodYaml,
		},
	}
	for _, tc := range testCases {
		t.Run(tc.desc, func(t *testing.T) {
			oldPod := mustNewPod(t, tc.oldPodYaml)
			newPod := mustNewPod(t, tc.newPodYaml)
			if tc.mutateOld != nil {
				tc.mutateOld(oldPod)
			}
			if tc.mutateNew != nil {
				tc.mutateNew(newPod)
			}
			observer := NewObserver()
			observer.OnUpdate(oldPod, newPod)
			if tc.wantOOMInfo == nil {
				assert.Empty(t, observer.GetObservedOomsChannel())
				return
			}
			info := <-observer.GetObservedOomsChannel()
			assert.Equal(t, *tc.wantOOMInfo, info)
		})
	}
}

func TestParseEvictionEvent(t *testing.T) {
	parseTimestamp := func(str string) time.Time {
		timestamp, err := time.Parse(time.RFC3339, "2018-02-23T13:38:48Z")
		assert.NoError(t, err)
		return timestamp.UTC()
	}
	parseResources := func(str string) model.ResourceAmount {
		memory, err := resource.ParseQuantity(str)
		assert.NoError(t, err)
		return model.ResourceAmount(memory.Value())
	}

	toContainerID := func(namespace, pod, container string) model.ContainerID {
		return model.ContainerID{
			PodID: model.PodID{
				PodName:   pod,
				Namespace: namespace,
			},
			ContainerName: container,
		}
	}

	testCases := []struct {
		event   string
		oomInfo []OomInfo
	}{
		{
			event: `
apiVersion: v1
kind: Event
metadata:
  annotations:
    offending_containers: test-container
    offending_containers_usage: 1024Ki
    starved_resource: memory
  creationTimestamp: 2018-02-23T13:38:48Z
involvedObject:
  apiVersion: v1
  kind: Pod
  name: pod1
  namespace: test-namespace
reason: Evicted
`,
			oomInfo: []OomInfo{
				{
					Timestamp:   parseTimestamp("2018-02-23T13:38:48Z "),
					Memory:      parseResources("1024Ki"),
					ContainerID: toContainerID("test-namespace", "pod1", "test-container"),
				},
			},
		},
		{
			event: `
apiVersion: v1
kind: Event
metadata:
  annotations:
    offending_containers: test-container,other-container
    offending_containers_usage: 1024Ki,2048Ki
    starved_resource: memory,memory
  creationTimestamp: 2018-02-23T13:38:48Z
involvedObject:
  apiVersion: v1
  kind: Pod
  name: pod1
  namespace: test-namespace
reason: Evicted
`,
			oomInfo: []OomInfo{
				{
					Timestamp:   parseTimestamp("2018-02-23T13:38:48Z "),
					Memory:      parseResources("1024Ki"),
					ContainerID: toContainerID("test-namespace", "pod1", "test-container"),
				},
				{
					Timestamp:   parseTimestamp("2018-02-23T13:38:48Z "),
					Memory:      parseResources("2048Ki"),
					ContainerID: toContainerID("test-namespace", "pod1", "other-container"),
				},
			},
		},
		{
			event: `
apiVersion: v1
kind: Event
metadata:
  annotations:
    offending_containers: test-container,other-container
    offending_containers_usage: 1024Ki,2048Ki
    starved_resource: memory,evictable                       # invalid resource skipped
  creationTimestamp: 2018-02-23T13:38:48Z
involvedObject:
  apiVersion: v1
  kind: Pod
  name: pod1
  namespace: test-namespace
reason: Evicted
`,
			oomInfo: []OomInfo{
				{
					Timestamp:   parseTimestamp("2018-02-23T13:38:48Z "),
					Memory:      parseResources("1024Ki"),
					ContainerID: toContainerID("test-namespace", "pod1", "test-container"),
				},
			},
		},
		{
			event: `
apiVersion: v1
kind: Event
metadata:
  annotations:
    offending_containers: test-container,other-container
    offending_containers_usage: 1024Ki,2048Ki
    starved_resource: memory                              # missing resource invalids all event
  creationTimestamp: 2018-02-23T13:38:48Z
involvedObject:
  apiVersion: v1
  kind: Pod
  name: pod1
  namespace: test-namespace
reason: Evicted
`,
			oomInfo: []OomInfo{},
		},
	}

	for _, tc := range testCases {
		event, err := newEvent(tc.event)
		assert.NoError(t, err)
		assert.NotNil(t, event)

		oomInfoArray := parseEvictionEvent(event)
		assert.Equal(t, tc.oomInfo, oomInfoArray)
	}
}

func TestOOMObserverDynamicQueueAndLazyChannel(t *testing.T) {
	t.Run("idle zero allocation and drain releases backing slice", func(t *testing.T) {
		o := NewObserver()
		assert.Nil(t, o.buf)
		assert.Nil(t, o.observedOomsChannel)

		var drained []OomInfo
		o.DrainObservedOoms(func(info OomInfo) {
			drained = append(drained, info)
		})
		assert.Empty(t, drained)
		assert.Nil(t, o.buf)
		assert.Nil(t, o.observedOomsChannel)

		for i := range 20 {
			o.push(OomInfo{Memory: model.ResourceAmount(i + 1)})
		}
		assert.Nil(t, o.observedOomsChannel)
		assert.NotNil(t, o.buf)

		o.DrainObservedOoms(func(info OomInfo) {
			drained = append(drained, info)
		})
		assert.Len(t, drained, 20)
		for i, info := range drained {
			assert.Equal(t, model.ResourceAmount(i+1), info.Memory)
		}
		assert.Nil(t, o.buf)
		assert.Equal(t, 0, o.count)
		assert.Equal(t, 0, o.head)
	})

	t.Run("ring wraparound preserves FIFO on grow and drain", func(t *testing.T) {
		o := NewObserver()
		o.buf = make([]OomInfo, 4)
		o.head = 2
		o.count = 3
		o.buf[2] = OomInfo{Memory: 1}
		o.buf[3] = OomInfo{Memory: 2}
		o.buf[0] = OomInfo{Memory: 3}

		o.push(OomInfo{Memory: 4})
		o.push(OomInfo{Memory: 5}) // triggers grow across wraparound
		o.push(OomInfo{Memory: 6})

		var got []model.ResourceAmount
		o.DrainObservedOoms(func(info OomInfo) {
			got = append(got, info.Memory)
		})
		assert.Equal(t, []model.ResourceAmount{1, 2, 3, 4, 5, 6}, got)
	})

	t.Run("blocking backpressure at max capacity unblocks on drain", func(t *testing.T) {
		o := NewObserver()
		for i := range maxObservedOomsCapacity {
			o.push(OomInfo{Memory: model.ResourceAmount(i)})
		}
		done := make(chan struct{})
		go func() {
			o.push(OomInfo{Memory: model.ResourceAmount(maxObservedOomsCapacity)})
			close(done)
		}()

		select {
		case <-done:
			t.Fatal("push unexpectedly succeeded past maxObservedOomsCapacity")
		case <-time.After(20 * time.Millisecond):
		}

		drainedCount := 0
		o.DrainObservedOoms(func(info OomInfo) {
			assert.Equal(t, model.ResourceAmount(drainedCount), info.Memory)
			drainedCount++
		})
		assert.Equal(t, maxObservedOomsCapacity, drainedCount)

		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatal("blocked push did not unblock after drain")
		}

		var extra []model.ResourceAmount
		o.DrainObservedOoms(func(info OomInfo) {
			extra = append(extra, info.Memory)
		})
		assert.Equal(t, []model.ResourceAmount{model.ResourceAmount(maxObservedOomsCapacity)}, extra)
	})

	t.Run("lazy GetObservedOomsChannel flushes buffered events FIFO and delegates subsequent pushes", func(t *testing.T) {
		o := NewObserver()
		for i := range 10 {
			o.push(OomInfo{Memory: model.ResourceAmount(i)})
		}
		ch := o.GetObservedOomsChannel()
		assert.Equal(t, maxObservedOomsCapacity, cap(ch))
		assert.Nil(t, o.buf)
		assert.Equal(t, 0, o.count)

		o.push(OomInfo{Memory: 10})
		for i := 0; i <= 10; i++ {
			info := <-ch
			assert.Equal(t, model.ResourceAmount(i), info.Memory)
		}

		// DrainObservedOoms also drains the materialized channel cleanly.
		o.push(OomInfo{Memory: 99})
		var got []model.ResourceAmount
		o.DrainObservedOoms(func(info OomInfo) {
			got = append(got, info.Memory)
		})
		assert.Equal(t, []model.ResourceAmount{99}, got)
	})
}
