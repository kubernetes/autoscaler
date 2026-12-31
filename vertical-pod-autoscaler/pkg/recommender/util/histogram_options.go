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
	"errors"
	"fmt"
	"math"
)

// HistogramOptions define the number and size of buckets of a histogram.
type HistogramOptions interface {
	// Returns the number of buckets in the histogram.
	NumBuckets() int
	// Returns the index of the bucket to which the given value falls.
	// If the value is outside of the range covered by the histogram, it
	// returns the closest bucket (either the first or the last one).
	FindBucket(value float64) int
	// Returns the start of the bucket with a given index. If the index is
	// outside the [0..NumBuckets() - 1] range, the result is undefined.
	GetBucketStart(bucket int) float64
	// Returns the minimum weight for a bucket to be considered non-empty.
	Epsilon() float64
}

// NewLinearHistogramOptions returns HistogramOptions describing a histogram
// with a given number of fixed-size buckets, with the first bucket start at 0.0
// and the last bucket start larger or equal to maxValue.
// Requires maxValue > 0, bucketSize > 0, epsilon > 0.
func NewLinearHistogramOptions(
	maxValue float64, bucketSize float64, epsilon float64) (HistogramOptions, error) {
	if maxValue <= 0.0 || bucketSize <= 0.0 || epsilon <= 0.0 {
		return nil, errors.New("maxValue and bucketSize must both be positive")
	}
	numBuckets := int(math.Ceil(maxValue/bucketSize)) + 1
	return &linearHistogramOptions{numBuckets, bucketSize, epsilon}, nil
}

// NewExponentialHistogramOptions returns HistogramOptions describing a
// histogram with exponentially growing bucket boundaries. The first bucket
// covers the range [0..firstBucketSize). Bucket with index n has size equal to firstBucketSize * ratio^n.
// It follows that the bucket with index n >= 1 starts at:
//
//	firstBucketSize * (1 + ratio + ratio^2 + ... + ratio^(n-1)) =
//	firstBucketSize * (ratio^n - 1) / (ratio - 1).
//
// The last bucket start is larger or equal to maxValue.
// Requires maxValue > 0, firstBucketSize > 0, ratio > 1, epsilon > 0.
func NewExponentialHistogramOptions(
	maxValue float64, firstBucketSize float64, ratio float64, epsilon float64) (HistogramOptions, error) {
	if maxValue <= 0.0 || firstBucketSize <= 0.0 || ratio <= 1.0 || epsilon <= 0.0 {
		return nil, errors.New(
			"maxValue, firstBucketSize and epsilon must be > 0.0, ratio must be > 1.0")
	}
	logRatio := math.Log(ratio)
	ratioMinusOne := ratio - 1
	numBuckets := int(math.Ceil(math.Log(maxValue*ratioMinusOne/firstBucketSize+1)/logRatio)) + 1
	var bucketStarts []float64
	if numBuckets <= 4096 {
		bucketStarts = make([]float64, numBuckets)
		for i := 1; i < numBuckets; i++ {
			bucketStarts[i] = firstBucketSize * (math.Pow(ratio, float64(i)) - 1) / ratioMinusOne
		}
	}
	opts := &exponentialHistogramOptions{
		numBuckets:      numBuckets,
		firstBucketSize: firstBucketSize,
		ratio:           ratio,
		ratioMinusOne:   ratioMinusOne,
		logRatio:        logRatio,
		epsilon:         epsilon,
		bucketStarts:    bucketStarts,
	}
	opts.initFindBucketLUT()
	return opts, nil
}

type linearHistogramOptions struct {
	numBuckets int
	bucketSize float64
	epsilon    float64
}

type exponentialHistogramOptions struct {
	numBuckets      int
	firstBucketSize float64
	ratio           float64
	ratioMinusOne   float64
	logRatio        float64
	epsilon         float64
	bucketStarts    []float64
	// Calibrated exact FindBucket thresholds and IEEE-754 top-bit lookup table
	// (indexed by int(math.Float64bits(v)>>47) - lutMinKey) for branch-minimal,
	// bit-exact FindBucket without math.Log.
	exactStarts     []float64
	bucketHint      []uint16
	firstExactStart float64
	lastExactStart  float64
	lutMinKey       int
}

func (o *exponentialHistogramOptions) initFindBucketLUT() {
	if o.numBuckets < 2 || len(o.bucketStarts) != o.numBuckets {
		return
	}
	exactStarts := make([]float64, o.numBuckets)
	for i := 1; i < o.numBuckets; i++ {
		s := o.bucketStarts[i]
		if s < o.firstBucketSize {
			s = o.firstBucketSize
		}
		steps := 0
		for o.findBucketLog(s) < i {
			next := math.Nextafter(s, math.Inf(1))
			if next == s || math.IsInf(next, 1) || steps >= 64 {
				return
			}
			s = next
			steps++
		}
		steps = 0
		for s > o.firstBucketSize && steps < 64 {
			prev := math.Nextafter(s, 0)
			if o.findBucketLog(prev) < i {
				break
			}
			s = prev
			steps++
		}
		if o.findBucketLog(s) != i || math.IsInf(s, 0) || math.IsNaN(s) || s <= 0 || (i > 1 && s <= exactStarts[i-1]) {
			return
		}
		exactStarts[i] = s
	}
	firstExact := exactStarts[1]
	lastExact := exactStarts[o.numBuckets-1]
	minKey := int(math.Float64bits(firstExact) >> 47)
	maxKey := int(math.Float64bits(lastExact) >> 47)
	lutSpan := maxKey - minKey + 1
	if lutSpan <= 0 || lutSpan > 4096 {
		return
	}
	hint := make([]uint16, lutSpan)
	b := 0
	maxHint := o.numBuckets - 2
	for k := range lutSpan {
		vLo := math.Float64frombits(uint64(minKey+k) << 47)
		for b < maxHint && exactStarts[b+1] <= vLo {
			b++
		}
		hint[k] = uint16(b)
	}
	o.exactStarts = exactStarts
	o.bucketHint = hint
	o.firstExactStart = firstExact
	o.lastExactStart = lastExact
	o.lutMinKey = minKey
}

func (o *linearHistogramOptions) NumBuckets() int {
	return o.numBuckets
}

func (o *linearHistogramOptions) FindBucket(value float64) int {
	bucket := int(value / o.bucketSize)
	if bucket < 0 {
		return 0
	}
	if bucket >= o.numBuckets {
		return o.numBuckets - 1
	}
	return bucket
}

func (o *linearHistogramOptions) GetBucketStart(bucket int) float64 {
	if bucket < 0 || bucket >= o.numBuckets {
		panic(fmt.Sprintf("index %d out of range [0..%d]", bucket, o.numBuckets-1))
	}
	return float64(bucket) * o.bucketSize
}

func (o *linearHistogramOptions) Epsilon() float64 {
	return o.epsilon
}

func (o *exponentialHistogramOptions) NumBuckets() int {
	return o.numBuckets
}

// Returns the index of the bucket for given value. This is the inverse function to
// GetBucketStart(), which yields the following formula for the bucket index:
//
//	bucket(value) = floor(log(value/firstBucketSize*(ratio-1)+1) / log(ratio))
func (o *exponentialHistogramOptions) FindBucket(value float64) int {
	if len(o.bucketHint) > 0 {
		return o.findBucketDirect(value)
	}
	return o.findBucketLog(value)
}

func (o *exponentialHistogramOptions) findBucketDirect(value float64) int {
	if !(value >= o.firstExactStart) {
		return 0
	}
	if value >= o.lastExactStart {
		return o.numBuckets - 1
	}
	b := int(o.bucketHint[int(math.Float64bits(value)>>47)-o.lutMinKey])
	starts := o.exactStarts
	for value >= starts[b+1] {
		b++
	}
	return b
}

func (o *exponentialHistogramOptions) findBucketLog(value float64) int {
	if !(value >= o.firstBucketSize) {
		return 0
	}
	if math.IsInf(value, 1) {
		return o.numBuckets - 1
	}
	bucket := int(math.Log(value*o.ratioMinusOne/o.firstBucketSize+1) / o.logRatio)
	if bucket >= o.numBuckets {
		return o.numBuckets - 1
	}
	return bucket
}

// Returns the start of the bucket with given index, according to the formula:
//
//	bucketStart(bucket) = firstBucketSize * (ratio^bucket - 1) / (ratio - 1).
func (o *exponentialHistogramOptions) GetBucketStart(bucket int) float64 {
	if bucket < 0 || bucket >= o.numBuckets {
		panic(fmt.Sprintf("index %d out of range [0..%d]", bucket, o.numBuckets-1))
	}
	if len(o.bucketStarts) == o.numBuckets {
		return o.bucketStarts[bucket]
	}
	if bucket == 0 {
		return 0.0
	}
	return o.firstBucketSize * (math.Pow(o.ratio, float64(bucket)) - 1) / o.ratioMinusOne
}

func (o *exponentialHistogramOptions) Epsilon() float64 {
	return o.epsilon
}
