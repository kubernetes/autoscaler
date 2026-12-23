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
	"math"
	"math/rand"
	"testing"

	"github.com/stretchr/testify/assert"
)

var (
	epsilon = 0.001
)

// Test all methods of LinearHistogramOptions using a sample bucketing scheme.
func TestLinearHistogramOptions(t *testing.T) {
	o, err := NewLinearHistogramOptions(5.0, 0.3, epsilon)
	assert.Nil(t, err)
	assert.Equal(t, epsilon, o.Epsilon())
	assert.Equal(t, 18, o.NumBuckets())

	assert.Equal(t, 0.0, o.GetBucketStart(0))
	assert.Equal(t, 5.1, o.GetBucketStart(17))

	assert.Equal(t, 0, o.FindBucket(-1.0))
	assert.Equal(t, 0, o.FindBucket(0.0))
	assert.Equal(t, 4, o.FindBucket(1.3))
	assert.Equal(t, 17, o.FindBucket(100.0))
}

// Test all methods of ExponentialHistogramOptions using a sample bucketing scheme.
func TestExponentialHistogramOptions(t *testing.T) {
	o, err := NewExponentialHistogramOptions(500.0, 40.0, 1.5, epsilon)
	assert.Nil(t, err)
	assert.Equal(t, epsilon, o.Epsilon())
	assert.Equal(t, 6, o.NumBuckets())

	assert.Equal(t, 0.0, o.GetBucketStart(0))
	assert.Equal(t, 40.0, o.GetBucketStart(1))
	assert.Equal(t, 100.0, o.GetBucketStart(2))
	assert.Equal(t, 190.0, o.GetBucketStart(3))
	assert.Equal(t, 325.0, o.GetBucketStart(4))
	assert.Equal(t, 527.5, o.GetBucketStart(5))

	assert.Equal(t, 0, o.FindBucket(-1.0))
	assert.Equal(t, 0, o.FindBucket(39.99))
	assert.Equal(t, 1, o.FindBucket(40.0))
	assert.Equal(t, 2, o.FindBucket(100.0))
	assert.Equal(t, 5, o.FindBucket(900.0))
}

func TestExponentialHistogramOptionsPrecomputedParity(t *testing.T) {
	configs := []struct {
		name            string
		maxValue        float64
		firstBucketSize float64
		ratio           float64
		eps             float64
	}{
		{name: "cpu-default", maxValue: 1000.0, firstBucketSize: 0.01, ratio: 1.05, eps: 1e-4},
		{name: "mem-default", maxValue: 1e12, firstBucketSize: 1e7, ratio: 1.05, eps: 1e-4},
		{name: "small", maxValue: 500.0, firstBucketSize: 40.0, ratio: 1.5, eps: 1e-3},
	}
	for _, cfg := range configs {
		t.Run(cfg.name, func(t *testing.T) {
			o, err := NewExponentialHistogramOptions(cfg.maxValue, cfg.firstBucketSize, cfg.ratio, cfg.eps)
			assert.NoError(t, err)
			n := o.NumBuckets()
			for b := range n {
				var expectedStart float64
				if b > 0 {
					expectedStart = cfg.firstBucketSize * (math.Pow(cfg.ratio, float64(b)) - 1) / (cfg.ratio - 1)
				}
				assert.Equal(t, expectedStart, o.GetBucketStart(b))
				for _, v := range []float64{
					math.Nextafter(expectedStart, math.Inf(-1)),
					expectedStart,
					math.Nextafter(expectedStart, math.Inf(1)),
				} {
					expectedBucket := 0
					if v >= cfg.firstBucketSize {
						expectedBucket = int(math.Log(v*(cfg.ratio-1)/cfg.firstBucketSize+1) / math.Log(cfg.ratio))
						if expectedBucket >= n {
							expectedBucket = n - 1
						}
					}
					assert.Equal(t, expectedBucket, o.FindBucket(v))
				}
			}
		})
	}
}

func TestExponentialHistogramOptionsFindBucketLUTParity(t *testing.T) {
	configs := []struct {
		name            string
		maxValue        float64
		firstBucketSize float64
		ratio           float64
		eps             float64
	}{
		{name: "cpu-default", maxValue: 1000.0, firstBucketSize: 0.01, ratio: 1.05, eps: 1e-4},
		{name: "mem-default", maxValue: 1e12, firstBucketSize: 1e7, ratio: 1.05, eps: 1e-4},
		{name: "fine-ratio", maxValue: 500.0, firstBucketSize: 0.01, ratio: 1.01, eps: 1e-4},
		{name: "coarse-ratio", maxValue: 1e9, firstBucketSize: 1.0, ratio: 2.0, eps: 1e-4},
	}
	rng := rand.New(rand.NewSource(42))
	for _, cfg := range configs {
		t.Run(cfg.name, func(t *testing.T) {
			oIface, err := NewExponentialHistogramOptions(cfg.maxValue, cfg.firstBucketSize, cfg.ratio, cfg.eps)
			assert.NoError(t, err)
			o := oIface.(*exponentialHistogramOptions)
			assert.NotEmpty(t, o.bucketHint, "expected LUT to be initialized for %s", cfg.name)

			// Special values: <= 0, -Inf, +Inf, NaN
			assert.Equal(t, 0, o.FindBucket(math.NaN()))
			for _, v := range []float64{math.Inf(-1), -1e10, -1, math.Copysign(0, -1), 0.0, math.SmallestNonzeroFloat64, math.Inf(1), cfg.maxValue * 100} {
				assert.Equal(t, o.findBucketLog(v), o.FindBucket(v), "special v=%g", v)
			}

			// Exact boundary +-2 ULPs around every bucket start and calibrated threshold.
			for b := 1; b < o.numBuckets; b++ {
				for _, center := range []float64{o.bucketStarts[b], o.exactStarts[b]} {
					v := center
					for range 2 {
						v = math.Nextafter(v, 0)
						assert.Equal(t, o.findBucketLog(v), o.FindBucket(v), "b=%d below v=%g", b, v)
					}
					assert.Equal(t, o.findBucketLog(center), o.FindBucket(center), "b=%d center v=%g", b, center)
					v = center
					for range 2 {
						v = math.Nextafter(v, math.Inf(1))
						assert.Equal(t, o.findBucketLog(v), o.FindBucket(v), "b=%d above v=%g", b, v)
					}
				}
			}

			// 2000 random log-uniform samples spanning [0.1*firstBucketSize, 10*maxValue].
			logMin := math.Log(cfg.firstBucketSize * 0.1)
			logMax := math.Log(cfg.maxValue * 10)
			for range 2000 {
				v := math.Exp(logMin + rng.Float64()*(logMax-logMin))
				assert.Equal(t, o.findBucketLog(v), o.FindBucket(v), "rand v=%g", v)
			}
		})
	}
}
