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

package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/cache"
	"k8s.io/klog/v2"

	vpa_types "k8s.io/autoscaler/vertical-pod-autoscaler/pkg/apis/autoscaling.k8s.io/v1"
	vpa_clientset "k8s.io/autoscaler/vertical-pod-autoscaler/pkg/client/clientset/versioned"
	vpa_api "k8s.io/autoscaler/vertical-pod-autoscaler/pkg/client/clientset/versioned/typed/autoscaling.k8s.io/v1"
	vpa_lister "k8s.io/autoscaler/vertical-pod-autoscaler/pkg/client/listers/autoscaling.k8s.io/v1"
	controllerfetcher "k8s.io/autoscaler/vertical-pod-autoscaler/pkg/target/controller_fetcher"
	"k8s.io/autoscaler/vertical-pod-autoscaler/pkg/utils/annotations"
	"k8s.io/autoscaler/vertical-pod-autoscaler/pkg/utils/client"
)

// VpaWithSelector is a pair of VPA and its selector.
type VpaWithSelector struct {
	Vpa      *vpa_types.VerticalPodAutoscaler
	Selector labels.Selector
}

// TargetRefIndex is the name of the informer index that indexes VPA objects
// by the namespace/kind/name of their targetRef.
const TargetRefIndex = "vpaTargetRef"

// TargetRefIndexKey returns the TargetRefIndex key for the given target controller.
func TargetRefIndexKey(namespace, kind, name string) string {
	return namespace + "/" + kind + "/" + name
}

// TargetRefIndexFunc indexes a VPA object by its targetRef. VPAs without a targetRef are not indexed.
func TargetRefIndexFunc(obj any) ([]string, error) {
	vpa, ok := obj.(*vpa_types.VerticalPodAutoscaler)
	if !ok {
		return nil, fmt.Errorf("expected *VerticalPodAutoscaler, got %T", obj)
	}
	if vpa.Spec.TargetRef == nil {
		return nil, nil
	}
	return []string{TargetRefIndexKey(vpa.Namespace, vpa.Spec.TargetRef.Kind, vpa.Spec.TargetRef.Name)}, nil
}

// VPAIndexers returns the indexers the VPA informer is built with. Test fixtures should
// use the same set so that lookups behave as they do in production.
func VPAIndexers() cache.Indexers {
	return cache.Indexers{
		cache.NamespaceIndex: cache.MetaNamespaceIndexFunc,
		TargetRefIndex:       TargetRefIndexFunc,
	}
}

type patchRecord struct {
	Op    string `json:"op,inline"`
	Path  string `json:"path,inline"`
	Value any    `json:"value"`
}

func resourceListSemanticEqual(a, b corev1.ResourceList) bool {
	if len(a) != len(b) {
		return false
	}
	if len(a) == 0 {
		return true
	}
	for k, va := range a {
		vb, ok := b[k]
		if !ok {
			return false
		}
		if va != vb && va.Cmp(vb) != 0 {
			return false
		}
	}
	return true
}

func vpaStatusSemanticEqual(a, b *vpa_types.VerticalPodAutoscalerStatus) bool {
	if a == b {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	if (a.ObservedGeneration == nil) != (b.ObservedGeneration == nil) {
		return false
	}
	if a.ObservedGeneration != nil && *a.ObservedGeneration != *b.ObservedGeneration {
		return false
	}
	if len(a.Conditions) != len(b.Conditions) {
		return false
	}
	for i := range a.Conditions {
		ca := &a.Conditions[i]
		cb := &b.Conditions[i]
		if ca.Type != cb.Type ||
			ca.Status != cb.Status ||
			ca.Reason != cb.Reason ||
			ca.Message != cb.Message ||
			ca.ObservedGeneration != cb.ObservedGeneration ||
			!ca.LastTransitionTime.Time.Equal(cb.LastTransitionTime.Time) {
			return false
		}
	}
	if a.Recommendation == b.Recommendation {
		return true
	}
	if a.Recommendation == nil || b.Recommendation == nil {
		return false
	}
	aRecs := a.Recommendation.ContainerRecommendations
	bRecs := b.Recommendation.ContainerRecommendations
	if len(aRecs) != len(bRecs) {
		return false
	}
	for i := range aRecs {
		ar := &aRecs[i]
		br := &bRecs[i]
		if ar.ContainerName != br.ContainerName {
			return false
		}
		if !resourceListSemanticEqual(ar.Target, br.Target) ||
			!resourceListSemanticEqual(ar.LowerBound, br.LowerBound) ||
			!resourceListSemanticEqual(ar.UpperBound, br.UpperBound) ||
			!resourceListSemanticEqual(ar.UncappedTarget, br.UncappedTarget) {
			return false
		}
	}
	return true
}

func appendJSONString(dst []byte, s string) []byte {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c < 0x20 || c >= 0x80 || c == '"' || c == '\\' || c == '<' || c == '>' || c == '&' {
			b, err := json.Marshal(s)
			if err == nil {
				return append(dst, b...)
			}
			return strconv.AppendQuote(dst, s)
		}
	}
	dst = append(dst, '"')
	dst = append(dst, s...)
	return append(dst, '"')
}

func appendMetav1TimeJSON(dst []byte, t metav1.Time) []byte {
	if t.IsZero() {
		return append(dst, "null"...)
	}
	dst = append(dst, '"')
	dst = t.UTC().AppendFormat(dst, time.RFC3339)
	return append(dst, '"')
}

var decimalSISuffixes = [...]string{"n", "u", "m", "", "k", "M", "G", "T", "P", "E"}
var binarySISuffixes = [...]string{"", "Ki", "Mi", "Gi", "Ti", "Pi", "Ei"}

func appendDecimalSIQuantityDigits(dst []byte, neg bool, u uint64, exp int) []byte {
	for u%10 == 0 {
		u /= 10
		exp++
	}
	rem := exp % 3
	if rem < 0 {
		rem += 3
	}
	for rem > 0 {
		u *= 10
		exp--
		rem--
	}
	idx := (exp + 9) / 3
	if idx < 0 || idx >= len(decimalSISuffixes) || exp != idx*3-9 {
		return nil
	}
	dst = append(dst, '"')
	if neg {
		dst = append(dst, '-')
	}
	dst = strconv.AppendUint(dst, u, 10)
	dst = append(dst, decimalSISuffixes[idx]...)
	return append(dst, '"')
}

func appendQuantityJSON(dst []byte, q resource.Quantity) []byte {
	if q.IsZero() {
		return append(dst, `"0"`...)
	}
	switch q.Format {
	case resource.BinarySI:
		if val, ok := q.AsInt64(); ok && val != math.MinInt64 && q == *resource.NewQuantity(val, resource.BinarySI) {
			neg := val < 0
			var u uint64
			if neg {
				u = uint64(-val)
			} else {
				u = uint64(val)
			}
			if val <= -1024 || val >= 1024 {
				exp := 0
				for u%1024 == 0 && exp < len(binarySISuffixes)-1 {
					u /= 1024
					exp++
				}
				dst = append(dst, '"')
				if neg {
					dst = append(dst, '-')
				}
				dst = strconv.AppendUint(dst, u, 10)
				dst = append(dst, binarySISuffixes[exp]...)
				return append(dst, '"')
			}
			if out := appendDecimalSIQuantityDigits(dst, neg, u, 0); out != nil {
				return out
			}
		}
	case resource.DecimalSI:
		milli := q.MilliValue()
		if milli != 0 && milli != math.MinInt64 && q == *resource.NewScaledQuantity(milli, resource.Milli) {
			neg := milli < 0
			var u uint64
			if neg {
				u = uint64(-milli)
			} else {
				u = uint64(milli)
			}
			if out := appendDecimalSIQuantityDigits(dst, neg, u, -3); out != nil {
				return out
			}
		}
	default:
	}
	return appendJSONString(dst, q.String())
}

func appendResourceListJSON(dst []byte, rl corev1.ResourceList) []byte {
	if rl == nil {
		return append(dst, "null"...)
	}
	if len(rl) == 0 {
		return append(dst, "{}"...)
	}
	cpuQ, hasCPU := rl[corev1.ResourceCPU]
	memQ, hasMem := rl[corev1.ResourceMemory]
	known := 0
	if hasCPU {
		known++
	}
	if hasMem {
		known++
	}
	if known == len(rl) {
		dst = append(dst, '{')
		if hasCPU {
			dst = append(dst, `"cpu":`...)
			dst = appendQuantityJSON(dst, cpuQ)
		}
		if hasMem {
			if hasCPU {
				dst = append(dst, ',')
			}
			dst = append(dst, `"memory":`...)
			dst = appendQuantityJSON(dst, memQ)
		}
		return append(dst, '}')
	}

	var keysBuf [8]corev1.ResourceName
	var keys []corev1.ResourceName
	if len(rl) <= len(keysBuf) {
		keys = keysBuf[:0]
	} else {
		keys = make([]corev1.ResourceName, 0, len(rl))
	}
	for k := range rl {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	dst = append(dst, '{')
	for i, k := range keys {
		if i > 0 {
			dst = append(dst, ',')
		}
		dst = appendJSONString(dst, string(k))
		dst = append(dst, ':')
		dst = appendQuantityJSON(dst, rl[k])
	}
	return append(dst, '}')
}

func appendConditionJSON(dst []byte, c *vpa_types.VerticalPodAutoscalerCondition) []byte {
	dst = append(dst, `{"type":`...)
	dst = appendJSONString(dst, string(c.Type))
	dst = append(dst, `,"status":`...)
	dst = appendJSONString(dst, string(c.Status))
	dst = append(dst, `,"lastTransitionTime":`...)
	dst = appendMetav1TimeJSON(dst, c.LastTransitionTime)
	if c.Reason != "" {
		dst = append(dst, `,"reason":`...)
		dst = appendJSONString(dst, c.Reason)
	}
	if c.Message != "" {
		dst = append(dst, `,"message":`...)
		dst = appendJSONString(dst, c.Message)
	}
	if c.ObservedGeneration != 0 {
		dst = append(dst, `,"observedGeneration":`...)
		dst = strconv.AppendInt(dst, c.ObservedGeneration, 10)
	}
	return append(dst, '}')
}

func appendContainerRecommendationJSON(dst []byte, cr *vpa_types.RecommendedContainerResources) []byte {
	dst = append(dst, '{')
	wrote := false
	if cr.ContainerName != "" {
		dst = append(dst, `"containerName":`...)
		dst = appendJSONString(dst, cr.ContainerName)
		wrote = true
	}
	if wrote {
		dst = append(dst, ',')
	}
	dst = append(dst, `"target":`...)
	dst = appendResourceListJSON(dst, cr.Target)
	if len(cr.LowerBound) > 0 {
		dst = append(dst, `,"lowerBound":`...)
		dst = appendResourceListJSON(dst, cr.LowerBound)
	}
	if len(cr.UpperBound) > 0 {
		dst = append(dst, `,"upperBound":`...)
		dst = appendResourceListJSON(dst, cr.UpperBound)
	}
	if len(cr.UncappedTarget) > 0 {
		dst = append(dst, `,"uncappedTarget":`...)
		dst = appendResourceListJSON(dst, cr.UncappedTarget)
	}
	return append(dst, '}')
}

func marshalVpaStatusPatch(dst []byte, newStatus *vpa_types.VerticalPodAutoscalerStatus) []byte {
	dst = append(dst, `[{"op":"add","path":"/status","value":{`...)
	wrote := false
	if newStatus.Recommendation != nil {
		dst = append(dst, `"recommendation":{`...)
		if len(newStatus.Recommendation.ContainerRecommendations) > 0 {
			dst = append(dst, `"containerRecommendations":[`...)
			for i := range newStatus.Recommendation.ContainerRecommendations {
				if i > 0 {
					dst = append(dst, ',')
				}
				dst = appendContainerRecommendationJSON(dst, &newStatus.Recommendation.ContainerRecommendations[i])
			}
			dst = append(dst, ']')
		}
		dst = append(dst, '}')
		wrote = true
	}
	if len(newStatus.Conditions) > 0 {
		if wrote {
			dst = append(dst, ',')
		}
		dst = append(dst, `"conditions":[`...)
		for i := range newStatus.Conditions {
			if i > 0 {
				dst = append(dst, ',')
			}
			dst = appendConditionJSON(dst, &newStatus.Conditions[i])
		}
		dst = append(dst, ']')
		wrote = true
	}
	if newStatus.ObservedGeneration != nil {
		if wrote {
			dst = append(dst, ',')
		}
		dst = append(dst, `"observedGeneration":`...)
		dst = strconv.AppendInt(dst, *newStatus.ObservedGeneration, 10)
	}
	return append(dst, `}}]`...)
}

// UpdateVpaStatusIfNeeded updates the status field of the VPA API object.
func UpdateVpaStatusIfNeeded(vpaClient vpa_api.VerticalPodAutoscalerInterface, vpaName string, newStatus,
	oldStatus *vpa_types.VerticalPodAutoscalerStatus) (result *vpa_types.VerticalPodAutoscaler, err error) {
	result, _, err = UpdateVpaStatusIfNeededWithBuf(vpaClient, vpaName, newStatus, oldStatus, nil)
	return result, err
}

const maxReusablePatchBufCap = 64 * 1024

// UpdateVpaStatusIfNeededWithBuf updates the status field of the VPA API object
// when newStatus differs semantically from oldStatus, reusing scratch for JSON
// patch serialization. The returned slice may be retained by the caller for
// subsequent invocations.
func UpdateVpaStatusIfNeededWithBuf(
	vpaClient vpa_api.VerticalPodAutoscalerInterface,
	vpaName string,
	newStatus, oldStatus *vpa_types.VerticalPodAutoscalerStatus,
	scratch []byte,
) (*vpa_types.VerticalPodAutoscaler, []byte, error) {
	if vpaStatusSemanticEqual(oldStatus, newStatus) {
		return nil, scratch, nil
	}
	if cap(scratch) > maxReusablePatchBufCap {
		scratch = nil
	}
	if scratch == nil {
		scratch = make([]byte, 0, 1024)
	} else {
		scratch = scratch[:0]
	}
	scratch = marshalVpaStatusPatch(scratch, newStatus)
	payload := scratch
	if _, recordsActions := vpaClient.(interface{ Actions() []k8stesting.Action }); recordsActions {
		// client-go testing.Fake retains PatchAction slices across calls; clone only for fake clients.
		payload = bytes.Clone(scratch)
	}
	result, err := vpaClient.Patch(context.TODO(), vpaName, types.JSONPatchType, payload, metav1.PatchOptions{}, "status")
	return result, scratch, err
}

// NewVpasLister returns VerticalPodAutoscalerLister configured to fetch all VPA objects from namespace,
// set namespace to k8sapiv1.NamespaceAll to select all namespaces.
// The method blocks until vpaLister is initially populated.
func NewVpasLister(vpaClient *vpa_clientset.Clientset, stopChannel <-chan struct{}, namespace string) vpa_lister.VerticalPodAutoscalerLister {
	lister, _ := NewVpasListerWithIndexer(vpaClient, stopChannel, namespace)
	return lister
}

// NewVpasListerWithIndexer is like NewVpasLister but also returns the underlying indexer,
// which additionally indexes VPA objects by targetRef (see TargetRefIndex).
func NewVpasListerWithIndexer(vpaClient *vpa_clientset.Clientset, stopChannel <-chan struct{}, namespace string) (vpa_lister.VerticalPodAutoscalerLister, cache.Indexer) {
	vpaListWatch := cache.NewListWatchFromClient(vpaClient.AutoscalingV1().RESTClient(), "verticalpodautoscalers", namespace, fields.Everything())
	informerOptions := cache.InformerOptions{
		ObjectType:    &vpa_types.VerticalPodAutoscaler{},
		ListerWatcher: vpaListWatch,
		Handler:       &cache.ResourceEventHandlerFuncs{},
		ResyncPeriod:  1 * time.Hour,
		Indexers:      VPAIndexers(),
		Transform:     client.StripManagedFields,
	}

	store, controller := cache.NewInformerWithOptions(informerOptions)
	indexer, ok := store.(cache.Indexer)
	if !ok {
		klog.ErrorS(nil, "Expected Indexer, but got a Store that does not implement Indexer")
		klog.FlushAndExit(klog.ExitFlushTimeout, 1)
	}
	vpaLister := vpa_lister.NewVerticalPodAutoscalerLister(indexer)
	go controller.Run(stopChannel)
	if !cache.WaitForCacheSync(stopChannel, controller.HasSynced) {
		klog.ErrorS(nil, "Failed to sync VPA cache during initialization")
		klog.FlushAndExit(klog.ExitFlushTimeout, 1)
	} else {
		klog.InfoS("Initial VPA synced successfully")
	}
	return vpaLister, indexer
}

// NewVpaCheckpointLister returns VerticalPodAutoscalerCheckpointLister configured to fetch all VPACheckpoint objects from namespace,
// set namespace to k8sapiv1.NamespaceAll to select all namespaces.
// The method blocks until vpaCheckpointLister is initially populated.
func NewVpaCheckpointLister(vpaClient *vpa_clientset.Clientset, stopChannel <-chan struct{}, namespace string) vpa_lister.VerticalPodAutoscalerCheckpointLister {
	vpaListWatch := cache.NewListWatchFromClient(vpaClient.AutoscalingV1().RESTClient(), "verticalpodautoscalercheckpoints", namespace, fields.Everything())
	informerOptions := cache.InformerOptions{
		ObjectType:    &vpa_types.VerticalPodAutoscalerCheckpoint{},
		ListerWatcher: vpaListWatch,
		Handler:       &cache.ResourceEventHandlerFuncs{},
		ResyncPeriod:  1 * time.Hour,
		Indexers:      cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc},
		Transform:     client.StripManagedFields,
	}

	store, controller := cache.NewInformerWithOptions(informerOptions)
	indexer, ok := store.(cache.Indexer)
	if !ok {
		klog.ErrorS(nil, "Expected Indexer, but got a Store that does not implement Indexer")
		klog.FlushAndExit(klog.ExitFlushTimeout, 1)
	}
	vpaCheckpointLister := vpa_lister.NewVerticalPodAutoscalerCheckpointLister(indexer)
	go controller.Run(stopChannel)
	if !cache.WaitForCacheSync(stopChannel, controller.HasSynced) {
		klog.ErrorS(nil, "Failed to sync VPA checkpoint cache during initialization")
		klog.FlushAndExit(klog.ExitFlushTimeout, 1)
	} else {
		klog.InfoS("Initial VPA checkpoint synced successfully")
	}
	return vpaCheckpointLister
}

// PodLabelsMatchVPA returns true iff the vpaWithSelector matches the pod labels.
func PodLabelsMatchVPA(podNamespace string, labels labels.Set, vpaNamespace string, vpaSelector labels.Selector) bool {
	if podNamespace != vpaNamespace {
		return false
	}
	return vpaSelector.Matches(labels)
}

// Stronger returns true iff a is before b in the order to control a Pod (that matches both VPAs).
func Stronger(a, b *vpa_types.VerticalPodAutoscaler) bool {
	// Assume a is not nil and each valid object is before nil object.
	if b == nil {
		return true
	}
	// Compare creation timestamps of the VPA objects. This is the clue of the stronger logic.
	var aTime, bTime metav1.Time
	aTime = a.GetCreationTimestamp()
	bTime = b.GetCreationTimestamp()
	if !aTime.Equal(&bTime) {
		return aTime.Before(&bTime)
	}
	// If the timestamps are the same (unlikely, but possible e.g. in test environments): compare by name to have a complete deterministic order.
	return a.GetName() < b.GetName()
}

// FindParentControllerForPod returns the parent controller (topmost well-known or scalable controller) for the given Pod.
func FindParentControllerForPod(ctx context.Context, pod *corev1.Pod, ctrlFetcher controllerfetcher.ControllerFetcher) (*controllerfetcher.ControllerKeyWithAPIVersion, error) {
	var ownerRefrence *metav1.OwnerReference
	for i := range pod.OwnerReferences {
		r := pod.OwnerReferences[i]
		if r.Controller != nil && *r.Controller {
			ownerRefrence = &r
		}
	}
	if ownerRefrence == nil {
		// If the pod has no ownerReference, it cannot be under a VPA.
		return nil, nil
	}
	k := &controllerfetcher.ControllerKeyWithAPIVersion{
		ControllerKey: controllerfetcher.ControllerKey{
			Namespace: pod.Namespace,
			Kind:      ownerRefrence.Kind,
			Name:      ownerRefrence.Name,
		},
		ApiVersion: ownerRefrence.APIVersion,
	}
	controller, err := ctrlFetcher.FindTopMostWellKnownOrScalable(ctx, k)

	// ignore NodeInvalidOwner error when looking for the parent controller for a Pod. While this _is_ an error when
	// validating the targetRef of a VPA, this is a valid scenario when iterating over all Pods and finding their owner.
	// vpa updater and admission-controller don't care about these Pods, because they cannot have a valid VPA point to
	// them, so it is safe to ignore this here.
	if err != nil && !errors.Is(err, controllerfetcher.ErrNodeInvalidOwner) {
		return nil, err
	}
	return controller, nil
}

// GetUpdateMode returns the updatePolicy.updateMode for a given VPA.
// If the mode is not specified it returns the default (UpdateModeRecreate).
func GetUpdateMode(vpa *vpa_types.VerticalPodAutoscaler) vpa_types.UpdateMode {
	if vpa.Spec.UpdatePolicy == nil || vpa.Spec.UpdatePolicy.UpdateMode == nil || *vpa.Spec.UpdatePolicy.UpdateMode == "" {
		return vpa_types.UpdateModeRecreate
	}
	return *vpa.Spec.UpdatePolicy.UpdateMode
}

// HasStartupBoost returns true if VPA has StartupBoost defined either globally or at container level.
func HasStartupBoost(vpa *vpa_types.VerticalPodAutoscaler) bool {
	if vpa.Spec.StartupBoost != nil {
		return true
	}
	if vpa.Spec.ResourcePolicy != nil {
		for _, containerPolicy := range vpa.Spec.ResourcePolicy.ContainerPolicies {
			if containerPolicy.StartupBoost != nil {
				return true
			}
		}
	}
	return false
}

// GetContainerResourcePolicy returns the ContainerResourcePolicy for a given policy
// and container name. It returns nil if there is no policy specified for the container.
func GetContainerResourcePolicy(containerName string, policy *vpa_types.PodResourcePolicy) *vpa_types.ContainerResourcePolicy {
	var defaultPolicy *vpa_types.ContainerResourcePolicy
	if policy != nil {
		for i, containerPolicy := range policy.ContainerPolicies {
			if containerPolicy.ContainerName == containerName {
				return &policy.ContainerPolicies[i]
			}
			if containerPolicy.ContainerName == vpa_types.DefaultContainerResourcePolicy {
				defaultPolicy = &policy.ContainerPolicies[i]
			}
		}
	}
	return defaultPolicy
}

// GetContainerControlledValues returns controlled resource values
func GetContainerControlledValues(name string, vpaResourcePolicy *vpa_types.PodResourcePolicy) vpa_types.ContainerControlledValues {
	containerPolicy := GetContainerResourcePolicy(name, vpaResourcePolicy)
	if containerPolicy == nil || containerPolicy.ControlledValues == nil {
		return vpa_types.ContainerControlledValuesRequestsAndLimits
	}
	return *containerPolicy.ControlledValues
}

func isCheckpointNotFoundErr(err error, checkpointName string) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	const suffix = `" not found`
	if checkpointName == "" {
		return strings.Contains(msg, `"" not found`)
	}
	for idx := 0; idx < len(msg); {
		pos := strings.Index(msg[idx:], checkpointName)
		if pos < 0 {
			return false
		}
		abs := idx + pos
		after := abs + len(checkpointName)
		if abs > 0 && msg[abs-1] == '"' && after+len(suffix) <= len(msg) && msg[after:after+len(suffix)] == suffix {
			return true
		}
		idx = abs + 1
	}
	return false
}

// PatchOrCreateVpaCheckpointRaw patches the checkpoint /status using a
// pre-serialized JSON patch payload and invokes buildCreateObj only if the
// checkpoint does not yet exist on the API server.
func PatchOrCreateVpaCheckpointRaw(
	vpaCheckpointClient vpa_api.VerticalPodAutoscalerCheckpointInterface,
	namespace, checkpointName, containerName string,
	patchBytes []byte,
	buildCreateObj func() (*vpa_types.VerticalPodAutoscalerCheckpoint, error),
) error {
	_, err := vpaCheckpointClient.Patch(context.TODO(), checkpointName, types.JSONPatchType, patchBytes, metav1.PatchOptions{})
	if isCheckpointNotFoundErr(err, checkpointName) {
		vpaCheckpoint, buildErr := buildCreateObj()
		if buildErr != nil {
			return buildErr
		}
		_, err = vpaCheckpointClient.Create(context.TODO(), vpaCheckpoint, metav1.CreateOptions{})
	}
	if err != nil {
		return fmt.Errorf("cannot save checkpoint for vpa %s/%s container %s. Reason: %+v", namespace, checkpointName, containerName, err)
	}
	return nil
}

// CreateOrUpdateVpaCheckpoint updates the status field of the VPA Checkpoint API object.
// If object doesn't exits it is created.
func CreateOrUpdateVpaCheckpoint(vpaCheckpointClient vpa_api.VerticalPodAutoscalerCheckpointInterface,
	vpaCheckpoint *vpa_types.VerticalPodAutoscalerCheckpoint) error {
	patches := []patchRecord{{
		Op:    "replace",
		Path:  "/status",
		Value: vpaCheckpoint.Status,
	}}
	patchBytes, err := json.Marshal(patches)
	if err != nil {
		return fmt.Errorf("cannot marshal VPA checkpoint status patches %+v. Reason: %+v", patches, err)
	}
	_, err = vpaCheckpointClient.Patch(context.TODO(), vpaCheckpoint.Name, types.JSONPatchType, patchBytes, metav1.PatchOptions{})
	if isCheckpointNotFoundErr(err, vpaCheckpoint.Name) {
		_, err = vpaCheckpointClient.Create(context.TODO(), vpaCheckpoint, metav1.CreateOptions{})
	}
	if err != nil {
		return fmt.Errorf("cannot save checkpoint for vpa %s/%s container %s. Reason: %+v", vpaCheckpoint.Namespace, vpaCheckpoint.Name, vpaCheckpoint.Spec.ContainerName, err)
	}
	return nil
}

// GetExpiredStartupCPUBoostAnnotations returns the names of the containers that have passed their startup boost duration.
func GetExpiredStartupCPUBoostAnnotations(pod *corev1.Pod, vpa *vpa_types.VerticalPodAutoscaler) []string {
	var expiredAnnotations []string

	_, readyCond := GetPodCondition(&pod.Status, corev1.PodReady)
	if readyCond == nil || readyCond.Status != corev1.ConditionTrue {
		return expiredAnnotations
	}
	readyTime := readyCond.LastTransitionTime.Time

	for k := range pod.Annotations {
		if containerName, found := strings.CutPrefix(k, annotations.StartupCPUBoostAnnotationPrefix); found {
			boostDuration := getContainerCPUStartupBoostDuration(containerName, vpa)
			if boostDuration == 0 || time.Since(readyTime) > time.Duration(boostDuration)*time.Second {
				expiredAnnotations = append(expiredAnnotations, k)
			}
		}
	}

	return expiredAnnotations
}

func getContainerCPUStartupBoostDuration(containerName string, vpa *vpa_types.VerticalPodAutoscaler) int32 {
	var boostDuration int32
	if vpa.Spec.StartupBoost != nil && vpa.Spec.StartupBoost.CPU != nil && vpa.Spec.StartupBoost.CPU.DurationSeconds != nil {
		boostDuration = *vpa.Spec.StartupBoost.CPU.DurationSeconds // Default to pod-level
	}

	if vpa.Spec.ResourcePolicy != nil {
		crp := GetContainerResourcePolicy(containerName, vpa.Spec.ResourcePolicy)
		if crp != nil && crp.StartupBoost != nil && crp.StartupBoost.CPU != nil && crp.StartupBoost.CPU.DurationSeconds != nil {
			boostDuration = *crp.StartupBoost.CPU.DurationSeconds
		}
	}
	return boostDuration
}

// GetBoostRemainingDuration returns the shortest remaining time until the next
// container's startup boost expires. The caller should re-check after processing
// in case other containers have longer durations still pending.
// Returns 0 if all boosts have already expired or if the pod is not ready.
func GetBoostRemainingDuration(pod *corev1.Pod, vpa *vpa_types.VerticalPodAutoscaler) time.Duration {
	_, readyCond := GetPodCondition(&pod.Status, corev1.PodReady)
	if readyCond == nil || readyCond.Status != corev1.ConditionTrue {
		return 0
	}
	readyTime := readyCond.LastTransitionTime.Time

	var minRemaining time.Duration
	found := false
	for k := range pod.Annotations {
		if containerName, ok := strings.CutPrefix(k, annotations.StartupCPUBoostAnnotationPrefix); ok {
			boostDuration := time.Duration(getContainerCPUStartupBoostDuration(containerName, vpa)) * time.Second
			remaining := boostDuration - time.Since(readyTime)
			if remaining <= 0 {
				continue
			}
			if !found || remaining < minRemaining {
				minRemaining = remaining
				found = true
			}
		}
	}
	return minRemaining
}

// PodHasCPUBoostInProgressAnnotation returns true if the pod has any CPU boost in progress annotation.
func PodHasCPUBoostInProgressAnnotation(pod *corev1.Pod) bool {
	if pod.Annotations == nil {
		return false
	}
	for k := range pod.Annotations {
		if strings.HasPrefix(k, annotations.StartupCPUBoostAnnotationPrefix) {
			return true
		}
	}
	return false
}

// IsPodReady returns true if a pod is ready; false otherwise.
func IsPodReady(pod *corev1.Pod) bool {
	_, condition := GetPodCondition(&pod.Status, corev1.PodReady)
	return condition != nil && condition.Status == corev1.ConditionTrue
}

// GetPodCondition extracts the provided condition from the given status and returns that.
// Returns nil and -1 if the condition is not present, and the index of the located condition.
func GetPodCondition(status *corev1.PodStatus, conditionType corev1.PodConditionType) (int, *corev1.PodCondition) {
	if status == nil {
		return -1, nil
	}
	if status.Conditions == nil {
		return -1, nil
	}
	for i := range status.Conditions {
		if status.Conditions[i].Type == conditionType {
			return i, &status.Conditions[i]
		}
	}
	return -1, nil
}
