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
	"bytes"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"sigs.k8s.io/yaml"
)

func TestEmbeddedCRDs(t *testing.T) {
	// expectedCRDs maps CRD filenames in config/crd/ to their corresponding embedded byte variables.
	// When adding new CRD definitions to config/crd/, please ensure you:
	// 1. Expose them as an embedded []byte variable in embedcrds.go.
	// 2. Add the variable to AllCRDs in embedcrds.go.
	// 3. Register the new mapping here in expectedCRDs.
	expectedCRDs := map[string][]byte{
		"autoscaling.x-k8s.io_capacitybuffers.yaml":      CapacityBufferCRD,
		"autoscaling.x-k8s.io_capacityquotas.yaml":       CapacityQuotaCRD,
		"autoscaling.x-k8s.io_provisioningrequests.yaml": ProvisioningRequestCRD,
	}

	// Read the crd/ directory and make sure every YAML file is in expectedCRDs
	files, err := os.ReadDir("config/crd")
	if err != nil {
		t.Fatalf("Failed to read crd/ directory: %v", err)
	}

	foundFiles := make(map[string]bool)
	for _, file := range files {
		if file.IsDir() {
			continue
		}
		ext := filepath.Ext(file.Name())
		if ext != ".yaml" && ext != ".yml" {
			continue
		}

		name := file.Name()
		foundFiles[name] = true

		embeddedBytes, ok := expectedCRDs[name]
		if !ok {
			t.Errorf("Found new CRD file %q in config/crd/ directory, but it is not exposed as an embedded variable in embedcrds.go. Please add it.", name)
			continue
		}

		// Verify that the embedded bytes match the on-disk file contents exactly
		onDiskBytes, err := os.ReadFile(filepath.Join("config/crd", name))
		if err != nil {
			t.Errorf("Failed to read on-disk file %q: %v", name, err)
			continue
		}

		if string(onDiskBytes) != string(embeddedBytes) {
			t.Errorf("Embedded content for %q does not match the on-disk file contents", name)
		}
	}

	// Verify that we don't have extra files in expectedCRDs that don't exist on disk
	for name := range expectedCRDs {
		if !foundFiles[name] {
			t.Errorf("Config contains embedded variable for %q, but the file was not found in config/crd/ directory", name)
		}
	}

	// Verify that AllCRDs contains all expected CRDs and its length matches the number of CRD files found on disk
	if len(AllCRDs) != len(foundFiles) {
		t.Errorf("AllCRDs has length %d, but found %d CRD files in config/crd/", len(AllCRDs), len(foundFiles))
	}
	for name, expectedBytes := range expectedCRDs {
		found := false
		for _, crd := range AllCRDs {
			if bytes.Equal(crd, expectedBytes) {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("AllCRDs does not contain the CRD defined in %q", name)
		}
	}
}

func TestCRDs(t *testing.T) {
	crds := CRDs()
	if len(crds) != len(AllCRDs) {
		t.Fatalf("CRDs() returned %d CRDs, want %d", len(crds), len(AllCRDs))
	}

	for i, raw := range AllCRDs {
		var want apiextensionsv1.CustomResourceDefinition
		if err := yaml.UnmarshalStrict(raw, &want); err != nil {
			t.Fatalf("failed to unmarshal AllCRDs[%d]: %v", i, err)
		}

		got := crds[i]
		if got == nil {
			t.Fatalf("CRDs()[%d] is nil", i)
		}
		if got.Kind != "CustomResourceDefinition" {
			t.Errorf("CRDs()[%d].Kind = %q, want %q", i, got.Kind, "CustomResourceDefinition")
		}
		if got.APIVersion != apiextensionsv1.SchemeGroupVersion.String() {
			t.Errorf("CRDs()[%d].APIVersion = %q, want %q", i, got.APIVersion, apiextensionsv1.SchemeGroupVersion.String())
		}
		if got.Name == "" {
			t.Errorf("CRDs()[%d].Name is empty", i)
		}
		if !reflect.DeepEqual(got, &want) {
			t.Errorf("CRDs()[%d] (%q) does not match unmarshaled YAML", i, want.Name)
		}
		storageCount := 0
		for _, v := range got.Spec.Versions {
			if v.Storage {
				storageCount++
			}
		}
		if storageCount != 1 {
			t.Errorf("CRDs()[%d] (%q) storage version count = %d, want 1", i, got.Name, storageCount)
		}
	}

	// Mutating returned objects must not affect subsequent calls.
	origName := crds[0].Name
	crds[0].Name = "mutated"
	if crds[0].Labels == nil {
		crds[0].Labels = map[string]string{}
	}
	crds[0].Labels["test-mutation"] = "true"

	fresh := CRDs()
	if fresh[0].Name != origName {
		t.Errorf("mutating CRDs()[0].Name leaked to subsequent call: got %q, want %q", fresh[0].Name, origName)
	}
	if _, mutated := fresh[0].Labels["test-mutation"]; mutated {
		t.Errorf("mutating CRDs()[0].Labels leaked to subsequent call")
	}
}
