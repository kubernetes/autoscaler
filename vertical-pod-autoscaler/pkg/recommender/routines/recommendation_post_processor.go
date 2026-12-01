/*
Copyright 2022 The Kubernetes Authors.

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

package routines

import (
	vpa_types "k8s.io/autoscaler/vertical-pod-autoscaler/pkg/apis/autoscaling.k8s.io/v1"
)

// RecommendationPostProcessor can amend the recommendation according to the defined policies
type RecommendationPostProcessor interface {
	Process(vpa *vpa_types.VerticalPodAutoscaler, recommendation *vpa_types.RecommendedPodResources) *vpa_types.RecommendedPodResources
}

// inPlacePostProcessor is an optional internal interface implemented by
// post-processors that treat input ResourceList maps as immutable
// (copy-on-write) and may reuse unchanged ResourceList maps from prevRec.
type inPlacePostProcessor interface {
	processOwned(
		vpa *vpa_types.VerticalPodAutoscaler,
		recommendation *vpa_types.RecommendedPodResources,
		prevRec *vpa_types.RecommendedPodResources,
		humanizeMemory bool,
	) *vpa_types.RecommendedPodResources
}
