/*
Copyright 2025 The Kubernetes Authors.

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

package features

import (
	"k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/apimachinery/pkg/util/version"
	"k8s.io/component-base/featuregate"

	"k8s.io/autoscaler/vertical-pod-autoscaler/common"
)

const (
	// Every feature gate should add method here following this template:
	//
	// // alpha: v1.X
	// // components: admission-controller, recommender, updater
	//
	// MyFeature featuregate.Feature = "MyFeature".
	//
	// Feature gates should be listed in alphabetical, case-sensitive
	// (upper before any lower case character) order. This reduces the risk
	// of code conflicts because changes are more likely to be scattered
	// across the file.
	//
	// In each feature gate description, you must specify "components".
	// The feature must be enabled by the --feature-gates argument on each listed component.

	// alpha: v1.7.0
	// components: admission-controller, updater

	// CPUStartupBoost enables the CPU startup boost feature.
	CPUStartupBoost featuregate.Feature = "CPUStartupBoost"

	// alpha: v1.9.0
	// components: admission-controller, recommender, updater

	// ExtraNodeAllocatableResources makes VPA take the extra node allocatable
	// resources of a pod into account (pod.status.extraNodeAllocatableResources,
	// KEP-5517), see "DRA Node Allocatable Resources" in docs/features.md.
	// Requires the DRANodeAllocatableResources feature gate to be enabled on the cluster.
	ExtraNodeAllocatableResources featuregate.Feature = "ExtraNodeAllocatableResources"

	// alpha: v1.5.0
	// components: admission-controller, recommender, updater

	// PerVPAConfig enables the ability to specify component-specific configuration
	// parameters at the individual VPA object level. This allows for different
	// optimization strategies to be applied to different workloads within the
	// same cluster.
	PerVPAConfig featuregate.Feature = "PerVPAConfig"

	// alpha: v1.7.0
	// components: admission-controller, updater

	// InPlace enables the InPlace update mode to be used.
	// Requires KEP-1287 InPlacePodVerticalScaling feature-gate to be enabled on the cluster.
	InPlace featuregate.Feature = "InPlace"

	// alpha: v1.9.0
	// components: admission-controller, recommender, updater

	// VPAInitialDelay enables the updatePolicy.initialDelaySeconds field, which
	// delays actuation of recommendations for a period after the VPA is created.
	VPAInitialDelay featuregate.Feature = "VPAInitialDelay"
)

// MutableFeatureGate is a mutable, versioned, global FeatureGate.
var MutableFeatureGate featuregate.MutableVersionedFeatureGate = featuregate.NewFeatureGate()

// Enabled is a helper function for MutableFeatureGate.Enabled(f)
func Enabled(f featuregate.Feature) bool {
	return MutableFeatureGate.Enabled(f)
}

func init() {
	// set the emulation version to align with VPA versioning system
	runtime.Must(MutableFeatureGate.SetEmulationVersion(version.MustParse(common.VerticalPodAutoscalerVersion())))
	runtime.Must(MutableFeatureGate.AddVersioned(defaultVersionedFeatureGates))
}
