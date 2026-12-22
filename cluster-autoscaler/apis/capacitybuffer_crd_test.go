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
	"context"
	"fmt"
	"reflect"
	"strings"
	"testing"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	cbv1 "k8s.io/autoscaler/cluster-autoscaler/apis/capacitybuffer/autoscaling.x-k8s.io/v1"
	cbfake "k8s.io/autoscaler/cluster-autoscaler/apis/capacitybuffer/client/clientset/versioned/fake"
	cbscheme "k8s.io/autoscaler/cluster-autoscaler/apis/capacitybuffer/client/clientset/versioned/scheme"
	"sigs.k8s.io/yaml"
)

func TestCapacityBufferCRDVersions(t *testing.T) {
	var cbCRD *apiextensionsv1.CustomResourceDefinition
	for _, crd := range CRDs() {
		if crd.Name == "capacitybuffers.autoscaling.x-k8s.io" {
			cbCRD = crd
			break
		}
	}
	if cbCRD == nil {
		t.Fatalf("CapacityBuffer CRD not found in CRDs()")
	}

	if cbCRD.Spec.Group != "autoscaling.x-k8s.io" {
		t.Errorf("CRD group = %q, want %q", cbCRD.Spec.Group, "autoscaling.x-k8s.io")
	}
	if cbCRD.Spec.Names.Kind != "CapacityBuffer" {
		t.Errorf("CRD kind = %q, want %q", cbCRD.Spec.Names.Kind, "CapacityBuffer")
	}
	if cbCRD.Spec.Scope != apiextensionsv1.NamespaceScoped {
		t.Errorf("CRD scope = %q, want %q", cbCRD.Spec.Scope, apiextensionsv1.NamespaceScoped)
	}

	versions := make(map[string]apiextensionsv1.CustomResourceDefinitionVersion, len(cbCRD.Spec.Versions))
	storageCount := 0
	for _, v := range cbCRD.Spec.Versions {
		if _, dup := versions[v.Name]; dup {
			t.Fatalf("duplicate CRD version %q", v.Name)
		}
		versions[v.Name] = v
		if v.Storage {
			storageCount++
		}
	}
	if storageCount != 1 {
		t.Errorf("storage version count = %d, want 1", storageCount)
	}

	// Keep v1beta1 as storage version during the initial v1 rollout for safe upgrades.
	wantVersions := map[string]struct {
		served     bool
		storage    bool
		deprecated bool
	}{
		"v1":       {served: true, storage: false, deprecated: false},
		"v1beta1":  {served: true, storage: true, deprecated: false},
		"v1alpha1": {served: true, storage: false, deprecated: true},
	}
	if len(versions) != len(wantVersions) {
		t.Fatalf("CRD version count = %d, want %d", len(versions), len(wantVersions))
	}

	for name, want := range wantVersions {
		got, ok := versions[name]
		if !ok {
			t.Fatalf("missing CRD version %q", name)
		}
		if got.Served != want.served {
			t.Errorf("version %s Served = %v, want %v", name, got.Served, want.served)
		}
		if got.Storage != want.storage {
			t.Errorf("version %s Storage = %v, want %v", name, got.Storage, want.storage)
		}
		if got.Deprecated != want.deprecated {
			t.Errorf("version %s Deprecated = %v, want %v", name, got.Deprecated, want.deprecated)
		}
		if got.Subresources == nil || got.Subresources.Status == nil {
			t.Errorf("version %s missing status subresource", name)
		}
		if got.Schema == nil || got.Schema.OpenAPIV3Schema == nil {
			t.Fatalf("version %s missing OpenAPIV3Schema", name)
		}
	}

	v1Ver := versions["v1"]
	v1beta1Ver := versions["v1beta1"]

	if !reflect.DeepEqual(v1Ver.AdditionalPrinterColumns, v1beta1Ver.AdditionalPrinterColumns) {
		t.Errorf("v1 and v1beta1 AdditionalPrinterColumns differ:\nv1:      %+v\nv1beta1: %+v", v1Ver.AdditionalPrinterColumns, v1beta1Ver.AdditionalPrinterColumns)
	}

	// Because conversion.strategy defaults to None, v1 and v1beta1 must remain
	// structurally identical so trivial conversion is lossless in both directions.
	if cbCRD.Spec.Conversion != nil && cbCRD.Spec.Conversion.Strategy != apiextensionsv1.NoneConverter {
		t.Errorf("CRD conversion strategy = %q, want %q (or nil spec.conversion)", cbCRD.Spec.Conversion.Strategy, apiextensionsv1.NoneConverter)
	}
	v1Schema := stripSchemaDescriptions(v1Ver.Schema.OpenAPIV3Schema)
	v1beta1Schema := stripSchemaDescriptions(v1beta1Ver.Schema.OpenAPIV3Schema)
	if !reflect.DeepEqual(v1Schema, v1beta1Schema) {
		t.Errorf("v1 and v1beta1 OpenAPIV3Schema differ structurally (ignoring descriptions): %s", firstSchemaYAMLDiff(v1Schema, v1beta1Schema))
	}

	condDesc := v1Ver.Schema.OpenAPIV3Schema.Properties["status"].Properties["conditions"].Description
	if condDesc == "" {
		t.Errorf("v1 status.conditions description is empty")
	}
	if strings.Contains(condDesc, `"Ready"`) {
		t.Errorf("v1 status.conditions description still references outdated \"Ready\" condition: %q", condDesc)
	}
}

func stripSchemaDescriptions(in *apiextensionsv1.JSONSchemaProps) *apiextensionsv1.JSONSchemaProps {
	if in == nil {
		return nil
	}
	out := in.DeepCopy()
	clearDescriptions(out)
	return out
}

func clearDescriptions(s *apiextensionsv1.JSONSchemaProps) {
	if s == nil {
		return
	}
	s.Description = ""
	for k, prop := range s.Properties {
		clearDescriptions(&prop)
		s.Properties[k] = prop
	}
	for k, prop := range s.PatternProperties {
		clearDescriptions(&prop)
		s.PatternProperties[k] = prop
	}
	for k, def := range s.Definitions {
		clearDescriptions(&def)
		s.Definitions[k] = def
	}
	if s.Items != nil {
		clearDescriptions(s.Items.Schema)
		for i := range s.Items.JSONSchemas {
			clearDescriptions(&s.Items.JSONSchemas[i])
		}
	}
	if s.AdditionalProperties != nil {
		clearDescriptions(s.AdditionalProperties.Schema)
	}
	if s.AdditionalItems != nil {
		clearDescriptions(s.AdditionalItems.Schema)
	}
	for i := range s.AllOf {
		clearDescriptions(&s.AllOf[i])
	}
	for i := range s.OneOf {
		clearDescriptions(&s.OneOf[i])
	}
	for i := range s.AnyOf {
		clearDescriptions(&s.AnyOf[i])
	}
	clearDescriptions(s.Not)
	for _, dep := range s.Dependencies {
		clearDescriptions(dep.Schema)
	}
}

func firstSchemaYAMLDiff(v1Schema, v1beta1Schema *apiextensionsv1.JSONSchemaProps) string {
	ay, errA := yaml.Marshal(v1Schema)
	by, errB := yaml.Marshal(v1beta1Schema)
	if errA != nil || errB != nil {
		return "failed to marshal for diff"
	}
	aLines := strings.Split(string(ay), "\n")
	bLines := strings.Split(string(by), "\n")
	for i := 0; i < len(aLines) || i < len(bLines); i++ {
		var al, bl string
		if i < len(aLines) {
			al = aLines[i]
		}
		if i < len(bLines) {
			bl = bLines[i]
		}
		if al != bl {
			return fmt.Sprintf("first diff at YAML line %d:\nv1:      %s\nv1beta1: %s", i+1, al, bl)
		}
	}
	return "marshaled YAML matched (likely nil vs. empty slice/map)"
}

func TestCapacityBufferV1RegistrationAndClient(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := cbv1.AddToScheme(scheme); err != nil {
		t.Fatalf("cbv1.AddToScheme failed: %v", err)
	}

	wantGV := schema.GroupVersion{Group: "autoscaling.x-k8s.io", Version: "v1"}
	if cbv1.SchemeGroupVersion != wantGV {
		t.Errorf("cbv1.SchemeGroupVersion = %v, want %v", cbv1.SchemeGroupVersion, wantGV)
	}

	for _, kind := range []string{"CapacityBuffer", "CapacityBufferList"} {
		gvk := wantGV.WithKind(kind)
		if _, err := scheme.New(gvk); err != nil {
			t.Errorf("scheme.New(%v) failed: %v", gvk, err)
		}
		if _, err := cbscheme.Scheme.New(gvk); err != nil {
			t.Errorf("cbscheme.Scheme.New(%v) failed: %v", gvk, err)
		}
	}

	wantGR := schema.GroupResource{Group: "autoscaling.x-k8s.io", Resource: "capacitybuffers"}
	if gotGR := cbv1.Resource("capacitybuffers"); gotGR != wantGR {
		t.Errorf("Resource(\"capacitybuffers\") = %v, want %v", gotGR, wantGR)
	}

	replicas := int32(2)
	strategy := "buffer.x-k8s.io/active-capacity"
	orig := &cbv1.CapacityBuffer{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-buffer",
			Namespace: "default",
		},
		Spec: cbv1.CapacityBufferSpec{
			ProvisioningStrategy: &strategy,
			PodTemplateRef:       &cbv1.LocalObjectRef{Name: "pt-1"},
			Replicas:             &replicas,
			Limits: &cbv1.ResourceList{
				"cpu": resource.MustParse("4"),
			},
		},
		Status: cbv1.CapacityBufferStatus{
			Conditions: []metav1.Condition{
				{
					Type:   "ReadyForProvisioning",
					Status: metav1.ConditionTrue,
					Reason: "AttributesSetSuccessfully",
				},
			},
		},
	}

	copied := orig.DeepCopy()
	*copied.Spec.Replicas = 9
	copied.Spec.PodTemplateRef.Name = "pt-mutated"
	(*copied.Spec.Limits)["cpu"] = resource.MustParse("16")
	copied.Status.Conditions[0].Status = metav1.ConditionFalse

	if *orig.Spec.Replicas != 2 || orig.Spec.PodTemplateRef.Name != "pt-1" {
		t.Errorf("DeepCopy did not isolate Spec fields")
	}
	if cpu := (*orig.Spec.Limits)["cpu"]; cpu.Cmp(resource.MustParse("4")) != 0 {
		t.Errorf("DeepCopy did not isolate Spec.Limits: got %v, want 4", cpu.String())
	}
	if orig.Status.Conditions[0].Status != metav1.ConditionTrue {
		t.Errorf("DeepCopy did not isolate Status.Conditions")
	}

	ctx := context.Background()
	clientset := cbfake.NewSimpleClientset()
	client := clientset.AutoscalingV1().CapacityBuffers("default")

	created, err := client.Create(ctx, orig, metav1.CreateOptions{})
	if err != nil {
		t.Fatalf("Create failed: %v", err)
	}

	got, err := client.Get(ctx, created.Name, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("Get failed: %v", err)
	}
	if !reflect.DeepEqual(got.Spec, orig.Spec) {
		gotYAML, _ := yaml.Marshal(got.Spec)
		wantYAML, _ := yaml.Marshal(orig.Spec)
		t.Errorf("Get Spec mismatch:\ngot:\n%s\nwant:\n%s", gotYAML, wantYAML)
	}

	readyReplicas := int32(2)
	got.Status.ReadyReplicas = &readyReplicas
	updated, err := client.UpdateStatus(ctx, got, metav1.UpdateOptions{})
	if err != nil {
		t.Fatalf("UpdateStatus failed: %v", err)
	}
	if updated.Status.ReadyReplicas == nil {
		t.Errorf("UpdateStatus ReadyReplicas = nil, want 2")
	} else if *updated.Status.ReadyReplicas != 2 {
		t.Errorf("UpdateStatus ReadyReplicas = %d, want 2", *updated.Status.ReadyReplicas)
	}

	list, err := client.List(ctx, metav1.ListOptions{})
	if err != nil {
		t.Fatalf("List failed: %v", err)
	}
	if len(list.Items) != 1 || list.Items[0].Name != "test-buffer" {
		t.Errorf("List Items = %+v, want 1 item named test-buffer", list.Items)
	}

	if err := client.Delete(ctx, created.Name, metav1.DeleteOptions{}); err != nil {
		t.Fatalf("Delete failed: %v", err)
	}
	if _, err := client.Get(ctx, created.Name, metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Errorf("Get after Delete err = %v, want NotFound", err)
	}
}
