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

package spec

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestGetPodSpecsReturnsNoResults(t *testing.T) {
	// given
	tc := newEmptySpecClientTestCase()
	client := tc.createFakeSpecClient()

	// when
	podSpecs, err := client.GetPodSpecs()

	// then
	assert.NoError(t, err)
	assert.Empty(t, podSpecs)
}

func TestGetPodSpecsReturnsSpecs(t *testing.T) {
	// given
	tc := newSpecClientTestCase()
	client := tc.createFakeSpecClient()

	// when
	podSpecs, err := client.GetPodSpecs()

	// then
	assert.NoError(t, err)
	assert.Equal(t, len(tc.podSpecs), len(podSpecs), "SpecClient returned different number of results then expected")
	for _, podSpec := range podSpecs {
		assert.Contains(t, tc.podSpecs, podSpec, "One of returned BasicPodSpec is different than expected")
	}
}

func TestInternResourcesRefreshesOnCapSaturation(t *testing.T) {
	client := NewSpecClient(nil).(*specClient)
	for i := range maxInternedResourceEntries {
		_ = client.internResources(int64(i+1), 1024)
	}
	assert.Len(t, client.internedResources, maxInternedResourceEntries)

	// Inserting one more distinct pair clears the saturated table and caches the new pair.
	fresh := client.internResources(999_999, 2048)
	assert.Len(t, client.internedResources, 1)

	allocs := testing.AllocsPerRun(50, func() {
		got := client.internResources(999_999, 2048)
		assert.Equal(t, fresh, got)
	})
	assert.Equal(t, float64(0), allocs)
}
