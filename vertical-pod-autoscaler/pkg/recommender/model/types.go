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

package model

import (
	"errors"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/klog/v2"

	vpa_api_util "k8s.io/autoscaler/vertical-pod-autoscaler/pkg/utils/vpa"
)

// ResourceName represents the name of the resource monitored by recommender.
type ResourceName string

// ResourceAmount represents quantity of a certain resource within a container.
// Note this keeps CPU in millicores (which is not a standard unit in APIs)
// and memory in bytes.
// Allowed values are in the range from 0 to MaxResourceAmount.
type ResourceAmount int64

// Resources is a map from resource name to the corresponding ResourceAmount.
type Resources map[ResourceName]ResourceAmount

const (
	// ResourceCPU represents CPU in millicores (1core = 1000millicores).
	ResourceCPU ResourceName = "cpu"
	// ResourceMemory represents memory, in bytes. (500Gi = 500GiB = 500 * 1024 * 1024 * 1024).
	ResourceMemory ResourceName = "memory"
	// MaxResourceAmount is the maximum allowed value of resource amount.
	MaxResourceAmount = ResourceAmount(1e14)
)

// CPUAmountFromCores converts CPU cores to a ResourceAmount.
func CPUAmountFromCores(cores float64) ResourceAmount {
	return resourceAmountFromFloat(cores * 1000.0)
}

// CoresFromCPUAmount converts ResourceAmount to number of cores expressed as float64.
func CoresFromCPUAmount(cpuAmount ResourceAmount) float64 {
	return float64(cpuAmount) / 1000.0
}

// QuantityFromCPUAmount converts CPU ResourceAmount to a resource.Quantity.
func QuantityFromCPUAmount(cpuAmount ResourceAmount) resource.Quantity {
	return *resource.NewScaledQuantity(int64(cpuAmount), -3)
}

// MemoryAmountFromBytes converts memory bytes to a ResourceAmount.
func MemoryAmountFromBytes(bytes float64) ResourceAmount {
	return resourceAmountFromFloat(bytes)
}

// BytesFromMemoryAmount converts ResourceAmount to number of bytes expressed as float64.
func BytesFromMemoryAmount(memoryAmount ResourceAmount) float64 {
	return float64(memoryAmount)
}

// QuantityFromMemoryAmount converts memory ResourceAmount to a resource.Quantity.
func QuantityFromMemoryAmount(memoryAmount ResourceAmount) resource.Quantity {
	return *resource.NewQuantity(int64(memoryAmount), resource.BinarySI)
}

// ScaleResource returns the resource amount multiplied by a given factor.
func ScaleResource(amount ResourceAmount, factor float64) ResourceAmount {
	return resourceAmountFromFloat(float64(amount) * factor)
}

// CPUQuantityFromAmount formats a CPU ResourceAmount into a resource.Quantity
// applying optional millicore rounding identically to ResourcesAsResourceList.
func CPUQuantityFromAmount(resourceAmount ResourceAmount, roundCPUMillicores int) resource.Quantity {
	if roundCPUMillicores != 1 && resourceAmount != 0 {
		roundedValues, err := RoundUpToScale(resourceAmount, roundCPUMillicores)
		if err != nil {
			if klog.V(4).Enabled() {
				klog.V(4).InfoS("Error rounding CPU value; leaving unchanged", "rawValue", resourceAmount, "scale", roundCPUMillicores, "error", err)
			}
		} else {
			if klog.V(4).Enabled() {
				klog.V(4).InfoS("Successfully rounded CPU value", "rawValue", resourceAmount, "roundedValue", roundedValues)
			}
			resourceAmount = roundedValues
		}
	}
	return QuantityFromCPUAmount(resourceAmount)
}

// MemoryQuantityFromAmount formats a memory ResourceAmount into a resource.Quantity
// applying optional byte rounding and humanization identically to ResourcesAsResourceList.
func MemoryQuantityFromAmount(resourceAmount ResourceAmount, humanizeMemory bool, roundMemoryBytes int) resource.Quantity {
	if roundMemoryBytes != 1 && resourceAmount != 0 {
		roundedValues, err := RoundUpToScale(resourceAmount, roundMemoryBytes)
		if err != nil {
			if klog.V(4).Enabled() {
				klog.V(4).InfoS("Error rounding memory value; leaving unchanged", "rawValue", resourceAmount, "scale", roundMemoryBytes, "error", err)
			}
		} else {
			if klog.V(4).Enabled() {
				klog.V(4).InfoS("Successfully rounded memory value", "rawValue", resourceAmount, "roundedValue", roundedValues)
			}
			resourceAmount = roundedValues
		}
	}
	quantity := QuantityFromMemoryAmount(resourceAmount)
	if humanizeMemory && !quantity.IsZero() {
		rawValues := quantity.Value()
		humanizedValue := HumanizeMemoryQuantity(rawValues)
		if klog.V(4).Enabled() {
			klog.V(4).InfoS("DEPRECATED: Converting raw value to humanized value. Use --round-memory-bytes instead.", "rawValue", rawValues, "humanizedValue", humanizedValue)
		}
		quantity = resource.MustParse(humanizedValue)
	}
	return quantity
}

// ResourceQuantitiesFromAmounts computes formatted CPU and memory quantities on the stack
// without allocating a corev1.ResourceList map.
func ResourceQuantitiesFromAmounts(hasCPU bool, cpuAmount ResourceAmount, hasMem bool, memAmount ResourceAmount, humanizeMemory bool, roundCPUMillicores, roundMemoryBytes int) (cpuQ, memQ resource.Quantity) {
	if hasCPU {
		cpuQ = CPUQuantityFromAmount(cpuAmount, roundCPUMillicores)
	}
	if hasMem {
		memQ = MemoryQuantityFromAmount(memAmount, humanizeMemory, roundMemoryBytes)
	}
	return cpuQ, memQ
}

func quantityMatchesForReuse(existing, want resource.Quantity) bool {
	if existing == want {
		return true
	}
	if existing.Format != want.Format || existing.Cmp(want) != 0 {
		return false
	}
	return existing.String() == want.String()
}

// ResourceListMatchesQuantities returns true iff list is a non-nil ResourceList
// containing the exact specified CPU and memory quantities with matching formats
// and string representations.
func ResourceListMatchesQuantities(list corev1.ResourceList, hasCPU bool, cpuQ resource.Quantity, hasMem bool, memQ resource.Quantity) bool {
	if list == nil {
		return false
	}
	expectedLen := 0
	if hasCPU {
		expectedLen++
	}
	if hasMem {
		expectedLen++
	}
	if len(list) != expectedLen {
		return false
	}
	if hasCPU {
		q, ok := list[corev1.ResourceCPU]
		if !ok || !quantityMatchesForReuse(q, cpuQ) {
			return false
		}
	}
	if hasMem {
		q, ok := list[corev1.ResourceMemory]
		if !ok || !quantityMatchesForReuse(q, memQ) {
			return false
		}
	}
	return true
}

// BuildResourceListFromQuantities allocates a tightly sized corev1.ResourceList
// populated with the provided CPU and/or memory quantities.
func BuildResourceListFromQuantities(hasCPU bool, cpuQ resource.Quantity, hasMem bool, memQ resource.Quantity) corev1.ResourceList {
	size := 0
	if hasCPU {
		size++
	}
	if hasMem {
		size++
	}
	result := make(corev1.ResourceList, size)
	if hasCPU {
		result[corev1.ResourceCPU] = cpuQ
	}
	if hasMem {
		result[corev1.ResourceMemory] = memQ
	}
	return result
}

// BuildResourceListFromAmounts converts CPU and memory ResourceAmounts directly into
// a corev1.ResourceList without an intermediate model.Resources map.
func BuildResourceListFromAmounts(hasCPU bool, cpuAmount ResourceAmount, hasMem bool, memAmount ResourceAmount, humanizeMemory bool, roundCPUMillicores, roundMemoryBytes int) corev1.ResourceList {
	cpuQ, memQ := ResourceQuantitiesFromAmounts(hasCPU, cpuAmount, hasMem, memAmount, humanizeMemory, roundCPUMillicores, roundMemoryBytes)
	return BuildResourceListFromQuantities(hasCPU, cpuQ, hasMem, memQ)
}

// InternResourceListFromQuantities returns a shared read-only corev1.ResourceList
// for the given optional CPU and memory quantities. Callers must not mutate it.
func InternResourceListFromQuantities(hasCPU bool, cpu resource.Quantity, hasMem bool, mem resource.Quantity) corev1.ResourceList {
	return vpa_api_util.InternResourceListFromQuantities(hasCPU, cpu, hasMem, mem)
}

// ResourcesAsResourceList converts internal Resources representation to ResourcesList.
func ResourcesAsResourceList(resources Resources, humanizeMemory bool, roundCPUMillicores, roundMemoryBytes int) corev1.ResourceList {
	result := make(corev1.ResourceList, len(resources))
	for key, resourceAmount := range resources {
		switch key {
		case ResourceCPU:
			result[corev1.ResourceCPU] = CPUQuantityFromAmount(resourceAmount, roundCPUMillicores)
		case ResourceMemory:
			result[corev1.ResourceMemory] = MemoryQuantityFromAmount(resourceAmount, humanizeMemory, roundMemoryBytes)
		default:
			klog.ErrorS(nil, "Cannot translate resource name", "resourceName", key)
		}
	}
	return result
}

// ResourceNamesApiToModel converts an array of resource names expressed in API types into model types.
func ResourceNamesApiToModel(resources []corev1.ResourceName) *[]ResourceName {
	result := make([]ResourceName, 0, len(resources))
	for _, resource := range resources {
		switch resource {
		case corev1.ResourceCPU:
			result = append(result, ResourceCPU)
		case corev1.ResourceMemory:
			result = append(result, ResourceMemory)
		default:
			klog.ErrorS(nil, "Cannot translate resource name", "resourceName", resource)
			continue
		}
	}
	return &result
}

// ResourceAmountMax returns the larger of two resource amounts.
func ResourceAmountMax(amount1, amount2 ResourceAmount) ResourceAmount {
	if amount1 > amount2 {
		return amount1
	}
	return amount2
}

func resourceAmountFromFloat(amount float64) ResourceAmount {
	if amount > float64(MaxResourceAmount) {
		return MaxResourceAmount
	}

	if amount < 0 {
		amount = 0
	}

	return ResourceAmount(amount)
}

// HumanizeMemoryQuantity converts raw bytes to human-readable string using binary units (KiB, MiB, GiB, TiB) with two decimal places.
func HumanizeMemoryQuantity(bytes int64) string {
	//nolint:revive // local unit constants use conventional KiB/MiB/GiB/TiB names
	const (
		KiB = 1024
		MiB = 1024 * KiB
		GiB = 1024 * MiB
		TiB = 1024 * GiB
	)

	switch {
	case bytes >= TiB:
		return fmt.Sprintf("%.2fTi", float64(bytes)/float64(TiB))
	case bytes >= GiB:
		return fmt.Sprintf("%.2fGi", float64(bytes)/float64(GiB))
	case bytes >= MiB:
		return fmt.Sprintf("%.2fMi", float64(bytes)/float64(MiB))
	case bytes >= KiB:
		return fmt.Sprintf("%.2fKi", float64(bytes)/float64(KiB))
	default:
		return fmt.Sprintf("%d", bytes)
	}
}

// RoundUpToScale rounds the value to the nearest multiple of scale, rounding up
func RoundUpToScale(value ResourceAmount, scale int) (ResourceAmount, error) {
	if scale <= 0 {
		return value, errors.New("scale must be greater than zero")
	}
	if scale == 1 || value == 0 {
		return value, nil
	}
	scale64 := int64(scale)
	v := int64(value)
	if v > 0 {
		rem := v % scale64
		if rem == 0 {
			return value, nil
		}
		return ResourceAmount(v + (scale64 - rem)), nil
	}
	return ResourceAmount((v / scale64) * scale64), nil
}

// PodID contains information needed to identify a Pod within a cluster.
type PodID struct {
	// Namespaces where the Pod is defined.
	Namespace string
	// PodName is the name of the pod unique within a namespace.
	PodName string
}

// ContainerID contains information needed to identify a Container within a cluster.
type ContainerID struct {
	PodID
	// ContainerName is the name of the container, unique within a pod.
	ContainerName string
}

// VpaID contains information needed to identify a VPA API object within a cluster.
type VpaID struct {
	Namespace string
	VpaName   string
}
