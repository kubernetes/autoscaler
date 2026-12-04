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

package util

import (
	"fmt"
	"math"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	vpa_types "k8s.io/autoscaler/vertical-pod-autoscaler/pkg/apis/autoscaling.k8s.io/v1"
)

var (
	// When the decay factor exceeds 2^maxDecayExponent the histogram is
	// renormalized by shifting the decay start time forward.
	maxDecayExponent = 100
)

const (
	refTimeSetBit uint32 = 1 << 31
	minutesPerDay        = 24 * 60
)

var decay24hMinuteLUT = func() [minutesPerDay + 1]float64 {
	var lut [minutesPerDay + 1]float64
	for m := 0; m <= minutesPerDay; m++ {
		lut[m] = math.Exp2(float64(m) / float64(minutesPerDay))
	}
	return lut
}()

// A histogram that gives newer samples a higher weight than the old samples,
// gradually decaying ("forgetting") the past samples. The weight of each sample
// is multiplied by the factor of 2^((sampleTime - referenceTimestamp) / halfLife).
// This means that the sample loses half of its weight ("importance") with
// each halfLife period.
// Since only relative (and not absolute) weights of samples matter, the
// referenceTimestamp can be shifted at any time, which is equivalent to multiplying all
// weights by a constant. In practice the referenceTimestamp is shifted forward whenever
// the exponents become too large, to avoid floating point arithmetics overflow.
type decayingHistogram struct {
	// Embed histogram first so all pointer fields (options, bucketWeight.ptr)
	// remain within the first 24 B (ptrdata = 24 B) and histogram.aux stores
	// refTime nanoseconds + refTimeSetBit inside the 64 B histogram footprint.
	// Total size: 64 + 8 + 8 = 80 B exact (ptrdata 24 B).
	histogram
	// Decay half life period.
	halfLife time.Duration
	// Reference time UTC Unix seconds (valid iff histogram.aux&refTimeSetBit != 0).
	// Full time.Time range is preserved without int64 nanosecond overflow.
	refSec int64
}

func (h *decayingHistogram) refTime() time.Time {
	if h.aux&refTimeSetBit == 0 {
		return time.Time{}
	}
	return time.Unix(h.refSec, int64(h.histogram.aux&^refTimeSetBit)).UTC()
}

func (h *decayingHistogram) setRefTime(t time.Time) {
	if t.IsZero() {
		h.refSec = 0
		h.aux = 0
		return
	}
	u := t.UTC()
	h.refSec = u.Unix()
	h.aux = refTimeSetBit | uint32(u.Nanosecond())
}

// DecayingHistogramStorage embeds a decayingHistogram inline so callers can
// co-allocate decaying histograms alongside owning structs or per-worker
// scratch buffers without separate heap allocations while preserving the
// exact *decayingHistogram runtime type required by Merge and Equals.
type DecayingHistogramStorage struct {
	h decayingHistogram
}

// Init initializes the embedded decaying histogram and returns it as a Histogram.
func (s *DecayingHistogramStorage) Init(options HistogramOptions, halfLife time.Duration) Histogram {
	s.h = decayingHistogram{
		histogram: histogram{
			options:   options,
			minBucket: int32(options.NumBuckets() - 1),
		},
		halfLife: halfLife,
	}
	return &s.h
}

// ResetReuse resets the embedded decaying histogram to empty while retaining
// any previously allocated bucket slice capacity for zero-allocation reuse.
func (s *DecayingHistogramStorage) ResetReuse(options HistogramOptions, halfLife time.Duration) Histogram {
	s.h.resetReuse(options)
	s.h.halfLife = halfLife
	s.h.refSec = 0
	return &s.h
}

// CloneFrom copies src into the embedded decaying histogram, reusing any
// previously allocated bucket slice capacity. Returns nil if src is not a
// *decayingHistogram.
func (s *DecayingHistogramStorage) CloneFrom(src Histogram) Histogram {
	o, ok := src.(*decayingHistogram)
	if !ok {
		return nil
	}
	o.cloneInto(&s.h.histogram)
	s.h.halfLife = o.halfLife
	s.h.refSec = o.refSec
	s.h.aux = o.aux
	return &s.h
}

// Release returns any pooled backing bucketWeight slice held by s and resets s to empty.
func (s *DecayingHistogramStorage) Release() {
	recycleHistSlice(s.h.bucketWeight)
	s.h = decayingHistogram{}
}

// NewDecayingHistogram returns a new DecayingHistogram instance using given options.
func NewDecayingHistogram(options HistogramOptions, halfLife time.Duration) Histogram {
	return &decayingHistogram{
		histogram: histogram{
			options:   options,
			minBucket: int32(options.NumBuckets() - 1),
		},
		halfLife: halfLife,
	}
}

func (h *decayingHistogram) Percentile(percentile float64) float64 {
	return h.histogram.Percentile(percentile)
}

func (h *decayingHistogram) AddSample(value float64, weight float64, time time.Time) {
	h.histogram.AddSample(value, weight*h.decayFactor(time), time)
}

func (h *decayingHistogram) SubtractSample(value float64, weight float64, time time.Time) {
	h.histogram.SubtractSample(value, weight*h.decayFactor(time), time)
}

func (h *decayingHistogram) Merge(other Histogram) {
	o := other.(*decayingHistogram)
	if h.halfLife != o.halfLife {
		panic("can't merge decaying histograms with different half life periods")
	}
	if h == o || (h.refSec == o.refSec && h.aux == o.aux) {
		h.mergeScaled(&o.histogram, 1.0, false)
		return
	}
	// Align the older referenceTimestamp with the younger one without mutating other.
	hRef := h.refTime()
	oRef := o.refTime()
	if hRef.Before(oRef) {
		h.shiftReferenceTimestamp(oRef)
		h.mergeScaled(&o.histogram, 1.0, false)
	} else if oRef.Before(hRef) {
		newRef := hRef.Round(o.halfLife)
		exponent := round(float64(oRef.Sub(newRef)) / float64(o.halfLife))
		h.mergeScaled(&o.histogram, math.Ldexp(1., exponent), true)
	} else {
		h.mergeScaled(&o.histogram, 1.0, false)
	}
}

func (h *decayingHistogram) Equals(other Histogram) bool {
	h2, typesMatch := (other).(*decayingHistogram)
	return typesMatch && h.halfLife == h2.halfLife && h.refSec == h2.refSec && h.aux == h2.aux && h.histogram.Equals(&h2.histogram)
}

func (h *decayingHistogram) IsEmpty() bool {
	return h.histogram.IsEmpty()
}

func (h *decayingHistogram) String() string {
	return fmt.Sprintf("referenceTimestamp: %v, halfLife: %v\n%s", h.refTime(), h.halfLife, h.histogram.String())
}

func (h *decayingHistogram) shiftReferenceTimestamp(newreferenceTimestamp time.Time) {
	// Make sure the decay start is an integer multiple of halfLife.
	newreferenceTimestamp = newreferenceTimestamp.Round(h.halfLife)
	if h.totalWeight != 0.0 || h.minBucket <= h.maxBucket {
		exponent := round(float64(h.refTime().Sub(newreferenceTimestamp)) / float64(h.halfLife))
		h.scale(math.Ldexp(1., exponent)) // Scale all weights by 2^exponent.
	}
	h.setRefTime(newreferenceTimestamp)
}

func (h *decayingHistogram) decayFactor(timestamp time.Time) float64 {
	// Max timestamp before the exponent grows too large.
	ref := h.refTime()
	maxAllowedTimestamp := ref.Add(
		time.Duration(int64(h.halfLife) * int64(maxDecayExponent)))
	if timestamp.After(maxAllowedTimestamp) {
		// The exponent has grown too large. Renormalize the histogram by
		// shifting the referenceTimestamp to the current timestamp and rescaling
		// the weights accordingly.
		h.shiftReferenceTimestamp(timestamp)
		ref = h.refTime()
	}
	delta := timestamp.Sub(ref)
	if h.halfLife == 24*time.Hour && delta%time.Minute == 0 {
		totalMins := int(delta / time.Minute)
		days := totalMins / minutesPerDay
		remMins := totalMins % minutesPerDay
		if remMins < 0 {
			remMins += minutesPerDay
			days--
		}
		return math.Ldexp(decay24hMinuteLUT[remMins], days)
	}
	return math.Exp2(float64(delta) / float64(h.halfLife))
}

func (h *decayingHistogram) SaveToChekpoint() (*vpa_types.HistogramCheckpoint, error) {
	checkpoint, err := h.histogram.SaveToChekpoint()
	if err != nil {
		return checkpoint, err
	}
	checkpoint.ReferenceTimestamp = metav1.NewTime(h.refTime())
	return checkpoint, nil
}

// AppendCheckpointJSON appends the JSON encoding of h's HistogramCheckpoint directly
// to dst without allocating an intermediate HistogramCheckpoint or BucketWeights map.
func (h *decayingHistogram) AppendCheckpointJSON(dst []byte) ([]byte, error) {
	return h.appendCheckpointJSON(dst, h.refTime())
}

func (h *decayingHistogram) LoadFromCheckpoint(checkpoint *vpa_types.HistogramCheckpoint) error {
	err := h.histogram.LoadFromCheckpoint(checkpoint)
	if err != nil {
		return err
	}
	h.setRefTime(checkpoint.ReferenceTimestamp.Time)
	return nil
}

func round(x float64) int {
	return int(math.Floor(x + 0.5))
}
