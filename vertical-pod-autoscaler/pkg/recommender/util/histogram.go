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
	"strconv"
	"strings"
	"sync"
	"time"

	vpa_types "k8s.io/autoscaler/vertical-pod-autoscaler/pkg/apis/autoscaling.k8s.io/v1"
)

const (
	// MaxCheckpointWeight is the maximum weight that can be stored in
	// HistogramCheckpoint in a single bucket
	MaxCheckpointWeight uint32 = 10000

	// Compact histogram storage transition thresholds:
	// - maxMode2SpanFromMode1: max bucket span when upgrading Mode 1 directly to Mode 2;
	//   wider spans start in Mode 3 (sparse pairs) to avoid dense zero gaps.
	// - maxMode2SpanBeforeSparse: if growing Mode 2 exceeds this span and is <25% dense,
	//   convert to Mode 3.
	// - minMode3PairsForDense: once Mode 3 accumulates enough pairs with span <= 3*pairs,
	//   promote to Mode 2 for O(1) indexing and SIMD-friendly merge loops.
	maxMode2SpanFromMode1    = 16
	maxMode2SpanBeforeSparse = 24
	minMode3PairsForDense    = 8
)

// Histogram represents an approximate distribution of some variable.
type Histogram interface {
	// Returns an approximation of the given percentile of the distribution.
	// Note: the argument passed to Percentile() is a number between
	// 0 and 1. For example 0.5 corresponds to the median and 0.9 to the
	// 90th percentile.
	// If the histogram is empty, Percentile() returns 0.0.
	Percentile(percentile float64) float64

	// Add a sample with a given value and weight.
	AddSample(value float64, weight float64, time time.Time)

	// Remove a sample with a given value and weight. Note that the total
	// weight of samples with a given value cannot be negative.
	SubtractSample(value float64, weight float64, time time.Time)

	// Add all samples from another histogram. Requires the histograms to be
	// of the exact same type.
	Merge(other Histogram)

	// Returns true if the histogram is empty.
	IsEmpty() bool

	// Returns true if the histogram is equal to another one. The two
	// histograms must use the same HistogramOptions object (not two
	// different copies).
	// If the two histograms are not of the same runtime type returns false.
	Equals(other Histogram) bool

	// Returns a human-readable text description of the histogram.
	String() string

	// SaveToChekpoint returns a representation of the histogram as a
	// HistogramCheckpoint. During conversion buckets with small weights
	// can be omitted.
	SaveToChekpoint() (*vpa_types.HistogramCheckpoint, error)

	// LoadFromCheckpoint loads data from the checkpoint into the histogram
	// by appending samples.
	LoadFromCheckpoint(*vpa_types.HistogramCheckpoint) error
}

// NewHistogram returns a new Histogram instance using given options.
func NewHistogram(options HistogramOptions) Histogram {
	return &histogram{
		options:   options,
		minBucket: int32(options.NumBuckets() - 1),
	}
}

// Simple bucket-based implementation of the Histogram interface. Each bucket
// holds the total weight of samples that belong to it.
// Percentile() returns the upper bound of the corresponding bucket.
// Resolution (bucket boundaries) of the histogram depends on the options.
// There's no interpolation within buckets (i.e. one sample falls to exactly one
// bucket).
// A bucket is considered empty if its weight is smaller than options.Epsilon().
//
// Bucket weights are stored in a 4-mode compact representation to avoid
// allocating full-width dense arrays for empty, single-bucket, narrow-window,
// or sparse histograms:
//   - Mode 0 (empty): len(bucketWeight) == 0 && bucketOffset == 0.
//     All buckets have weight 0.0. totalWeight >= 0.0.
//   - Mode 1 (single-bucket inline): len(bucketWeight) == 0 && bucketOffset > 0.
//     Ironclad invariant: bucket b = int(bucketOffset - 1) has weight strictly
//     equal to totalWeight > 0.0, and every other bucket has weight 0.0.
//     Whenever totalWeight can diverge from bucketWeight(b), we materialize
//     Mode 2 or Mode 3 instead of entering or remaining in Mode 1.
//   - Mode 2 (windowed dense): len(bucketWeight) > 0 && bucketOffset >= 0.
//     bucketWeight[i] stores bucket int(bucketOffset) + i.
//   - Mode 3 (sparse sorted pairs): len(bucketWeight) > 0 && bucketOffset == -1.
//     bucketWeight stores sorted (bucketIdx, weight) float64 pairs:
//     bucketWeight[2*i] = float64(bucketIdx), bucketWeight[2*i+1] = weight.
type histogram struct {
	// Bucketing scheme.
	options HistogramOptions
	// Compact bucket weight storage (see comment above).
	bucketWeight []float64
	// Total cumulative weight of samples in all buckets.
	totalWeight float64
	// Index of the first non-empty bucket if there's any. Otherwise index
	// of the last bucket.
	minBucket int32
	// Index of the last non-empty bucket if there's any. Otherwise 0.
	maxBucket int32
	// Storage mode / base bucket index (see comment above).
	bucketOffset int32
	// Auxiliary 32-bit slot packed inside histogram's 64 B footprint.
	// Used by decayingHistogram to store refTime nanoseconds + valid bit
	// without growing decayingHistogram beyond 80 B.
	aux uint32
}

// roundUpFloat64Cap aligns a float64 slice element count up to an exact Go
// runtime size class (bounded by maxCap) so Mode 2 allocations avoid both
// internal span fragmentation and unnecessary 2x over-allocation.
func roundUpFloat64Cap(need, maxCap int) int {
	if need <= 1 {
		return 1
	}
	var c int
	switch {
	case need <= 4:
		c = need
	case need <= 32:
		c = (need + 1) &^ 1
	case need <= 64:
		c = (need + 3) &^ 3
	case need <= 96:
		c = (need + 7) &^ 7
	case need <= 192:
		c = (need + 15) &^ 15
	case need <= 288:
		c = (need + 31) &^ 31
	default:
		c = need
	}
	if maxCap > 0 && c > maxCap {
		c = maxCap
	}
	return c
}

// 24 exact size-class pools for histogram backing slices [2..512] float64s.
// Typed *[N]float64 pointers avoid boxing/escaping slice headers on sync.Pool.Put.
var histSlicePools [24]sync.Pool

func histPoolIndex(c int) (poolIdx, poolCap int) {
	switch {
	case c <= 2:
		return 0, 2
	case c <= 4:
		return 1, 4
	case c <= 6:
		return 2, 6
	case c <= 8:
		return 3, 8
	case c <= 10:
		return 4, 10
	case c <= 12:
		return 5, 12
	case c <= 14:
		return 6, 14
	case c <= 16:
		return 7, 16
	case c <= 18:
		return 8, 18
	case c <= 20:
		return 9, 20
	case c <= 24:
		return 10, 24
	case c <= 28:
		return 11, 28
	case c <= 32:
		return 12, 32
	case c <= 36:
		return 13, 36
	case c <= 40:
		return 14, 40
	case c <= 48:
		return 15, 48
	case c <= 64:
		return 16, 64
	case c <= 72:
		return 17, 72
	case c <= 96:
		return 18, 96
	case c <= 128:
		return 19, 128
	case c <= 192:
		return 20, 192
	case c <= 256:
		return 21, 256
	case c <= 384:
		return 22, 384
	case c <= 512:
		return 23, 512
	default:
		return -1, c
	}
}

func allocHistSlice(length, allocCap int) []float64 {
	if allocCap >= 2 && allocCap <= 512 {
		idx, poolCap := histPoolIndex(allocCap)
		if idx >= 0 && poolCap <= allocCap+allocCap/2 {
			if v := histSlicePools[idx].Get(); v != nil {
				switch p := v.(type) {
				case *[2]float64:
					return p[:length]
				case *[4]float64:
					return p[:length]
				case *[6]float64:
					return p[:length]
				case *[8]float64:
					return p[:length]
				case *[10]float64:
					return p[:length]
				case *[12]float64:
					return p[:length]
				case *[14]float64:
					return p[:length]
				case *[16]float64:
					return p[:length]
				case *[18]float64:
					return p[:length]
				case *[20]float64:
					return p[:length]
				case *[24]float64:
					return p[:length]
				case *[28]float64:
					return p[:length]
				case *[32]float64:
					return p[:length]
				case *[36]float64:
					return p[:length]
				case *[40]float64:
					return p[:length]
				case *[48]float64:
					return p[:length]
				case *[64]float64:
					return p[:length]
				case *[72]float64:
					return p[:length]
				case *[96]float64:
					return p[:length]
				case *[128]float64:
					return p[:length]
				case *[192]float64:
					return p[:length]
				case *[256]float64:
					return p[:length]
				case *[384]float64:
					return p[:length]
				case *[512]float64:
					return p[:length]
				}
			}
			return make([]float64, length, poolCap)
		}
	}
	return make([]float64, length, allocCap)
}

func recycleHistSlice(s []float64) {
	c := cap(s)
	if c < 2 || c > 512 {
		return
	}
	s = s[:c]
	clear(s)
	switch c {
	case 2:
		histSlicePools[0].Put((*[2]float64)(s[:2]))
	case 4:
		histSlicePools[1].Put((*[4]float64)(s[:4]))
	case 6:
		histSlicePools[2].Put((*[6]float64)(s[:6]))
	case 8:
		histSlicePools[3].Put((*[8]float64)(s[:8]))
	case 10:
		histSlicePools[4].Put((*[10]float64)(s[:10]))
	case 12:
		histSlicePools[5].Put((*[12]float64)(s[:12]))
	case 14:
		histSlicePools[6].Put((*[14]float64)(s[:14]))
	case 16:
		histSlicePools[7].Put((*[16]float64)(s[:16]))
	case 18:
		histSlicePools[8].Put((*[18]float64)(s[:18]))
	case 20:
		histSlicePools[9].Put((*[20]float64)(s[:20]))
	case 24:
		histSlicePools[10].Put((*[24]float64)(s[:24]))
	case 28:
		histSlicePools[11].Put((*[28]float64)(s[:28]))
	case 32:
		histSlicePools[12].Put((*[32]float64)(s[:32]))
	case 36:
		histSlicePools[13].Put((*[36]float64)(s[:36]))
	case 40:
		histSlicePools[14].Put((*[40]float64)(s[:40]))
	case 48:
		histSlicePools[15].Put((*[48]float64)(s[:48]))
	case 64:
		histSlicePools[16].Put((*[64]float64)(s[:64]))
	case 72:
		histSlicePools[17].Put((*[72]float64)(s[:72]))
	case 96:
		histSlicePools[18].Put((*[96]float64)(s[:96]))
	case 128:
		histSlicePools[19].Put((*[128]float64)(s[:128]))
	case 192:
		histSlicePools[20].Put((*[192]float64)(s[:192]))
	case 256:
		histSlicePools[21].Put((*[256]float64)(s[:256]))
	case 384:
		histSlicePools[22].Put((*[384]float64)(s[:384]))
	case 512:
		histSlicePools[23].Put((*[512]float64)(s[:512]))
	default:
	}
}

func nextMode2Cap(need, curCap, maxCap int) int {
	if curCap == 0 {
		return roundUpFloat64Cap(need, maxCap)
	}
	grown := max(curCap*2, curCap+2, need)
	return roundUpFloat64Cap(grown, maxCap)
}

func (h *histogram) bucketWeightAt(bucket int) float64 {
	if len(h.bucketWeight) == 0 {
		if h.bucketOffset > 0 && int(h.bucketOffset-1) == bucket {
			return h.totalWeight
		}
		return 0.0
	}
	if h.bucketOffset >= 0 {
		idx := bucket - int(h.bucketOffset)
		if idx >= 0 && idx < len(h.bucketWeight) {
			return h.bucketWeight[idx]
		}
		return 0.0
	}
	// Mode 3: binary search sorted (bucket, weight) pairs.
	pairs := h.bucketWeight
	lo, hi := 0, len(pairs)/2
	for lo < hi {
		mid := int(uint(lo+hi) >> 1)
		b := int(pairs[2*mid])
		if b < bucket {
			lo = mid + 1
		} else if b > bucket {
			hi = mid
		} else {
			return pairs[2*mid+1]
		}
	}
	return 0.0
}

// materializeMode1ToMode2 converts a Mode 1 histogram into a 1-element Mode 2
// histogram preserving bucketWeight(b) == old totalWeight so callers can safely
// update totalWeight independently of bucketWeight(b).
func (h *histogram) materializeMode1ToMode2() {
	b := int(h.bucketOffset - 1)
	w := h.totalWeight
	if cap(h.bucketWeight) >= 1 {
		h.bucketWeight = h.bucketWeight[:1]
	} else {
		h.bucketWeight = make([]float64, 1)
	}
	h.bucketWeight[0] = w
	h.bucketOffset = int32(b)
}

// ensureMode2Range ensures h is in Mode 2 and covers [minB..maxB].
// Caller must ensure h is not in Mode 3 (bucketOffset != -1) and minB <= maxB.
func (h *histogram) ensureMode2Range(minB, maxB int) {
	if len(h.bucketWeight) == 0 {
		existingBucket := -1
		existingWeight := 0.0
		if h.bucketOffset > 0 {
			existingBucket = int(h.bucketOffset - 1)
			existingWeight = h.totalWeight
			if existingBucket < minB {
				minB = existingBucket
			}
			if existingBucket > maxB {
				maxB = existingBucket
			}
		}
		n := maxB - minB + 1
		if cap(h.bucketWeight) >= n {
			h.bucketWeight = h.bucketWeight[:n]
			clear(h.bucketWeight)
		} else {
			allocCap := nextMode2Cap(n, 0, h.options.NumBuckets())
			old := h.bucketWeight
			h.bucketWeight = allocHistSlice(n, allocCap)
			recycleHistSlice(old)
		}
		h.bucketOffset = int32(minB)
		if existingBucket >= 0 {
			h.bucketWeight[existingBucket-minB] = existingWeight
		}
		return
	}

	curStart := int(h.bucketOffset)
	curLen := len(h.bucketWeight)
	curEnd := curStart + curLen - 1
	if minB >= curStart && maxB <= curEnd {
		return
	}
	newStart := min(minB, curStart)
	newEnd := max(maxB, curEnd)
	newLen := newEnd - newStart + 1
	if newLen <= cap(h.bucketWeight) {
		shift := curStart - newStart
		h.bucketWeight = h.bucketWeight[:newLen]
		if shift > 0 {
			copy(h.bucketWeight[shift:shift+curLen], h.bucketWeight[:curLen])
			clear(h.bucketWeight[:shift])
		}
		if shift+curLen < newLen {
			clear(h.bucketWeight[shift+curLen:])
		}
		h.bucketOffset = int32(newStart)
		return
	}

	allocCap := nextMode2Cap(newLen, cap(h.bucketWeight), h.options.NumBuckets())
	old := h.bucketWeight
	next := allocHistSlice(newLen, allocCap)
	copy(next[curStart-newStart:], old)
	h.bucketWeight = next
	h.bucketOffset = int32(newStart)
	recycleHistSlice(old)
}

func (h *histogram) convertMode2ToMode3(extraBucket int, extraWeight float64) float64 {
	old := h.bucketWeight
	offset := int(h.bucketOffset)
	nonZero := 0
	for _, w := range old {
		if w != 0.0 {
			nonZero++
		}
	}
	pairCap := nonZero * 2
	if extraWeight != 0.0 {
		pairCap += 2
	}
	pairs := allocHistSlice(0, pairCap)
	inserted := extraWeight == 0.0
	for i, w := range old {
		if w == 0.0 {
			continue
		}
		b := offset + i
		if !inserted && extraBucket < b {
			pairs = append(pairs, float64(extraBucket), extraWeight)
			inserted = true
		}
		pairs = append(pairs, float64(b), w)
	}
	if !inserted {
		pairs = append(pairs, float64(extraBucket), extraWeight)
	}
	if len(pairs) == 0 {
		h.bucketWeight = nil
		h.bucketOffset = 0
		recycleHistSlice(old)
		recycleHistSlice(pairs)
		return 0.0
	}
	h.bucketWeight = pairs
	h.bucketOffset = -1
	recycleHistSlice(old)
	return extraWeight
}

func (h *histogram) promoteMode3ToMode2() {
	pairs := h.bucketWeight
	if len(pairs) == 0 {
		h.bucketWeight = nil
		h.bucketOffset = 0
		return
	}
	firstB := int(pairs[0])
	lastB := int(pairs[len(pairs)-2])
	span := lastB - firstB + 1
	if span <= cap(pairs) {
		var tmpBuf [64]float64
		var tmp []float64
		if len(pairs) <= len(tmpBuf) {
			tmp = tmpBuf[:len(pairs)]
		} else {
			tmp = make([]float64, len(pairs))
		}
		copy(tmp, pairs)
		dense := pairs[:span]
		clear(dense)
		for i := 0; i < len(tmp); i += 2 {
			dense[int(tmp[i])-firstB] = tmp[i+1]
		}
		h.bucketWeight = dense
		h.bucketOffset = int32(firstB)
		return
	}
	allocCap := roundUpFloat64Cap(span, h.options.NumBuckets())
	dense := allocHistSlice(span, allocCap)
	for i := 0; i < len(pairs); i += 2 {
		dense[int(pairs[i])-firstB] = pairs[i+1]
	}
	h.bucketWeight = dense
	h.bucketOffset = int32(firstB)
	recycleHistSlice(pairs)
}

func (h *histogram) addBucketWeightMode3(bucket int, weight float64) float64 {
	pairs := h.bucketWeight
	n := len(pairs) / 2
	lo, hi := 0, n
	for lo < hi {
		mid := int(uint(lo+hi) >> 1)
		b := int(pairs[2*mid])
		if b < bucket {
			lo = mid + 1
		} else if b > bucket {
			hi = mid
		} else {
			pairs[2*mid+1] += weight
			return pairs[2*mid+1]
		}
	}
	if weight == 0.0 {
		return 0.0
	}
	idx := 2 * lo
	newLen := len(pairs) + 2
	if newLen <= cap(pairs) {
		pairs = pairs[:newLen]
		copy(pairs[idx+2:], pairs[idx:newLen-2])
	} else {
		allocCap := nextMode2Cap(newLen, cap(pairs), 0)
		grown := allocHistSlice(newLen, allocCap)
		copy(grown[:idx], pairs[:idx])
		copy(grown[idx+2:], pairs[idx:])
		recycleHistSlice(pairs)
		pairs = grown
	}
	pairs[idx] = float64(bucket)
	pairs[idx+1] = weight
	h.bucketWeight = pairs

	numPairs := len(pairs) / 2
	if numPairs >= minMode3PairsForDense {
		span := int(pairs[len(pairs)-2]) - int(pairs[0]) + 1
		if span <= numPairs*2 {
			h.promoteMode3ToMode2()
		}
	}
	return weight
}

// addBucketWeightOnly adds weight to a single bucket without modifying
// totalWeight, minBucket, or maxBucket. The histogram is guaranteed not to
// stay in Mode 1 after this call (preserving the Mode 1 totalWeight invariant).
func (h *histogram) addBucketWeightOnly(bucket int, weight float64) float64 {
	if len(h.bucketWeight) == 0 {
		if h.bucketOffset == 0 {
			if weight == 0.0 {
				return 0.0
			}
			h.ensureMode2Range(bucket, bucket)
			h.bucketWeight[0] = weight
			return weight
		}
		existing := int(h.bucketOffset - 1)
		if bucket == existing {
			h.materializeMode1ToMode2()
			h.bucketWeight[0] += weight
			return h.bucketWeight[0]
		}
		span := existing - bucket + 1
		if bucket > existing {
			span = bucket - existing + 1
		}
		if span <= maxMode2SpanFromMode1 {
			h.ensureMode2Range(bucket, bucket)
			idx := bucket - int(h.bucketOffset)
			h.bucketWeight[idx] += weight
			return h.bucketWeight[idx]
		}
		existingWeight := h.totalWeight
		if weight == 0.0 {
			h.materializeMode1ToMode2()
			return 0.0
		}
		if cap(h.bucketWeight) >= 4 {
			h.bucketWeight = h.bucketWeight[:4]
		} else {
			recycleHistSlice(h.bucketWeight)
			h.bucketWeight = allocHistSlice(4, 4)
		}
		h.bucketOffset = -1
		if bucket < existing {
			h.bucketWeight[0] = float64(bucket)
			h.bucketWeight[1] = weight
			h.bucketWeight[2] = float64(existing)
			h.bucketWeight[3] = existingWeight
		} else {
			h.bucketWeight[0] = float64(existing)
			h.bucketWeight[1] = existingWeight
			h.bucketWeight[2] = float64(bucket)
			h.bucketWeight[3] = weight
		}
		return weight
	}

	if h.bucketOffset >= 0 {
		curStart := int(h.bucketOffset)
		idx := bucket - curStart
		if idx >= 0 && idx < len(h.bucketWeight) {
			h.bucketWeight[idx] += weight
			return h.bucketWeight[idx]
		}
		if weight == 0.0 {
			return 0.0
		}
		newStart := min(bucket, curStart)
		newEnd := max(bucket, curStart+len(h.bucketWeight)-1)
		newSpan := newEnd - newStart + 1
		if newSpan > maxMode2SpanBeforeSparse && len(h.bucketWeight) <= maxMode2SpanBeforeSparse*2 {
			nonZero := 0
			for _, w := range h.bucketWeight {
				if w != 0.0 {
					nonZero++
				}
			}
			if (nonZero+1)*4 < newSpan {
				return h.convertMode2ToMode3(bucket, weight)
			}
		}
		h.ensureMode2Range(newStart, newEnd)
		idx = bucket - int(h.bucketOffset)
		h.bucketWeight[idx] += weight
		return h.bucketWeight[idx]
	}

	return h.addBucketWeightMode3(bucket, weight)
}

func (h *histogram) AddSample(value float64, weight float64, time time.Time) {
	if weight < 0.0 {
		panic("sample weight must be non-negative")
	}
	epsilon := h.options.Epsilon()
	if weight == 0.0 && epsilon > 0.0 {
		return
	}
	bucket := h.options.FindBucket(value)

	var newWeight float64
	if len(h.bucketWeight) == 0 {
		if h.bucketOffset == 0 {
			// Mode 0: enter Mode 1 only if totalWeight == 0.0 and weight > 0.0
			// so the Mode 1 invariant (bucketWeight(b) == totalWeight > 0) holds.
			if h.totalWeight == 0.0 && weight > 0.0 {
				h.bucketOffset = int32(bucket + 1)
				h.totalWeight = weight
				newWeight = weight
			} else {
				newWeight = h.addBucketWeightOnly(bucket, weight)
				h.totalWeight += weight
			}
		} else {
			// Mode 1: stay in Mode 1 only when adding to the same bucket.
			existing := int(h.bucketOffset - 1)
			if bucket == existing {
				h.totalWeight += weight
				newWeight = h.totalWeight
			} else {
				newWeight = h.addBucketWeightOnly(bucket, weight)
				h.totalWeight += weight
			}
		}
	} else if h.bucketOffset >= 0 {
		idx := bucket - int(h.bucketOffset)
		if idx >= 0 && idx < len(h.bucketWeight) {
			h.bucketWeight[idx] += weight
			newWeight = h.bucketWeight[idx]
			h.totalWeight += weight
		} else {
			newWeight = h.addBucketWeightOnly(bucket, weight)
			h.totalWeight += weight
		}
	} else {
		newWeight = h.addBucketWeightMode3(bucket, weight)
		h.totalWeight += weight
	}

	if newWeight >= epsilon {
		if bucket < int(h.minBucket) {
			h.minBucket = int32(bucket)
		}
		if bucket > int(h.maxBucket) {
			h.maxBucket = int32(bucket)
		}
	}
}

func safeSubtract(value, sub, epsilon float64) float64 {
	value -= sub
	if value < epsilon {
		return 0.0
	}
	return value
}

func (h *histogram) SubtractSample(value float64, weight float64, time time.Time) {
	if weight < 0.0 {
		panic("sample weight must be non-negative")
	}
	bucket := h.options.FindBucket(value)
	epsilon := h.options.Epsilon()

	if len(h.bucketWeight) == 0 {
		if h.bucketOffset == 0 {
			h.totalWeight = safeSubtract(h.totalWeight, weight, epsilon)
			h.updateMinAndMaxBucket()
			return
		}
		existing := int(h.bucketOffset - 1)
		oldW := h.totalWeight
		if bucket == existing {
			newW := safeSubtract(oldW, weight, epsilon)
			if newW == 0.0 {
				h.bucketOffset = 0
				h.totalWeight = 0.0
				h.minBucket = int32(h.options.NumBuckets() - 1)
				h.maxBucket = 0
				return
			}
			h.totalWeight = newW
			h.updateMinAndMaxBucket()
			return
		}
		// Subtracting a different bucket leaves bucketWeight(existing) unchanged
		// while decreasing totalWeight; materialize Mode 2 if they diverge.
		newTotal := safeSubtract(oldW, weight, epsilon)
		if newTotal != oldW {
			h.materializeMode1ToMode2()
			h.totalWeight = newTotal
		}
		h.updateMinAndMaxBucket()
		return
	}

	h.totalWeight = safeSubtract(h.totalWeight, weight, epsilon)
	if h.bucketOffset >= 0 {
		idx := bucket - int(h.bucketOffset)
		if idx >= 0 && idx < len(h.bucketWeight) {
			h.bucketWeight[idx] = safeSubtract(h.bucketWeight[idx], weight, epsilon)
		}
		h.updateMinAndMaxBucket()
		return
	}

	// Mode 3: binary search and update/delete pair.
	pairs := h.bucketWeight
	lo, hi := 0, len(pairs)/2
	for lo < hi {
		mid := int(uint(lo+hi) >> 1)
		b := int(pairs[2*mid])
		if b < bucket {
			lo = mid + 1
		} else if b > bucket {
			hi = mid
		} else {
			newW := safeSubtract(pairs[2*mid+1], weight, epsilon)
			if newW == 0.0 {
				copy(pairs[2*mid:], pairs[2*mid+2:])
				pairs = pairs[:len(pairs)-2]
				if len(pairs) == 0 {
					h.bucketWeight = nil
					h.bucketOffset = 0
				} else {
					h.bucketWeight = pairs
				}
			} else {
				pairs[2*mid+1] = newW
			}
			break
		}
	}
	h.updateMinAndMaxBucket()
}

// scaledMinMaxBuckets computes the exact (minBucket, maxBucket) that o would
// have after o.scale(factor), without mutating o.
func (o *histogram) scaledMinMaxBuckets(factor float64) (minB, maxB int) {
	eps := o.options.Epsilon()
	lastBucket := o.options.NumBuckets() - 1
	oMin := int(o.minBucket)
	oMax := int(o.maxBucket)
	if oMin > oMax {
		return lastBucket, 0
	}
	if len(o.bucketWeight) == 0 {
		if o.bucketOffset > 0 {
			b := int(o.bucketOffset - 1)
			if b >= oMin && b <= oMax && o.totalWeight*factor >= eps {
				return b, b
			}
		} else if eps <= 0.0 {
			return oMin, oMax
		}
		return lastBucket, 0
	}
	if o.bucketOffset >= 0 {
		offset := int(o.bucketOffset)
		weights := o.bucketWeight
		lo := max(oMin, offset)
		hi := oMax
		if end := offset + len(weights) - 1; hi > end {
			hi = end
		}
		if eps <= 0.0 {
			return oMin, oMax
		}
		effMin := lastBucket
		found := false
		for b := lo; b <= hi; b++ {
			if weights[b-offset]*factor >= eps {
				effMin = b
				found = true
				break
			}
		}
		if !found {
			return lastBucket, 0
		}
		effMax := effMin
		for b := hi; b > effMin; b-- {
			if weights[b-offset]*factor >= eps {
				effMax = b
				break
			}
		}
		return effMin, effMax
	}
	// Mode 3.
	if eps <= 0.0 {
		return oMin, oMax
	}
	pairs := o.bucketWeight
	effMin := lastBucket
	effMax := 0
	found := false
	for i := 0; i < len(pairs); i += 2 {
		b := int(pairs[i])
		if b < oMin {
			continue
		}
		if b > oMax {
			break
		}
		if pairs[i+1]*factor >= eps {
			if !found {
				effMin = b
				found = true
			}
			effMax = b
		}
	}
	if !found {
		return lastBucket, 0
	}
	return effMin, effMax
}

func (h *histogram) Merge(other Histogram) {
	o := other.(*histogram)
	h.mergeScaled(o, 1.0, false)
}

// mergeScaled merges o (optionally virtually scaled by factor without mutating
// o) into h. Semantics match upstream scale(factor) followed by Merge(o).
func (h *histogram) mergeScaled(o *histogram, factor float64, scaled bool) {
	if h.options != o.options {
		panic("can't merge histograms with different options")
	}
	if h == o {
		if scaled {
			var tmp histogram
			h.cloneInto(&tmp)
			h.mergeScaled(&tmp, factor, true)
			return
		}
		if h.minBucket > h.maxBucket {
			if h.totalWeight != 0.0 {
				if len(h.bucketWeight) == 0 && h.bucketOffset > 0 {
					// Preserve Mode 1 bucket weight before totalWeight diverges
					// (e.g. a single sub-epsilon sample 0 < w < epsilon).
					h.materializeMode1ToMode2()
				}
				h.totalWeight *= 2
			}
			return
		}
		if len(h.bucketWeight) == 0 {
			if h.bucketOffset > 0 {
				b := int(h.bucketOffset - 1)
				if b >= int(h.minBucket) && b <= int(h.maxBucket) {
					h.totalWeight *= 2
					return
				}
				if h.totalWeight != 0.0 {
					h.materializeMode1ToMode2()
					h.totalWeight *= 2
				}
				return
			}
			h.totalWeight *= 2
			return
		}
		if h.bucketOffset >= 0 {
			offset := int(h.bucketOffset)
			lo := max(int(h.minBucket), offset)
			hi := int(h.maxBucket)
			if end := offset + len(h.bucketWeight) - 1; hi > end {
				hi = end
			}
			for b := lo; b <= hi; b++ {
				h.bucketWeight[b-offset] *= 2
			}
		} else {
			for i := 0; i < len(h.bucketWeight); i += 2 {
				b := int(h.bucketWeight[i])
				if b >= int(h.minBucket) && b <= int(h.maxBucket) {
					h.bucketWeight[i+1] *= 2
				}
			}
		}
		h.totalWeight *= 2
		return
	}

	scaledTotal := o.totalWeight
	var effMin, effMax int
	if scaled {
		scaledTotal *= factor
		effMin, effMax = o.scaledMinMaxBuckets(factor)
	} else {
		effMin = int(o.minBucket)
		effMax = int(o.maxBucket)
	}

	// Subcase A: no bucket weights from o are merged.
	if effMin > effMax {
		if scaledTotal == 0.0 {
			return
		}
		if len(h.bucketWeight) == 0 && h.bucketOffset > 0 {
			// Preserve Mode 1 bucket weight before totalWeight diverges.
			h.materializeMode1ToMode2()
		}
		h.totalWeight += scaledTotal
		return
	}

	// Subcase B: single bucket [effMin..effMax].
	if effMin == effMax {
		b := effMin
		w := o.bucketWeightAt(b)
		if scaled {
			w *= factor
		}
		// Enter or stay in Mode 1 ONLY when the ironclad invariant holds:
		// bucketWeight(b) == totalWeight > 0.0.
		if len(h.bucketWeight) == 0 && w > 0.0 && w == scaledTotal {
			if h.bucketOffset == 0 && h.totalWeight == 0.0 {
				h.bucketOffset = int32(b + 1)
				h.totalWeight = scaledTotal
				if b < int(h.minBucket) {
					h.minBucket = int32(b)
				}
				if b > int(h.maxBucket) {
					h.maxBucket = int32(b)
				}
				return
			}
			if h.bucketOffset > 0 && int(h.bucketOffset-1) == b {
				h.totalWeight += scaledTotal
				if b < int(h.minBucket) {
					h.minBucket = int32(b)
				}
				if b > int(h.maxBucket) {
					h.maxBucket = int32(b)
				}
				return
			}
		}
		if len(h.bucketWeight) == 0 && h.bucketOffset > 0 && w == 0.0 && scaledTotal != 0.0 {
			h.materializeMode1ToMode2()
		} else if w > 0.0 {
			h.addBucketWeightOnly(b, w)
		}
		h.totalWeight += scaledTotal
		if b < int(h.minBucket) {
			h.minBucket = int32(b)
		}
		if b > int(h.maxBucket) {
			h.maxBucket = int32(b)
		}
		return
	}

	// Subcase C: multiple buckets [effMin..effMax] (effMin < effMax).
	// Materialize Mode 0 or Mode 1 destination into Mode 2 or Mode 3.
	if len(h.bucketWeight) == 0 {
		if h.bucketOffset > 0 {
			existing := int(h.bucketOffset - 1)
			lo := min(effMin, existing)
			hi := max(effMax, existing)
			if o.bucketOffset == -1 && hi-lo+1 > maxMode2SpanBeforeSparse {
				existingWeight := h.totalWeight
				if cap(h.bucketWeight) >= 2 {
					h.bucketWeight = h.bucketWeight[:2]
				} else {
					recycleHistSlice(h.bucketWeight)
					h.bucketWeight = allocHistSlice(2, 2)
				}
				h.bucketWeight[0] = float64(existing)
				h.bucketWeight[1] = existingWeight
				h.bucketOffset = -1
			} else {
				h.ensureMode2Range(lo, hi)
			}
		} else {
			if o.bucketOffset == -1 && effMax-effMin+1 > maxMode2SpanBeforeSparse {
				// Copy o's pairs in [effMin..effMax] directly into Mode 3.
				pairs := o.bucketWeight
				count := 0
				for i := 0; i < len(pairs); i += 2 {
					b := int(pairs[i])
					if b >= effMin && b <= effMax && pairs[i+1] != 0.0 {
						count++
					}
				}
				if count > 0 {
					need := count * 2
					if cap(h.bucketWeight) >= need {
						h.bucketWeight = h.bucketWeight[:0]
					} else {
						recycleHistSlice(h.bucketWeight)
						h.bucketWeight = allocHistSlice(0, need)
					}
					for i := 0; i < len(pairs); i += 2 {
						b := int(pairs[i])
						if b < effMin {
							continue
						}
						if b > effMax {
							break
						}
						w := pairs[i+1]
						if w == 0.0 {
							continue
						}
						if scaled {
							w *= factor
						}
						h.bucketWeight = append(h.bucketWeight, float64(b), w)
					}
					h.bucketOffset = -1
				}
				h.totalWeight += scaledTotal
				if effMin < int(h.minBucket) {
					h.minBucket = int32(effMin)
				}
				if effMax > int(h.maxBucket) {
					h.maxBucket = int32(effMax)
				}
				return
			}
			h.ensureMode2Range(effMin, effMax)
		}
	}

	// Fast path: Mode 2 dst <- Mode 2 src tight slice loop.
	if h.bucketOffset >= 0 && len(o.bucketWeight) > 0 && o.bucketOffset >= 0 {
		srcOffset := int(o.bucketOffset)
		lo := max(effMin, srcOffset)
		hi := effMax
		if srcEnd := srcOffset + len(o.bucketWeight) - 1; hi > srcEnd {
			hi = srcEnd
		}
		if lo <= hi {
			h.ensureMode2Range(lo, hi)
			dst := h.bucketWeight[lo-int(h.bucketOffset) : hi-int(h.bucketOffset)+1]
			src := o.bucketWeight[lo-srcOffset : hi-srcOffset+1]
			if scaled {
				for i, w := range src {
					dst[i] += w * factor
				}
			} else {
				for i, w := range src {
					dst[i] += w
				}
			}
		}
	} else if len(o.bucketWeight) > 0 && o.bucketOffset >= 0 {
		// Mode 3 dst <- Mode 2 src.
		srcOffset := int(o.bucketOffset)
		lo := max(effMin, srcOffset)
		hi := effMax
		if srcEnd := srcOffset + len(o.bucketWeight) - 1; hi > srcEnd {
			hi = srcEnd
		}
		for b := lo; b <= hi; b++ {
			w := o.bucketWeight[b-srcOffset]
			if w == 0.0 {
				continue
			}
			if scaled {
				w *= factor
			}
			h.addBucketWeightOnly(b, w)
		}
	} else if len(o.bucketWeight) > 0 && o.bucketOffset == -1 {
		// Any dst <- Mode 3 src.
		pairs := o.bucketWeight
		for i := 0; i < len(pairs); i += 2 {
			b := int(pairs[i])
			if b < effMin {
				continue
			}
			if b > effMax {
				break
			}
			w := pairs[i+1]
			if w == 0.0 {
				continue
			}
			if scaled {
				w *= factor
			}
			h.addBucketWeightOnly(b, w)
		}
	} else if o.bucketOffset > 0 {
		// Mode 1 src with effMin < effMax (only reachable if epsilon == 0).
		b := int(o.bucketOffset - 1)
		if b >= effMin && b <= effMax {
			w := o.totalWeight
			if scaled {
				w *= factor
			}
			if w != 0.0 {
				h.addBucketWeightOnly(b, w)
			}
		}
	}

	h.totalWeight += scaledTotal
	if effMin < int(h.minBucket) {
		h.minBucket = int32(effMin)
	}
	if effMax > int(h.maxBucket) {
		h.maxBucket = int32(effMax)
	}
}

func (h *histogram) Percentile(percentile float64) float64 {
	if h.IsEmpty() {
		return 0.0
	}
	maxB := int(h.maxBucket)
	bucket := int(h.minBucket)
	if bucket < maxB {
		partialSum := 0.0
		threshold := percentile * h.totalWeight
		if len(h.bucketWeight) == 0 {
			for ; bucket < maxB; bucket++ {
				partialSum += h.bucketWeightAt(bucket)
				if partialSum >= threshold {
					break
				}
			}
		} else if h.bucketOffset >= 0 {
			offset := int(h.bucketOffset)
			weights := h.bucketWeight
			if bucket >= offset && maxB <= offset+len(weights) {
				for ; bucket < maxB; bucket++ {
					partialSum += weights[bucket-offset]
					if partialSum >= threshold {
						break
					}
				}
			} else {
				for ; bucket < maxB; bucket++ {
					if idx := bucket - offset; idx >= 0 && idx < len(weights) {
						partialSum += weights[idx]
					}
					if partialSum >= threshold {
						break
					}
				}
			}
		} else {
			pairs := h.bucketWeight
			numPairs := len(pairs) / 2
			lo, hi := 0, numPairs
			for lo < hi {
				mid := int(uint(lo+hi) >> 1)
				if int(pairs[2*mid]) < bucket {
					lo = mid + 1
				} else {
					hi = mid
				}
			}
			for i := lo; i < numPairs; i++ {
				pb := int(pairs[2*i])
				if pb >= maxB {
					if partialSum >= threshold {
						break
					}
					bucket = maxB
					break
				}
				if pb > bucket && partialSum >= threshold {
					break
				}
				bucket = pb
				partialSum += pairs[2*i+1]
				if partialSum >= threshold {
					break
				}
			}
			if bucket < maxB && partialSum < threshold {
				bucket = maxB
			}
		}
	}
	if bucket < h.options.NumBuckets()-1 {
		// Return the end of the bucket.
		return h.options.GetBucketStart(bucket + 1)
	}
	// Return the start of the last bucket (note that the last bucket
	// doesn't have an upper bound).
	return h.options.GetBucketStart(bucket)
}

func (h *histogram) IsEmpty() bool {
	return h.bucketWeightAt(int(h.minBucket)) < h.options.Epsilon()
}

func (h *histogram) String() string {
	lines := []string{
		fmt.Sprintf("minBucket: %d, maxBucket: %d, totalWeight: %.3f",
			h.minBucket, h.maxBucket, h.totalWeight),
		"%-tile\tvalue",
	}
	for i := 0; i <= 100; i += 5 {
		lines = append(lines, fmt.Sprintf("%d\t%.3f", i, h.Percentile(0.01*float64(i))))
	}
	return strings.Join(lines, "\n")
}

func (h *histogram) Equals(other Histogram) bool {
	h2, typesMatch := other.(*histogram)
	if !typesMatch || h.options != h2.options || h.minBucket != h2.minBucket || h.maxBucket != h2.maxBucket {
		return false
	}
	maxB := int(h.maxBucket)
	for bucket := int(h.minBucket); bucket <= maxB; bucket++ {
		diff := h.bucketWeightAt(bucket) - h2.bucketWeightAt(bucket)
		if diff > 1e-15 || diff < -1e-15 {
			return false
		}
	}
	return true
}

// Adjusts the value of minBucket and maxBucket after any operation that
// decreases weights.
func (h *histogram) updateMinAndMaxBucket() {
	epsilon := h.options.Epsilon()
	lastBucket := h.options.NumBuckets() - 1
	if epsilon <= 0.0 {
		return
	}
	if len(h.bucketWeight) == 0 {
		if h.bucketOffset > 0 {
			b := int(h.bucketOffset - 1)
			if h.totalWeight >= epsilon {
				if b >= int(h.minBucket) {
					h.minBucket = int32(b)
				} else {
					h.minBucket = int32(lastBucket)
				}
				if b <= int(h.maxBucket) {
					h.maxBucket = int32(b)
				} else {
					h.maxBucket = 0
				}
				return
			}
		}
		h.minBucket = int32(lastBucket)
		h.maxBucket = 0
		return
	}
	if h.bucketOffset >= 0 {
		offset := int(h.bucketOffset)
		weights := h.bucketWeight
		end := offset + len(weights) - 1
		lo := max(int(h.minBucket), offset)
		hiLimit := min(end, lastBucket)
		newMin := lastBucket
		for b := lo; b <= hiLimit; b++ {
			if weights[b-offset] >= epsilon {
				newMin = b
				break
			}
		}
		h.minBucket = int32(newMin)

		hi := min(int(h.maxBucket), end)
		loLimit := max(offset, 0)
		newMax := 0
		for b := hi; b >= loLimit; b-- {
			if weights[b-offset] >= epsilon {
				newMax = b
				break
			}
		}
		h.maxBucket = int32(newMax)
		return
	}
	// Mode 3.
	pairs := h.bucketWeight
	newMin := lastBucket
	foundMin := false
	newMax := 0
	oldMax := int(h.maxBucket)
	for i := 0; i < len(pairs); i += 2 {
		b := int(pairs[i])
		if pairs[i+1] >= epsilon {
			if !foundMin && b >= int(h.minBucket) {
				newMin = b
				foundMin = true
			}
			if b <= oldMax {
				newMax = b
			}
		}
	}
	h.minBucket = int32(newMin)
	h.maxBucket = int32(newMax)
}

func (h *histogram) SaveToChekpoint() (*vpa_types.HistogramCheckpoint, error) {
	maxB := int(h.maxBucket)
	if int(h.minBucket) > maxB {
		return &vpa_types.HistogramCheckpoint{
			BucketWeights: make(map[int]uint32),
			TotalWeight:   h.totalWeight,
		}, nil
	}
	if len(h.bucketWeight) == 0 {
		if h.bucketOffset > 0 {
			b := int(h.bucketOffset - 1)
			if b >= int(h.minBucket) && b <= maxB && h.totalWeight > 0.0 {
				bw := make(map[int]uint32, 1)
				bw[b] = MaxCheckpointWeight
				return &vpa_types.HistogramCheckpoint{
					BucketWeights: bw,
					TotalWeight:   h.totalWeight,
				}, nil
			}
		}
		return &vpa_types.HistogramCheckpoint{
			BucketWeights: make(map[int]uint32),
			TotalWeight:   h.totalWeight,
		}, nil
	}
	if h.bucketOffset >= 0 {
		offset := int(h.bucketOffset)
		weights := h.bucketWeight
		lo := max(int(h.minBucket), offset)
		hi := maxB
		if end := offset + len(weights) - 1; hi > end {
			hi = end
		}
		maxWeight := 0.0
		nonZero := 0
		for b := lo; b <= hi; b++ {
			w := weights[b-offset]
			if w > 0.0 {
				nonZero++
				if w > maxWeight {
					maxWeight = w
				}
			}
		}
		if maxWeight == 0.0 {
			return &vpa_types.HistogramCheckpoint{
				BucketWeights: make(map[int]uint32),
				TotalWeight:   h.totalWeight,
			}, nil
		}
		bw := make(map[int]uint32, nonZero)
		ratio := float64(MaxCheckpointWeight) / maxWeight
		for b := lo; b <= hi; b++ {
			w := weights[b-offset]
			if w <= 0.0 {
				continue
			}
			newWeight := uint32(round(w * ratio))
			if newWeight > 0 {
				bw[b] = newWeight
			}
		}
		return &vpa_types.HistogramCheckpoint{
			BucketWeights: bw,
			TotalWeight:   h.totalWeight,
		}, nil
	}
	// Mode 3.
	pairs := h.bucketWeight
	maxWeight := 0.0
	nonZero := 0
	for i := 0; i < len(pairs); i += 2 {
		b := int(pairs[i])
		if b < int(h.minBucket) {
			continue
		}
		if b > maxB {
			break
		}
		w := pairs[i+1]
		if w > 0.0 {
			nonZero++
			if w > maxWeight {
				maxWeight = w
			}
		}
	}
	if maxWeight == 0.0 {
		return &vpa_types.HistogramCheckpoint{
			BucketWeights: make(map[int]uint32),
			TotalWeight:   h.totalWeight,
		}, nil
	}
	bw := make(map[int]uint32, nonZero)
	ratio := float64(MaxCheckpointWeight) / maxWeight
	for i := 0; i < len(pairs); i += 2 {
		b := int(pairs[i])
		if b < int(h.minBucket) {
			continue
		}
		if b > maxB {
			break
		}
		w := pairs[i+1]
		if w <= 0.0 {
			continue
		}
		newWeight := uint32(round(w * ratio))
		if newWeight > 0 {
			bw[b] = newWeight
		}
	}
	return &vpa_types.HistogramCheckpoint{
		BucketWeights: bw,
		TotalWeight:   h.totalWeight,
	}, nil
}

func (h *histogram) LoadFromCheckpoint(checkpoint *vpa_types.HistogramCheckpoint) error {
	if checkpoint == nil {
		return errors.New("cannot load from empty checkpoint")
	}
	if checkpoint.TotalWeight < 0.0 {
		return fmt.Errorf("cannot load checkpoint with negative weight %v", checkpoint.TotalWeight)
	}
	numBuckets := h.options.NumBuckets()
	sum := int64(0)
	nonZeroCount := 0
	onlyBucket := 0
	var onlyWeight uint32
	cpMin := numBuckets
	cpMax := -1
	allMin := numBuckets
	allMax := -1
	for bucket, weight := range checkpoint.BucketWeights {
		sum += int64(weight)
		if bucket >= numBuckets {
			return fmt.Errorf("checkpoint has bucket %v that is exceeding histogram buckets %v", bucket, numBuckets)
		}
		if bucket < 0 {
			return fmt.Errorf("checkpoint has a negative bucket %v", bucket)
		}
		if bucket < allMin {
			allMin = bucket
		}
		if bucket > allMax {
			allMax = bucket
		}
		if weight > 0 {
			nonZeroCount++
			onlyBucket = bucket
			onlyWeight = weight
			if bucket < cpMin {
				cpMin = bucket
			}
			if bucket > cpMax {
				cpMax = bucket
			}
		}
	}
	if sum == 0 {
		return nil
	}
	ratio := checkpoint.TotalWeight / float64(sum)

	if nonZeroCount == 1 {
		w := float64(onlyWeight) * ratio
		if len(h.bucketWeight) == 0 && w > 0.0 && w == checkpoint.TotalWeight {
			if h.bucketOffset == 0 && h.totalWeight == 0.0 {
				h.bucketOffset = int32(onlyBucket + 1)
				h.totalWeight = checkpoint.TotalWeight
				if allMin < int(h.minBucket) {
					h.minBucket = int32(allMin)
				}
				if allMax > int(h.maxBucket) {
					h.maxBucket = int32(allMax)
				}
				h.updateMinAndMaxBucket()
				return nil
			}
			if h.bucketOffset > 0 && int(h.bucketOffset-1) == onlyBucket {
				h.totalWeight += checkpoint.TotalWeight
				if allMin < int(h.minBucket) {
					h.minBucket = int32(allMin)
				}
				if allMax > int(h.maxBucket) {
					h.maxBucket = int32(allMax)
				}
				h.updateMinAndMaxBucket()
				return nil
			}
		}
		if w > 0.0 {
			h.addBucketWeightOnly(onlyBucket, w)
		} else if len(h.bucketWeight) == 0 && h.bucketOffset > 0 && checkpoint.TotalWeight != 0.0 {
			h.materializeMode1ToMode2()
		}
		h.totalWeight += checkpoint.TotalWeight
		if allMin < int(h.minBucket) {
			h.minBucket = int32(allMin)
		}
		if allMax > int(h.maxBucket) {
			h.maxBucket = int32(allMax)
		}
		h.updateMinAndMaxBucket()
		return nil
	}

	if len(h.bucketWeight) == 0 && h.bucketOffset == 0 && checkpoint.TotalWeight > 0.0 {
		span := cpMax - cpMin + 1
		if nonZeroCount*2 < span {
			pairs := allocHistSlice(0, nonZeroCount*2)
			for bucket, weight := range checkpoint.BucketWeights {
				if weight > 0 {
					w := float64(weight) * ratio
					if w > 0.0 {
						pairs = append(pairs, float64(bucket), w)
					}
				}
			}
			if len(pairs) > 2 {
				sortMode3Pairs(pairs)
			}
			if len(pairs) > 0 {
				h.bucketWeight = pairs
				h.bucketOffset = -1
			} else {
				recycleHistSlice(pairs)
			}
			if allMin < int(h.minBucket) {
				h.minBucket = int32(allMin)
			}
			if allMax > int(h.maxBucket) {
				h.maxBucket = int32(allMax)
			}
			h.totalWeight += checkpoint.TotalWeight
			h.updateMinAndMaxBucket()
			return nil
		}
		if cap(h.bucketWeight) >= span {
			h.bucketWeight = h.bucketWeight[:span]
			clear(h.bucketWeight)
		} else {
			allocCap := roundUpFloat64Cap(span, h.options.NumBuckets())
			recycleHistSlice(h.bucketWeight)
			h.bucketWeight = allocHistSlice(span, allocCap)
		}
		h.bucketOffset = int32(cpMin)
	}

	if len(h.bucketWeight) > 0 && h.bucketOffset >= 0 && cpMin >= int(h.bucketOffset) && cpMax < int(h.bucketOffset)+len(h.bucketWeight) {
		offset := int(h.bucketOffset)
		for bucket, weight := range checkpoint.BucketWeights {
			if weight > 0 {
				h.bucketWeight[bucket-offset] += float64(weight) * ratio
			}
		}
	} else {
		for bucket, weight := range checkpoint.BucketWeights {
			if weight > 0 {
				h.addBucketWeightOnly(bucket, float64(weight)*ratio)
			}
		}
	}
	if allMin < int(h.minBucket) {
		h.minBucket = int32(allMin)
	}
	if allMax > int(h.maxBucket) {
		h.maxBucket = int32(allMax)
	}
	h.totalWeight += checkpoint.TotalWeight

	// In some cases where the weight of the max bucket is close (equal or less) to `MaxCheckpointWeight` times epsilon
	// and there are buckets with weights slightly higher or equal to epsilon, saving the histogram to a checkpoint and
	// then loading it will cause the weights that are close to epsilon to become smaller than epsilon due to rounding errors
	// and differences between the load and save algorithm. If one of those weights is the min weight, this will cause the
	// histogram to incorrectly become "empty" and the `Percentile(...)` function to always return 0.
	// To cover for such cases, the min and max buckets are updated here, so that those less than epsilon are dropped.
	// For more information check https://github.com/kubernetes/autoscaler/issues/7726
	h.updateMinAndMaxBucket()

	return nil
}

// sortMode3Pairs sorts (bucketIdx, weight) float64 pairs in-place by ascending bucketIdx.
func sortMode3Pairs(pairs []float64) {
	n := len(pairs) / 2
	if n <= 1 {
		return
	}
	if n <= 24 {
		for i := 1; i < n; i++ {
			kb, kw := pairs[2*i], pairs[2*i+1]
			j := i - 1
			for j >= 0 && pairs[2*j] > kb {
				pairs[2*(j+1)] = pairs[2*j]
				pairs[2*(j+1)+1] = pairs[2*j+1]
				j--
			}
			pairs[2*(j+1)] = kb
			pairs[2*(j+1)+1] = kw
		}
		return
	}
	siftDown := func(root, end int) {
		for {
			child := 2*root + 1
			if child >= end {
				break
			}
			if child+1 < end && pairs[2*(child+1)] > pairs[2*child] {
				child++
			}
			if pairs[2*root] >= pairs[2*child] {
				break
			}
			pairs[2*root], pairs[2*child] = pairs[2*child], pairs[2*root]
			pairs[2*root+1], pairs[2*child+1] = pairs[2*child+1], pairs[2*root+1]
			root = child
		}
	}
	for start := (n - 2) / 2; start >= 0; start-- {
		siftDown(start, n)
	}
	for end := n - 1; end > 0; end-- {
		pairs[0], pairs[2*end] = pairs[2*end], pairs[0]
		pairs[1], pairs[2*end+1] = pairs[2*end+1], pairs[1]
		siftDown(0, end)
	}
}

// Multiplies all weights by a given factor. The factor must be non-negative.
// (note: this operation does not affect the percentiles of the distribution)
func (h *histogram) scale(factor float64) {
	if factor < 0.0 {
		panic("scale factor must be non-negative")
	}
	if len(h.bucketWeight) == 0 {
		if h.bucketOffset == 0 {
			h.totalWeight *= factor
			h.updateMinAndMaxBucket()
			return
		}
		b := int(h.bucketOffset - 1)
		if b >= int(h.minBucket) && b <= int(h.maxBucket) {
			newW := h.totalWeight * factor
			if newW == 0.0 {
				h.bucketOffset = 0
				h.totalWeight = 0.0
				h.minBucket = int32(h.options.NumBuckets() - 1)
				h.maxBucket = 0
				return
			}
			h.totalWeight = newW
			h.updateMinAndMaxBucket()
			return
		}
		// Sub-epsilon bucket outside [minBucket..maxBucket]: upstream does not
		// scale bucketWeight[b], only totalWeight. Materialize Mode 2 if they diverge.
		if factor != 1.0 {
			h.materializeMode1ToMode2()
			h.totalWeight *= factor
		}
		h.updateMinAndMaxBucket()
		return
	}

	if h.bucketOffset >= 0 {
		offset := int(h.bucketOffset)
		lo := max(int(h.minBucket), offset)
		hi := int(h.maxBucket)
		if end := offset + len(h.bucketWeight) - 1; hi > end {
			hi = end
		}
		for b := lo; b <= hi; b++ {
			h.bucketWeight[b-offset] *= factor
		}
	} else {
		maxB := int(h.maxBucket)
		for i := 0; i < len(h.bucketWeight); i += 2 {
			b := int(h.bucketWeight[i])
			if b >= int(h.minBucket) && b <= maxB {
				h.bucketWeight[i+1] *= factor
			}
		}
	}
	h.totalWeight *= factor
	// Some buckets might become empty (weight < epsilon), so adjust min and max buckets.
	h.updateMinAndMaxBucket()
}

// resetReuse resets h to Mode 0 while retaining any backing bucketWeight slice
// capacity for zero-allocation reuse in scratch buffers.
func (h *histogram) resetReuse(options HistogramOptions) {
	h.options = options
	if h.bucketWeight != nil {
		h.bucketWeight = h.bucketWeight[:0]
	}
	h.totalWeight = 0.0
	h.minBucket = int32(options.NumBuckets() - 1)
	h.maxBucket = 0
	h.bucketOffset = 0
	h.aux = 0
}

// cloneInto copies h into dst, reusing dst's backing bucketWeight slice capacity
// whenever sufficient.
func (h *histogram) cloneInto(dst *histogram) {
	dst.options = h.options
	dst.totalWeight = h.totalWeight
	dst.minBucket = h.minBucket
	dst.maxBucket = h.maxBucket
	dst.bucketOffset = h.bucketOffset
	n := len(h.bucketWeight)
	if n == 0 {
		if dst.bucketWeight != nil {
			dst.bucketWeight = dst.bucketWeight[:0]
		}
		return
	}
	if cap(dst.bucketWeight) >= n {
		dst.bucketWeight = dst.bucketWeight[:n]
	} else {
		maxCap := 0
		if h.bucketOffset >= 0 {
			maxCap = h.options.NumBuckets()
		}
		recycleHistSlice(dst.bucketWeight)
		dst.bucketWeight = allocHistSlice(n, roundUpFloat64Cap(n, maxCap))
	}
	copy(dst.bucketWeight, h.bucketWeight)
}

// CheckpointJSONAppender appends the JSON encoding of a HistogramCheckpoint
// directly to dst without allocating intermediate checkpoint structs or maps.
type CheckpointJSONAppender interface {
	AppendCheckpointJSON(dst []byte) ([]byte, error)
}

// AppendCheckpointJSON appends the JSON representation of h's HistogramCheckpoint
// directly into dst without allocating an intermediate map[int]uint32.
func (h *histogram) AppendCheckpointJSON(dst []byte) ([]byte, error) {
	return h.appendCheckpointJSON(dst, time.Time{})
}

func (h *histogram) appendCheckpointJSON(dst []byte, refTime time.Time) ([]byte, error) {
	dst = append(dst, `{"referenceTimestamp":`...)
	if refTime.IsZero() {
		dst = append(dst, "null"...)
	} else {
		dst = append(dst, '"')
		dst = refTime.UTC().AppendFormat(dst, time.RFC3339)
		dst = append(dst, '"')
	}

	maxB := int(h.maxBucket)
	if int(h.minBucket) <= maxB {
		if len(h.bucketWeight) == 0 {
			if h.bucketOffset > 0 {
				b := int(h.bucketOffset - 1)
				if b >= int(h.minBucket) && b <= maxB && h.totalWeight > 0.0 {
					dst = append(dst, `,"bucketWeights":{"`...)
					dst = strconv.AppendInt(dst, int64(b), 10)
					dst = append(dst, `":`...)
					dst = strconv.AppendUint(dst, uint64(MaxCheckpointWeight), 10)
					dst = append(dst, '}')
				}
			}
		} else if h.bucketOffset >= 0 {
			offset := int(h.bucketOffset)
			weights := h.bucketWeight
			lo := max(int(h.minBucket), offset)
			hi := maxB
			if end := offset + len(weights) - 1; hi > end {
				hi = end
			}
			maxWeight := 0.0
			for b := lo; b <= hi; b++ {
				if w := weights[b-offset]; w > maxWeight {
					maxWeight = w
				}
			}
			if maxWeight > 0.0 {
				ratio := float64(MaxCheckpointWeight) / maxWeight
				wroteBucket := false
				for b := lo; b <= hi; b++ {
					w := weights[b-offset]
					if w <= 0.0 {
						continue
					}
					newWeight := uint32(round(w * ratio))
					if newWeight == 0 {
						continue
					}
					if !wroteBucket {
						dst = append(dst, `,"bucketWeights":{`...)
						wroteBucket = true
					} else {
						dst = append(dst, ',')
					}
					dst = append(dst, '"')
					dst = strconv.AppendInt(dst, int64(b), 10)
					dst = append(dst, `":`...)
					dst = strconv.AppendUint(dst, uint64(newWeight), 10)
				}
				if wroteBucket {
					dst = append(dst, '}')
				}
			}
		} else {
			pairs := h.bucketWeight
			maxWeight := 0.0
			for i := 0; i < len(pairs); i += 2 {
				b := int(pairs[i])
				if b < int(h.minBucket) {
					continue
				}
				if b > maxB {
					break
				}
				if w := pairs[i+1]; w > maxWeight {
					maxWeight = w
				}
			}
			if maxWeight > 0.0 {
				ratio := float64(MaxCheckpointWeight) / maxWeight
				wroteBucket := false
				for i := 0; i < len(pairs); i += 2 {
					b := int(pairs[i])
					if b < int(h.minBucket) {
						continue
					}
					if b > maxB {
						break
					}
					w := pairs[i+1]
					if w <= 0.0 {
						continue
					}
					newWeight := uint32(round(w * ratio))
					if newWeight == 0 {
						continue
					}
					if !wroteBucket {
						dst = append(dst, `,"bucketWeights":{`...)
						wroteBucket = true
					} else {
						dst = append(dst, ',')
					}
					dst = append(dst, '"')
					dst = strconv.AppendInt(dst, int64(b), 10)
					dst = append(dst, `":`...)
					dst = strconv.AppendUint(dst, uint64(newWeight), 10)
				}
				if wroteBucket {
					dst = append(dst, '}')
				}
			}
		}
	}

	if h.totalWeight != 0.0 {
		dst = append(dst, `,"totalWeight":`...)
		var err error
		dst, err = appendJSONFloat64(dst, h.totalWeight)
		if err != nil {
			return nil, err
		}
	}

	dst = append(dst, '}')
	return dst, nil
}

// appendJSONFloat64 formats f identically to encoding/json's floatEncoder (ES6 rules).
func appendJSONFloat64(dst []byte, f float64) ([]byte, error) {
	if math.IsInf(f, 0) || math.IsNaN(f) {
		return dst, fmt.Errorf("json: unsupported value: %v", f)
	}
	abs := math.Abs(f)
	fmtByte := byte('f')
	if abs != 0 && (abs < 1e-6 || abs >= 1e21) {
		fmtByte = 'e'
	}
	start := len(dst)
	dst = strconv.AppendFloat(dst, f, fmtByte, -1, 64)
	if fmtByte == 'e' {
		n := len(dst)
		if n-start >= 4 && dst[n-4] == 'e' && dst[n-3] == '-' && dst[n-2] == '0' {
			dst[n-2] = dst[n-1]
			dst = dst[:n-1]
		}
	}
	return dst, nil
}
