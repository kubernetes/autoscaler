/*
Copyright 2026 The Kubernetes Authors.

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
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/kubernetes/fake"
	core "k8s.io/client-go/testing"

	"k8s.io/autoscaler/vertical-pod-autoscaler/pkg/recommender/input/oom"
)

var (
	eventsResource = corev1.SchemeGroupVersion.WithResource("events")
	eventsKind     = corev1.SchemeGroupVersion.WithKind("Event")
)

// eventWatches wraps the fake clientset's own watch handling (the object
// tracker, which replays the stored objects newer than the requested resource
// version, as the API server does) and keeps each watch so a test can end it,
// as the API server does when a watch times out. Before the next watch starts,
// a test can change the stored events (beforeNext) and make that watch fail
// with "410 Gone" (expireNext).
type eventWatches struct {
	mu         sync.Mutex
	watches    []watch.Interface
	rvs        []string
	expireNext bool
	beforeNext func() error
	beforeErr  error
}

func (e *eventWatches) count() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return len(e.watches)
}

func (e *eventWatches) rv(i int) string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.rvs[i]
}

func (e *eventWatches) stopLatest() {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.watches[len(e.watches)-1].Stop()
}

func (e *eventWatches) latestStopped() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	w, ok := e.watches[len(e.watches)-1].(interface{ IsStopped() bool })
	return ok && w.IsStopped()
}

// whileDisconnected runs change after the current watch ends and before the
// next one starts, and makes that next watch fail with "410 Gone".
func (e *eventWatches) whileDisconnected(change func() error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.beforeNext = change
	e.expireNext = true
}

func (e *eventWatches) changeErr() error {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.beforeErr
}

func newEvictionWatchClient(t *testing.T) (*fake.Clientset, *eventWatches) {
	t.Helper()
	client := fake.NewClientset()
	stamp := func(action core.Action) (bool, runtime.Object, error) {
		if err := stampResourceVersion(client, action.(interface{ GetObject() runtime.Object }).GetObject()); err != nil {
			return true, nil, err
		}
		return false, nil, nil
	}
	client.PrependReactor("create", "events", stamp)
	client.PrependReactor("update", "events", stamp)

	watches := &eventWatches{}
	client.PrependWatchReactor("events", func(action core.Action) (bool, watch.Interface, error) {
		opts := action.(core.WatchActionImpl).ListOptions
		watches.mu.Lock()
		change, expire := watches.beforeNext, watches.expireNext
		watches.beforeNext, watches.expireNext = nil, false
		if change != nil {
			// The fake clientset holds its lock while a reactor runs, so
			// the change goes to the tracker directly.
			watches.beforeErr = change()
		}
		watches.mu.Unlock()
		var w watch.Interface
		if expire {
			// The API server no longer has the history for the
			// requested resource version: "410 Gone".
			fw := watch.NewRaceFreeFake()
			fw.Error(&apierrors.NewResourceExpired("too old resource version").ErrStatus)
			fw.Stop()
			w = fw
		} else {
			var err error
			w, err = client.Tracker().Watch(action.GetResource(), action.GetNamespace(), opts)
			if err != nil {
				return true, nil, err
			}
		}
		watches.mu.Lock()
		watches.watches = append(watches.watches, w)
		watches.rvs = append(watches.rvs, opts.ResourceVersion)
		watches.mu.Unlock()
		return true, w, nil
	})
	return client, watches
}

// stampResourceVersion writes into obj the resource version the tracker will
// store it under. The tracker keeps a resource version beside each object but
// does not write it into the object; the API server does, and an informer
// watches again from the last one it saw.
func stampResourceVersion(client *fake.Clientset, obj runtime.Object) error {
	objMeta, err := meta.Accessor(obj)
	if err != nil {
		return err
	}
	list, err := client.Tracker().List(eventsResource, eventsKind, "")
	if err != nil {
		return err
	}
	listMeta, err := meta.ListAccessor(list)
	if err != nil {
		return err
	}
	rv, err := strconv.ParseInt(listMeta.GetResourceVersion(), 10, 64)
	if err != nil {
		return err
	}
	objMeta.SetResourceVersion(strconv.FormatInt(rv+1, 10))
	return nil
}

// trackerCreate stores an event the way the API server would, without the
// fake clientset's reactors.
func trackerCreate(client *fake.Clientset, event *corev1.Event) error {
	if err := stampResourceVersion(client, event); err != nil {
		return err
	}
	return client.Tracker().Create(eventsResource, event, event.Namespace)
}

func eventLists(client *fake.Clientset) int {
	n := 0
	for _, action := range client.Actions() {
		if action.GetVerb() == "list" && action.GetResource() == eventsResource {
			n++
		}
	}
	return n
}

func memoryEvictionEvent(name, uid, pod, usage string) *corev1.Event {
	return &corev1.Event{
		ObjectMeta: metav1.ObjectMeta{
			Namespace:         "default",
			Name:              name,
			UID:               types.UID(uid),
			CreationTimestamp: metav1.NewTime(time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)),
			Annotations: map[string]string{
				"offending_containers":       "app",
				"offending_containers_usage": usage,
				"starved_resource":           "memory",
			},
		},
		Reason: "Evicted",
		InvolvedObject: corev1.ObjectReference{
			Kind:      "Pod",
			Namespace: "default",
			Name:      pod,
		},
	}
}

func createEvent(t *testing.T, client *fake.Clientset, event *corev1.Event) *corev1.Event {
	t.Helper()
	created, err := client.CoreV1().Events(event.Namespace).Create(t.Context(), event, metav1.CreateOptions{})
	require.NoError(t, err)
	return created
}

func waitFor(t *testing.T, timeout time.Duration, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out after %v waiting for %s", timeout, what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func waitReceived(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(10 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
	}
}

func nextOOM(t *testing.T, ooms <-chan oom.OomInfo) oom.OomInfo {
	t.Helper()
	select {
	case info := <-ooms:
		return info
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for an OOM")
		return oom.OomInfo{}
	}
}

// untilMarker creates one more eviction event and returns what the observer
// reports before it. Events reach the observer in order, so a repeat of an
// earlier event would come before the marker.
func untilMarker(t *testing.T, client *fake.Clientset, ooms <-chan oom.OomInfo) []oom.OomInfo {
	t.Helper()
	createEvent(t, client, memoryEvictionEvent("marker.evicted", "uid-marker", "marker", "100Mi"))
	var got []oom.OomInfo
	for {
		info := nextOOM(t, ooms)
		if info.ContainerID.PodName == "marker" {
			return got
		}
		got = append(got, info)
	}
}

// One eviction event must reach the observer once, also after the watch is
// ended by the API server and started again from the last resource version.
func TestEvictionEventIsObservedOnceAcrossRewatch(t *testing.T) {
	client, watches := newEvictionWatchClient(t)
	observer := oom.NewObserver()
	ooms := observer.GetObservedOomsChannel()

	WatchEvictionEventsWithRetries(t.Context(), client, observer, "")
	waitFor(t, 5*time.Second, "the first watch", func() bool { return watches.count() >= 1 })
	created := createEvent(t, client, memoryEvictionEvent("pod-1.evicted", "uid-1", "pod-1", "600Mi"))
	require.Equal(t, "pod-1", nextOOM(t, ooms).ContainerID.PodName, "the live event")

	// The API server ends every watch after a timeout; the event is kept for
	// one hour, so it is still stored when the next watch starts.
	watches.stopLatest()
	waitFor(t, 30*time.Second, "the next watch", func() bool { return watches.count() >= 2 })
	require.Empty(t, untilMarker(t, client, ooms), "the eviction event was reported again")
	require.Equal(t, created.ResourceVersion, watches.rv(1), "the next watch starts from the last event's resource version")
}

// The eviction events stored when the recommender starts are read once, as
// before.
func TestEvictionEventsStoredAtStartAreObservedOnce(t *testing.T) {
	client, watches := newEvictionWatchClient(t)
	createEvent(t, client, memoryEvictionEvent("pod-1.evicted", "uid-1", "pod-1", "600Mi"))
	observer := oom.NewObserver()
	ooms := observer.GetObservedOomsChannel()

	WatchEvictionEventsWithRetries(t.Context(), client, observer, "")
	require.Equal(t, "pod-1", nextOOM(t, ooms).ContainerID.PodName)
	require.Empty(t, untilMarker(t, client, ooms))
	require.Equal(t, 1, watches.count())
}

// A watch that ends with "410 Gone" is followed by a new list. Eviction events
// already seen must not be reported again, and an event created in the meantime
// must be reported once.
func TestEvictionEventIsObservedOnceAcrossExpiredWatch(t *testing.T) {
	client, watches := newEvictionWatchClient(t)
	observer := oom.NewObserver()
	ooms := observer.GetObservedOomsChannel()

	WatchEvictionEventsWithRetries(t.Context(), client, observer, "")
	waitFor(t, 5*time.Second, "the first watch", func() bool { return watches.count() >= 1 })
	createEvent(t, client, memoryEvictionEvent("pod-1.evicted", "uid-1", "pod-1", "600Mi"))
	require.Equal(t, "pod-1", nextOOM(t, ooms).ContainerID.PodName, "the live event")
	listsBefore := eventLists(client)

	created := memoryEvictionEvent("pod-2.evicted", "uid-2", "pod-2", "600Mi")
	watches.whileDisconnected(func() error { return trackerCreate(client, created) })
	watches.stopLatest()
	// The expired watch, then the one after it.
	waitFor(t, 60*time.Second, "a watch after the expired one", func() bool { return watches.count() >= 3 })
	require.NoError(t, watches.changeErr())

	got := untilMarker(t, client, ooms)
	perPod := map[string]int{}
	for _, info := range got {
		perPod[info.ContainerID.PodName]++
	}
	require.Equal(t, map[string]int{"pod-2": 1}, perPod)
	require.Equal(t, listsBefore+1, eventLists(client), "the expired watch is followed by a full read")
	require.Equal(t, created.ResourceVersion, watches.rv(2), "the watch after the full read starts from its resource version")
}

// An update of an eviction event (its count raised) is not a new eviction. An
// event deleted and created again under the same name while the watch was down
// reaches the informer as an update with a new UID, and is a new eviction.
func TestEvictionEventReplacedUnderSameNameIsObserved(t *testing.T) {
	client, watches := newEvictionWatchClient(t)
	observer := oom.NewObserver()
	ooms := observer.GetObservedOomsChannel()

	WatchEvictionEventsWithRetries(t.Context(), client, observer, "")
	waitFor(t, 5*time.Second, "the first watch", func() bool { return watches.count() >= 1 })
	first := createEvent(t, client, memoryEvictionEvent("pod-1.evicted", "uid-1", "pod-1", "600Mi"))
	require.Equal(t, "pod-1", nextOOM(t, ooms).ContainerID.PodName, "the live event")

	first.Count = 2
	_, err := client.CoreV1().Events("default").Update(t.Context(), first, metav1.UpdateOptions{})
	require.NoError(t, err)

	watches.whileDisconnected(func() error {
		if err := client.Tracker().Delete(eventsResource, first.Namespace, first.Name); err != nil {
			return err
		}
		return trackerCreate(client, memoryEvictionEvent("pod-1.evicted", "uid-2", "pod-1", "700Mi"))
	})
	watches.stopLatest()
	waitFor(t, 60*time.Second, "a watch after the expired one", func() bool { return watches.count() >= 3 })
	require.NoError(t, watches.changeErr())

	got := untilMarker(t, client, ooms)
	require.Len(t, got, 1, "the update must be ignored and the replacement reported once: %v", got)
	require.Equal(t, "pod-1", got[0].ContainerID.PodName)
	require.EqualValues(t, 700*1024*1024, got[0].Memory)
}

// stalledObserver is a consumer that stops reading: OnEvent never returns
// until the test ends.
type stalledObserver struct {
	oom.Observer
	entered chan struct{}
	release chan struct{}
}

func (s *stalledObserver) OnEvent(*corev1.Event) {
	select {
	case s.entered <- struct{}{}:
	default:
	}
	<-s.release
}

// The eviction event informer stops on the pod informer's stop channel, also
// while the consumer of eviction events has stopped reading.
func TestEvictionWatchStopsWithPodInformerWhileConsumerIsStalled(t *testing.T) {
	client, watches := newEvictionWatchClient(t)
	observer := &stalledObserver{Observer: oom.NewObserver(), entered: make(chan struct{}, 1), release: make(chan struct{})}
	t.Cleanup(func() { close(observer.release) })
	stopCh := make(chan struct{})

	watchEvictionEventsUntil(t.Context(), stopCh, client, observer, "")
	waitFor(t, 5*time.Second, "the first watch", func() bool { return watches.count() >= 1 })
	createEvent(t, client, memoryEvictionEvent("pod-1.evicted", "uid-1", "pod-1", "600Mi"))
	waitReceived(t, observer.entered, "the consumer to receive the event")

	close(stopCh)
	waitFor(t, 10*time.Second, "the eviction event watch to stop", watches.latestStopped)
	require.Equal(t, 1, watches.count())
}
