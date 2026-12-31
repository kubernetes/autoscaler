/*
Copyright The Kubernetes Authors.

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

package util

import (
	"testing"
	"time"
)

// BenchmarkCompactHistogramMergeAndPercentile measures allocating, populating,
// merging, and querying percentiles across exponential decaying histograms
// matching VPA recommender CPU and memory bucket configurations.
func BenchmarkCompactHistogramMergeAndPercentile(b *testing.B) {
	opts, err := NewExponentialHistogramOptions(1e12, 1e7, 1.05, 1e-4)
	if err != nil {
		b.Fatal(err)
	}
	halfLife := 24 * time.Hour
	t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

	const replicaCount = 16
	replicas := make([]Histogram, replicaCount)
	for r := range replicaCount {
		h := NewDecayingHistogram(opts, halfLife)
		base := float64(128+r*8) * 1024 * 1024
		for s := range 8 {
			h.AddSample(base+float64(s)*4*1024*1024, 1.0, t0.Add(time.Duration(s)*time.Hour))
		}
		replicas[r] = h
	}

	b.ReportAllocs()
	for b.Loop() {
		agg := NewDecayingHistogram(opts, halfLife)
		for _, r := range replicas {
			agg.Merge(r)
		}
		_ = agg.Percentile(0.5)
		_ = agg.Percentile(0.9)
		_ = agg.Percentile(0.99)
	}
}

// BenchmarkExponentialFindBucket measures exponential bucket lookup across 1024
// representative container usage values.
func BenchmarkExponentialFindBucket(b *testing.B) {
	opts, err := NewExponentialHistogramOptions(1e12, 1e7, 1.05, 1e-4)
	if err != nil {
		b.Fatal(err)
	}
	values := make([]float64, 1024)
	for i := range values {
		values[i] = 1e7 * float64(1+(i*97)%50000)
	}

	b.ReportAllocs()
	for b.Loop() {
		acc := 0
		for _, v := range values {
			acc += opts.FindBucket(v)
		}
		if acc < 0 {
			b.Fatal(acc)
		}
	}
}
