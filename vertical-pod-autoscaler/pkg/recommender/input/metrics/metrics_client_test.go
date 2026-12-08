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

package metrics

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/klog/v2/ktesting"
	"k8s.io/metrics/pkg/apis/metrics/v1beta1"
)

// namespaceRecordingLister returns one PodMetrics per requested namespace and
// records the namespaces it was asked for. It fails for namespaces in failFor.
type namespaceRecordingLister struct {
	calls   []string
	failFor map[string]bool
}

func (l *namespaceRecordingLister) List(_ context.Context, namespace string, _ metav1.ListOptions) (*v1beta1.PodMetricsList, error) {
	l.calls = append(l.calls, namespace)
	if l.failFor[namespace] {
		return nil, fmt.Errorf("list failed")
	}
	return &v1beta1.PodMetricsList{Items: []v1beta1.PodMetrics{{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: "pod"},
		Containers: []v1beta1.ContainerMetrics{{Name: "ctr", Usage: corev1.ResourceList{}}},
	}}}, nil
}

func TestGetContainersMetricsMultipleNamespaces(t *testing.T) {
	_, tctx := ktesting.NewTestContext(t)
	lister := &namespaceRecordingLister{}

	snapshots, err := NewMetricsClient(lister, []string{"ns-a", "ns-b"}, "test").GetContainersMetrics(tctx)

	assert.NoError(t, err)
	assert.Equal(t, []string{"ns-a", "ns-b"}, lister.calls)
	var namespaces []string
	for _, snap := range snapshots {
		namespaces = append(namespaces, snap.ID.Namespace)
	}
	assert.Equal(t, []string{"ns-a", "ns-b"}, namespaces)
}

func TestGetContainersMetricsErrorInOneNamespace(t *testing.T) {
	_, tctx := ktesting.NewTestContext(t)
	lister := &namespaceRecordingLister{failFor: map[string]bool{"ns-b": true}}

	snapshots, err := NewMetricsClient(lister, []string{"ns-a", "ns-b"}, "test").GetContainersMetrics(tctx)

	assert.ErrorContains(t, err, "ns-b")
	assert.Nil(t, snapshots)
}

// failingLister fails every List call with err.
type failingLister struct {
	err error
}

func (l failingLister) List(context.Context, string, metav1.ListOptions) (*v1beta1.PodMetricsList, error) {
	return nil, l.err
}

func TestGetContainersMetricsErrorWrapping(t *testing.T) {
	sentinel := errors.New("sentinel")
	tests := []struct {
		name       string
		namespaces []string
		wantSame   bool
	}{
		{name: "one namespace returns the error unwrapped", namespaces: []string{"ns-a"}, wantSame: true},
		{name: "two namespaces wrap the error", namespaces: []string{"ns-a", "ns-b"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, tctx := ktesting.NewTestContext(t)

			_, err := NewMetricsClient(failingLister{err: sentinel}, tc.namespaces, "test").GetContainersMetrics(tctx)

			assert.ErrorIs(t, err, sentinel)
			if tc.wantSame {
				assert.True(t, err == sentinel, "error must be returned unwrapped")
			} else {
				assert.NotEqual(t, sentinel, err)
			}
		})
	}
}

func TestGetContainersMetricsReturnsEmptyList(t *testing.T) {
	_, tctx := ktesting.NewTestContext(t)
	tc := newEmptyMetricsClientTestCase()
	emptyMetricsClient := tc.createFakeMetricsClient()

	containerMetricsSnapshots, err := emptyMetricsClient.GetContainersMetrics(tctx)

	assert.NoError(t, err)
	assert.Empty(t, containerMetricsSnapshots, "should be empty for empty MetricsGetter")
}

func TestGetContainersMetricsReturnsResults(t *testing.T) {
	_, tctx := ktesting.NewTestContext(t)
	tc := newMetricsClientTestCase()
	fakeMetricsClient := tc.createFakeMetricsClient()

	snapshots, err := fakeMetricsClient.GetContainersMetrics(tctx)

	assert.NoError(t, err)
	assert.Len(t, snapshots, len(tc.getAllSnaps()), "It should return right number of snapshots")
	for _, snap := range snapshots {
		assert.Contains(t, tc.getAllSnaps(), snap, "One of returned ContainerMetricsSnapshot is different then expected ")
	}
}
