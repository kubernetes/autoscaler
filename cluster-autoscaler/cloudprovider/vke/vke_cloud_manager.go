/*
Copyright 2020 The Kubernetes Authors.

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

package vke

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"sync"
	"time"

	"k8s.io/autoscaler/cluster-autoscaler/cloudprovider/vke/sdk"
	"k8s.io/klog/v2"
)

const (
	flavorCacheDuration = time.Hour
	// flavorRetryInterval is the minimum time between two flavor listings caused by a failure or an unknown flavor.
	flavorRetryInterval = time.Minute
)

// ClientInterface defines all mandatory methods to be exposed as a client (mock or API)
type ClientInterface interface {
	// ListNodePools lists all the node pools found in a Kubernetes cluster.
	ListNodePools(ctx context.Context, clusterID string) ([]sdk.NodePool, error)

	// ListNodePoolNodes lists all the nodes contained in a node pool.
	ListNodePoolNodes(ctx context.Context, clusterID string, poolID string) ([]sdk.Node, error)

	// DeleteNode deletes a specific node.
	DeleteNode(ctx context.Context, clusterID string, nodeGroupID string, id string) error

	// ListClusterFlavors lists all available flavors usable in a Kubernetes cluster.
	ListClusterFlavors(ctx context.Context, clusterID string) ([]sdk.Flavor, error)

	// AddNode adds a node to a node pool.
	AddNode(ctx context.Context, clusterID string, nodeGroupID string) (*sdk.Node, error)
}

// VKEManager handles VKE API state for the cloud provider.
type VKEManager struct {
	Client            ClientInterface
	OpenStackProvider *sdk.OpenStackProvider

	ClusterID string
	ProjectID string

	authURL                     string
	applicationCredentialID     string
	applicationCredentialSecret string

	nodePoolsTTL time.Duration
	nodesTTL     time.Duration
	now          func() time.Time

	// state holds the node pools and nodes. Its mutex also guards Client.
	state cloudState

	// flavorsMu is held while listing the flavors, so concurrent callers share one API call.
	flavorsMu        sync.Mutex
	flavors          map[string]sdk.Flavor
	flavorsExpireAt  time.Time
	flavorsAttemptAt time.Time
	flavorsErr       error
}

// Config is the JSON cloud-config payload for the VKE provider.
type Config struct {
	// ClusterID is the id associated with the cluster where CA is running.
	ClusterID string `json:"cluster_id"`
	// OpenStack keystone credentials if CA is run without API consumer.
	// By default, this is used as it on cluster control plane.
	OpenStackAuthUrl            string `json:"openstack_auth_url"`
	OpenStackDomain             string `json:"openstack_domain"`
	ApplicationCredentialID     string `json:"application_key"`
	ApplicationCredentialSecret string `json:"application_secret"`
	TenantID                    string `json:"tenant_id"`

	// NodePoolsCacheTTLSeconds is how long a node pool listing is reused, 30 seconds by default.
	// 0 lists the node pools on every loop. The maximum is 300.
	NodePoolsCacheTTLSeconds *int `json:"node_pools_cache_ttl_seconds,omitempty"`
	// NodesCacheTTLSeconds is how long the node listing of a pool is reused, 60 seconds by default.
	// 0 lists the nodes every time they are needed. The maximum is 300.
	NodesCacheTTLSeconds *int `json:"nodes_cache_ttl_seconds,omitempty"`
}

// NewManager initializes manager state from a cloud provider configuration file.
// OpenStack authentication is deferred until the first Refresh/ReAuthenticate call.
func NewManager(configFile io.Reader) (*VKEManager, error) {
	cfg, err := readConfig(configFile)
	if err != nil {
		return nil, fmt.Errorf("failed to read config file: %w", err)
	}

	err = validatePayload(cfg)
	if err != nil {
		return nil, fmt.Errorf("config content validation failed: %w", err)
	}

	return &VKEManager{
		ProjectID:                   cfg.TenantID,
		ClusterID:                   cfg.ClusterID,
		authURL:                     cfg.OpenStackAuthUrl,
		applicationCredentialID:     cfg.ApplicationCredentialID,
		applicationCredentialSecret: cfg.ApplicationCredentialSecret,

		nodePoolsTTL: cacheTTL(cfg.NodePoolsCacheTTLSeconds, defaultNodePoolsCacheTTL),
		nodesTTL:     cacheTTL(cfg.NodesCacheTTLSeconds, defaultNodesCacheTTL),
		now:          time.Now,

		state: newCloudState(),
	}, nil
}

// getFlavorsByID returns the available flavors. The returned map must not be modified.
func (m *VKEManager) getFlavorsByID() (map[string]sdk.Flavor, error) {
	m.flavorsMu.Lock()
	defer m.flavorsMu.Unlock()
	return m.getFlavorsLocked()
}

func (m *VKEManager) getFlavorsLocked() (map[string]sdk.Flavor, error) {
	now := m.now()
	if now.Before(m.flavorsExpireAt) {
		return m.flavors, nil
	}

	if m.flavorsErr == nil || now.Sub(m.flavorsAttemptAt) >= flavorRetryInterval {
		klog.V(4).Info("Listing flavors to update flavors cache")
		m.state.mu.Lock()
		m.state.stats.listFlavors++
		client := m.Client
		m.state.mu.Unlock()

		flavors, err := client.ListClusterFlavors(context.Background(), m.ClusterID)
		m.flavorsAttemptAt = now
		m.flavorsErr = err
		if err == nil {
			m.flavors = make(map[string]sdk.Flavor, len(flavors))
			for _, flavor := range flavors {
				m.flavors[flavor.Id] = flavor
			}
			m.flavorsExpireAt = now.Add(flavorCacheDuration)
			return m.flavors, nil
		}
		klog.Warningf("Failed to list available flavors: %v", err)
	}

	// Flavors do not change, so the previous ones are still right when the API fails.
	if m.flavors != nil {
		return m.flavors, nil
	}
	return nil, fmt.Errorf("failed to list available flavors: %w", m.flavorsErr)
}

// getFlavorByName returns the given flavor from cache or API
func (m *VKEManager) getFlavorByName(flavorName string) (sdk.Flavor, error) {
	m.flavorsMu.Lock()
	defer m.flavorsMu.Unlock()

	flavors, err := m.getFlavorsLocked()
	if err != nil {
		return sdk.Flavor{}, err
	}
	if flavor, ok := flavors[flavorName]; ok {
		return flavor, nil
	}

	// The API only returns the flavors used by the node pools, so a new pool can bring a new flavor.
	if m.now().Sub(m.flavorsAttemptAt) >= flavorRetryInterval {
		m.flavorsExpireAt = time.Time{}
		flavors, err = m.getFlavorsLocked()
		if err != nil {
			return sdk.Flavor{}, err
		}
		if flavor, ok := flavors[flavorName]; ok {
			return flavor, nil
		}
	}

	return sdk.Flavor{}, fmt.Errorf("flavor %s not found in available flavors", flavorName)
}

// ReAuthenticate allows OpenStack keystone token to be revoked and re-created to call API
func (m *VKEManager) ReAuthenticate() error {
	if m.OpenStackProvider == nil {
		openStackProvider, err := sdk.NewOpenStackProvider(m.authURL, m.applicationCredentialID, m.applicationCredentialSecret, m.ProjectID)
		if err != nil {
			return fmt.Errorf("failed to create OpenStack provider: %w", err)
		}
		m.OpenStackProvider = openStackProvider
	} else if m.OpenStackProvider.IsTokenExpired() {
		klog.V(4).Infof("OpenStack token expired, re-authenticating")
		err := m.OpenStackProvider.ReauthenticateToken()
		if err != nil {
			return fmt.Errorf("failed to re-authenticate OpenStack token: %w", err)
		}
	}

	client, err := sdk.NewDefaultClientWithToken(m.OpenStackProvider.AuthUrl, m.OpenStackProvider.Token)
	if err != nil {
		return fmt.Errorf("failed to re-create client: %w", err)
	}

	m.setClient(client)

	return nil
}

// readConfig read cloud provider configuration file into a struct
func readConfig(configFile io.Reader) (*Config, error) {
	cfg := &Config{}
	if configFile != nil {
		body, err := io.ReadAll(configFile)
		if err != nil {
			return nil, fmt.Errorf("failed to read content: %w", err)
		}

		err = json.Unmarshal(body, cfg)
		if err != nil {
			return nil, fmt.Errorf("failed to unmarshal body: %w", err)
		}
	}

	return cfg, nil
}

// validatePayload check that cloud provider configuration file is correctly formatted
func validatePayload(cfg *Config) error {
	if cfg.ClusterID == "" {
		return fmt.Errorf("`cluster_id` not found in config file")
	}

	if cfg.TenantID == "" {
		return fmt.Errorf("`tenant_id` not found in config file")
	}
	if cfg.ApplicationCredentialID == "" {
		return fmt.Errorf("`application_key` not found in config file")
	}
	if cfg.ApplicationCredentialSecret == "" {
		return fmt.Errorf("`application_secret` not found in config file")
	}
	if cfg.OpenStackAuthUrl == "" {
		return fmt.Errorf("`openstack_auth_url` not found in config file")
	}
	if err := validateCacheTTL("node_pools_cache_ttl_seconds", cfg.NodePoolsCacheTTLSeconds); err != nil {
		return err
	}
	if err := validateCacheTTL("nodes_cache_ttl_seconds", cfg.NodesCacheTTLSeconds); err != nil {
		return err
	}
	return nil
}

// validateCacheTTL checks an optional cache TTL
func validateCacheTTL(name string, seconds *int) error {
	if seconds == nil {
		return nil
	}
	if maxSeconds := int(maxCacheTTL / time.Second); *seconds < 0 || *seconds > maxSeconds {
		return fmt.Errorf("`%s` must be between 0 and %d", name, maxSeconds)
	}
	return nil
}

// cacheTTL returns an optional cache TTL, or its default
func cacheTTL(seconds *int, defaultTTL time.Duration) time.Duration {
	if seconds == nil {
		return defaultTTL
	}
	return time.Duration(*seconds) * time.Second
}
