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
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"k8s.io/klog/v2/ktesting"

	"k8s.io/autoscaler/vertical-pod-autoscaler/pkg/recommender/model"
)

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

func TestStreamContainersMetricsParity(t *testing.T) {
	_, tctx := ktesting.NewTestContext(t)
	tc := newMetricsClientTestCase()
	client := tc.createFakeMetricsClient()

	expected, err := client.GetContainersMetrics(tctx)
	assert.NoError(t, err)

	streamer, ok := client.(MetricsStreamer)
	assert.True(t, ok, "metricsClient must implement MetricsStreamer")

	var got []*ContainerMetricsSnapshot
	count, err := streamer.StreamContainersMetrics(tctx, func(id model.ContainerID, ts time.Time, cpu, mem model.ResourceAmount) {
		got = append(got, &ContainerMetricsSnapshot{
			ID:           id,
			SnapshotTime: ts,
			Usage: model.Resources{
				model.ResourceCPU:    cpu,
				model.ResourceMemory: mem,
			},
		})
	})
	assert.NoError(t, err)
	assert.Equal(t, len(expected), count)
	assert.Len(t, got, len(expected))
	for i := range expected {
		assert.Equal(t, expected[i].ID, got[i].ID)
		assert.Equal(t, expected[i].SnapshotTime, got[i].SnapshotTime)
		assert.Equal(t, expected[i].Usage, got[i].Usage)
	}
}
