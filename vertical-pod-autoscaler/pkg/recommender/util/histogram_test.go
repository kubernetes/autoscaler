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

package util

import (
	"encoding/json"
	"fmt"
	"math"
	"math/rand"
	"testing"
	"time"
	"unsafe"

	"github.com/stretchr/testify/assert"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	vpa_types "k8s.io/autoscaler/vertical-pod-autoscaler/pkg/apis/autoscaling.k8s.io/v1"
)

var (
	// Minimum precision of histogram values (relative).
	valueEpsilon = 1e-15
	// Minimum precision of histogram weights (absolute).
	weightEpsilon = 1e-15
	// Arbitrary timestamp.
	anyTime = time.Time{}
	// Test histogram options.
	testHistogramOptions, _ = NewLinearHistogramOptions(10.0, 1.0, weightEpsilon)
)

// Verifies that Percentile() returns 0.0 when called on an empty histogram for
// any percentile.
func TestPercentilesEmptyHistogram(t *testing.T) {
	h := NewHistogram(testHistogramOptions)
	for p := -0.5; p <= 1.5; p += 0.5 {
		assert.Equal(t, 0.0, h.Percentile(p))
	}
}

// Verifies that Percentile() returns the correct values of selected
// percentiles on the following histogram: { 1: 1, 2: 2, 3: 3, 4: 4 }.
func TestPercentiles(t *testing.T) {
	h := NewHistogram(testHistogramOptions)
	for i := 1; i <= 4; i++ {
		h.AddSample(float64(i), float64(i), anyTime)
	}
	assert.InEpsilon(t, 2, h.Percentile(0.0), valueEpsilon)
	assert.InEpsilon(t, 2, h.Percentile(0.1), valueEpsilon)
	assert.InEpsilon(t, 3, h.Percentile(0.2), valueEpsilon)
	assert.InEpsilon(t, 3, h.Percentile(0.3), valueEpsilon)
	assert.InEpsilon(t, 4, h.Percentile(0.4), valueEpsilon)
	assert.InEpsilon(t, 4, h.Percentile(0.5), valueEpsilon)
	assert.InEpsilon(t, 4, h.Percentile(0.6), valueEpsilon)
	assert.InEpsilon(t, 5, h.Percentile(0.7), valueEpsilon)
	assert.InEpsilon(t, 5, h.Percentile(0.8), valueEpsilon)
	assert.InEpsilon(t, 5, h.Percentile(0.9), valueEpsilon)
	assert.InEpsilon(t, 5, h.Percentile(1.0), valueEpsilon)
}

// Verifies that querying percentile < 0.0 returns the minimum value in the
// histogram, while querying percentile > 1.0 returns the maximum of the
// histogram.
func TestPercentileOutOfBounds(t *testing.T) {
	options, err := NewLinearHistogramOptions(1.0, 0.1, weightEpsilon)
	assert.Nil(t, err)
	h := NewHistogram(options)
	h.AddSample(0.1, 0.1, anyTime)
	h.AddSample(0.2, 0.2, anyTime)

	assert.InEpsilon(t, 0.2, h.Percentile(-0.1), valueEpsilon)
	assert.InEpsilon(t, 0.3, h.Percentile(1.1), valueEpsilon)

	// Fill the boundary buckets.
	h.AddSample(0.0, 0.1, anyTime)
	h.AddSample(1.0, 0.2, anyTime)
	assert.InEpsilon(t, 0.1, h.Percentile(-0.1), valueEpsilon)
	assert.InEpsilon(t, 1.0, h.Percentile(1.1), valueEpsilon)
}

// Verifies that IsEmpty() returns true on an empty histogram and false otherwise.
func TestEmptyHistogram(t *testing.T) {
	options, err := NewLinearHistogramOptions(1.0, 0.1, weightEpsilon)
	assert.Nil(t, err)
	h := NewHistogram(options)
	assert.True(t, h.IsEmpty())
	h.AddSample(0.1, weightEpsilon*2.5, anyTime) // Sample weight = epsilon * 2.5.
	assert.False(t, h.IsEmpty())
	h.SubtractSample(0.1, weightEpsilon, anyTime) // Sample weight = epsilon * 1.5.
	assert.False(t, h.IsEmpty())
	h.SubtractSample(0.1, weightEpsilon, anyTime) // Sample weight = epsilon * 0.5.
	assert.True(t, h.IsEmpty())
}

// Verifies that IsEmpty() returns false if we add epsilon-weight sample to a non-empty histogram.
func TestNonEmptyOnEpsilonAddition(t *testing.T) {
	options, err := NewLinearHistogramOptions(1.0, 0.1, weightEpsilon)
	assert.Nil(t, err)
	h := NewHistogram(options)
	assert.True(t, h.IsEmpty())

	h.AddSample(9.9, weightEpsilon*3, anyTime)
	assert.False(t, h.IsEmpty())
	h.AddSample(0.1, weightEpsilon*0.3, anyTime)
	assert.False(t, h.IsEmpty()) // weight*3 sample should make the histogram non-empty
	h.AddSample(999.9, weightEpsilon*0.3, anyTime)
	assert.False(t, h.IsEmpty())
}

// Verifies that Merge() works as expected on two sample histograms.
func TestHistogramMerge(t *testing.T) {
	h1 := NewHistogram(testHistogramOptions)
	h1.AddSample(1, 1, anyTime)
	h1.AddSample(2, 1, anyTime)

	h2 := NewHistogram(testHistogramOptions)
	h2.AddSample(2, 1, anyTime)
	h2.AddSample(3, 1, anyTime)

	expected := NewHistogram(testHistogramOptions)
	expected.AddSample(1, 1, anyTime)
	expected.AddSample(2, 1, anyTime)
	expected.AddSample(2, 1, anyTime)
	expected.AddSample(3, 1, anyTime)

	h1.Merge(h2)
	assert.True(t, h1.Equals(expected))
}

func TestHistogramSaveToCheckpointEmpty(t *testing.T) {
	h := NewHistogram(testHistogramOptions)
	s, err := h.SaveToChekpoint()
	assert.NoError(t, err)
	assert.Equal(t, 0., s.TotalWeight)
	assert.Len(t, s.BucketWeights, 0)
}

func TestHistogramSaveToCheckpoint(t *testing.T) {
	h := NewHistogram(testHistogramOptions)
	h.AddSample(1, 1, anyTime)
	s, err := h.SaveToChekpoint()
	assert.NoError(t, err)
	bucket := testHistogramOptions.FindBucket(1)
	assert.Equal(t, 1., s.TotalWeight)
	assert.Len(t, s.BucketWeights, 1)
	assert.Contains(t, s.BucketWeights, bucket)
	assert.Equal(t, MaxCheckpointWeight, s.BucketWeights[bucket])
}

func TestHistogramSaveToCheckpointDropsRelativelySmallValues(t *testing.T) {
	h := NewHistogram(testHistogramOptions)

	v1, w1 := 1., 1.
	v2, w2 := 2., 100000.

	h.AddSample(v1, w1, anyTime)
	h.AddSample(v2, w2, anyTime)

	bucket1 := testHistogramOptions.FindBucket(v1)
	bucket2 := testHistogramOptions.FindBucket(v2)
	assert.NotEqualf(t, bucket1, bucket2, "For this test %v and %v have to be stored in different buckets", v1, v2)
	assert.True(t, w1 < (w2/float64(MaxCheckpointWeight))/2, "w1 to be omitted has to be less than (0.5*w2)/MaxCheckpointWeight")

	s, err := h.SaveToChekpoint()
	assert.NoError(t, err)

	assert.Equal(t, 100001. /* w1 + w2 */, s.TotalWeight)
	// Bucket 1 shouldn't be there
	assert.Len(t, s.BucketWeights, 1)
	assert.Contains(t, s.BucketWeights, bucket2)
	assert.Equal(t, MaxCheckpointWeight, s.BucketWeights[bucket2])
}

func TestHistogramSaveToCheckpointForMultipleValues(t *testing.T) {
	h := NewHistogram(testHistogramOptions)

	v1, w1 := 1., 1.
	v2, w2 := 2., 10000.
	v3, w3 := 3., 50.

	h.AddSample(v1, w1, anyTime)
	h.AddSample(v2, w2, anyTime)
	h.AddSample(v3, w3, anyTime)

	bucket1 := testHistogramOptions.FindBucket(v1)
	bucket2 := testHistogramOptions.FindBucket(v2)
	bucket3 := testHistogramOptions.FindBucket(v3)

	assert.Truef(t, areUnique(bucket1, bucket2, bucket3), "For this test values %v have to be stored in different buckets", []float64{v1, v2, v3})

	s, err := h.SaveToChekpoint()
	assert.NoError(t, err)
	assert.Equal(t, 10051. /* w1 + w2 + w3 */, s.TotalWeight)
	assert.Len(t, s.BucketWeights, 3)
	assert.Equal(t, uint32(1), s.BucketWeights[bucket1])
	assert.Equal(t, uint32(10000), s.BucketWeights[bucket2])
	assert.Equal(t, uint32(50), s.BucketWeights[bucket3])
}

func TestHistogramLoadFromCheckpoint(t *testing.T) {
	checkpoint := vpa_types.HistogramCheckpoint{
		TotalWeight: 6.0,
		BucketWeights: map[int]uint32{
			0: 1,
			1: 2,
		},
	}
	h := histogram{
		options:      testHistogramOptions,
		bucketWeight: make([]float64, testHistogramOptions.NumBuckets()),
		totalWeight:  0.0,
		minBucket:    int32(testHistogramOptions.NumBuckets() - 1),
		maxBucket:    0}
	err := h.LoadFromCheckpoint(&checkpoint)
	assert.NoError(t, err)
	assert.Equal(t, 6.0, h.totalWeight)
	assert.Equal(t, 2.0, h.bucketWeight[0])
	assert.Equal(t, 4.0, h.bucketWeight[1])
}

func TestHistogramLoadFromCheckpointReturnsErrorOnNegativeBucket(t *testing.T) {
	checkpoint := vpa_types.HistogramCheckpoint{
		TotalWeight: 1.0,
		BucketWeights: map[int]uint32{
			-1: 1,
		},
	}
	h := NewHistogram(testHistogramOptions)
	err := h.LoadFromCheckpoint(&checkpoint)
	assert.Error(t, err)
}

func TestHistogramLoadFromCheckpointReturnsErrorOnInvalidBucket(t *testing.T) {
	checkpoint := vpa_types.HistogramCheckpoint{
		TotalWeight: 1.0,
		BucketWeights: map[int]uint32{
			99: 1,
		},
	}
	h := NewHistogram(testHistogramOptions)
	err := h.LoadFromCheckpoint(&checkpoint)
	assert.Error(t, err)
}

func TestHistogramLoadFromCheckpointReturnsErrorNegativeTotaWeight(t *testing.T) {
	checkpoint := vpa_types.HistogramCheckpoint{
		TotalWeight:   -1.0,
		BucketWeights: map[int]uint32{},
	}
	h := NewHistogram(testHistogramOptions)
	err := h.LoadFromCheckpoint(&checkpoint)
	assert.Error(t, err)
}

func TestHistogramLoadFromCheckpointReturnsErrorOnNilInput(t *testing.T) {
	h := NewHistogram(testHistogramOptions)
	err := h.LoadFromCheckpoint(nil)
	assert.Error(t, err)
}

func TestHistogramIsNotEmptyAfterSavingAndLoadingCheckpointsWithBoundaryValues(t *testing.T) {
	// There is a specific scenario in which the weights of the minimum and maximum histogram buckets,
	// when saved to a VPACheckpoint and subsequently loaded, result in diminished weights for the minimum buckets.

	// This issue arises due to rounding errors when converting float weights to integers in the VPACheckpoint.
	// For instance, consider the weights:
	// `w1` which approximates but is slightly larger than or equal to `epsilon`,
	// `w2` which approximates but is slightly smaller than or equal to (`MaxCheckpointWeight` * `epsilon`) - `epsilon`.

	// When these weights are stored in a VPACheckpoint, they are translated to integers:
	// `w1` rounds to `1` (`wi1`),
	// `w2` rounds to `MaxCheckpointWeight` (`wi2`).

	// Upon loading from the VPACheckpoint, the histogram reconstructs its weights using a calculated ratio,
	// aimed at reverting integer weights back to float values. This ratio is derived from:
	// (`w1` + `w2`) / (`wi1` + `wi2`)
	// Reference:  https://github.com/kubernetes/autoscaler/blob/aa1d413ea3bf319b56c7b2e65ade1a028e149439/vertical-pod-autoscaler//pkg/recommender/util/histogram.go#L256-L269

	// Given the maximum potential values for `w1`, `w2`, `wi1` and `wi2` we arrive at:
	// (`epsilon` + `MaxCheckpointWeight` * `epsilon` - `epsilon`) / (1 + MaxCheckpointWeight) = epsilon * `MaxCheckpointWeight` / (1 + MaxCheckpointWeight)

	// Consequently, the maximum value for this ratio is less than `epsilon`, implying that when `w1`,
	// initially scaled to `1`, is adjusted by this ratio, its recalculated weight falls short of `epsilon`.
	// When the `minBucket`'s weight is less than `epsilon`, the `histogram.IsEmpty()` returns true.
	// Reference: https://github.com/kubernetes/autoscaler/blob/aa1d413ea3bf319b56c7b2e65ade1a028e149439/vertical-pod-autoscaler/pkg/recommender/util/histogram.go#L181-L183
	// Consequently, the `histogram.Percentile(...)` function will always return 0.
	// Reference: https://github.com/kubernetes/autoscaler/blob/aa1d413ea3bf319b56c7b2e65ade1a028e149439/vertical-pod-autoscaler/pkg/recommender/util/histogram.go#L159-L162
	// The same behavior can be observed when there are more than two weights.

	// This test ensures that in such cases the histogram does not become empty.
	// For more information check https://github.com/kubernetes/autoscaler/issues/7726

	histogram := NewHistogram(testHistogramOptions)
	histogram.AddSample(1, weightEpsilon, anyTime)
	histogram.AddSample(2, (float64(MaxCheckpointWeight)*weightEpsilon - weightEpsilon), anyTime)
	assert.False(t, histogram.IsEmpty())

	checkpoint, err := histogram.SaveToChekpoint()
	assert.NoError(t, err)

	newHistogram := NewHistogram(testHistogramOptions)
	err = newHistogram.LoadFromCheckpoint(checkpoint)
	assert.NoError(t, err)
	assert.False(t, newHistogram.IsEmpty())
}

func areUnique(values ...any) bool {
	dict := make(map[any]bool)
	for i, v := range values {
		dict[v] = true
		if len(dict) != i+1 {
			return false
		}
	}
	return true
}

// denseRefHistogram is a faithful dense-slice reference implementation of the
// upstream VPA histogram used for differential equivalence verification.
type denseRefHistogram struct {
	options      HistogramOptions
	bucketWeight []float64
	totalWeight  float64
	minBucket    int
	maxBucket    int
}

func newDenseRefHistogram(options HistogramOptions) *denseRefHistogram {
	return &denseRefHistogram{
		options:      options,
		bucketWeight: make([]float64, options.NumBuckets()),
		minBucket:    options.NumBuckets() - 1,
		maxBucket:    0,
	}
}

func (h *denseRefHistogram) AddSample(value, weight float64, _ time.Time) {
	if weight < 0.0 {
		panic("sample weight must be non-negative")
	}
	bucket := h.options.FindBucket(value)
	h.bucketWeight[bucket] += weight
	h.totalWeight += weight
	if h.bucketWeight[bucket] >= h.options.Epsilon() {
		if bucket < h.minBucket {
			h.minBucket = bucket
		}
		if bucket > h.maxBucket {
			h.maxBucket = bucket
		}
	}
}

func (h *denseRefHistogram) SubtractSample(value, weight float64, _ time.Time) {
	if weight < 0.0 {
		panic("sample weight must be non-negative")
	}
	bucket := h.options.FindBucket(value)
	epsilon := h.options.Epsilon()
	h.totalWeight = safeSubtract(h.totalWeight, weight, epsilon)
	h.bucketWeight[bucket] = safeSubtract(h.bucketWeight[bucket], weight, epsilon)
	h.updateMinAndMaxBucket()
}

func (h *denseRefHistogram) Merge(o *denseRefHistogram) {
	if h.options != o.options {
		panic("can't merge histograms with different options")
	}
	for bucket := o.minBucket; bucket <= o.maxBucket; bucket++ {
		h.bucketWeight[bucket] += o.bucketWeight[bucket]
	}
	h.totalWeight += o.totalWeight
	if o.minBucket < h.minBucket {
		h.minBucket = o.minBucket
	}
	if o.maxBucket > h.maxBucket {
		h.maxBucket = o.maxBucket
	}
}

func (h *denseRefHistogram) IsEmpty() bool {
	return h.bucketWeight[h.minBucket] < h.options.Epsilon()
}

func (h *denseRefHistogram) Percentile(percentile float64) float64 {
	if h.IsEmpty() {
		return 0.0
	}
	partialSum := 0.0
	threshold := percentile * h.totalWeight
	bucket := h.minBucket
	for ; bucket < h.maxBucket; bucket++ {
		partialSum += h.bucketWeight[bucket]
		if partialSum >= threshold {
			break
		}
	}
	if bucket < h.options.NumBuckets()-1 {
		return h.options.GetBucketStart(bucket + 1)
	}
	return h.options.GetBucketStart(bucket)
}

func (h *denseRefHistogram) updateMinAndMaxBucket() {
	epsilon := h.options.Epsilon()
	lastBucket := h.options.NumBuckets() - 1
	for h.minBucket < lastBucket && h.bucketWeight[h.minBucket] < epsilon {
		h.minBucket++
	}
	for h.maxBucket > 0 && h.bucketWeight[h.maxBucket] < epsilon {
		h.maxBucket--
	}
}

func (h *denseRefHistogram) scale(factor float64) {
	if factor < 0.0 {
		panic("scale factor must be non-negative")
	}
	for bucket := h.minBucket; bucket <= h.maxBucket; bucket++ {
		h.bucketWeight[bucket] *= factor
	}
	h.totalWeight *= factor
	h.updateMinAndMaxBucket()
}

func (h *denseRefHistogram) SaveToChekpoint() (*vpa_types.HistogramCheckpoint, error) {
	result := vpa_types.HistogramCheckpoint{
		BucketWeights: make(map[int]uint32),
		TotalWeight:   h.totalWeight,
	}
	maxWeight := 0.0
	for bucket := h.minBucket; bucket <= h.maxBucket; bucket++ {
		if h.bucketWeight[bucket] > maxWeight {
			maxWeight = h.bucketWeight[bucket]
		}
	}
	if maxWeight == 0.0 {
		return &result, nil
	}
	ratio := float64(MaxCheckpointWeight) / maxWeight
	for bucket := h.minBucket; bucket <= h.maxBucket; bucket++ {
		newWeight := uint32(round(h.bucketWeight[bucket] * ratio))
		if newWeight > 0 {
			result.BucketWeights[bucket] = newWeight
		}
	}
	return &result, nil
}

func (h *denseRefHistogram) LoadFromCheckpoint(checkpoint *vpa_types.HistogramCheckpoint) error {
	if checkpoint == nil {
		return fmt.Errorf("cannot load from empty checkpoint")
	}
	if checkpoint.TotalWeight < 0.0 {
		return fmt.Errorf("cannot load checkpoint with negative weight %v", checkpoint.TotalWeight)
	}
	sum := int64(0)
	for bucket, weight := range checkpoint.BucketWeights {
		sum += int64(weight)
		if bucket >= h.options.NumBuckets() || bucket < 0 {
			return fmt.Errorf("invalid bucket %v", bucket)
		}
	}
	if sum == 0 {
		return nil
	}
	ratio := checkpoint.TotalWeight / float64(sum)
	for bucket, weight := range checkpoint.BucketWeights {
		h.bucketWeight[bucket] += float64(weight) * ratio
		if bucket < h.minBucket {
			h.minBucket = bucket
		}
		if bucket > h.maxBucket {
			h.maxBucket = bucket
		}
	}
	h.totalWeight += checkpoint.TotalWeight
	h.updateMinAndMaxBucket()
	return nil
}

type denseRefDecayingHistogram struct {
	denseRefHistogram
	halfLife           time.Duration
	referenceTimestamp time.Time
}

func newDenseRefDecayingHistogram(options HistogramOptions, halfLife time.Duration) *denseRefDecayingHistogram {
	return &denseRefDecayingHistogram{
		denseRefHistogram: *newDenseRefHistogram(options),
		halfLife:          halfLife,
	}
}

func (h *denseRefDecayingHistogram) shiftReferenceTimestamp(newRef time.Time) {
	newRef = newRef.Round(h.halfLife)
	exponent := round(float64(h.referenceTimestamp.Sub(newRef)) / float64(h.halfLife))
	h.scale(math.Ldexp(1., exponent))
	h.referenceTimestamp = newRef
}

func (h *denseRefDecayingHistogram) decayFactor(ts time.Time) float64 {
	maxAllowed := h.referenceTimestamp.Add(time.Duration(int64(h.halfLife) * int64(maxDecayExponent)))
	if ts.After(maxAllowed) {
		h.shiftReferenceTimestamp(ts)
	}
	return math.Exp2(float64(ts.Sub(h.referenceTimestamp)) / float64(h.halfLife))
}

func (h *denseRefDecayingHistogram) AddSample(value, weight float64, ts time.Time) {
	h.denseRefHistogram.AddSample(value, weight*h.decayFactor(ts), ts)
}

func (h *denseRefDecayingHistogram) SubtractSample(value, weight float64, ts time.Time) {
	h.denseRefHistogram.SubtractSample(value, weight*h.decayFactor(ts), ts)
}

func (h *denseRefDecayingHistogram) Merge(o *denseRefDecayingHistogram) {
	if h.halfLife != o.halfLife {
		panic("can't merge decaying histograms with different half life periods")
	}
	if h.referenceTimestamp.Before(o.referenceTimestamp) {
		h.shiftReferenceTimestamp(o.referenceTimestamp)
	} else if o.referenceTimestamp.Before(h.referenceTimestamp) {
		// Copy o before shifting so non-mutating Merge parity can be checked cleanly.
		oCopy := &denseRefDecayingHistogram{
			denseRefHistogram: denseRefHistogram{
				options:      o.options,
				bucketWeight: append([]float64(nil), o.bucketWeight...),
				totalWeight:  o.totalWeight,
				minBucket:    o.minBucket,
				maxBucket:    o.maxBucket,
			},
			halfLife:           o.halfLife,
			referenceTimestamp: o.referenceTimestamp,
		}
		oCopy.shiftReferenceTimestamp(h.referenceTimestamp)
		h.denseRefHistogram.Merge(&oCopy.denseRefHistogram)
		return
	}
	h.denseRefHistogram.Merge(&o.denseRefHistogram)
}

func (h *denseRefDecayingHistogram) SaveToChekpoint() (*vpa_types.HistogramCheckpoint, error) {
	cp, err := h.denseRefHistogram.SaveToChekpoint()
	if err != nil {
		return cp, err
	}
	cp.ReferenceTimestamp = metav1.NewTime(h.referenceTimestamp)
	return cp, nil
}

func (h *denseRefDecayingHistogram) LoadFromCheckpoint(cp *vpa_types.HistogramCheckpoint) error {
	if err := h.denseRefHistogram.LoadFromCheckpoint(cp); err != nil {
		return err
	}
	h.referenceTimestamp = cp.ReferenceTimestamp.Time
	return nil
}

func assertHistogramMatchesRef(t *testing.T, label string, got *histogram, ref *denseRefHistogram) {
	t.Helper()
	assert.Equal(t, ref.minBucket, int(got.minBucket), "%s: minBucket mismatch", label)
	assert.Equal(t, ref.maxBucket, int(got.maxBucket), "%s: maxBucket mismatch", label)
	assert.Equal(t, ref.IsEmpty(), got.IsEmpty(), "%s: IsEmpty mismatch", label)
	assert.InDelta(t, ref.totalWeight, got.totalWeight, 1e-12*(1.0+math.Abs(ref.totalWeight)), "%s: totalWeight mismatch", label)
	if len(got.bucketWeight) == 0 && got.bucketOffset > 0 {
		assert.Greater(t, got.totalWeight, 0.0, "%s: Mode 1 invariant violated (totalWeight <= 0)", label)
		b := int(got.bucketOffset - 1)
		assert.InDelta(t, ref.bucketWeight[b], got.totalWeight, 1e-12*(1.0+math.Abs(ref.bucketWeight[b])),
			"%s: Mode 1 invariant violated (bucketWeight[%d] != totalWeight)", label, b)
	}
	numBuckets := ref.options.NumBuckets()
	for b := range numBuckets {
		gotW := got.bucketWeightAt(b)
		refW := ref.bucketWeight[b]
		if math.Abs(gotW-refW) > 1e-12*(1.0+math.Abs(refW)) {
			t.Fatalf("%s: bucket %d weight mismatch: got=%g ref=%g", label, b, gotW, refW)
		}
	}
	for _, p := range []float64{-0.1, 0.0, 0.1, 0.5, 0.9, 0.99, 1.0, 1.1} {
		assert.Equal(t, ref.Percentile(p), got.Percentile(p), "%s: Percentile(%v) mismatch", label, p)
	}
}

func TestCompactHistogramStructSizes(t *testing.T) {
	assert.LessOrEqual(t, unsafe.Sizeof(histogram{}), uintptr(64), "histogram struct should fit in 64 bytes")
	assert.LessOrEqual(t, unsafe.Sizeof(decayingHistogram{}), uintptr(80), "decayingHistogram struct should fit in 80 bytes")
}

func TestCompactHistogramMode1TotalWeightInvariants(t *testing.T) {
	eps := 1e-6
	opts, err := NewLinearHistogramOptions(20.0, 1.0, eps)
	assert.NoError(t, err)

	t.Run("Mode1SubtractDifferentBucket", func(t *testing.T) {
		got := NewHistogram(opts).(*histogram)
		ref := newDenseRefHistogram(opts)

		got.AddSample(5.0, 10.0, anyTime)
		ref.AddSample(5.0, 10.0, anyTime)
		got.SubtractSample(2.0, 3.0, anyTime)
		ref.SubtractSample(2.0, 3.0, anyTime)
		assertHistogramMatchesRef(t, "after diff-bucket subtract", got, ref)

		got.AddSample(5.0, 2.0, anyTime)
		ref.AddSample(5.0, 2.0, anyTime)
		assertHistogramMatchesRef(t, "after follow-up add", got, ref)
	})

	t.Run("Mode1SubEpsilonScale", func(t *testing.T) {
		got := NewHistogram(opts).(*histogram)
		ref := newDenseRefHistogram(opts)

		got.AddSample(5.0, 0.5*eps, anyTime)
		ref.AddSample(5.0, 0.5*eps, anyTime)
		assert.True(t, got.IsEmpty())
		got.scale(0.5)
		ref.scale(0.5)
		assertHistogramMatchesRef(t, "after sub-epsilon scale", got, ref)

		got.AddSample(5.0, 0.6*eps, anyTime)
		ref.AddSample(5.0, 0.6*eps, anyTime)
		assertHistogramMatchesRef(t, "after crossing epsilon", got, ref)
	})

	t.Run("Mode1MergeEmptyWithNonZeroTotalWeight", func(t *testing.T) {
		dst := NewHistogram(opts).(*histogram)
		dstRef := newDenseRefHistogram(opts)
		dst.AddSample(5.0, 10.0, anyTime)
		dstRef.AddSample(5.0, 10.0, anyTime)

		src := NewHistogram(opts).(*histogram)
		srcRef := newDenseRefHistogram(opts)
		src.AddSample(2.0, 0.4*eps, anyTime)
		srcRef.AddSample(2.0, 0.4*eps, anyTime)

		dst.Merge(src)
		dstRef.Merge(srcRef)
		assertHistogramMatchesRef(t, "after merging empty src with residual totalWeight", dst, dstRef)
	})

	t.Run("Mode0NonZeroTotalWeightAddAndMerge", func(t *testing.T) {
		h := NewHistogram(opts).(*histogram)
		ref := newDenseRefHistogram(opts)

		sub := NewHistogram(opts).(*histogram)
		subRef := newDenseRefHistogram(opts)
		sub.AddSample(1.0, 0.4*eps, anyTime)
		subRef.AddSample(1.0, 0.4*eps, anyTime)

		h.Merge(sub)
		ref.Merge(subRef)
		assertHistogramMatchesRef(t, "mode0 after residual merge", h, ref)

		h.AddSample(4.0, 2.0, anyTime)
		ref.AddSample(4.0, 2.0, anyTime)
		assertHistogramMatchesRef(t, "mode0 residual then add", h, ref)
	})

	t.Run("Mode1MergeFromSkewedSingleBucketSrc", func(t *testing.T) {
		src := NewHistogram(opts).(*histogram)
		srcRef := newDenseRefHistogram(opts)
		src.AddSample(5.0, 10.0, anyTime)
		srcRef.AddSample(5.0, 10.0, anyTime)
		src.SubtractSample(2.0, 3.0, anyTime)
		srcRef.SubtractSample(2.0, 3.0, anyTime)

		dst := NewHistogram(opts).(*histogram)
		dstRef := newDenseRefHistogram(opts)
		dst.Merge(src)
		dstRef.Merge(srcRef)
		assertHistogramMatchesRef(t, "mode0 <- skewed single-bucket src", dst, dstRef)

		dst2 := NewHistogram(opts).(*histogram)
		dst2Ref := newDenseRefHistogram(opts)
		dst2.AddSample(5.0, 4.0, anyTime)
		dst2Ref.AddSample(5.0, 4.0, anyTime)
		dst2.Merge(src)
		dst2Ref.Merge(srcRef)
		assertHistogramMatchesRef(t, "mode1 <- skewed single-bucket src", dst2, dst2Ref)
	})

	t.Run("Mode1LoadFromCheckpointSkewedAndEmpty", func(t *testing.T) {
		h := NewHistogram(opts).(*histogram)
		ref := newDenseRefHistogram(opts)
		h.AddSample(5.0, 10.0, anyTime)
		ref.AddSample(5.0, 10.0, anyTime)

		cp := &vpa_types.HistogramCheckpoint{
			TotalWeight: 5.0,
			BucketWeights: map[int]uint32{
				5: 100,
				2: 0,
			},
		}
		assert.NoError(t, h.LoadFromCheckpoint(cp))
		assert.NoError(t, ref.LoadFromCheckpoint(cp))
		assertHistogramMatchesRef(t, "after checkpoint load with zero entry", h, ref)

		// Load checkpoint with zero TotalWeight into Mode 1.
		cpZero := &vpa_types.HistogramCheckpoint{
			TotalWeight:   0.0,
			BucketWeights: map[int]uint32{5: 1},
		}
		assert.NoError(t, h.LoadFromCheckpoint(cpZero))
		assert.NoError(t, ref.LoadFromCheckpoint(cpZero))
		assertHistogramMatchesRef(t, "after zero-weight checkpoint load", h, ref)
	})

	t.Run("DecayingHistogramMergeNonMutatingAndEmptyFastPath", func(t *testing.T) {
		halfLife := time.Hour
		base := time.Unix(0, 0)
		h1 := NewDecayingHistogram(opts, halfLife).(*decayingHistogram)
		r1 := newDenseRefDecayingHistogram(opts, halfLife)
		h2 := NewDecayingHistogram(opts, halfLife).(*decayingHistogram)
		r2 := newDenseRefDecayingHistogram(opts, halfLife)

		// Older sample in h2, newer sample in h1 forces scaled merge of h2 without mutating h2.
		h2.AddSample(3.0, 5.0, base.Add(1*time.Hour))
		r2.AddSample(3.0, 5.0, base.Add(1*time.Hour))
		h2Snap := NewDecayingHistogram(opts, halfLife).(*decayingHistogram)
		h2Snap.AddSample(3.0, 5.0, base.Add(1*time.Hour))

		h1.AddSample(7.0, 2.0, base.Add(120*time.Hour))
		r1.AddSample(7.0, 2.0, base.Add(120*time.Hour))

		h1.Merge(h2)
		r1.Merge(r2)
		assertHistogramMatchesRef(t, "decaying h1 after non-mutating merge", &h1.histogram, &r1.denseRefHistogram)
		assert.True(t, h2.Equals(h2Snap), "Merge must not mutate other decayingHistogram")

		// Empty fast-path shiftReferenceTimestamp must still update referenceTimestamp.
		emptyH := NewDecayingHistogram(opts, halfLife).(*decayingHistogram)
		emptyR := newDenseRefDecayingHistogram(opts, halfLife)
		emptyH.AddSample(4.0, 1.0, base.Add(150*time.Hour))
		emptyR.AddSample(4.0, 1.0, base.Add(150*time.Hour))
		assert.True(t, emptyH.refTime().Equal(emptyR.referenceTimestamp))
		assertHistogramMatchesRef(t, "empty decaying shift", &emptyH.histogram, &emptyR.denseRefHistogram)
	})

	t.Run("Mode1SubEpsilonSelfMerge", func(t *testing.T) {
		// Regression test for Mode 1 sub-epsilon self-merge:
		// A Mode 1 histogram holding a single sub-epsilon sample (0 < w < epsilon)
		// has minBucket > maxBucket. Self-merging must double totalWeight WITHOUT
		// inflating bucketWeight[b], keeping IsEmpty() == true and Percentile(0.9) == 0.
		got := NewHistogram(opts).(*histogram)
		ref := newDenseRefHistogram(opts)

		got.AddSample(5.0, 6e-7, anyTime)
		ref.AddSample(5.0, 6e-7, anyTime)
		assert.True(t, got.IsEmpty())
		assertHistogramMatchesRef(t, "sub-epsilon before self-merge", got, ref)

		got.Merge(got)
		ref.Merge(ref)
		assert.True(t, got.IsEmpty(), "sub-epsilon self-merge must remain empty")
		assert.Equal(t, 0.0, got.Percentile(0.9), "sub-epsilon self-merge must return 0.0 percentile")
		assertHistogramMatchesRef(t, "sub-epsilon after self-merge", got, ref)

		// Follow-up sub-epsilon sample still below epsilon (6e-7 + 1e-7 = 7e-7 < 1e-6).
		got.AddSample(5.0, 1e-7, anyTime)
		ref.AddSample(5.0, 1e-7, anyTime)
		assert.True(t, got.IsEmpty())
		assert.Equal(t, 0.0, got.Percentile(0.9))
		assertHistogramMatchesRef(t, "sub-epsilon after +1e-7", got, ref)

		// Crossing epsilon (7e-7 + 4e-7 = 1.1e-6 >= 1e-6) activates bucket 5 with preserved totalWeight.
		got.AddSample(5.0, 4e-7, anyTime)
		ref.AddSample(5.0, 4e-7, anyTime)
		assert.False(t, got.IsEmpty())
		assertHistogramMatchesRef(t, "sub-epsilon after crossing epsilon", got, ref)

		// Same self-merge scenario on decayingHistogram (both fresh sub-epsilon and decayed-below-epsilon).
		halfLife := time.Hour
		base := time.Unix(0, 0)
		dh := NewDecayingHistogram(opts, halfLife).(*decayingHistogram)
		dr := newDenseRefDecayingHistogram(opts, halfLife)
		dh.AddSample(5.0, 6e-7, base)
		dr.AddSample(5.0, 6e-7, base)
		dh.Merge(dh)
		dr.Merge(dr)
		assert.True(t, dh.IsEmpty())
		assert.Equal(t, 0.0, dh.Percentile(0.9))
		assertHistogramMatchesRef(t, "decaying fresh sub-epsilon self-merge", &dh.histogram, &dr.denseRefHistogram)

		dh.AddSample(5.0, 1e-7, base)
		dr.AddSample(5.0, 1e-7, base)
		assertHistogramMatchesRef(t, "decaying fresh sub-epsilon +1e-7", &dh.histogram, &dr.denseRefHistogram)

		// Mode 1 histogram that decays below epsilon via shiftReferenceTimestamp then self-merges.
		dh2 := NewDecayingHistogram(opts, halfLife).(*decayingHistogram)
		dr2 := newDenseRefDecayingHistogram(opts, halfLife)
		dh2.AddSample(5.0, 1.0, base)
		dr2.AddSample(5.0, 1.0, base)
		dh2.shiftReferenceTimestamp(base.Add(21 * halfLife)) // 2^-21 ~= 4.77e-7 < 1e-6
		dr2.shiftReferenceTimestamp(base.Add(21 * halfLife))
		assert.True(t, dh2.IsEmpty())
		dh2.Merge(dh2)
		dr2.Merge(dr2)
		assert.True(t, dh2.IsEmpty())
		assert.Equal(t, 0.0, dh2.Percentile(0.9))
		assertHistogramMatchesRef(t, "decaying shifted sub-epsilon self-merge", &dh2.histogram, &dr2.denseRefHistogram)

		// Scaled self-merge via mergeScaled(self, 0.5, true).
		sh := NewHistogram(opts).(*histogram)
		sr := newDenseRefHistogram(opts)
		sh.AddSample(5.0, 4.0, anyTime)
		sr.AddSample(5.0, 4.0, anyTime)
		sh.mergeScaled(sh, 0.5, true)
		scaledCopy := newDenseRefHistogram(opts)
		scaledCopy.AddSample(5.0, 4.0, anyTime)
		scaledCopy.scale(0.5)
		sr.Merge(scaledCopy)
		assertHistogramMatchesRef(t, "scaled self-merge Mode 1", sh, sr)
	})
}

func TestCompactHistogramDifferentialAgainstDense(t *testing.T) {
	linearOpts, err := NewLinearHistogramOptions(100.0, 1.0, 1e-5)
	assert.NoError(t, err)
	cpuOpts, err := NewExponentialHistogramOptions(200.0, 0.01, 1.05, 0.001)
	assert.NoError(t, err)
	memOpts, err := NewExponentialHistogramOptions(1e12, 1e7, 1.05, 0.001)
	assert.NoError(t, err)

	// 1. Exhaustive 4x4 mode merge matrix (Mode 0, 1, 2, 3 x Mode 0, 1, 2, 3).
	buildMode := func(mode int) (*histogram, *denseRefHistogram) {
		h := NewHistogram(linearOpts).(*histogram)
		r := newDenseRefHistogram(linearOpts)
		add := func(v, w float64) {
			h.AddSample(v, w, anyTime)
			r.AddSample(v, w, anyTime)
		}
		switch mode {
		case 1:
			// Mode 1 (single bucket)
			add(10.0, 3.5)
		case 2:
			// Mode 2 (narrow dense window)
			add(10.0, 2.0)
			add(12.0, 4.0)
			add(15.0, 1.5)
		case 3:
			// Mode 3 (wide sparse pairs)
			add(2.0, 1.0)
			add(60.0, 2.5)
			add(95.0, 3.0)
		default:
			// Mode 0 (empty)
		}
		return h, r
	}
	for dstMode := 0; dstMode <= 3; dstMode++ {
		for srcMode := 0; srcMode <= 3; srcMode++ {
			dst, dstRef := buildMode(dstMode)
			src, srcRef := buildMode(srcMode)
			dst.Merge(src)
			dstRef.Merge(srcRef)
			assertHistogramMatchesRef(t, fmt.Sprintf("matrix dst=%d src=%d", dstMode, srcMode), dst, dstRef)
		}
	}

	// 2. Randomized differential test across linear, CPU exp, and memory exp options.
	optionSets := []struct {
		name   string
		opts   HistogramOptions
		maxVal float64
	}{
		{"linear", linearOpts, 100.0},
		{"cpu_exp", cpuOpts, 200.0},
		{"mem_exp", memOpts, 1e12},
	}

	for _, os := range optionSets {
		t.Run(os.name, func(t *testing.T) {
			rng := rand.New(rand.NewSource(42))
			halfLife := 24 * time.Hour
			baseTime := time.Unix(1700000000, 0)
			const poolSize = 8
			gotPool := make([]*decayingHistogram, poolSize)
			refPool := make([]*denseRefDecayingHistogram, poolSize)
			for i := range poolSize {
				gotPool[i] = NewDecayingHistogram(os.opts, halfLife).(*decayingHistogram)
				refPool[i] = newDenseRefDecayingHistogram(os.opts, halfLife)
			}

			for step := range 1200 {
				idx := rng.Intn(poolSize)
				h := gotPool[idx]
				r := refPool[idx]
				ts := baseTime.Add(time.Duration(rng.Intn(200)) * time.Hour)
				op := rng.Intn(100)
				switch {
				case op < 45:
					val := rng.Float64() * os.maxVal
					var w float64
					if rng.Intn(10) == 0 {
						// Sub-epsilon / boundary weights.
						w = os.opts.Epsilon() * rng.Float64() * 2.0
					} else {
						w = 0.01 + rng.Float64()*10.0
					}
					h.AddSample(val, w, ts)
					r.AddSample(val, w, ts)
				case op < 65:
					val := rng.Float64() * os.maxVal
					w := rng.Float64() * 5.0
					h.SubtractSample(val, w, ts)
					r.SubtractSample(val, w, ts)
				case op < 85:
					srcIdx := rng.Intn(poolSize)
					h.Merge(gotPool[srcIdx])
					r.Merge(refPool[srcIdx])
				case op < 95:
					cpGot, errGot := h.SaveToChekpoint()
					cpRef, errRef := r.SaveToChekpoint()
					assert.NoError(t, errGot)
					assert.NoError(t, errRef)
					assert.Equal(t, cpRef.BucketWeights, cpGot.BucketWeights, "step %d checkpoint buckets", step)
					assert.True(t, cpRef.ReferenceTimestamp.Equal(&cpGot.ReferenceTimestamp), "step %d checkpoint refTime", step)

					reloadedGot := NewDecayingHistogram(os.opts, halfLife).(*decayingHistogram)
					reloadedRef := newDenseRefDecayingHistogram(os.opts, halfLife)
					assert.NoError(t, reloadedGot.LoadFromCheckpoint(cpGot))
					assert.NoError(t, reloadedRef.LoadFromCheckpoint(cpRef))
					assertHistogramMatchesRef(t, fmt.Sprintf("%s step %d reload", os.name, step), &reloadedGot.histogram, &reloadedRef.denseRefHistogram)
					gotPool[idx] = reloadedGot
					refPool[idx] = reloadedRef
				default:
					// Exercise DecayingHistogramStorage CloneFrom + ResetReuse.
					var storage DecayingHistogramStorage
					cloned := storage.CloneFrom(h).(*decayingHistogram)
					assert.True(t, cloned.Equals(h), "step %d CloneFrom equality", step)
					assertHistogramMatchesRef(t, fmt.Sprintf("%s step %d clone", os.name, step), &cloned.histogram, &r.denseRefHistogram)
				}
				assertHistogramMatchesRef(t, fmt.Sprintf("%s step %d", os.name, step), &gotPool[idx].histogram, &refPool[idx].denseRefHistogram)
			}
		})
	}
}

func TestCompactHistogramTightSizingAndCheckpointLoad(t *testing.T) {
	opts, err := NewLinearHistogramOptions(200.0, 1.0, 1e-6)
	assert.NoError(t, err)

	t.Run("PromoteMode3ToMode2DoesNotDoubleAlloc", func(t *testing.T) {
		got := NewHistogram(opts).(*histogram)
		ref := newDenseRefHistogram(opts)
		// Force Mode 3 with widely separated initial buckets, then fill enough
		// buckets within a 20-bucket span to trigger promotion (span <= 2*numPairs).
		got.AddSample(10.0, 1.0, anyTime)
		ref.AddSample(10.0, 1.0, anyTime)
		got.AddSample(29.0, 1.0, anyTime)
		ref.AddSample(29.0, 1.0, anyTime)
		assert.Equal(t, int32(-1), got.bucketOffset, "expected Mode 3 after wide second bucket")

		for _, b := range []float64{11, 13, 15, 17, 19, 21, 23, 25, 27} {
			got.AddSample(b, 1.5, anyTime)
			ref.AddSample(b, 1.5, anyTime)
		}
		assert.GreaterOrEqual(t, got.bucketOffset, int32(0), "expected promotion to Mode 2")
		assert.Equal(t, 20, len(got.bucketWeight))
		assert.LessOrEqual(t, cap(got.bucketWeight), 32)
		assertHistogramMatchesRef(t, "after tight Mode 3 promotion", got, ref)
	})

	t.Run("PromoteMode3ToMode2InPlaceZeroAllocAndLargeHeapFallback", func(t *testing.T) {
		// In-place zero-alloc promotion when span <= cap(pairs) and len(pairs) <= 64.
		got := NewHistogram(opts).(*histogram)
		ref := newDenseRefHistogram(opts)
		got.AddSample(10.0, 1.0, anyTime)
		ref.AddSample(10.0, 1.0, anyTime)
		got.AddSample(29.0, 2.0, anyTime)
		ref.AddSample(29.0, 2.0, anyTime)
		for _, b := range []float64{12, 14, 16, 18, 20, 22, 24} {
			got.AddSample(b, b*0.25, anyTime)
			ref.AddSample(b, b*0.25, anyTime)
		}
		assert.Equal(t, int32(-1), got.bucketOffset)
		preCap := cap(got.bucketWeight)
		prePtr := &got.bucketWeight[0]
		origPairs := append([]float64(nil), got.bucketWeight...)
		allocs := testing.AllocsPerRun(5, func() {
			got.bucketOffset = -1
			got.bucketWeight = got.bucketWeight[:len(origPairs)]
			copy(got.bucketWeight, origPairs)
			got.promoteMode3ToMode2()
		})
		assert.Equal(t, 0.0, allocs, "in-place Mode 3 -> Mode 2 promotion should allocate 0 times")
		assert.Equal(t, int32(10), got.bucketOffset)
		assert.Equal(t, 20, len(got.bucketWeight))
		assert.Equal(t, preCap, cap(got.bucketWeight))
		assert.Equal(t, prePtr, &got.bucketWeight[0], "should reuse backing array in-place")
		assertHistogramMatchesRef(t, "in-place promotion", got, ref)

		// Large Mode 3 (>32 pairs, len(pairs) > 64) exercises heap scratch fallback in promoteMode3ToMode2.
		big := NewHistogram(opts).(*histogram)
		bigRef := newDenseRefHistogram(opts)
		pairs := make([]float64, 0, 80)
		for i := range 40 {
			b := 10 + i*2
			w := float64(i + 1)
			pairs = append(pairs, float64(b), w)
			bigRef.AddSample(float64(b), w, anyTime)
		}
		big.bucketWeight = pairs
		big.bucketOffset = -1
		big.minBucket = 10
		big.maxBucket = 88
		big.totalWeight = bigRef.totalWeight
		big.promoteMode3ToMode2()
		assert.Equal(t, int32(10), big.bucketOffset)
		assert.Equal(t, 79, len(big.bucketWeight))
		assertHistogramMatchesRef(t, "large (>64 pairs) promotion", big, bigRef)
	})

	t.Run("LoadFromCheckpointSparseAndDenseAndLarge", func(t *testing.T) {
		// Sparse checkpoint (nonZeroCount*2 < span) loads directly into sorted Mode 3 pairs.
		sparseCP := &vpa_types.HistogramCheckpoint{
			TotalWeight: 150.0,
			BucketWeights: map[int]uint32{
				120: 10,
				5:   20,
				60:  30,
				180: 40,
			},
		}
		gotSparse := NewHistogram(opts).(*histogram)
		refSparse := newDenseRefHistogram(opts)
		assert.NoError(t, gotSparse.LoadFromCheckpoint(sparseCP))
		assert.NoError(t, refSparse.LoadFromCheckpoint(sparseCP))
		assert.Equal(t, int32(-1), gotSparse.bucketOffset, "sparse checkpoint should load into Mode 3")
		assert.Equal(t, 8, len(gotSparse.bucketWeight))
		assert.Equal(t, 8, cap(gotSparse.bucketWeight))
		assertHistogramMatchesRef(t, "sparse checkpoint load", gotSparse, refSparse)

		// Large sparse checkpoint (>24 non-zero buckets, exercises heapsort path in sortMode3Pairs).
		largeSparseWeights := make(map[int]uint32, 30)
		for i := range 30 {
			largeSparseWeights[i*6] = uint32(i + 1)
		}
		largeSparseCP := &vpa_types.HistogramCheckpoint{
			TotalWeight:   500.0,
			BucketWeights: largeSparseWeights,
		}
		gotLarge := NewHistogram(opts).(*histogram)
		refLarge := newDenseRefHistogram(opts)
		assert.NoError(t, gotLarge.LoadFromCheckpoint(largeSparseCP))
		assert.NoError(t, refLarge.LoadFromCheckpoint(largeSparseCP))
		assert.Equal(t, int32(-1), gotLarge.bucketOffset)
		assert.Equal(t, 60, len(gotLarge.bucketWeight))
		assertHistogramMatchesRef(t, "large sparse checkpoint load", gotLarge, refLarge)

		// Dense checkpoint (span <= nonZeroCount*2) loads directly into exact-aligned Mode 2.
		denseWeights := make(map[int]uint32, 12)
		for b := 40; b < 58; b++ {
			if b%3 != 2 {
				denseWeights[b] = uint32(b - 39)
			}
		}
		denseCP := &vpa_types.HistogramCheckpoint{
			TotalWeight:   240.0,
			BucketWeights: denseWeights,
		}
		gotDense := NewHistogram(opts).(*histogram)
		refDense := newDenseRefHistogram(opts)
		assert.NoError(t, gotDense.LoadFromCheckpoint(denseCP))
		assert.NoError(t, refDense.LoadFromCheckpoint(denseCP))
		assert.Equal(t, int32(40), gotDense.bucketOffset)
		assert.Equal(t, 18, len(gotDense.bucketWeight))
		assert.LessOrEqual(t, cap(gotDense.bucketWeight), roundUpFloat64Cap(18, opts.NumBuckets()))
		assertHistogramMatchesRef(t, "dense checkpoint load", gotDense, refDense)
	})
}

func TestCompactHistogramAppendCheckpointJSONParity(t *testing.T) {
	opts, err := NewLinearHistogramOptions(200.0, 1.0, 1e-9)
	assert.NoError(t, err)
	halfLife := time.Hour
	nonUTC := time.FixedZone("UTC+2", 2*3600)
	refTime := time.Date(2026, 4, 15, 12, 34, 56, 789000000, nonUTC)

	assertParity := func(t *testing.T, name string, h Histogram) {
		t.Helper()
		t.Run(name, func(t *testing.T) {
			cp, err := h.SaveToChekpoint()
			assert.NoError(t, err)
			expectedJSON, err := json.Marshal(cp)
			assert.NoError(t, err)

			appender, ok := h.(CheckpointJSONAppender)
			if !assert.True(t, ok, "histogram must implement CheckpointJSONAppender") {
				return
			}
			gotJSON, err := appender.AppendCheckpointJSON(nil)
			assert.NoError(t, err)

			var gotCP, expCP vpa_types.HistogramCheckpoint
			assert.NoError(t, json.Unmarshal(gotJSON, &gotCP))
			assert.NoError(t, json.Unmarshal(expectedJSON, &expCP))
			assert.Equal(t, expCP.BucketWeights, gotCP.BucketWeights)
			assert.Equal(t, expCP.TotalWeight, gotCP.TotalWeight)
			assert.True(t, expCP.ReferenceTimestamp.Time.Equal(gotCP.ReferenceTimestamp.Time))

			var gotRaw, expRaw map[string]json.RawMessage
			assert.NoError(t, json.Unmarshal(gotJSON, &gotRaw))
			assert.NoError(t, json.Unmarshal(expectedJSON, &expRaw))
			assert.Equal(t, len(expRaw), len(gotRaw), "JSON key count mismatch: got=%s want=%s", string(gotJSON), string(expectedJSON))
			assert.Equal(t, string(expRaw["referenceTimestamp"]), string(gotRaw["referenceTimestamp"]))
			assert.Equal(t, string(expRaw["totalWeight"]), string(gotRaw["totalWeight"]))
			_, expHasBW := expRaw["bucketWeights"]
			_, gotHasBW := gotRaw["bucketWeights"]
			assert.Equal(t, expHasBW, gotHasBW)
		})
	}

	// Mode 0: empty plain and decaying.
	assertParity(t, "Mode0_Plain", NewHistogram(opts))
	assertParity(t, "Mode0_Decaying", NewDecayingHistogram(opts, halfLife))

	// Mode 1: single bucket plain and decaying with non-UTC timestamp.
	m1Plain := NewHistogram(opts)
	m1Plain.AddSample(42.0, 2.5, anyTime)
	assertParity(t, "Mode1_Plain", m1Plain)

	m1Decay := NewDecayingHistogram(opts, halfLife).(*decayingHistogram)
	m1Decay.setRefTime(refTime)
	m1Decay.histogram.AddSample(42.0, 2.5, anyTime)
	assertParity(t, "Mode1_Decaying_NonUTC", m1Decay)

	// Mode 2: dense multi-bucket plain and decaying.
	m2Plain := NewHistogram(opts)
	for _, b := range []float64{10, 11, 12, 13, 15} {
		m2Plain.AddSample(b, b*0.5, anyTime)
	}
	assertParity(t, "Mode2_Plain", m2Plain)

	m2Decay := NewDecayingHistogram(opts, halfLife).(*decayingHistogram)
	m2Decay.setRefTime(refTime)
	for _, b := range []float64{10, 11, 12, 13, 15} {
		m2Decay.histogram.AddSample(b, b*0.5, anyTime)
	}
	assertParity(t, "Mode2_Decaying", m2Decay)

	// Mode 3: sparse multi-bucket plain and decaying.
	m3Plain := NewHistogram(opts).(*histogram)
	m3Plain.AddSample(5.0, 1.0, anyTime)
	m3Plain.AddSample(150.0, 3.25, anyTime)
	m3Plain.AddSample(90.0, 0.5, anyTime)
	assert.Equal(t, int32(-1), m3Plain.bucketOffset)
	assertParity(t, "Mode3_Plain", m3Plain)

	m3Decay := NewDecayingHistogram(opts, halfLife).(*decayingHistogram)
	m3Decay.setRefTime(refTime)
	m3Decay.histogram.AddSample(5.0, 1.0, anyTime)
	m3Decay.histogram.AddSample(150.0, 3.25, anyTime)
	assert.Equal(t, int32(-1), m3Decay.bucketOffset)
	assertParity(t, "Mode3_Decaying", m3Decay)

	// Sub-epsilon / zeroed weights after subtraction.
	subZero := NewHistogram(opts)
	subZero.AddSample(10.0, 1.0, anyTime)
	subZero.SubtractSample(10.0, 1.0, anyTime)
	assertParity(t, "SubZero_Empty", subZero)

	// Scientific-notation float formatting parity (1e-8, 1e-9, 1.5e22).
	for _, w := range []float64{1e-8, 5e-9, 1.5e22} {
		h := NewHistogram(opts).(*histogram)
		h.AddSample(7.0, w, anyTime)
		assertParity(t, fmt.Sprintf("SciFloat_%g", w), h)
	}

	// NaN and Inf must error just like encoding/json.
	for _, bad := range []float64{math.NaN(), math.Inf(1), math.Inf(-1)} {
		h := NewHistogram(opts).(*histogram)
		h.totalWeight = bad
		_, err := h.AppendCheckpointJSON(nil)
		assert.Error(t, err, "expected error for totalWeight=%v", bad)
	}
}

func TestHistSlicePoolZeroAllocAndParity(t *testing.T) {
	// Cap 1 stays un-rounded and must not enter pools.
	s1 := allocHistSlice(1, 1)
	assert.Equal(t, 1, cap(s1))
	recycleHistSlice(s1)

	tiers := []int{2, 4, 6, 8, 10, 12, 14, 16, 18, 20, 24, 28, 32, 36, 40, 48, 64, 72, 96, 128, 192, 256, 384, 512}
	for _, c := range tiers {
		s := allocHistSlice(c, c)
		for i := range s {
			s[i] = float64(i + 1)
		}
		recycleHistSlice(s)
		reused := allocHistSlice(c, c)
		assert.Equal(t, c, cap(reused))
		for i, v := range reused {
			assert.Equal(t, 0.0, v, "cap=%d index %d not cleared", c, i)
		}
		recycleHistSlice(reused)

		allocs := testing.AllocsPerRun(50, func() {
			sl := allocHistSlice(c, c)
			sl[0] = 42.0
			recycleHistSlice(sl)
		})
		assert.Zero(t, allocs, "expected 0 allocs for pooled array cap=%d", c)
	}
}
