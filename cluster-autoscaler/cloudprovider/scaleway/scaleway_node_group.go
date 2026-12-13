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

package scaleway

import (
	"context"
	"fmt"
	"slices"
	"strings"

	apiv1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/api/validate/content"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/autoscaler/cluster-autoscaler/cloudprovider/scaleway/scalewaygo"
	"k8s.io/klog/v2"
	"sigs.k8s.io/cluster-autoscaler/pkg/cloudprovider"
	"sigs.k8s.io/cluster-autoscaler/pkg/config"
	"sigs.k8s.io/cluster-autoscaler/pkg/simulator/framework"
)

// NodeGroup contains configuration info and functions to control a set
// of nodes that have the same capacity and set of labels.
type NodeGroup struct {
	scalewaygo.Client

	nodes map[string]*scalewaygo.Node
	pool  scalewaygo.Pool
}

// MaxSize returns maximum size of the node group.
func (ng *NodeGroup) MaxSize(ctx context.Context) int {
	klog.V(6).Info("MaxSize,called")
	return ng.pool.MaxSize
}

// MinSize returns minimum size of the node group.
func (ng *NodeGroup) MinSize(ctx context.Context) int {
	klog.V(6).Info("MinSize,called")
	return ng.pool.MinSize
}

// TargetSize returns the current target size of the node group. It is possible that the
// number of nodes in Kubernetes is different at the moment but should be equal
// to Size() once everything stabilizes (new nodes finish startup and registration or
// removed nodes are deleted completely). Implementation required.
func (ng *NodeGroup) TargetSize(ctx context.Context) (int, error) {
	klog.V(6).Info("TargetSize,called")
	return ng.pool.Size, nil
}

// IncreaseSize increases the size of the node group. To delete a node you need
// to explicitly name it and use DeleteNode. This function should wait until
// node group size is updated. Implementation required.
func (ng *NodeGroup) IncreaseSize(ctx context.Context, delta int) error {
	klog.V(4).Infof("IncreaseSize,ClusterID=%s,delta=%d", ng.pool.ClusterID, delta)

	if delta <= 0 {
		return fmt.Errorf("delta must be strictly positive, have: %d", delta)
	}

	targetSize := ng.pool.Size + delta

	if targetSize < 0 {
		return fmt.Errorf("size cannot be negative. current: %d delta: %d", ng.pool.Size, delta)
	}

	if targetSize > ng.MaxSize(context.TODO()) {
		return fmt.Errorf("size increase is too large. current: %d desired: %d max: %d", ng.pool.Size, targetSize, ng.MaxSize(context.TODO()))
	}

	updatedPool, err := ng.UpdatePool(context.Background(), ng.pool.ID, targetSize)
	if err != nil {
		return err
	}

	ng.pool.Size = updatedPool.Size
	ng.pool.Status = updatedPool.Status
	return nil
}

// AtomicIncreaseSize tries to increase the size of the node group atomically.
// It returns error if requesting the entire delta fails. The method doesn't wait until the new instances appear.
// Implementation is optional. Implementation of this method generally requires external cloud provider support
// for atomically requesting multiple instances. If implemented, CA will take advantage of the method while scaling up
// BestEffortAtomicScaleUp ProvisioningClass, guaranteeing that all instances required for such a
// ProvisioningRequest are provisioned atomically.
func (ng *NodeGroup) AtomicIncreaseSize(ctx context.Context, delta int) error {
	return cloudprovider.ErrNotImplemented
}

// DeleteNodes deletes nodes from this node group. Error is returned either on
// failure or if the given node doesn't belong to this node group. This function
// should wait until node group size is updated. Implementation required.
func (ng *NodeGroup) DeleteNodes(ctx context.Context, nodes []*apiv1.Node) error {
	// The ctx parameter was added to the NodeGroup interface methods, and all in-tree NodeGroup implementations were mechanically adapted as part of that (PR#10164).
	// This particular method had already been using a Context object internally - its usage was kept as-is, it was just renamed to `emptyCtx`.
	// This should likely be refactored away, and the method should likely just propagate the `ctx` parameter instead.
	emptyCtx := context.Background()
	klog.V(4).Infof("DeleteNodes: %d nodes to reclaim", len(nodes))
	for _, n := range nodes {
		node, ok := ng.nodes[n.Spec.ProviderID]
		if !ok {
			klog.Errorf("DeleteNodes,ProviderID=%s,PoolID=%s,node marked for deletion not found in pool", n.Spec.ProviderID, ng.pool.ID)
			continue
		}

		deletedNode, err := ng.DeleteNode(emptyCtx, node.ID)
		if err != nil {
			return err
		}

		ng.pool.Size--
		ng.nodes[n.Spec.ProviderID].Status = deletedNode.Status
	}

	return nil
}

// ForceDeleteNodes deletes nodes from this node group, without checking for
// constraints like minimal size validation etc. Error is returned either on
// failure or if the given node doesn't belong to this node group. This function
// should wait until node group size is updated.
func (ng *NodeGroup) ForceDeleteNodes(ctx context.Context, nodes []*apiv1.Node) error {
	return cloudprovider.ErrNotImplemented
}

// DecreaseTargetSize decreases the target size of the node group. This function
// doesn't permit to delete any existing node and can be used only to reduce the
// request for new nodes that have not been yet fulfilled. Delta should be negative.
// It is assumed that cloud provider will not delete the existing nodes when there
// is an option to just decrease the target. Implementation required.
func (ng *NodeGroup) DecreaseTargetSize(ctx context.Context, delta int) error {
	klog.V(4).Infof("DecreaseTargetSize,ClusterID=%s,delta=%d", ng.pool.ClusterID, delta)

	if delta >= 0 {
		return fmt.Errorf("delta must be strictly negative, have: %d", delta)
	}

	// A timed-out scale-up can hold a NodeGroup from before new nodes joined.
	// Use the current pool and its nodes to avoid removing existing instances.
	_, pools, err := ng.ListPools(ctx, ng.pool.ClusterID)
	if err != nil {
		return fmt.Errorf("failed to list pools for cluster %s: %w", ng.pool.ClusterID, err)
	}
	i := slices.IndexFunc(pools, func(p scalewaygo.Pool) bool { return p.ID == ng.pool.ID })
	if i < 0 {
		return fmt.Errorf("pool %s not found in cluster %s", ng.pool.ID, ng.pool.ClusterID)
	}
	pool := pools[i]
	if !pool.Autoscaling {
		return fmt.Errorf("autoscaling is disabled for pool %s", pool.ID)
	}

	targetSize := pool.Size + delta
	if targetSize < 0 {
		return fmt.Errorf("size cannot be negative. current: %d delta: %d", pool.Size, delta)
	}
	if targetSize < pool.MinSize {
		return fmt.Errorf("size decrease is too large. current: %d desired: %d min: %d", pool.Size, targetSize, pool.MinSize)
	}

	_, nodes, err := ng.ListNodes(ctx, pool.ClusterID)
	if err != nil {
		return fmt.Errorf("failed to list nodes for cluster %s: %w", pool.ClusterID, err)
	}
	existing := 0
	for _, node := range nodes {
		if node.PoolID == pool.ID && node.Status != scalewaygo.NodeStatusDeleted {
			existing++
		}
	}
	if targetSize < existing {
		return fmt.Errorf("cannot decrease pool %s to %d with %d existing nodes", pool.ID, targetSize, existing)
	}

	updatedPool, err := ng.UpdatePool(ctx, pool.ID, targetSize)
	if err != nil {
		return err
	}

	ng.pool.Size = updatedPool.Size
	ng.pool.Status = scalewaygo.PoolStatusScaling

	return nil
}

// Id returns an unique identifier of the node group.
func (ng *NodeGroup) Id() string {
	return ng.pool.ID
}

// Debug returns a string containing all information regarding this node group.
func (ng *NodeGroup) Debug(ctx context.Context) string {
	klog.V(4).Info("Debug,called")
	return fmt.Sprintf("id:%s,status:%s,version:%s,autoscaling:%t,size:%d,min_size:%d,max_size:%d", ng.Id(), ng.pool.Status, ng.pool.Version, ng.pool.Autoscaling, ng.pool.Size, ng.MinSize(context.TODO()), ng.MaxSize(context.TODO()))
}

// Nodes returns a list of all nodes that belong to this node group.
// It is required that Instance objects returned by this method have Id field set.
// Other fields are optional.
// This list should include also instances that might have not become a kubernetes node yet.
func (ng *NodeGroup) Nodes(ctx context.Context) ([]cloudprovider.Instance, error) {
	klog.V(4).Infof("Nodes,PoolID=%s", ng.pool.ID)

	nodes := make([]cloudprovider.Instance, 0, len(ng.nodes))
	for _, node := range ng.nodes {
		nodes = append(nodes, cloudprovider.Instance{
			Id:     node.ProviderID,
			Status: fromScwStatus(node.Status),
		})
	}

	return nodes, nil
}

// TemplateNodeInfo returns a framework.NodeInfo structure of an empty
// (as if just started) node. This will be used in scale-up simulations to
// predict what would a new node look like if a node group was expanded. The returned
// NodeInfo is expected to have a fully populated Node object, with all of the labels,
// capacity and allocatable information as well as all pods that are started on
// the node by default, using manifest (most likely only kube-proxy). Implementation optional.
func (ng *NodeGroup) TemplateNodeInfo(ctx context.Context) (*framework.NodeInfo, error) {
	klog.V(4).Infof("TemplateNodeInfo,PoolID=%s", ng.pool.ID)
	node := apiv1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name:   ng.pool.Labels[apiv1.LabelHostname],
			Labels: ng.pool.Labels,
		},
		Status: apiv1.NodeStatus{
			Capacity:    apiv1.ResourceList{},
			Allocatable: apiv1.ResourceList{},
		},
	}

	for capacityName, capacityValue := range ng.pool.Capacity {
		node.Status.Capacity[apiv1.ResourceName(capacityName)] = *resource.NewQuantity(capacityValue, resource.DecimalSI)
	}

	for allocatableName, allocatableValue := range ng.pool.Allocatable {
		node.Status.Allocatable[apiv1.ResourceName(allocatableName)] = *resource.NewQuantity(allocatableValue, resource.DecimalSI)
	}

	node.Status.Conditions = cloudprovider.BuildReadyConditions()
	node.Spec.Taints = convertTaints(ng.pool.NodeTaints)

	nodeInfo := framework.NewNodeInfo(&node, nil, framework.NewPodInfo(cloudprovider.BuildKubeProxy(ng.pool.Name), nil))

	return nodeInfo, nil
}

// Exist checks if the node group really exists on the cloud provider side. Allows to tell the
// theoretical node group from the real one. Implementation required.
func (ng *NodeGroup) Exist(ctx context.Context) bool {
	klog.V(4).Infof("Exist,PoolID=%s", ng.pool.ID)
	return true
}

// Create creates the node group on the cloud provider side. Implementation optional.
func (ng *NodeGroup) Create(ctx context.Context) (cloudprovider.NodeGroup, error) {
	return nil, cloudprovider.ErrNotImplemented
}

// Delete deletes the node group on the cloud provider side.
// This will be executed only for autoprovisioned node groups, once their size drops to 0.
// Implementation optional.
func (ng *NodeGroup) Delete(ctx context.Context) error {
	return cloudprovider.ErrNotImplemented
}

// Autoprovisioned returns true if the node group is autoprovisioned. An autoprovisioned group
// was created by CA and can be deleted when scaled to 0.
func (ng *NodeGroup) Autoprovisioned(ctx context.Context) bool {
	return false
}

// GetOptions returns NodeGroupAutoscalingOptions that should be used for this particular
// NodeGroup. Returning a nil will result in using default options.
// Implementation optional. Callers MUST handle `cloudprovider.ErrNotImplemented`.
func (ng *NodeGroup) GetOptions(ctx context.Context, defaults config.NodeGroupAutoscalingOptions) (*config.NodeGroupAutoscalingOptions, error) {
	return nil, cloudprovider.ErrNotImplemented
}

func fromScwStatus(status scalewaygo.NodeStatus) *cloudprovider.InstanceStatus {
	st := &cloudprovider.InstanceStatus{}
	switch status {
	case scalewaygo.NodeStatusReady:
		st.State = cloudprovider.InstanceRunning
	case scalewaygo.NodeStatusCreating, scalewaygo.NodeStatusStarting,
		scalewaygo.NodeStatusRegistering, scalewaygo.NodeStatusNotReady,
		scalewaygo.NodeStatusUpgrading, scalewaygo.NodeStatusRebooting:
		st.State = cloudprovider.InstanceCreating
	case scalewaygo.NodeStatusDeleting:
		st.State = cloudprovider.InstanceDeleting
	case scalewaygo.NodeStatusCreationError:
		st.State = cloudprovider.InstanceCreating
		st.ErrorInfo = &cloudprovider.InstanceErrorInfo{
			ErrorCode:    string(scalewaygo.NodeStatusCreationError),
			ErrorMessage: "scaleway node could not be created",
		}
	case scalewaygo.NodeStatusDeleted:
		st.ErrorInfo = &cloudprovider.InstanceErrorInfo{
			ErrorCode:    string(scalewaygo.NodeStatusDeleted),
			ErrorMessage: "node has already been deleted",
		}
	case scalewaygo.NodeStatusLocked:
		st.ErrorInfo = &cloudprovider.InstanceErrorInfo{
			ErrorCode:    string(scalewaygo.NodeStatusLocked),
			ErrorMessage: "node is locked for legal reasons",
		}
	default:
		st.ErrorInfo = &cloudprovider.InstanceErrorInfo{
			ErrorCode: string(status),
		}
	}

	return st
}

func convertTaints(taints []scalewaygo.Taint) []apiv1.Taint {
	k8sTaints := make([]apiv1.Taint, 0, len(taints))

	for _, taint := range taints {
		var effect apiv1.TaintEffect

		switch apiv1.TaintEffect(taint.Effect) {
		case apiv1.TaintEffectNoExecute:
			effect = apiv1.TaintEffectNoExecute
		case apiv1.TaintEffectNoSchedule:
			effect = apiv1.TaintEffectNoSchedule
		case apiv1.TaintEffectPreferNoSchedule:
			effect = apiv1.TaintEffectPreferNoSchedule
		default:
			klog.Warningf("ignoring taint %s with unsupported effect %s", taint.Key, taint.Effect)
			continue
		}

		if errs := content.IsLabelKey(taint.Key); len(errs) > 0 {
			klog.Warningf("ignoring taint with invalid key %s: %s", taint.Key, strings.Join(errs, "; "))
			continue
		}
		if errs := content.IsLabelValue(taint.Value); len(errs) > 0 {
			klog.Warningf("ignoring taint %s with invalid value %s: %s", taint.Key, taint.Value, strings.Join(errs, "; "))
			continue
		}

		k8sTaints = append(k8sTaints, apiv1.Taint{
			Key:    taint.Key,
			Value:  taint.Value,
			Effect: effect,
		})
	}

	return k8sTaints
}
