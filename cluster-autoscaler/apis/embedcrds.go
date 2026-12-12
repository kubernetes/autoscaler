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

package apis

import (
	_ "embed" // This is by design.
	"fmt"
	"sync"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"sigs.k8s.io/yaml"
)

// AllCRDs contains all embedded cluster-autoscaler CRD definitions as raw YAML bytes.
// Downstream consumers (such as integration/E2E test suites or controllers)
// can use this list to install all cluster-autoscaler CRDs without needing
// to manually enumerate each definition or update callers when new CRDs are added.
var AllCRDs = [][]byte{
	CapacityBufferCRD,
	CapacityQuotaCRD,
	ProvisioningRequestCRD,
}

var parsedCRDs = sync.OnceValue(func() []*apiextensionsv1.CustomResourceDefinition {
	crds := make([]*apiextensionsv1.CustomResourceDefinition, 0, len(AllCRDs))
	for _, raw := range AllCRDs {
		var crd apiextensionsv1.CustomResourceDefinition
		if err := yaml.UnmarshalStrict(raw, &crd); err != nil {
			panic(fmt.Sprintf("failed to unmarshal embedded CRD: %v", err))
		}
		crds = append(crds, &crd)
	}
	return crds
})

// CRDs returns fresh copies of all embedded cluster-autoscaler CRD definitions
// unmarshaled as typed apiextensionsv1.CustomResourceDefinition objects.
func CRDs() []*apiextensionsv1.CustomResourceDefinition {
	cached := parsedCRDs()
	out := make([]*apiextensionsv1.CustomResourceDefinition, len(cached))
	for i, crd := range cached {
		out[i] = crd.DeepCopy()
	}
	return out
}

// The following block embeds the cluster-autoscaler Custom Resource Definition (CRD) YAML
// files statically into the compiled Go binary.
//
// WHY THIS EXISTS:
// Downstream consumers (such as external controllers or testing environments) that import
// this module often need to load and install these CRD schemas onto a target Kubernetes cluster
// (for example, in integration/E2E test suites). To avoid manual copy-pasting of static YAML
// assets from the upstream repository, these definitions are bundled directly into the client package.
var (
	// CapacityBufferCRD holds the embedded YAML bytes for the CapacityBuffer CRD.
	//go:embed config/crd/autoscaling.x-k8s.io_capacitybuffers.yaml
	CapacityBufferCRD []byte

	// CapacityQuotaCRD holds the embedded YAML bytes for the CapacityQuota CRD.
	//go:embed config/crd/autoscaling.x-k8s.io_capacityquotas.yaml
	CapacityQuotaCRD []byte

	// ProvisioningRequestCRD holds the embedded YAML bytes for the ProvisioningRequest CRD.
	//go:embed config/crd/autoscaling.x-k8s.io_provisioningrequests.yaml
	ProvisioningRequestCRD []byte
)
