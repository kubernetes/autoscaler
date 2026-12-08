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
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	providerazureconsts "sigs.k8s.io/cloud-provider-azure/pkg/consts"
)

func TestGetSubscriptionIDFromIMDS(t *testing.T) {
	t.Run("returns subscription ID", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, providerazureconsts.ImdsInstanceURI, r.URL.Path)
			assert.Equal(t, "True", r.Header.Get("Metadata"))
			assert.Equal(t, "json", r.URL.Query().Get("format"))
			assert.Equal(t, providerazureconsts.ImdsInstanceAPIVersion, r.URL.Query().Get("api-version"))
			_, _ = w.Write([]byte(`{"compute":{"subscriptionId":"sub-from-imds","name":"vm"},"network":{}}`))
		}))
		defer server.Close()

		subID, err := getSubscriptionIDFromIMDS(context.Background(), server.URL)
		assert.NoError(t, err)
		assert.Equal(t, "sub-from-imds", subID)
	})

	t.Run("non-200 response is an error", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusInternalServerError)
		}))
		defer server.Close()

		_, err := getSubscriptionIDFromIMDS(context.Background(), server.URL)
		assert.Error(t, err)
	})

	t.Run("malformed body is an error", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(`not json`))
		}))
		defer server.Close()

		_, err := getSubscriptionIDFromIMDS(context.Background(), server.URL)
		assert.Error(t, err)
	})
}
