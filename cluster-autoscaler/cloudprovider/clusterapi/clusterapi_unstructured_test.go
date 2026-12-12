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

package clusterapi

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	authv1 "k8s.io/api/authorization/v1"
	v1 "k8s.io/api/core/v1"
	resourceapi "k8s.io/api/resource/v1"
	storagev1 "k8s.io/api/storage/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	utilfeature "k8s.io/apiserver/pkg/util/feature"
	clientgotesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/cache"
	"k8s.io/dynamic-resource-allocation/cel"
	"k8s.io/dynamic-resource-allocation/structured"
	"k8s.io/kubernetes/pkg/scheduler/framework/plugins/dynamicresources"
	plfeature "k8s.io/kubernetes/pkg/scheduler/framework/plugins/feature"
	"k8s.io/utils/ptr"
)

const (
	cpuStatusKey             = "cpu"
	memoryStatusKey          = "memory"
	nvidiaGpuStatusKey       = "nvidia.com/gpu"
	architectureStatusKey    = "architecture"
	operatingSystemStatusKey = "operatingSystem"

	arm64 = "arm64"
	linux = "linux"
)

func TestSetSize(t *testing.T) {
	initialReplicas := 1
	updatedReplicas := 5
	finalReplicas := 0

	test := func(t *testing.T, testConfig *TestConfig) {
		controller := NewTestMachineController(t)
		defer controller.Stop()
		controller.AddTestConfigs(testConfig)

		testResource := testConfig.machineSet
		if testConfig.machineDeployment != nil {
			testResource = testConfig.machineDeployment
		}

		sr, err := newUnstructuredScalableResource(controller.machineController, testResource)
		if err != nil {
			t.Fatal(err)
		}

		gvr, err := sr.GroupVersionResource()
		if err != nil {
			t.Fatal(err)
		}

		// First update to updatedReplicas
		err = sr.SetSize(updatedReplicas)
		if err != nil {
			t.Fatal(err)
		}

		s, err := sr.controller.managementScaleClient.Scales(testResource.GetNamespace()).
			Get(context.TODO(), gvr.GroupResource(), testResource.GetName(), metav1.GetOptions{})
		if err != nil {
			t.Fatalf("error getting scale subresource: %v", err)
		}

		if s.Spec.Replicas != int32(updatedReplicas) {
			t.Errorf("expected %v, got: %v", updatedReplicas, s.Spec.Replicas)
		}

		replicas, found, err := unstructured.NestedInt64(sr.unstructured.Object, "spec", "replicas")
		if err != nil {
			t.Fatal(err)
		}
		if !found {
			t.Fatal("replicas = 0")
		}
		if replicas != int64(updatedReplicas) {
			t.Errorf("expected %v, got: %v", updatedReplicas, replicas)
		}

		// Second update to finalReplicas
		err = sr.SetSize(finalReplicas)
		if err != nil {
			t.Fatal(err)
		}

		s, err = sr.controller.managementScaleClient.Scales(testResource.GetNamespace()).
			Get(context.TODO(), gvr.GroupResource(), testResource.GetName(), metav1.GetOptions{})
		if err != nil {
			t.Fatalf("error getting scale subresource: %v", err)
		}

		if s.Spec.Replicas != int32(finalReplicas) {
			t.Errorf("expected %v, got: %v", finalReplicas, s.Spec.Replicas)
		}

		replicas, found, err = unstructured.NestedInt64(sr.unstructured.Object, "spec", "replicas")
		if err != nil {
			t.Fatal(err)
		}
		if !found {
			t.Fatal("replicas = 0")
		}
		if replicas != int64(finalReplicas) {
			t.Errorf("expected %v, got: %v", finalReplicas, replicas)
		}
	}

	annotations := map[string]string{
		nodeGroupMinSizeAnnotationKey: "0",
		nodeGroupMaxSizeAnnotationKey: "10",
	}
	t.Run("MachineSet", func(t *testing.T) {
		testConfig := NewTestConfigBuilder().
			ForMachineSet().
			WithNodeCount(initialReplicas).
			WithAnnotations(annotations).
			Build()
		test(t, testConfig)
	})

	t.Run("MachineDeployment", func(t *testing.T) {
		testConfig := NewTestConfigBuilder().
			ForMachineDeployment().
			WithNodeCount(initialReplicas).
			WithAnnotations(annotations).
			Build()
		test(t, testConfig)
	})

	// Simulates the scenario where a user lowers the maxSize annotation
	// below the current replica count. SetSize must allow decreasing
	// replicas even though the target is still above maxSize.
	scaleDownAboveMaxTest := func(t *testing.T, testConfig *TestConfig) {
		controller := NewTestMachineController(t)
		defer controller.Stop()
		controller.AddTestConfigs(testConfig)

		testResource := testConfig.machineSet
		if testConfig.machineDeployment != nil {
			testResource = testConfig.machineDeployment
		}

		sr, err := newUnstructuredScalableResource(controller.machineController, testResource)
		if err != nil {
			t.Fatal(err)
		}

		// Lower maxSize below current replicas
		sr.maxSize = 2

		// Scale down by 1: desired (3) is still above maxSize (2) but
		// below current (4), so this must succeed.
		err = sr.SetSize(3)
		if err != nil {
			t.Fatalf("expected SetSize to succeed when scaling down toward maxSize, got: %v", err)
		}

		// Scale down to maxSize must also succeed.
		err = sr.SetSize(2)
		if err != nil {
			t.Fatalf("expected SetSize to succeed when scaling down to maxSize, got: %v", err)
		}

		// Scale up above maxSize must still fail.
		err = sr.SetSize(3)
		if err == nil {
			t.Fatal("expected SetSize to fail when scaling up above maxSize")
		}
	}

	scaleDownAboveMaxAnnotations := map[string]string{
		nodeGroupMinSizeAnnotationKey: "0",
		nodeGroupMaxSizeAnnotationKey: "10",
	}
	t.Run("ScaleDownWhenAboveMax/MachineSet", func(t *testing.T) {
		testConfig := NewTestConfigBuilder().
			ForMachineSet().
			WithNodeCount(4).
			WithAnnotations(scaleDownAboveMaxAnnotations).
			Build()
		scaleDownAboveMaxTest(t, testConfig)
	})

	t.Run("ScaleDownWhenAboveMax/MachineDeployment", func(t *testing.T) {
		testConfig := NewTestConfigBuilder().
			ForMachineDeployment().
			WithNodeCount(4).
			WithAnnotations(scaleDownAboveMaxAnnotations).
			Build()
		scaleDownAboveMaxTest(t, testConfig)
	})
}

func TestReplicas(t *testing.T) {
	initialReplicas := 1
	updatedReplicas := 5

	test := func(t *testing.T, testConfig *TestConfig) {
		controller := NewTestMachineController(t)
		defer controller.Stop()
		controller.AddTestConfigs(testConfig)

		testResource := testConfig.machineSet
		if testConfig.machineDeployment != nil {
			testResource = testConfig.machineDeployment
		}

		sr, err := newUnstructuredScalableResource(controller.machineController, testResource)
		if err != nil {
			t.Fatal(err)
		}

		gvr, err := sr.GroupVersionResource()
		if err != nil {
			t.Fatal(err)
		}

		i, err := sr.Replicas()
		if err != nil {
			t.Fatal(err)
		}

		if i != initialReplicas {
			t.Errorf("expected %v, got: %v", initialReplicas, i)
		}

		// fetch and update machineSet
		s, err := sr.controller.managementScaleClient.Scales(testResource.GetNamespace()).
			Get(context.TODO(), gvr.GroupResource(), testResource.GetName(), metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}

		s.Spec.Replicas = int32(updatedReplicas)

		ch := make(chan error)
		checkDone := func(obj interface{}) (bool, error) {
			u, ok := obj.(*unstructured.Unstructured)
			if !ok {
				return false, nil
			}
			sr, err := newUnstructuredScalableResource(controller.machineController, u)
			if err != nil {
				return true, err
			}
			i, err := sr.Replicas()
			if err != nil {
				return true, err
			}
			if i != updatedReplicas {
				return true, fmt.Errorf("expected %v, got: %v", updatedReplicas, i)
			}
			return true, nil
		}
		handler := cache.ResourceEventHandlerFuncs{
			AddFunc: func(obj interface{}) {
				match, err := checkDone(obj)
				if match {
					ch <- err
				}
			},
			UpdateFunc: func(oldObj, newObj interface{}) {
				match, err := checkDone(newObj)
				if match {
					ch <- err
				}
			},
		}

		if _, err := controller.machineSetInformer.Informer().AddEventHandler(handler); err != nil {
			t.Fatal(err)
		}
		if _, err := controller.machineDeploymentInformer.Informer().AddEventHandler(handler); err != nil {
			t.Fatal(err)
		}

		_, err = sr.controller.managementScaleClient.Scales(testResource.GetNamespace()).
			Update(context.TODO(), gvr.GroupResource(), s, metav1.UpdateOptions{})
		if err != nil {
			t.Fatal(err)
		}

		lastErr := fmt.Errorf("no updates received yet")
		for lastErr != nil {
			select {
			case err = <-ch:
				lastErr = err
			case <-time.After(1 * time.Second):
				t.Fatal(fmt.Errorf("timeout while waiting for update. Last error was: %v", lastErr))
			}
		}
	}

	t.Run("MachineSet", func(t *testing.T) {
		testConfig := NewTestConfigBuilder().
			ForMachineSet().
			WithNodeCount(initialReplicas).
			Build()
		test(t, testConfig)
	})

	t.Run("MachineDeployment", func(t *testing.T) {
		testConfig := NewTestConfigBuilder().
			ForMachineDeployment().
			WithNodeCount(initialReplicas).
			Build()
		test(t, testConfig)
	})
}

func TestSetSizeAndReplicas(t *testing.T) {
	initialReplicas := 1
	updatedReplicas := 5

	test := func(t *testing.T, testConfig *TestConfig) {
		controller := NewTestMachineController(t)
		defer controller.Stop()
		controller.AddTestConfigs(testConfig)

		testResource := testConfig.machineSet
		if testConfig.machineDeployment != nil {
			testResource = testConfig.machineDeployment
		}

		sr, err := newUnstructuredScalableResource(controller.machineController, testResource)
		if err != nil {
			t.Fatal(err)
		}

		i, err := sr.Replicas()
		if err != nil {
			t.Fatal(err)
		}

		if i != initialReplicas {
			t.Errorf("expected %v, got: %v", initialReplicas, i)
		}

		err = sr.SetSize(updatedReplicas)
		if err != nil {
			t.Fatal(err)
		}

		i, err = sr.Replicas()
		if err != nil {
			t.Fatal(err)
		}

		if i != updatedReplicas {
			t.Errorf("expected %v, got: %v", updatedReplicas, i)
		}
	}

	annotations := map[string]string{
		nodeGroupMinSizeAnnotationKey: "1",
		nodeGroupMaxSizeAnnotationKey: "10",
	}

	t.Run("MachineSet", func(t *testing.T) {
		testConfig := NewTestConfigBuilder().
			ForMachineSet().
			WithNodeCount(initialReplicas).
			WithAnnotations(annotations).
			Build()
		test(t, testConfig)
	})

	t.Run("MachineDeployment", func(t *testing.T) {
		testConfig := NewTestConfigBuilder().
			ForMachineDeployment().
			WithNodeCount(initialReplicas).
			WithAnnotations(annotations).
			Build()
		test(t, testConfig)
	})
}

func TestAnnotations(t *testing.T) {
	cpuQuantity := resource.MustParse("2")
	memQuantity := resource.MustParse("1024Mi")
	diskQuantity := resource.MustParse("100Gi")
	gpuQuantity := resource.MustParse("1")
	maxPodsQuantity := resource.MustParse("42")
	expectedTaints := []v1.Taint{{Key: "key1", Effect: v1.TaintEffectNoSchedule, Value: "value1"}, {Key: "key2", Effect: v1.TaintEffectNoExecute, Value: "value2"}}
	testNodeName := "test-node"
	draDriver := "test-driver"
	expectedResourceSlice := &resourceapi.ResourceSlice{
		ObjectMeta: metav1.ObjectMeta{
			Name: testNodeName + "-" + draDriver,
		},
		Spec: resourceapi.ResourceSliceSpec{
			Driver:   draDriver,
			NodeName: &testNodeName,
			Pool: resourceapi.ResourcePool{
				Name:               testNodeName,
				ResourceSliceCount: 1,
			},
			Devices: []resourceapi.Device{
				{
					Name: "gpu-0",
					Attributes: map[resourceapi.QualifiedName]resourceapi.DeviceAttribute{
						"type": {
							StringValue: ptr.To(GpuDeviceType),
						},
					},
				},
			},
		},
	}
	annotations := map[string]string{
		cpuKey:          cpuQuantity.String(),
		memoryKey:       memQuantity.String(),
		diskCapacityKey: diskQuantity.String(),
		gpuCountKey:     gpuQuantity.String(),
		maxPodsKey:      maxPodsQuantity.String(),
		taintsKey:       "key1=value1:NoSchedule,key2=value2:NoExecute",
		labelsKey:       "key3=value3,key4=value4,key5=value5",
		draDriverKey:    draDriver,
	}

	test := func(t *testing.T, testConfig *TestConfig, testResource *unstructured.Unstructured) {
		controller := NewTestMachineController(t)
		defer controller.Stop()
		controller.AddTestConfigs(testConfig)

		sr, err := newUnstructuredScalableResource(controller.machineController, testResource)
		if err != nil {
			t.Fatal(err)
		}

		if cpu, err := sr.InstanceCPUCapacityAnnotation(); err != nil {
			t.Fatal(err)
		} else if cpuQuantity.Cmp(cpu) != 0 {
			t.Errorf("expected %v, got %v", cpuQuantity, cpu)
		}

		if mem, err := sr.InstanceMemoryCapacityAnnotation(); err != nil {
			t.Fatal(err)
		} else if memQuantity.Cmp(mem) != 0 {
			t.Errorf("expected %v, got %v", memQuantity, mem)
		}

		if disk, err := sr.InstanceEphemeralDiskCapacityAnnotation(); err != nil {
			t.Fatal(err)
		} else if diskQuantity.Cmp(disk) != 0 {
			t.Errorf("expected %v, got %v", diskQuantity, disk)
		}

		if gpu, err := sr.InstanceGPUCapacityAnnotation(); err != nil {
			t.Fatal(err)
		} else if gpuQuantity.Cmp(gpu) != 0 {
			t.Errorf("expected %v, got %v", gpuQuantity, gpu)
		}

		if maxPods, err := sr.InstanceMaxPodsCapacityAnnotation(); err != nil {
			t.Fatal(err)
		} else if maxPodsQuantity.Cmp(maxPods) != 0 {
			t.Errorf("expected %v, got %v", maxPodsQuantity, maxPods)
		}

		if resourceSlices, err := sr.InstanceResourceSlices(testNodeName); err != nil {
			t.Fatal(err)
		} else {
			for _, resourceslice := range resourceSlices {
				assert.Equal(t, expectedResourceSlice, resourceslice)
			}
		}

		taints := sr.Taints()
		assert.Equal(t, expectedTaints, taints)

		labels := sr.Labels()
		assert.Len(t, labels, 3)
		assert.Equal(t, "value3", labels["key3"])
		assert.Equal(t, "value4", labels["key4"])
		assert.Equal(t, "value5", labels["key5"])
	}

	t.Run("MachineSet", func(t *testing.T) {
		testConfig := NewTestConfigBuilder().
			ForMachineSet().
			WithNodeCount(1).
			WithAnnotations(annotations).
			Build()
		test(t, testConfig, testConfig.machineSet)
	})

	t.Run("MachineDeployment", func(t *testing.T) {
		testConfig := NewTestConfigBuilder().
			ForMachineDeployment().
			WithNodeCount(1).
			WithAnnotations(annotations).
			Build()
		test(t, testConfig, testConfig.machineDeployment)
	})
}

// fakeDeviceClassLister is the minimal structured.DeviceClassLister needed to
// drive the DRA allocator in TestInstanceResourceSlicesAreAllocatable.
type fakeDeviceClassLister struct {
	classes []*resourceapi.DeviceClass
}

func (f fakeDeviceClassLister) List() ([]*resourceapi.DeviceClass, error) {
	return f.classes, nil
}

func (f fakeDeviceClassLister) Get(className string) (*resourceapi.DeviceClass, error) {
	for _, class := range f.classes {
		if class.Name == className {
			return class, nil
		}
	}
	return nil, fmt.Errorf("device class %q not found", className)
}

// TODO: Move this allocator validation to a shared test helper or centralized
// template validation once one exists, rather than duplicating it across providers.
// See #7799.
// TestInstanceResourceSlicesAreAllocatable is a regression test for #10199.
// It feeds the ResourceSlice(s) returned by InstanceResourceSlices into the
// real DRA structured allocator (k8s.io/dynamic-resource-allocation/structured)
// and asserts that a matching claim can actually be allocated from them.
//
// Before the #10199 fix, ResourceSliceCount was left at its zero value, so the
// allocator always treated the synthetic pool as incomplete and refused to
// allocate from it, no matter how many devices it advertised. Asserting
// ResourceSliceCount == 1 alone does not catch that: this test additionally
// exercises the same allocator logic the scheduler relies on.
func TestInstanceResourceSlicesAreAllocatable(t *testing.T) {
	testNodeName := "test-node"
	draDriver := "test-driver"
	deviceClassName := "test-class"

	annotations := map[string]string{
		gpuCountKey:  "1",
		draDriverKey: draDriver,
	}

	controller := NewTestMachineController(t)
	defer controller.Stop()
	testConfig := NewTestConfigBuilder().
		ForMachineSet().
		WithNodeCount(1).
		WithAnnotations(annotations).
		Build()
	controller.AddTestConfigs(testConfig)

	sr, err := newUnstructuredScalableResource(controller.machineController, testConfig.machineSet)
	if err != nil {
		t.Fatal(err)
	}

	slices, err := sr.InstanceResourceSlices(testNodeName)
	if err != nil {
		t.Fatal(err)
	}
	if len(slices) != 1 {
		t.Fatalf("expected exactly one generated ResourceSlice, got %d", len(slices))
	}

	node := &v1.Node{ObjectMeta: metav1.ObjectMeta{Name: testNodeName}}
	class := &resourceapi.DeviceClass{ObjectMeta: metav1.ObjectMeta{Name: deviceClassName}}
	claim := &resourceapi.ResourceClaim{
		ObjectMeta: metav1.ObjectMeta{Name: "test-claim", Namespace: "default", UID: "test-claim-uid"},
		Spec: resourceapi.ResourceClaimSpec{
			Devices: resourceapi.DeviceClaim{
				Requests: []resourceapi.DeviceRequest{
					{
						Name: "gpu",
						Exactly: &resourceapi.ExactDeviceRequest{
							DeviceClassName: deviceClassName,
							AllocationMode:  resourceapi.DeviceAllocationModeExactCount,
							Count:           1,
						},
					},
				},
			},
		},
	}

	features := dynamicresources.AllocatorFeatures(
		plfeature.NewSchedulerFeaturesFromGates(utilfeature.DefaultFeatureGate),
	)

	allocator, err := structured.NewAllocator(
		context.Background(),
		features,
		structured.AllocatedState{},
		fakeDeviceClassLister{classes: []*resourceapi.DeviceClass{class}},
		slices,
		cel.NewCache(1, cel.Features{}),
	)
	if err != nil {
		t.Fatalf("failed to construct DRA allocator: %v", err)
	}

	results, err := allocator.Allocate(context.Background(), node, []*resourceapi.ResourceClaim{claim})
	if err != nil {
		t.Fatalf("DRA allocator returned an unexpected error: %v", err)
	}

	// A nil/empty result means the allocator could not satisfy the claim. That is
	// exactly what happens when the synthetic ResourcePool advertises the wrong
	// ResourceSliceCount: the allocator treats the pool as incomplete and refuses
	// to allocate from it, regardless of how many matching devices it contains.
	if len(results) == 0 {
		t.Fatal("DRA allocator could not allocate a device from the ClusterAPI-generated ResourceSlice; the synthetic pool is being treated as incomplete (regression of #10199)")
	}
}

func TestCanScaleFromZero(t *testing.T) {
	testConfigs := []struct {
		name        string
		annotations map[string]string
		capacity    map[string]string
		canScale    bool
	}{
		{
			"can scale from zero",
			map[string]string{
				cpuKey:    "1",
				memoryKey: "1024Mi",
			},
			nil,
			true,
		},
		{
			"with missing CPU info cannot scale from zero",
			map[string]string{
				memoryKey: "1024Mi",
			},
			nil,
			false,
		},
		{
			"with missing Memory info cannot scale from zero",
			map[string]string{
				cpuKey: "1",
			},
			nil,
			false,
		},
		{
			"with no information cannot scale from zero",
			map[string]string{},
			nil,
			false,
		},
		{
			"with capacity in machine template can scale from zero",
			map[string]string{},
			map[string]string{
				cpuStatusKey:    "1",
				memoryStatusKey: "4G",
			},
			true,
		},
		{
			"with missing cpu capacity in machine template cannot scale from zero",
			map[string]string{},
			map[string]string{
				memoryStatusKey: "4G",
			},
			false,
		},
		{
			"with missing memory capacity in machine template cannot scale from zero",
			map[string]string{},
			map[string]string{
				cpuStatusKey: "1",
			},
			false,
		},
		{
			"with both annotations and capacity in machine template can scale from zero",
			map[string]string{
				cpuKey:    "1",
				memoryKey: "1024Mi",
			},
			map[string]string{
				cpuStatusKey:    "1",
				memoryStatusKey: "4G",
			},
			true,
		},
		{
			"with incomplete annotations and capacity in machine template cannot scale from zero",
			map[string]string{
				cpuKey: "1",
			},
			map[string]string{
				nvidiaGpuStatusKey: "1",
			},
			false,
		},
		{
			"with complete information split across annotations and capacity in machine template can scale from zero",
			map[string]string{
				cpuKey: "1",
			},
			map[string]string{
				memoryStatusKey: "4G",
			},
			true,
		},
	}

	for _, tc := range testConfigs {
		testname := fmt.Sprintf("MachineSet %s", tc.name)
		t.Run(testname, func(t *testing.T) {
			msTestConfig := NewTestConfigBuilder().
				ForMachineSet().
				WithNodeCount(1).
				WithAnnotations(tc.annotations).
				WithCapacity(tc.capacity).
				Build()
			controller := NewTestMachineController(t)
			defer controller.Stop()
			controller.AddTestConfigs(msTestConfig)

			testResource := msTestConfig.machineSet

			sr, err := newUnstructuredScalableResource(controller.machineController, testResource)
			if err != nil {
				t.Fatal(err)
			}

			canScale := sr.CanScaleFromZero()
			if canScale != tc.canScale {
				t.Errorf("expected %v, got %v", tc.canScale, canScale)
			}
		})
	}

	for _, tc := range testConfigs {
		testname := fmt.Sprintf("MachineDeployment %s", tc.name)
		t.Run(testname, func(t *testing.T) {
			mdTestConfig := NewTestConfigBuilder().
				ForMachineDeployment().
				WithNodeCount(1).
				WithAnnotations(tc.annotations).
				WithCapacity(tc.capacity).
				Build()
			controller := NewTestMachineController(t)
			defer controller.Stop()
			controller.AddTestConfigs(mdTestConfig)

			testResource := mdTestConfig.machineDeployment

			sr, err := newUnstructuredScalableResource(controller.machineController, testResource)
			if err != nil {
				t.Fatal(err)
			}

			canScale := sr.CanScaleFromZero()
			if canScale != tc.canScale {
				t.Errorf("expected %v, got %v", tc.canScale, canScale)
			}
		})
	}
}

func TestInstanceSystemInfo(t *testing.T) {
	// use a constant capacity as that's necessary for the business logic to consider the resource scalable
	capacity := map[string]string{
		cpuStatusKey:    "1",
		memoryStatusKey: "4G",
	}
	testConfigs := []struct {
		name         string
		nodeInfo     map[string]string
		expectedArch string
		expectedOS   string
	}{
		{
			"with no architecture or operating system in machine template's status' nodeInfo, the system info is empty",
			map[string]string{},
			"",
			"",
		},
		{
			"with architecture in machine template's status' nodeInfo, the system info is filled in the scalable resource",
			map[string]string{
				architectureStatusKey: arm64,
			},
			arm64,
			"",
		},
		{
			"with operating system in machine template's status' nodeInfo, the system info is filled in the scalable resource",
			map[string]string{
				operatingSystemStatusKey: linux,
			},
			"",
			linux,
		},
		{
			"with architecture and operating system in machine template's status' nodeInfo, the system info is filled in the scalable resource",
			map[string]string{
				architectureStatusKey:    arm64,
				operatingSystemStatusKey: linux,
			},
			arm64,
			linux,
		},
	}

	for _, tc := range testConfigs {
		testname := fmt.Sprintf("MachineSet %s", tc.name)
		t.Run(testname, func(t *testing.T) {
			mdTestConfig := NewTestConfigBuilder().
				ForMachineSet().
				WithNodeCount(1).
				WithCapacity(capacity).
				WithNodeInfo(tc.nodeInfo).
				Build()
			controller := NewTestMachineController(t)
			defer controller.Stop()
			controller.AddTestConfigs(mdTestConfig)

			testResource := mdTestConfig.machineSet

			sr, err := newUnstructuredScalableResource(controller.machineController, testResource)
			if err != nil {
				t.Fatal(err)
			}

			sysInfo := sr.InstanceSystemInfo()
			if sysInfo.Architecture != tc.expectedArch {
				t.Errorf("expected architecture %s, got %s", tc.nodeInfo[architectureStatusKey], sysInfo.Architecture)
			}
			if sysInfo.OperatingSystem != tc.expectedOS {
				t.Errorf("expected operating system %s, got %s", tc.nodeInfo[operatingSystemStatusKey], sysInfo.OperatingSystem)
			}
		})
	}

	for _, tc := range testConfigs {
		testname := fmt.Sprintf("MachineDeployment %s", tc.name)
		t.Run(testname, func(t *testing.T) {
			mdTestConfig := NewTestConfigBuilder().
				ForMachineDeployment().
				WithNodeCount(1).
				WithCapacity(capacity).
				WithNodeInfo(tc.nodeInfo).
				Build()
			controller := NewTestMachineController(t)
			defer controller.Stop()
			controller.AddTestConfigs(mdTestConfig)

			testResource := mdTestConfig.machineDeployment

			sr, err := newUnstructuredScalableResource(controller.machineController, testResource)
			if err != nil {
				t.Fatal(err)
			}

			sysInfo := sr.InstanceSystemInfo()
			if sysInfo.Architecture != tc.expectedArch {
				t.Errorf("expected architecture %s, got %s", tc.nodeInfo[architectureStatusKey], sysInfo.Architecture)
			}

			if sysInfo.OperatingSystem != tc.expectedOS {
				t.Errorf("expected operating system %s, got %s", tc.nodeInfo[operatingSystemStatusKey], sysInfo.OperatingSystem)
			}
		})
	}
}

func TestParseCSIDriverAnnotation(t *testing.T) {
	for _, tc := range []struct {
		description   string
		annotationVal string
		expected      []storagev1.CSINodeDriver
	}{
		{
			description:   "empty string",
			annotationVal: "",
			expected:      []storagev1.CSINodeDriver{},
		},
		{
			description:   "single valid driver",
			annotationVal: "ebs.csi.aws.com=25",
			expected: []storagev1.CSINodeDriver{
				{
					Name: "ebs.csi.aws.com",
					Allocatable: &storagev1.VolumeNodeResources{
						Count: ptr.To(int32(25)),
					},
				},
			},
		},
		{
			description:   "multiple valid drivers",
			annotationVal: "ebs.csi.aws.com=25,efs.csi.aws.com=16,disk.csi.azure.com=16",
			expected: []storagev1.CSINodeDriver{
				{
					Name: "ebs.csi.aws.com",
					Allocatable: &storagev1.VolumeNodeResources{
						Count: ptr.To(int32(25)),
					},
				},
				{
					Name: "efs.csi.aws.com",
					Allocatable: &storagev1.VolumeNodeResources{
						Count: ptr.To(int32(16)),
					},
				},
				{
					Name: "disk.csi.azure.com",
					Allocatable: &storagev1.VolumeNodeResources{
						Count: ptr.To(int32(16)),
					},
				},
			},
		},
		{
			description:   "drivers with whitespace",
			annotationVal: " ebs.csi.aws.com = 25 , efs.csi.aws.com = 16 ",
			expected: []storagev1.CSINodeDriver{
				{
					Name: "ebs.csi.aws.com",
					Allocatable: &storagev1.VolumeNodeResources{
						Count: ptr.To(int32(25)),
					},
				},
				{
					Name: "efs.csi.aws.com",
					Allocatable: &storagev1.VolumeNodeResources{
						Count: ptr.To(int32(16)),
					},
				},
			},
		},
		{
			description:   "single driver with large volume limit",
			annotationVal: "ebs.csi.aws.com=1000",
			expected: []storagev1.CSINodeDriver{
				{
					Name: "ebs.csi.aws.com",
					Allocatable: &storagev1.VolumeNodeResources{
						Count: ptr.To(int32(1000)),
					},
				},
			},
		},
		{
			description:   "invalid format - missing equals sign",
			annotationVal: "ebs.csi.aws.com25",
			expected:      []storagev1.CSINodeDriver{},
		},
		{
			description:   "invalid format - empty driver name",
			annotationVal: "=25",
			expected:      []storagev1.CSINodeDriver{},
		},
		{
			description:   "invalid format - non-integer volume limit",
			annotationVal: "ebs.csi.aws.com=abc",
			expected:      []storagev1.CSINodeDriver{},
		},
		{
			description:   "invalid format - negative volume limit",
			annotationVal: "ebs.csi.aws.com=-5",
			expected:      []storagev1.CSINodeDriver{},
		},
		{
			description:   "zero volume limit is valid",
			annotationVal: "ebs.csi.aws.com=0",
			expected: []storagev1.CSINodeDriver{
				{
					Name:        "ebs.csi.aws.com",
					Allocatable: nil,
				},
			},
		},
		{
			description:   "invalid format - fractional volume limit",
			annotationVal: "ebs.csi.aws.com=25.5",
			expected:      []storagev1.CSINodeDriver{},
		},
		{
			description:   "mixed valid and invalid drivers - should skip invalid ones",
			annotationVal: "ebs.csi.aws.com=25,invalid-format,efs.csi.aws.com=16,=10,disk.csi.azure.com=0",
			expected: []storagev1.CSINodeDriver{
				{
					Name: "ebs.csi.aws.com",
					Allocatable: &storagev1.VolumeNodeResources{
						Count: ptr.To(int32(25)),
					},
				},
				{
					Name: "efs.csi.aws.com",
					Allocatable: &storagev1.VolumeNodeResources{
						Count: ptr.To(int32(16)),
					},
				},
				{
					Name:        "disk.csi.azure.com",
					Allocatable: nil,
				},
			},
		},
		{
			description:   "comma-separated with empty entries",
			annotationVal: "ebs.csi.aws.com=25,,efs.csi.aws.com=16,",
			expected: []storagev1.CSINodeDriver{
				{
					Name: "ebs.csi.aws.com",
					Allocatable: &storagev1.VolumeNodeResources{
						Count: ptr.To(int32(25)),
					},
				},
				{
					Name: "efs.csi.aws.com",
					Allocatable: &storagev1.VolumeNodeResources{
						Count: ptr.To(int32(16)),
					},
				},
			},
		},
		{
			description:   "volume limit at int32 max",
			annotationVal: "ebs.csi.aws.com=2147483647",
			expected: []storagev1.CSINodeDriver{
				{
					Name: "ebs.csi.aws.com",
					Allocatable: &storagev1.VolumeNodeResources{
						Count: ptr.To(int32(2147483647)),
					},
				},
			},
		},
	} {
		t.Run(tc.description, func(t *testing.T) {
			got := parseCSIDriverAnnotation(tc.annotationVal)
			assert.Equal(t, len(tc.expected), len(got), "expected %d drivers, got %d", len(tc.expected), len(got))

			for i, expectedDriver := range tc.expected {
				if i >= len(got) {
					t.Fatalf("expected driver at index %d but got only %d drivers", i, len(got))
				}
				gotDriver := got[i]
				assert.Equal(t, expectedDriver.Name, gotDriver.Name, "driver name mismatch at index %d", i)
				if expectedDriver.Allocatable == nil {
					assert.Nil(t, gotDriver.Allocatable, "expected nil Allocatable at index %d", i)
				} else {
					assert.NotNil(t, gotDriver.Allocatable, "expected non-nil Allocatable at index %d", i)
					if gotDriver.Allocatable != nil {
						assert.NotNil(t, gotDriver.Allocatable.Count, "expected non-nil Count at index %d", i)
						if gotDriver.Allocatable.Count != nil {
							assert.Equal(t, *expectedDriver.Allocatable.Count, *gotDriver.Allocatable.Count, "volume limit mismatch at index %d", i)
						}
					}
				}
			}
		})
	}
}

// The autoscaler main loop rebuilds scalable resource wrappers on every
// iteration, so kind version discovery must be cached at the controller
// level. Uncached, each rebuild issues live ServerGroups() and
// ServerResourcesForGroupVersion() calls per node group, which exceeds the
// discovery client's rate limits on large clusters and stalls the loop.
func TestReadInfrastructureReferenceResourceCachesDiscovery(t *testing.T) {
	mdTestConfig := NewTestConfigBuilder().
		ForMachineDeployment().
		WithNodeCount(1).
		WithCapacity(map[string]string{cpuStatusKey: "1", memoryStatusKey: "4G"}).
		Build()
	controller := NewTestMachineController(t)
	defer controller.Stop()
	if err := controller.AddTestConfigs(mdTestConfig); err != nil {
		t.Fatal(err)
	}

	discoveryCallsBefore := len(controller.discoveryClient.Actions())

	// Simulate two loop iterations: two wrappers over the same MachineDeployment.
	for i := 0; i < 2; i++ {
		sr, err := newUnstructuredScalableResource(controller.machineController, mdTestConfig.machineDeployment)
		if err != nil {
			t.Fatal(err)
		}
		infra, err := sr.readInfrastructureReferenceResource()
		if err != nil {
			t.Fatal(err)
		}
		if infra == nil {
			t.Fatal("expected infrastructure reference resource to be resolved")
		}
	}

	// One resolution round is 1 ServerGroups + 1 ServerResourcesForGroupVersion
	// action. The second wrapper must hit the controller cache.
	discoveryCalls := len(controller.discoveryClient.Actions()) - discoveryCallsBefore
	t.Logf("discovery actions issued: %d", discoveryCalls)
	if discoveryCalls != 2 {
		t.Errorf("expected exactly one discovery round (2 actions) across wrapper rebuilds, got %d actions", discoveryCalls)
	}

	// Once the TTL expires, the next resolution must re-query discovery and
	// refresh the cache entry.
	controller.machineController.kindVersionCache.Range(func(key, value any) bool {
		entry := value.(kindVersionCacheEntry)
		entry.cachedAt = time.Now().Add(-2 * kindVersionCacheTTL)
		controller.machineController.kindVersionCache.Store(key, entry)
		return true
	})

	sr, err := newUnstructuredScalableResource(controller.machineController, mdTestConfig.machineDeployment)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := sr.readInfrastructureReferenceResource(); err != nil {
		t.Fatal(err)
	}

	discoveryCalls = len(controller.discoveryClient.Actions()) - discoveryCallsBefore
	if discoveryCalls != 4 {
		t.Errorf("expected rediscovery after TTL expiration (4 actions total), got %d actions", discoveryCalls)
	}

	// Confirm the refreshed cache entry serves subsequent lookups within TTL.
	sr, err = newUnstructuredScalableResource(controller.machineController, mdTestConfig.machineDeployment)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := sr.readInfrastructureReferenceResource(); err != nil {
		t.Fatal(err)
	}

	discoveryCalls = len(controller.discoveryClient.Actions()) - discoveryCallsBefore
	if discoveryCalls != 4 {
		t.Errorf("expected refreshed cache entry to be reused within TTL (4 actions total), got %d actions", discoveryCalls)
	}
}

// TestReadInfrastructureReferenceResourceScalesWithoutExtraDiscovery reproduces
// the incident shape: many node groups whose scalable resource wrappers are
// rebuilt on every main loop iteration. Without caching, each wrapper rebuild
// issues a full discovery round, which exhausts the discovery client's rate
// limits on large clusters.
func TestReadInfrastructureReferenceResourceScalesWithoutExtraDiscovery(t *testing.T) {
	const nodeGroups = 50
	const loopIterations = 2

	mdTestConfigs := NewTestConfigBuilder().
		ForMachineDeployment().
		WithNodeCount(0).
		WithCapacity(map[string]string{cpuStatusKey: "1", memoryStatusKey: "4G"}).
		BuildMultiple(nodeGroups)
	controller := NewTestMachineController(t)
	defer controller.Stop()
	if err := controller.AddTestConfigs(mdTestConfigs...); err != nil {
		t.Fatal(err)
	}

	discoveryCallsBefore := len(controller.discoveryClient.Actions())

	for iter := 0; iter < loopIterations; iter++ {
		for _, config := range mdTestConfigs {
			sr, err := newUnstructuredScalableResource(controller.machineController, config.machineDeployment)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := sr.readInfrastructureReferenceResource(); err != nil {
				t.Fatal(err)
			}
		}
	}

	// All node groups share one (apiGroup, kind) pair, so the whole run must
	// cost a single discovery round: 1 ServerGroups + 1
	// ServerResourcesForGroupVersion action.
	discoveryCalls := len(controller.discoveryClient.Actions()) - discoveryCallsBefore
	t.Logf("discovery actions issued for %d node groups across %d loop iterations: %d", nodeGroups, loopIterations, discoveryCalls)
	if discoveryCalls != 2 {
		t.Errorf("expected exactly one discovery round (2 actions) for %d node groups across %d loop iterations, got %d actions",
			nodeGroups, loopIterations, discoveryCalls)
	}
}

// TestCanScaleFromZeroWithoutInfrastructureAccess verifies that CanScaleFromZero
// and InstanceCapacity do not block in WaitForCacheSync when the autoscaler
// lacks RBAC permissions to list or watch infrastructure machine templates.
func TestCanScaleFromZeroWithoutInfrastructureAccess(t *testing.T) {
	testCases := []struct {
		name               string
		annotations        map[string]string
		deniedVerb         string
		namespaceOnlyGrant bool
		sarErr             error
		canScale           bool
	}{
		{
			name: "with CPU and memory annotations can scale from zero when list access is denied",
			annotations: map[string]string{
				cpuKey:    "2",
				memoryKey: "4Gi",
			},
			deniedVerb: "list",
			canScale:   true,
		},
		{
			name: "with CPU and memory annotations can scale from zero when watch access is denied",
			annotations: map[string]string{
				cpuKey:    "2",
				memoryKey: "4Gi",
			},
			deniedVerb: "watch",
			canScale:   true,
		},
		{
			name: "with CPU and memory annotations can scale from zero when only namespace-scoped access is granted but informer watches all namespaces",
			annotations: map[string]string{
				cpuKey:    "2",
				memoryKey: "4Gi",
			},
			namespaceOnlyGrant: true,
			canScale:           true,
		},
		{
			name: "with CPU and memory annotations can scale from zero when SelfSubjectAccessReview errors",
			annotations: map[string]string{
				cpuKey:    "2",
				memoryKey: "4Gi",
			},
			sarErr:   fmt.Errorf("sar request failed"),
			canScale: true,
		},
		{
			name:        "without capacity annotations cannot scale from zero and does not block when list access is denied",
			annotations: map[string]string{},
			deniedVerb:  "list",
			canScale:    false,
		},
	}

	for _, tc := range testCases {
		for _, scalableType := range []string{"MachineSet", "MachineDeployment"} {
			t.Run(fmt.Sprintf("%s %s", scalableType, tc.name), func(t *testing.T) {
				builder := NewTestConfigBuilder()
				if scalableType == "MachineSet" {
					builder = builder.ForMachineSet()
				} else {
					builder = builder.ForMachineDeployment()
				}
				testConfig := builder.
					WithNodeCount(0).
					WithAnnotations(tc.annotations).
					WithCapacity(map[string]string{cpuStatusKey: "4", memoryStatusKey: "8Gi"}).
					Build()

				controller := NewTestMachineController(t)
				defer controller.Stop()
				if err := controller.AddTestConfigs(testConfig); err != nil {
					t.Fatal(err)
				}

				// Simulate RBAC Forbidden on machinetemplates so starting an informer would block WaitForCacheSync forever.
				controller.dynamicClientset.PrependReactor("list", "machinetemplates", func(action clientgotesting.Action) (bool, runtime.Object, error) {
					return true, nil, apierrors.NewForbidden(
						schema.GroupResource{Group: "infrastructure.cluster.x-k8s.io", Resource: "machinetemplates"},
						"",
						fmt.Errorf("machinetemplates is forbidden"),
					)
				})
				controller.managementClientset.PrependReactor("create", "selfsubjectaccessreviews", func(action clientgotesting.Action) (bool, runtime.Object, error) {
					if tc.sarErr != nil {
						return true, nil, tc.sarErr
					}
					createAction, ok := action.(clientgotesting.CreateAction)
					if !ok {
						return false, nil, nil
					}
					sar, ok := createAction.GetObject().(*authv1.SelfSubjectAccessReview)
					if !ok {
						return false, nil, nil
					}
					sar = sar.DeepCopy()
					if tc.namespaceOnlyGrant {
						sar.Status.Allowed = sar.Spec.ResourceAttributes.Namespace != metav1.NamespaceAll
					} else {
						sar.Status.Allowed = sar.Spec.ResourceAttributes.Verb != tc.deniedVerb
					}
					return true, sar, nil
				})

				testResource := testConfig.machineSet
				if scalableType == "MachineDeployment" {
					testResource = testConfig.machineDeployment
				}

				sr, err := newUnstructuredScalableResource(controller.machineController, testResource)
				if err != nil {
					t.Fatal(err)
				}

				canScale := sr.CanScaleFromZero()
				if canScale != tc.canScale {
					t.Errorf("expected CanScaleFromZero=%v, got %v", tc.canScale, canScale)
				}
				if tc.canScale {
					capacity, err := sr.InstanceCapacity()
					if err != nil {
						t.Fatalf("unexpected error getting InstanceCapacity: %v", err)
					}
					expectedCPU := resource.MustParse("2")
					expectedMem := resource.MustParse("4Gi")
					if gotCPU := capacity[v1.ResourceCPU]; expectedCPU.Cmp(gotCPU) != 0 {
						t.Errorf("expected CPU capacity %v from annotations, got %v", expectedCPU, gotCPU)
					}
					if gotMem := capacity[v1.ResourceMemory]; expectedMem.Cmp(gotMem) != 0 {
						t.Errorf("expected memory capacity %v from annotations, got %v", expectedMem, gotMem)
					}
				}
				if sysInfo := sr.InstanceSystemInfo(); sysInfo != nil {
					t.Errorf("expected nil InstanceSystemInfo when infrastructure access is denied, got %+v", sysInfo)
				}
			})
		}
	}
}

// TestReadInfrastructureReferenceResourceCachesAccessReview verifies that both
// allowed and denied SelfSubjectAccessReview decisions are cached across node
// groups and wrapper rebuilds within infraAccessCacheTTL, and refreshed once
// the TTL expires.
func TestReadInfrastructureReferenceResourceCachesAccessReview(t *testing.T) {
	for _, allowed := range []bool{true, false} {
		t.Run(fmt.Sprintf("allowed=%v", allowed), func(t *testing.T) {
			mdTestConfigs := NewTestConfigBuilder().
				ForMachineDeployment().
				WithNodeCount(0).
				WithAnnotations(map[string]string{cpuKey: "2", memoryKey: "4Gi"}).
				WithCapacity(map[string]string{cpuStatusKey: "4", memoryStatusKey: "8Gi"}).
				BuildMultiple(5)

			controller := NewTestMachineController(t)
			defer controller.Stop()
			if err := controller.AddTestConfigs(mdTestConfigs...); err != nil {
				t.Fatal(err)
			}

			var sarCalls int
			controller.managementClientset.PrependReactor("create", "selfsubjectaccessreviews", func(action clientgotesting.Action) (bool, runtime.Object, error) {
				sarCalls++
				createAction, ok := action.(clientgotesting.CreateAction)
				if !ok {
					return false, nil, nil
				}
				sar, ok := createAction.GetObject().(*authv1.SelfSubjectAccessReview)
				if !ok {
					return false, nil, nil
				}
				sar = sar.DeepCopy()
				sar.Status.Allowed = allowed
				return true, sar, nil
			})

			for iter := 0; iter < 2; iter++ {
				for _, cfg := range mdTestConfigs {
					sr, err := newUnstructuredScalableResource(controller.machineController, cfg.machineDeployment)
					if err != nil {
						t.Fatal(err)
					}
					if !sr.CanScaleFromZero() {
						t.Fatal("expected node group to scale from zero")
					}
				}
			}

			expectedPerRound := 1
			if allowed {
				expectedPerRound = 2 // "list" and "watch"
			}
			if sarCalls != expectedPerRound {
				t.Fatalf("expected %d SelfSubjectAccessReview calls across 5 node groups and 2 iterations, got %d", expectedPerRound, sarCalls)
			}

			// Expire the cache entry and verify the next lookup refreshes it.
			controller.machineController.infraAccessCache.Range(func(key, value any) bool {
				entry := value.(infraAccessCacheEntry)
				entry.cachedAt = time.Now().Add(-2 * infraAccessCacheTTL)
				controller.machineController.infraAccessCache.Store(key, entry)
				return true
			})

			sr, err := newUnstructuredScalableResource(controller.machineController, mdTestConfigs[0].machineDeployment)
			if err != nil {
				t.Fatal(err)
			}
			if !sr.CanScaleFromZero() {
				t.Fatal("expected node group to scale from zero after cache refresh")
			}
			if sarCalls != 2*expectedPerRound {
				t.Fatalf("expected %d SelfSubjectAccessReview calls after TTL expiration, got %d", 2*expectedPerRound, sarCalls)
			}
		})
	}
}
