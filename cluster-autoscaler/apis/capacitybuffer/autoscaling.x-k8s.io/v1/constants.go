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

package v1

// Constants shared across implementations of the CapacityBuffer API.
// ReadyForProvisioning, Provisioning, and other implementation-specific
// conditions are intentionally not defined here. The v1 API doesn't define them
// or commit to maintaining them.
const (
	// ActiveProvisioningStrategy is the default spec.provisioningStrategy. The node
	// autoscaler adds placeholder pods for the buffer to its scheduling simulation,
	// and scales up so the buffer's capacity stays available.
	ActiveProvisioningStrategy = "buffer.x-k8s.io/active-capacity"

	// ActiveCondition is the top-level condition for whether a buffer is valid and
	// actively handled, as configured, by the implementation that serves it. It is
	// set, with observedGeneration, by the implementation that supports the
	// buffer's provisioning strategy, which decides which checks it covers. It does
	// not change as capacity is used and refilled; see ProvisionedCondition.
	// True: the buffer is valid, and the implementation is actively handling it. It
	// stays True when status.replicas is 0, as long as the configuration is valid.
	// False: the implementation found a problem; the reason and message say which.
	ActiveCondition = "Active"

	// ProvisionedCondition says whether the buffer's capacity is ready. It is set by
	// the node autoscaler once ActiveCondition is set, whether True or False, with
	// observedGeneration set to the generation its inputs, status.replicas and
	// ActiveCondition, were computed from.
	// True: the buffer is Active, not LimitedByQuotas, and every replica in
	// status.replicas fits on ready capacity, as defined by the provisioning
	// strategy and counted by status.readyReplicas. For ActiveProvisioningStrategy,
	// ready capacity is nodes that are initialized and ready to run pods. A buffer
	// that is Active, not LimitedByQuotas, and has 0 replicas is Provisioned.
	// False: otherwise; the reason says why.
	ProvisionedCondition = "Provisioned"

	// LimitedByQuotasCondition is set by the buffer controller. It is True when
	// status.replicas was lowered to fit the quotas that apply to the buffer, such
	// as the namespace's ResourceQuotas; the message lists the limiting quotas.
	LimitedByQuotasCondition = "LimitedByQuotas"

	// Reasons for ActiveCondition=False, in order of precedence. The first one
	// that applies wins. The spec doesn't define reasons for True.

	// ResolutionFailedReason is the reason for Active=False when the pod template
	// or replica count can't be resolved, including when a referenced object
	// doesn't exist.
	ResolutionFailedReason = "ResolutionFailed"

	// UnsatisfiableReason is the reason for Active=False when the implementation
	// knows that no capacity it can create satisfies the buffer's constraints, for
	// example a machine type that no node group or NodePool can create. It
	// is optional and implementation-specific: an implementation that can't tell
	// never uses it.
	UnsatisfiableReason = "Unsatisfiable"

	// Reasons for ProvisionedCondition=False, in order of precedence. The first
	// one that applies wins. The spec doesn't define reasons for True.

	// BufferNotActiveReason is the reason for Provisioned=False when the buffer is
	// not Active.
	BufferNotActiveReason = "BufferNotActive"

	// LimitedByQuotaReason is the reason for Provisioned=False when a quota or
	// limit configured in the cluster stops the buffer from getting all of its
	// capacity. It covers more than LimitedByQuotasCondition, which reports quotas
	// that lower status.replicas: it also covers quotas and limits the node
	// autoscaler enforces when it creates capacity, such as a CapacityQuota, a
	// NodePool limit, or a node group's maximum size. Cloud provider quotas use
	// CapacityNotReadyReason.
	LimitedByQuotaReason = "LimitedByQuota"

	// CapacityNotReadyReason is the reason for Provisioned=False when some replicas
	// don't fit on ready capacity, and the node autoscaler doesn't know that
	// capacity has been requested for all of them. It is also the fallback when
	// the node autoscaler can't tell.
	CapacityNotReadyReason = "CapacityNotReady"

	// ProvisioningInProgressReason is the reason for Provisioned=False when some
	// replicas don't fit on ready capacity yet, and capacity has been requested for
	// all of them. It is optional and implementation-specific: an implementation
	// that can't reliably tell uses CapacityNotReadyReason instead. It doesn't
	// promise that the capacity will arrive.
	ProvisioningInProgressReason = "ProvisioningInProgress"
)
