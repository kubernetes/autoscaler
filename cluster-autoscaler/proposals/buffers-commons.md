# CapacityBuffer Conditions and Shared API Constants

#### Author: Joshua Guo (joshuakguo)

This document is part of the [CapacityBuffer AEP](buffers.md). It defines the status conditions and shared API constants for `CapacityBuffer` v1, and replaces that AEP's list of conditions.

# Summary

This proposal defines the conditions every implementation of `CapacityBuffer` shares:

*   `Active` is new. It is the top-level condition for whether a buffer is valid and actively handled, as configured, by the implementation that serves it. It doesn't change as capacity is used and refilled, so administrators can alert on it ([#10080](https://github.com/kubernetes/autoscaler/issues/10080)).
*   `Provisioned` is new, and says whether all of the capacity the buffer asks for is ready: on nodes that are initialized and ready to run pods, as defined by its provisioning strategy ([#10127](https://github.com/kubernetes/autoscaler/issues/10127)). It changes as capacity is used and refilled.

`ReadyForProvisioning` and `Provisioning`, which the beta API defines, are dropped from the shared API in v1 and move to being Cluster Autoscaler-specific. Cluster Autoscaler keeps setting them for now. Karpenter deprecates them and stops setting them in v1, which is a breaking change from beta to v1 for its readers. The proposal also adds a shared `constants.go` next to the CRD with the shared condition types, the shared reasons, and the default provisioning strategy.

# Motivation

Buffer status has two gaps.

No shared condition says whether a buffer is valid. Cluster Autoscaler and Karpenter both set `ReadyForProvisioning`, but it reports internal state: the buffer controller's handoff to the node autoscaler. Administrators want one condition to alert on when a buffer is broken ([#10080](https://github.com/kubernetes/autoscaler/issues/10080)).

No condition says whether the buffer's capacity is there ([#10127](https://github.com/kubernetes/autoscaler/issues/10127)). `Provisioning` means different things in each implementation: in Cluster Autoscaler, the autoscaler is acting on the buffer; in Karpenter, the replicas fit on existing nodes, including uninitialized ones. `status.readyReplicas` ([#9238](https://github.com/kubernetes/autoscaler/pull/9238), [#10342](https://github.com/kubernetes/autoscaler/pull/10342)) is a count that consumers have to compare to `status.replicas` themselves.

The `CapacityBuffer` API is meant to be independent of the cloud provider and the node autoscaler, but its conditions are defined separately in each node autoscaler. Consumers such as Kueue should be able to read `Active` and `Provisioned` the same way on Cluster Autoscaler and Karpenter.

## Goals

*   Define `Active` and `Provisioned` with the same meaning across implementations
*   Keep capacity out of `Active`, so it stays stable
*   Add `Active` and `Provisioned` without changing what any existing condition means
*   Add a shared place for `CapacityBuffer` API constants
*   Agree on how implementations decide whether a new condition should be shared

## Non-Goals

*   A shared repository for the whole `CapacityBuffer` API ([#9857](https://github.com/kubernetes/autoscaler/issues/9857))
*   A shared meaning for `ReadyForProvisioning` or `Provisioning`, or replacing `status.readyReplicas`
*   Reserving capacity for a specific workload ([#9774](https://github.com/kubernetes/autoscaler/issues/9774))
*   Standardizing implementation-specific condition reasons, or events such as `TriggeredScaleUp` and `NotTriggerScaleUp`
*   New provisioning strategies
*   How `Active` and `Provisioned` apply to buffer types proposed later. Those proposals can refine these definitions.
*   Changing the default `kubectl get capacitybuffers` output ([#10384](https://github.com/kubernetes/autoscaler/issues/10384))

# Proposal

Some conditions are shared across implementations, and the rest stay specific to one implementation. A shared condition has one meaning, defined here and in `constants.go`, so consumers can read it the same way on any implementation. An implementation-specific condition means what its implementation says it means, so consumers shouldn't rely on it across implementations.

The proposed shared conditions are:

*   `Active`: the buffer is valid and actively handled, as configured, by the implementation that serves it. See [Active Condition](#active-condition).
*   `Provisioned`: all of the capacity the buffer asks for is ready. See [Provisioned Condition](#provisioned-condition).
*   `LimitedByQuotas`: `status.replicas` was lowered to fit the quotas that apply to the buffer, such as the namespace's `ResourceQuota`s.

Implementations can set their own conditions alongside these. `ReadyForProvisioning` and `Provisioning` move from the shared API to being Cluster Autoscaler-specific. See [Implementation-Specific Conditions](#implementation-specific-conditions).

## Active Condition

`Active` is the top-level condition for whether a buffer is valid and actively handled, as configured, by the implementation that serves it. Its meaning and reasons are shared, but each implementation decides which checks it runs. For example, Karpenter can also check whether any instance type can satisfy the buffer's constraints.

*   **True:** the buffer is valid, and the implementation serving it is actively handling it as configured.
*   **False:** the implementation found a problem with the buffer. The reason says what kind of problem, and the message gives the details.

When `Active` is False, the implementation sets the first reason that applies:

| Order | Reason | When |
|---|---|---|
| 1 | `ResolutionFailed` | The pod template or replica count can't be resolved, for example because the pod template, the scalable object, or the kind in `spec.scalableRef` doesn't exist. |
| 2 | `Unsatisfiable` (optional, implementation-specific) | The implementation knows that no capacity it can create satisfies the buffer's constraints, for example because the pod template requires a machine type that no node group or NodePool can create. |

Implementations map their checks onto these reasons where they fit, and put the specific cause in the message. For example, Cluster Autoscaler's `scalable-ref-watched` with `UnknownKind` becomes `ResolutionFailed`. An implementation that can't tell whether a buffer is satisfiable never uses `Unsatisfiable`, and those buffers report `Provisioned=False` with `CapacityNotReady` instead.

Implementations use a shared reason whenever one applies. For a check that applies only to one implementation or provider, an implementation can use its own CamelCase reason. A reason that could apply to other implementations is raised the same way as a new condition, described in [Implementation-Specific Conditions](#implementation-specific-conditions).

`Active` reflects the current spec and the objects it references, so it becomes False if, for example, the referenced workload is deleted. It stays True when `status.replicas` is 0, for example because `spec.replicas` is 0 or the scalable workload has scaled to 0, as long as the configuration is valid. It carries `observedGeneration`, so consumers can tell when the latest spec hasn't been evaluated yet. A buffer can be `Active` before any of its capacity exists. Temporary problems, such as a stockout, are reported by `Provisioned`. See [Monitoring Buffers](#monitoring-buffers) for which condition to wait on or alert on.

An implementation sets `Active` and `Provisioned` only on buffers whose provisioning strategy it supports, so a buffer without `Active` hasn't been picked up by any implementation. This assumes at most one implementation serves each strategy in a cluster.

## Provisioned Condition

`Provisioned` is set by the node autoscaler, which knows whether capacity exists. It sets it once `Active` is set, whether True or False, or in the same update if it writes both. Its presence shows that a node autoscaler has picked the buffer up.

*   **True:** the buffer is `Active`, not `LimitedByQuotas`, and every replica in `status.replicas` fits on ready capacity. An `Active` buffer that isn't `LimitedByQuotas` and has 0 replicas is `Provisioned`.
*   **False:** otherwise. The reason says which case applies.

When `Provisioned` is False, the node autoscaler sets the first reason that applies. The order puts the reason that most needs attention first, so a problem that blocks the buffer comes before progress.

| Order | Reason | When |
|---|---|---|
| 1 | `BufferNotActive` | `Active` is not True. |
| 2 | `LimitedByQuota` | A quota or limit configured in the cluster stops the buffer from getting all of its capacity: `LimitedByQuotas` is True, or a `CapacityQuota`, a NodePool limit, or a node group's maximum size blocks the capacity it needs. |
| 3 | `CapacityNotReady` | Some replicas don't fit on ready capacity, and the node autoscaler doesn't know that capacity has been requested for all of them. |
| 4 | `ProvisioningInProgress` (optional, implementation-specific) | Some replicas don't fit on ready capacity yet, and capacity has been requested for all of them. |

For example, workloads use all 10 replicas of a buffer, and the node autoscaler can only get capacity for 5 of them because a node group is at its maximum size. The buffer reports `LimitedByQuota` the whole time, including while those 5 are being provisioned, so the limit stays visible.

`CapacityNotReady` is also the fallback when the node autoscaler can't tell whether capacity has been requested, so consumers can't conclude from it that no capacity is coming. `ProvisioningInProgress` is optional, like `Unsatisfiable`. An implementation that can't reliably tell that capacity has been requested for a buffer, for example because it tracks scale-ups in memory or shares upcoming nodes across the cluster, uses `CapacityNotReady` and puts progress in the message. `ProvisioningInProgress` also isn't a promise: requested capacity can still fail to arrive. Limits from outside the cluster, such as cloud provider quotas, report `CapacityNotReady`. Implementation-specific causes, such as a stockout or a cloud provider quota, go in the message.

Ready capacity is defined by the provisioning strategy, and matches what `status.readyReplicas` counts. For `buffer.x-k8s.io/active-capacity`, it is nodes that are initialized and ready to run pods. Nodes that have launched or registered but aren't initialized yet don't count, such as Cluster Autoscaler's upcoming nodes or Karpenter's NodeClaims that aren't `Initialized`. A buffer whose missing replicas are all on such nodes reports `ProvisioningInProgress`, or `CapacityNotReady` on an implementation that doesn't use it. A strategy that keeps capacity on suspended nodes can count those nodes, even though Kubernetes reports them as not ready. The `status.readyReplicas` doc comment is updated to say this.

A buffer limited by quotas isn't `Provisioned`, even if all of its allowed replicas exist, because it has less capacity than its spec asks for. The `LimitedByQuotas` condition reports quotas that lower `status.replicas`, which today are the namespace's `ResourceQuota`s. Karpenter doesn't apply them today, so it never sets `LimitedByQuotas`. The `LimitedByQuota` reason covers more than that condition: it also covers quotas and limits the node autoscaler enforces when it creates capacity, such as `CapacityQuota`s, NodePool limits, and node group maximum sizes.

`Provisioned` doesn't reserve capacity: any pod that fits can use it.

The node autoscaler writes `Provisioned` in the same update as `status.readyReplicas`, with the `resourceVersion` it read. The two never disagree, and neither is computed from an outdated `status.replicas` or `Active`. `Provisioned`'s `observedGeneration` is the `metadata.generation` that its inputs, `status.replicas` and `Active`, were computed from. The shared spec doesn't say which component writes those inputs, so how an implementation tracks that generation is up to it. For example, Cluster Autoscaler can use `ReadyForProvisioning`'s `observedGeneration`.

As of each node autoscaler update, `Provisioned` is True exactly when `Active` is True, `LimitedByQuotas` isn't, and `status.readyReplicas` equals `status.replicas`. Between updates, `Provisioned` can lag a change to its inputs, such as a higher `status.replicas` after the referenced workload scales. A consumer that acts once on `Provisioned=True` can confirm it against the same inputs, using `status.readyReplicas` at least `status.replicas` so a scale-down doesn't fail the check, and check that `Provisioned`'s `observedGeneration` matches `metadata.generation`.

`Provisioned` is rewritten only when its status, reason, message, or `observedGeneration` changes, or along with a change to `status.readyReplicas`. Messages are deterministic for a given state, so a stable buffer causes no writes. The message can include counts, such as `6 of 10 replicas fit on ready capacity`.

## Implementation-Specific Conditions

The v1 API defines only the shared conditions above. Conditions outside it, such as Cluster Autoscaler's `cluster-autoscaler.kubernetes.io/scalable-ref-watched`, are implementation-specific: the v1 API doesn't define them or commit to maintaining them, and each implementation takes them through its own proposal and graduation process. Consumers that need a stable signal read `Active` and `Provisioned`.

`ReadyForProvisioning` and `Provisioning` are defined by the beta API and are dropped from the shared API in v1. They move to being Cluster Autoscaler-specific: Cluster Autoscaler keeps setting them for now, and its own proposal process decides whether to keep or remove them, including whether they move to a `cluster-autoscaler.kubernetes.io/` prefix. Karpenter stops setting them in v1, which is a breaking change from beta for anyone who reads them on Karpenter. An implementation can also set its own `Ready`, for example so Karpenter users' automation keeps working.

Before an implementation adds a new condition, it discusses it with the other implementations, for example at SIG Autoscaling. The outcome is one of:

*   Report the signal through an existing shared condition, for example as a reason on `Active` or `Provisioned`.
*   Add a new shared condition to this spec and `constants.go`, if more than one implementation needs it.
*   Keep it implementation-specific, if it only applies to one implementation or provider.

## Shared Constants

A new `constants.go` is added to the v1 API package, `cluster-autoscaler/apis/capacitybuffer/autoscaling.x-k8s.io/v1`. It holds the shared condition types, the shared reasons, the default provisioning strategy, and later any shared annotations. Values that already exist, such as `ActiveProvisioningStrategy` and `LimitedByQuotas`, come from the [Cluster Autoscaler](https://github.com/kubernetes-sigs/cluster-autoscaler/blob/main/pkg/capacitybuffer/constants.go) and [Karpenter](https://github.com/kubernetes-sigs/karpenter/blob/main/pkg/apis/autoscaling/v1beta1/constants.go) constants.

The shared reasons cover False only. `metav1.Condition` requires a non-empty reason, so when `Active` or `Provisioned` is True, implementations set one of their choosing, and consumers shouldn't rely on it. The proposed file is in the [Appendix](#appendix-proposed-constantsgo).

## Monitoring Buffers

Administrators can alert on:

*   `Active` missing a few minutes after the buffer is created: no implementation serves its provisioning strategy.
*   `Active` not True: the buffer is broken or can't be satisfied.
*   `Provisioned=False` with `CapacityNotReady` or `LimitedByQuota` for longer than a node takes to start: capacity can't be obtained, or a quota or limit configured in the cluster holds the buffer back.

`ProvisioningInProgress` is normal while a buffer refills. Implementations that don't report it show `CapacityNotReady` instead, which is why that alert waits longer than a node takes to start.

To wait for a buffer, wait on the condition that matches what you need:

*   `kubectl wait --for=condition=Active` returns once the buffer is valid, which can be before any capacity exists.
*   `kubectl wait --for=condition=Provisioned` returns once all of its capacity is ready.

Both conditions carry `observedGeneration`, so neither returns early for a spec change that hasn't been evaluated yet.

## Compatibility with Existing Implementations

No implementation sets `Active` or `Provisioned` today. The closest existing signals are:

| Proposed | Cluster Autoscaler today | Karpenter today |
|---|---|---|
| `Active=True` | `ReadyForProvisioning=True` | `ReadyForProvisioning=True` |
| `Active=False` / `ResolutionFailed` | `ReadyForProvisioning=False` / `error`, or `scalable-ref-watched=False` / `UnknownKind` | `ReadyForProvisioning=False` / `PodTemplateNotFound`, `ScalableRefNotFound`, or `ResolutionFailed` |
| `Active=False` / `Unsatisfiable` | None | None |
| `Provisioned=True` | `status.readyReplicas` equals `status.replicas`, except that at 0 replicas it sets `Provisioning=False` / `BufferIsEmpty` | `Provisioning=True` / `FitsExistingCapacity`, which also counts uninitialized nodes |
| `Provisioned=False` / `BufferNotActive` | `status.readyReplicas` drops to 0, and a buffer that was `Provisioning=True` gets `Provisioning=False` / `NotReadyForProvisioning` | `Provisioning=False` / `NotReadyForProvisioning` |
| `Provisioned=False` / `LimitedByQuota` | `LimitedByQuotas=True`, or a `NotTriggerScaleUp` event when a node group is at its maximum size | None for `ResourceQuota`s; `LimitedByQuotas` is never set |
| `Provisioned=False` / `CapacityNotReady` | `status.readyReplicas` below `status.replicas`, with a `NotTriggerScaleUp` event when no scale-up was possible | `Provisioning=False` / `RequiresNewCapacity` |
| `Provisioned=False` / `ProvisioningInProgress` | A `TriggeredScaleUp` event | `Provisioning=True` / `FitsExistingCapacity` on uninitialized nodes |

Cluster Autoscaler only processes buffers with `ActiveProvisioningStrategy`, while Karpenter processes buffers of every strategy.

Both implementations need to change to match this proposal. The condition list in [`buffers.md`](buffers.md#what-conditions-will-be-specified-in-the-buffer-state) is updated to point here.

# Open Questions

*   **Should a buffer that no node can be created for always be `Active=False` with `Unsatisfiable`?** Karpenter can report it through `Active`, while another implementation might report `Provisioned=False` with `CapacityNotReady`, the same as a stockout. Implementations decide differently when no node fits, and the answer changes as node groups and NodePools change.
*   **How is `Provisioned` computed for [capped buffers](https://github.com/kubernetes/autoscaler/issues/9774)?** They are filled by workloads instead of refilled, so `status.readyReplicas` drops while the buffer works as intended. Pods filling the buffer can also lower `status.replicas` and set `LimitedByQuotas` through the namespace's `ResourceQuota`s. One option is `status.readyReplicas + consumed chunks >= target chunk count`, with `LimitedByQuota` based on the target instead of `status.replicas`. This depends on the capped buffers design.

# Alternatives

## Do nothing

Each implementation keeps its own conditions, and no `Active` or `Provisioned` condition is set.

### Why not?

The implementations have already diverged on `Provisioning`, and changes in one repository aren't reviewed by the other's owners. Consumers such as Kueue would keep handling each implementation separately, with no shared condition for validity or for capacity.

## Use `Ready`, `Accepted`, or `ReadyForProvisioning` instead of `Active`

The shared validity condition is called `Ready`, as [#10080](https://github.com/kubernetes/autoscaler/issues/10080) asks, or `Accepted`, as in the Gateway API ([GEP-1364](https://gateway-api.sigs.k8s.io/geps/gep-1364/)), or `ReadyForProvisioning` becomes the shared condition.

### Why not?

`Ready` reads as the capacity being provisioned. On `Pod`, `Node`, and `NodeClaim` it means working end to end, and a buffer with no capacity yet would show `Ready=True` next to `readyReplicas: 0`. `Accepted` doesn't say the cluster can serve the buffer, and can read as a one-time admission. `ReadyForProvisioning` reports internal state: the handoff from the buffer controller to the node autoscaler, which another implementation might not have. `Active` follows Kueue, a main consumer of buffers, where a `ClusterQueue` is `Active` when it can admit new workloads.

## Make `Active` depend on current capacity

`Active` is True only when the buffer is valid and `Provisioned`.

### Why not?

It would flap whenever workloads use capacity and the node autoscaler refills it, so alerts on it would fire for healthy buffers. Consumers that need all of the capacity can read `Provisioned`.

## Remove `ReadyForProvisioning` and `Provisioning` from every implementation

Every implementation stops setting them in v1, and `Active` and `Provisioned` replace them.

### Why not?

Cluster Autoscaler's readers, including alerts, dashboards, and wrapper APIs, depend on them. Without a conversion webhook, removing a condition from one API version removes it from all of them. Because these conditions aren't part of the shared spec, each implementation decides for its own readers: Karpenter drops them in v1, and Cluster Autoscaler keeps them.

## Handle `Provisioned` differently on a buffer that isn't `Active`

The node autoscaler keeps `Provisioned` at its last value when a buffer becomes invalid, or doesn't set `Provisioned` until the buffer is first `Active=True`.

### Why not?

Keeping the last value lets `Provisioned=True` claim that a configuration that no longer exists is satisfied. Leaving it unset goes against the [API conventions](https://github.com/kubernetes/community/blob/master/contributors/devel/sig-architecture/api-conventions.md#typical-status-properties), which ask controllers to set their conditions the first time they see an object. Two invalid buffers would also report differently depending on their history.

## Leave `Active` reasons to each implementation

Each implementation uses its own reasons for `Active`, as for `ReadyForProvisioning` today.

### Why not?

Consumers and alerts couldn't tell an unresolvable buffer from an unsatisfiable one without knowing which implementation serves it. Shared reasons keep the kind of problem the same everywhere, and the message still carries the details.

## Require `ProvisioningInProgress`, or drop it

Every implementation reports `ProvisioningInProgress` when capacity has been requested, or no implementation does, and `CapacityNotReady` covers all missing capacity.

### Why not?

Requiring it would make implementations that can't reliably track requested capacity per buffer report progress they can't stand behind. Dropping it would hide progress from implementations that can track it.

## Name the quota reason `ExceedsResourceQuotas`, `ExceedsLimits`, or `QuotaExceeded`

The reason names only Kubernetes `ResourceQuota`s, or names the limits in general, or says a quota was exceeded.

### Why not?

`ExceedsResourceQuotas` covers only namespace `ResourceQuota`s, but node autoscalers also enforce `CapacityQuota`s, NodePool limits, and node group maximum sizes, and an administrator acts on all of them the same way: by raising the quota or limit. `ExceedsLimits` can be confused with the buffer's own `spec.limits`. `QuotaExceeded` suggests the buffer went over a quota, when it is held under one. `LimitedByQuota` says the buffer is limited by a quota, and covers all of these. Cloud provider quotas are outside the cluster, so they stay under `CapacityNotReady`.

## Use `status.readyReplicas` instead of a `Provisioned` condition

Consumers compare `status.readyReplicas` to `status.replicas`, as raised on [#10127](https://github.com/kubernetes/autoscaler/issues/10127).

### Why not?

`kubectl wait --for=jsonpath` can only compare a field to a fixed value, so it can't wait for one field to reach another, and a count has no reason. `Provisioned` complements `status.readyReplicas`.

## Put `Provisioning` in the shared constants

`Provisioning` gets one shared meaning, instead of a new `Provisioned` condition.

### Why not?

`Provisioning` names an activity, not an outcome. Consumers care whether capacity is ready, and a fully provisioned buffer isn't "provisioning" anything. Giving it one meaning would also change it for at least one implementation, breaking that implementation's existing readers.

## Document the shared semantics in the original proposal only

The definitions go in [`buffers.md`](buffers.md), and implementations keep their own constants.

### Why not?

Documents can't be imported, so the constants can still drift, and changes to them aren't reviewed next to the CRD.

# Appendix: Proposed `constants.go`

```go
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
```
