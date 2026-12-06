/*
Copyright 2018 The Kubernetes Authors.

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
	"k8s.io/autoscaler/vertical-pod-autoscaler/pkg/recommender/model"
	api_utils "k8s.io/autoscaler/vertical-pod-autoscaler/pkg/utils/vpa"
)

// GetContainerNameToAggregateStateMap returns ContainerNameToAggregateStateMap for pods.
func GetContainerNameToAggregateStateMap(vpa *model.Vpa) model.ContainerNameToAggregateStateMap {
	containerNameToAggregateStateMap := vpa.AggregateStateByContainerName()
	filteredContainerNameToAggregateStateMap := make(model.ContainerNameToAggregateStateMap, len(containerNameToAggregateStateMap))

	for containerName, aggregatedContainerState := range containerNameToAggregateStateMap {
		containerResourcePolicy := api_utils.GetContainerResourcePolicy(containerName, vpa.ResourcePolicy)
		autoscalingDisabled := containerResourcePolicy != nil && containerResourcePolicy.Mode != nil &&
			*containerResourcePolicy.Mode == vpa_types.ContainerScalingModeOff
		if !autoscalingDisabled {
			aggregatedContainerState.UpdateFromPolicy(containerResourcePolicy)
			filteredContainerNameToAggregateStateMap[containerName] = aggregatedContainerState
		}
	}
	return filteredContainerNameToAggregateStateMap
}

// getContainerNameToAggregateStateMapWithScratch builds the policy-filtered
// container aggregation map for vpa using the caller's reusable per-worker
// scratch space. The returned map and entries are valid until the next call
// with the same scratch instance and must be treated as read-only.
func getContainerNameToAggregateStateMapWithScratch(vpa *model.Vpa, scratch *model.AggregateStateScratch) model.ContainerNameToAggregateStateMap {
	if scratch == nil {
		return GetContainerNameToAggregateStateMap(vpa)
	}
	return vpa.AggregateStateByContainerNameForPolicyWithScratch(scratch)
}

func getContainerNameToAggregateStateEntriesWithScratch(vpa *model.Vpa, scratch *model.AggregateStateScratch) []model.AggregateStateEntry {
	if scratch == nil {
		scratch = model.NewAggregateStateScratch()
	}
	return vpa.AggregateStateEntriesForPolicyWithScratch(scratch)
}
