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

package config

import (
	"flag"
	"os"
	"time"

	"github.com/spf13/pflag"
	kube_flag "k8s.io/component-base/cli/flag"
	"k8s.io/klog/v2"

	"k8s.io/autoscaler/vertical-pod-autoscaler/common"
	"k8s.io/autoscaler/vertical-pod-autoscaler/pkg/features"
	"k8s.io/autoscaler/vertical-pod-autoscaler/pkg/updater/restriction"
	"k8s.io/autoscaler/vertical-pod-autoscaler/pkg/utils/status"
)

// UpdaterConfig holds all configuration for the admission controller component
type UpdaterConfig struct {
	// Common flags
	CommonFlags *common.CommonFlags

	UpdaterInterval              time.Duration
	MinReplicas                  int
	EvictionToleranceFraction    float64
	EvictionRateLimit            float64
	EvictionRateBurst            int
	Namespace                    string
	Address                      string
	UseAdmissionControllerStatus bool
	InPlaceSkipDisruptionBudget  bool
	InPlaceDeferredResizeTimeout time.Duration
	InPlaceResizeTimeout         time.Duration

	AdmissionControllerStatusLeaseName      string
	AdmissionControllerStatusLeaseNamespace string
	AdmissionControllerStatusLeaseTimeout   time.Duration

	DefaultUpdateThreshold     float64
	PodLifetimeUpdateThreshold time.Duration
	EvictAfterOOMThreshold     time.Duration

	ConcurrentCPUStartupBoostSyncs int
}

// DefaultUpdaterConfig returns a UpdaterConfig with default values
func DefaultUpdaterConfig() *UpdaterConfig {
	return &UpdaterConfig{
		CommonFlags:                  common.DefaultCommonConfig(),
		UpdaterInterval:              1 * time.Minute,
		MinReplicas:                  2,
		EvictionToleranceFraction:    0.5,
		EvictionRateLimit:            -1,
		EvictionRateBurst:            1,
		Namespace:                    os.Getenv("NAMESPACE"),
		Address:                      ":8943",
		UseAdmissionControllerStatus: true,
		InPlaceSkipDisruptionBudget:  false,
		InPlaceDeferredResizeTimeout: restriction.DefaultInPlaceDeferredResizeTimeout,
		InPlaceResizeTimeout:         restriction.DefaultInPlaceResizeTimeout,

		AdmissionControllerStatusLeaseName:      status.AdmissionControllerStatusName,
		AdmissionControllerStatusLeaseNamespace: "",
		AdmissionControllerStatusLeaseTimeout:   status.AdmissionControllerStatusTimeout,

		DefaultUpdateThreshold:     0.1,
		PodLifetimeUpdateThreshold: time.Hour * 12,
		EvictAfterOOMThreshold:     10 * time.Minute,

		ConcurrentCPUStartupBoostSyncs: 1,
	}
}

// InitUpdaterFlags initializes flags for the updater component
func InitUpdaterFlags() *UpdaterConfig {
	config := DefaultUpdaterConfig()
	config.CommonFlags = common.InitCommonFlags()

	flag.DurationVar(&config.UpdaterInterval, "updater-interval", config.UpdaterInterval, "How often updater should run")
	flag.IntVar(&config.MinReplicas, "min-replicas", config.MinReplicas, "Minimum number of replicas to perform update")
	flag.Float64Var(&config.EvictionToleranceFraction, "eviction-tolerance", config.EvictionToleranceFraction, "Fraction of replica count that can be evicted for update, if more than one pod can be evicted.")
	flag.Float64Var(&config.EvictionRateLimit, "eviction-rate-limit", config.EvictionRateLimit, "Number of pods that can be evicted per second. A rate limit set to 0 or -1 will disable the rate limiter.")
	flag.IntVar(&config.EvictionRateBurst, "eviction-rate-burst", config.EvictionRateBurst, "Burst of pods that can be evicted.")
	flag.StringVar(&config.Address, "address", config.Address, "The address to expose Prometheus metrics.")
	flag.BoolVar(&config.UseAdmissionControllerStatus, "use-admission-controller-status", config.UseAdmissionControllerStatus, "If true, updater will only evict pods when admission controller status is valid.")
	flag.BoolVar(&config.InPlaceSkipDisruptionBudget, "in-place-skip-disruption-budget", config.InPlaceSkipDisruptionBudget, "[BETA] If true, VPA updater skips disruption budget checks for in-place pod updates when all containers have NotRequired resize policy (or no policy defined) for both CPU and memory resources. Disruption budgets are still respected when any container has RestartContainer resize policy for any resource.")
	flag.DurationVar(&config.InPlaceDeferredResizeTimeout, "in-place-deferred-resize-timeout", config.InPlaceDeferredResizeTimeout, "How long an in-place resize can stay deferred by the kubelet before the updater falls back to eviction. Applies to any pod with an in-place resize in progress, except in the InPlace update mode, which never falls back to eviction.")
	flag.DurationVar(&config.InPlaceResizeTimeout, "in-place-resize-timeout", config.InPlaceResizeTimeout, "How long an in-place resize can stay in progress before the updater falls back to eviction. Applies to any pod with an in-place resize in progress, except in the InPlace update mode, which never falls back to eviction.")

	flag.StringVar(&config.AdmissionControllerStatusLeaseName, "admission-controller-status-lease-name", config.AdmissionControllerStatusLeaseName, "The name of the Lease object used to check the admission controller status. Must match the admission controller's --status-lease-name flag.")
	flag.StringVar(&config.AdmissionControllerStatusLeaseNamespace, "admission-controller-status-lease-namespace", config.AdmissionControllerStatusLeaseNamespace, "The namespace of the Lease object used to check the admission controller status. Defaults to the value of the NAMESPACE environment variable, or "+status.AdmissionControllerStatusNamespace+" if that is also unset. Must match the admission controller's --status-lease-namespace flag.")
	flag.DurationVar(&config.AdmissionControllerStatusLeaseTimeout, "admission-controller-status-lease-timeout", config.AdmissionControllerStatusLeaseTimeout, "The time after which the admission controller status is considered stale and the updater stops evicting pods. Must be longer than the admission controller's --status-lease-update-interval flag.")

	flag.Float64Var(&config.DefaultUpdateThreshold, "pod-update-threshold", config.DefaultUpdateThreshold, "Ignore updates that have priority lower than the value of this flag")
	flag.DurationVar(&config.PodLifetimeUpdateThreshold, "in-recommendation-bounds-eviction-lifetime-threshold", config.PodLifetimeUpdateThreshold, "Pods that live for at least that long can be evicted even if their request is within the [MinRecommended...MaxRecommended] range")
	flag.DurationVar(&config.EvictAfterOOMThreshold, "evict-after-oom-threshold", config.EvictAfterOOMThreshold, `The default threshold for evicting or in-place resizing Pods that have OOMed less than evict-after-oom-threshold since start and less than evict-after-oom-threshold ago, if the recommendation would change the Pod's resources.`)
	flag.IntVar(&config.ConcurrentCPUStartupBoostSyncs, "concurrent-cpu-startup-boost-syncs", config.ConcurrentCPUStartupBoostSyncs, "The number of workers processing CPU startup boost unboosting concurrently.")

	// These need to happen last. kube_flag.InitFlags() synchronizes and parses
	// flags from the flag package to pflag, so feature gates must be added to
	// pflag before InitFlags() is called.
	klog.InitFlags(nil)
	common.InitLoggingFlags()
	features.MutableFeatureGate.AddFlag(pflag.CommandLine)
	kube_flag.InitFlags()

	ValidateUpdaterConfig(config)

	return config
}

// ValidateUpdaterConfig performs validation of the updater flags
func ValidateUpdaterConfig(config *UpdaterConfig) {
	// TODO (omerap12): fill validation to all updater config flags.
	if config.ConcurrentCPUStartupBoostSyncs <= 0 {
		klog.ErrorS(nil, "--concurrent-cpu-startup-boost-syncs should be positive")
		klog.FlushAndExit(klog.ExitFlushTimeout, 1)
	}
	common.ValidateCommonConfig(config.CommonFlags)

	if config.AdmissionControllerStatusLeaseTimeout <= 0 {
		klog.ErrorS(nil, "--admission-controller-status-lease-timeout must be positive.")
		klog.FlushAndExit(klog.ExitFlushTimeout, 1)
	}

	if config.InPlaceDeferredResizeTimeout <= 0 {
		klog.ErrorS(nil, "--in-place-deferred-resize-timeout must be positive.")
		klog.FlushAndExit(klog.ExitFlushTimeout, 1)
	}

	if config.InPlaceResizeTimeout <= 0 {
		klog.ErrorS(nil, "--in-place-resize-timeout must be positive.")
		klog.FlushAndExit(klog.ExitFlushTimeout, 1)
	}
}
