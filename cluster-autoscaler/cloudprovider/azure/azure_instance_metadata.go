/*
Copyright 2026 The Kubernetes Authors.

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

package azure

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"time"

	providerazureconsts "sigs.k8s.io/cloud-provider-azure/pkg/consts"
)

// imdsComputeMetadata is the subset of the Azure Instance Metadata Service
// (IMDS) instance response that cluster-autoscaler needs.
type imdsComputeMetadata struct {
	Compute struct {
		SubscriptionID string `json:"subscriptionId,omitempty"`
	} `json:"compute,omitempty"`
}

// getSubscriptionIDFromIMDS queries the Azure Instance Metadata Service for the
// subscription ID of the VM that cluster-autoscaler is running on.
//
// It issues the same request as cloud-provider-azure's
// provider.InstanceMetadataService. It is implemented locally so that this
// package does not import sigs.k8s.io/cloud-provider-azure/pkg/provider, which
// pins a specific armcompute major version and so constrains which
// sigs.k8s.io/cloud-provider-azure/pkg/azclient versions can be used.
func getSubscriptionIDFromIMDS(ctx context.Context, imdsServer string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, imdsServer+providerazureconsts.ImdsInstanceURI, nil)
	if err != nil {
		return "", err
	}
	req.Header.Add("Metadata", "True")
	req.Header.Add("User-Agent", "golang/kubernetes-cloud-provider")

	q := req.URL.Query()
	q.Add("format", "json")
	q.Add("api-version", providerazureconsts.ImdsInstanceAPIVersion)
	req.URL.RawQuery = q.Encode()

	client := &http.Client{Timeout: time.Minute}
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("failure of getting instance metadata with response %q", resp.Status)
	}

	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", err
	}

	metadata := imdsComputeMetadata{}
	if err := json.Unmarshal(data, &metadata); err != nil {
		return "", err
	}
	return metadata.Compute.SubscriptionID, nil
}
