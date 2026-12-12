# AEP-7862: CPU Startup Boost

<!-- TOC -->
  - [Goals](#goals)
  - [Non-Goals](#non-goals)
- [Proposal](#proposal)
- [Design Details](#design-details)
  - [Workflow](#workflow)
  - [API Changes](#api-changes)
    - [Priority of <code>StartupBoost</code>](#priority-of-startupboost)
  - [Percentage Boost](#percentage-boost)
  - [Validation](#validation)
    - [Static Validation](#static-validation)
    - [Dynamic Validation](#dynamic-validation)
  - [Reactive Unboosting Architecture](#reactive-unboosting-architecture)
  - [Mitigating Failed In-Place Downsizes](#mitigating-failed-in-place-downsizes)
  - [Feature Enablement and Rollback](#feature-enablement-and-rollback)
    - [How can this feature be enabled / disabled in a live cluster?](#how-can-this-feature-be-enabled--disabled-in-a-live-cluster)
  - [Kubernetes Version Compatibility](#kubernetes-version-compatibility)
- [Test Plan](#test-plan)
- [Examples](#examples)
  - [Per-pod configurations (<code>startupBoost</code> configured in <code>VerticalPodAutoscalerSpec</code>)](#per-pod-configurations-startupboost-configured-in-verticalpodautoscalerspec)
    - [Startup CPU Boost Enabled &amp; VPA Disabled](#startup-cpu-boost-enabled--vpa-disabled)
    - [Startup CPU Boost Disabled &amp; VPA Enabled](#startup-cpu-boost-disabled--vpa-enabled)
    - [Startup CPU Boost Enabled &amp; VPA Enabled](#startup-cpu-boost-enabled--vpa-enabled)
  - [Per-container configurations (<code>startupBoost</code> configured in <code>ContainerPolicies</code>)](#per-container-configurations-startupboost-configured-in-containerpolicies)
    - [Startup CPU Boost Enabled &amp; VPA Disabled](#startup-cpu-boost-enabled--vpa-disabled-1)
    - [Startup CPU Boost Disabled &amp; VPA Enabled](#startup-cpu-boost-disabled--vpa-enabled-1)
    - [Startup CPU Boost Enabled &amp; VPA Enabled](#startup-cpu-boost-enabled--vpa-enabled-1)
- [Implementation History](#implementation-history)
<!-- /TOC -->

Long application start time is a known problem for more traditional workloads
running in containerized applications, especially Java workloads. This delay can
negatively impact the user experience and overall application performance. One
potential solution is to provide additional CPU resources to pods during their
startup phase, but this can lead to waste if the extra CPU resources are not
set back to their original values after the pods have started up.

This proposal allows VPA to boost the CPU request and limit of containers during
the pod startup and to scale the CPU resources back down when the pod is
`Ready` or after certain time has elapsed, leveraging the
[in-place pod resize Kubernetes feature](https://github.com/kubernetes/enhancements/tree/master/keps/sig-node/1287-in-place-update-pod-resources).

### Goals

* Allow VPA to boost the CPU request and limit of a pod's containers during the
pod (re-)creation time.
* Allow VPA to scale pods down [in-place](https://github.com/kubernetes/enhancements/tree/master/keps/sig-node/1287-in-place-update-pod-resources)
to the existing VPA recommendation for that container, if any, or to the CPU
resources configured in the pod spec, as soon as their [`Ready`](https://kubernetes.io/docs/concepts/workloads/pods/pod-lifecycle/#pod-conditions)
condition is true and `StartupBoost.CPU.DurationSeconds` has elapsed.

### Non-Goals

* Allow VPA to boost CPU resources of pods outside of the pod (re-)creation
time.
* Allow VPA to boost memory resources.
  * This is out of scope for now because the in-place pod resize feature
  [does not support memory limit decrease yet.](https://github.com/kubernetes/enhancements/tree/758ea034908515a934af09d03a927b24186af04c/keps/sig-node/1287-in-place-update-pod-resources#memory-limit-decreases)

## Proposal

* To extend [`VerticalPodAutoscalerSpec`](https://github.com/kubernetes/autoscaler/blob/vertical-pod-autoscaler-1.3.0/vertical-pod-autoscaler/pkg/apis/autoscaling.k8s.io/v1/types.go#L75)
with a new `StartupBoost` field to allow users to configure the CPU startup
boost.

* To extend [`ContainerResourcePolicy`](https://github.com/kubernetes/autoscaler/blob/vertical-pod-autoscaler-1.3.0/vertical-pod-autoscaler/pkg/apis/autoscaling.k8s.io/v1/types.go#L191)
with a new `StartupBoost` field to allow users to optionally customize the
startup boost behavior for individual containers.

* To enable only startup boost (if the `StartupBoost` config is present in the
VPA object) without having to ALSO use the traditional VPA functionality.

* To support a `Percentage` boost in addition to `Factor` and `Quantity`, so
users can apply a finer-grained multiplier to the CPU request used as the boost
base.

## Design Details

### Workflow

1.  The user first configures the CPU startup boost on their VPA object

1. When a pod targeted by that VPA is created, the kube-apiserver invokes the
VPA Admission Controller


1.  The VPA Admission Controller modifies the pod's containers CPU request and
    limits to align with its `StartupBoost` policy, if specified, during the pod
    creation. The base for the boost calculation is the applicable
    VPA-recommended CPU request. If it is unavailable or zero, the container's
    original CPU request from the pod spec is used as the base. `Factor` applies
    an integer multiplier to this base; `Percentage` applies a finer-grained
    percentage multiplier; `Quantity` adds a fixed CPU quantity.

    The behavior for CPU limits depends on the `ControlledValues` setting in the
    `ContainerResourcePolicy`:

    *   If `ControlledValues` is `RequestsOnly` , the boosted CPU request
        will be capped just below the container's original CPU limit(to preserve pod QoS), if one is set.
    *   If `ControlledValues` is `RequestsAndLimits` (the default), the CPU limit is also boosted.
        The new limit is calculated to maintain the container's original limit-to-request ratio, applied to the new boosted CPU request. In cases where this ratio cannot be established (e.g., if the original CPU limit was unspecified), the limit will not be changed by the boost.

1. The VPA Updater reactively unbooosts pods using an event-driven workqueue.
   A shared pod informer watches for pod add/update events. When a pod becomes
   `Ready` and has a CPU startup boost annotation, it is enqueued to a
   rate-limiting workqueue. Dedicated boost worker goroutines process the queue:

    * If the boost duration has not yet expired, the pod is re-enqueued with a
    precise delay matching the remaining boost duration (using `AddAfter`),
    avoiding unnecessary polling.
    * Once the pod is `Ready` and `StartupBoost.CPU.DurationSeconds` has elapsed,
    the worker scales down the CPU resources to the appropriate non-boosted
    value. This "unboosting" resizes the pod to whatever the recommendation is
    at that moment.

    The specific unboosting behavior is determined by the VPA `updatePolicy`:
    * If `updatePolicy` is `Auto`, `Recreate` or `InPlaceOrRecreate`, the VPA
    Updater will apply the current VPA recommendation, even if it's higher than
    the boosted value.
    * If `updatePolicy` is `Off` for the VPA object, or `mode` is `Off` in a
    container policy, the VPA Updater will revert the CPU resources to the
    values specified in the pod spec.
    * The scale down is applied [in-place](https://github.com/kubernetes/enhancements/tree/master/keps/sig-node/1287-in-place-update-pod-resources).

    The main `RunOnce` loop excludes pods with active CPU startup boost
    annotations from standard eviction and in-place update processing, so they
    are only handled by the boost workers.

### API Changes

The new `StartupBoost` parameter will be added to both:
   * [`VerticalPodAutoscalerSpec`](https://github.com/kubernetes/autoscaler/blob/vertical-pod-autoscaler-1.3.0/vertical-pod-autoscaler/pkg/apis/autoscaling.k8s.io/v1/types.go#L75):
   Will allow users to specify the default CPU startup boost for all containers of the pod targeted by the VPA object.
   * [`ContainerResourcePolicy`](https://github.com/kubernetes/autoscaler/blob/vertical-pod-autoscaler-1.3.0/vertical-pod-autoscaler/pkg/apis/autoscaling.k8s.io/v1/types.go#L191):
   Will allow users to optionally customize the startup boost behavior for individual containers.

Here is the Go struct definition for `CPUStartupBoost`:

```go
// +kubebuilder:validation:Enum=Factor;Quantity;Percentage
type CPUBoostType string

const (
    FactorType     CPUBoostType = "Factor"
    QuantityType   CPUBoostType = "Quantity"
    PercentageType CPUBoostType = "Percentage"
)

// +union
// +kubebuilder:validation:XValidation:rule="(self.type == 'Factor') == has(self.factor)",message="factor is required when type is Factor and forbidden otherwise"
// +kubebuilder:validation:XValidation:rule="(self.type == 'Quantity') == has(self.quantity)",message="quantity is required when type is Quantity and forbidden otherwise"
// +kubebuilder:validation:XValidation:rule="(self.type == 'Percentage') == has(self.percentage)",message="percentage is required when type is Percentage and forbidden otherwise"
type CPUStartupBoost struct {
    // +unionDiscriminator
    // +required
    Type CPUBoostType `json:"type"`

    // +unionMember=Factor
    // +optional
    // +kubebuilder:validation:Minimum=1
    Factor *int32 `json:"factor,omitempty"`

    // +unionMember=Quantity
    // +optional
    Quantity *resource.Quantity `json:"quantity,omitempty"`

    // +unionMember=Percentage
    // +kubebuilder:validation:Minimum=100
    // +kubebuilder:validation:Maximum=10000
    // +optional
    Percentage *int32 `json:"percentage,omitempty"`

    // +optional
    DurationSeconds *int32 `json:"durationSeconds,omitempty"`
}
```

`StartupBoost` will contain the following fields:
  * [Required] `StartupBoost.CPU.Type` (type: `string`): A string that specifies
  the kind of boost to apply. Supported values are:
    * `Factor`: The `StartupBoost.CPU.Factor` field will be interpreted as a
    multiplier for the recommended CPU request. For example, a value of `2` will
    double the CPU request.
    * `Quantity`: The `StartupBoost.CPU.Quantity` field will be interpreted as an
    additional CPU resource quantity (e.g., `"500m"`, `"1"`) to be added to the existing CPU
    request or limit during the boost phase.
    * `Percentage`: The `StartupBoost.CPU.Percentage` field is divided by 100
    and applied as a multiplier to the base CPU request. For example, `150`
    multiplies the base by 1.5.

    > [!NOTE]
    > For forward compatibility, an unrecognized `StartupBoost.CPU.Type` value will be treated as no boost.

  * [Optional] `StartupBoost.CPU.Factor`: (type: `integer`): The factor to apply to the CPU request.
     * Required when `StartupBoost.CPU.Type` is `Factor` and forbidden otherwise.
  * [Optional] `StartupBoost.CPU.Quantity`: (type: `resource.Quantity`): The additional CPU resource quantity.
     * Required when `StartupBoost.CPU.Type` is `Quantity` and forbidden otherwise.
  * [Optional] `StartupBoost.CPU.Percentage` (type: `int32`): A percentage-like
  integer multiplier, divided by 100 and applied to the base CPU request.
     * `100` represents a 1x multiplier, `150` a 1.5x multiplier, and `200` a
     2x multiplier.
     * Ratios below 1x are not permitted. The value must be in `[100, 10000]`.
     * Required when `StartupBoost.CPU.Type` is `Percentage` and forbidden otherwise.
  * [Optional] `StartupBoost.CPU.DurationSeconds` (type: `integer`): if specified, it
  indicates for how long to keep the pod boosted **after** it goes to `Ready`.
     * It defaults to `0` if not specified.

> [!IMPORTANT]
> The boosted CPU value will be capped by
> [`--max-allowed-cpu-boost`](https://github.com/kubernetes/autoscaler/blob/4b40a55bebd2ce184b289cd028969182d15f412c/vertical-pod-autoscaler/pkg/admission-controller/main.go#L86C1-L86C2)
> flag value, if set.

> [!NOTE]
> To ensure that containers are unboosted only after their applications are
> started and ready, it is recommended to configure a
> [Readiness or a Startup probe](https://kubernetes.io/docs/tasks/configure-pod-container/configure-liveness-readiness-startup-probes/)
> for the containers that will be CPU boosted. Check the [Test Plan](#test-plan)
> section for more details on this feature's behavior for different combinations
> of probers + `StartupBoost.CPU.DurationSeconds`.

#### Priority of `StartupBoost`

The new `StartupBoost` field will take precedence over the rest of the fields
in  [`VerticalPodAutoscalerSpec`](https://github.com/kubernetes/autoscaler/blob/vertical-pod-autoscaler-1.3.0/vertical-pod-autoscaler/pkg/apis/autoscaling.k8s.io/v1/types.go#L75)
and [`ContainerResourcePolicy`](https://github.com/kubernetes/autoscaler/blob/vertical-pod-autoscaler-1.3.0/vertical-pod-autoscaler/pkg/apis/autoscaling.k8s.io/v1/types.go#L191),
**except for**:
   * [`VerticalPodAutoscalerSpec.TargetRef`](https://github.com/kubernetes/autoscaler/blob/vertical-pod-autoscaler-1.3.0/vertical-pod-autoscaler/pkg/apis/autoscaling.k8s.io/v1/types.go#L88)
   * [`ContainerResourcePolicy.ContainerName`](https://github.com/kubernetes/autoscaler/blob/vertical-pod-autoscaler-1.3.0/vertical-pod-autoscaler/pkg/apis/autoscaling.k8s.io/v1/types.go#L192-L195)
   * [`ContainerResourcePolicy.ControlledValues`](https://github.com/kubernetes/autoscaler/blob/vertical-pod-autoscaler-1.3.0/vertical-pod-autoscaler/pkg/apis/autoscaling.k8s.io/v1/types.go#L214-L217)

This means that a container's CPU request/limit can be boosted during startup
beyond [`MaxAllowed`](https://github.com/kubernetes/autoscaler/blob/vertical-pod-autoscaler-1.3.0/vertical-pod-autoscaler/pkg/apis/autoscaling.k8s.io/v1/types.go#L203-L206),
for example, or it will be able to be boosted even if CPU is explicitly
excluded from [`ControlledResources`](https://github.com/kubernetes/autoscaler/blob/vertical-pod-autoscaler-1.3.0/vertical-pod-autoscaler/pkg/apis/autoscaling.k8s.io/v1/types.go#L208-L212).

### Percentage Boost

`Percentage` uses the same base CPU request as `Factor` and `Quantity`: the
applicable VPA recommendation, or the original pod CPU request when the
recommendation is unavailable or zero. The configured whole-number percentage
is divided by 100 to calculate the boosted request; for example, `150` applies
a 1.5x multiplier and `250` applies a 2.5x multiplier. This is a startup boost
calculation only and does not change the Recommender's CPU target or other
recommendations.

The value is constrained to `[100, 10000]`, matching the percentage multiplier
range in [AEP-8515](../8515-support-custom-request-to-limit-ratio/README.md).
The `100` minimum permits a 1x no-op, consistent with `Factor` value `1`;
values above `100` increase the base before rounding down to whole millicores
and applying the existing maximum CPU boost cap and `ControlledValues` rules.

### Validation

#### Static Validation

* We will check that the `startupBoost` configuration is valid when VPA objects
are created/updated:
   * The boost factor value is >= 1 (via CRD validation rules).
   * The CRD requires an integer `percentage` in `[100, 10000]` when `type` is
   `Percentage` and forbids it for `Factor` and `Quantity`. The `factor` and
   `quantity` fields are forbidden when `type` is `Percentage`.
   * The [feature enablement](#feature-enablement-and-rollback) flags must be
   on.


#### Dynamic Validation

* The boost is not intended to downscale the container. A multiplier of 1x
  leaves the base CPU request unchanged before applying the existing caps.
* If `Type` is set to `Factor` and `Value` is set to a value that can't be
  parsed as a `float64` (e.g., `500m`), the API must reject the `startupBoost`
  configuration as invalid.

### Reactive Unboosting Architecture

During the alpha phase of the feature, the unboosting mechanism was changed from
a synchronous scan inside the updater's main `RunOnce` loop (which iterated over
all pods every cycle) to a reactive, event-driven model:

1. **Shared pod informer**: The updater uses a `SharedInformerFactory` for pods
   (replacing a standalone reflector-based `PodLister`). This allows both the
   pod lister and pod event handlers to share the same cache.

2. **Workqueue**: A `TypedRateLimitingInterface[string]` workqueue with
   exponential back-off is used to track pods that need unboosting. Pod
   add/update events are filtered — only pods that are `Ready`, have a CPU boost
   annotation, and are not in an ignored namespace are enqueued.

3. **Dedicated boost workers**: Configurable via the
   `--concurrent-cpu-startup-boost-syncs` flag (default: `1`), one or more
   goroutines consume from the workqueue. Each worker:
   * Looks up the pod and its controlling VPA.
   * If the boost duration has not yet expired, re-enqueues with a precise delay
     (`AddAfter`) equal to the remaining time, so no unnecessary polling occurs.
   * If the boost has expired, performs the in-place unboost, respecting
     disruption budget and rate limiting.
   * If the VPA cannot be found after `5` retries, the item is dropped.

4. **Graceful shutdown**: The updater handles `SIGTERM`/`SIGINT` signals. On
   shutdown, the workqueue is drained and worker goroutines are waited on via a
   `WaitGroup`.

### Mitigating Failed In-Place Downsizes

The VPA Updater **will not** evict a pod if it attempted to scaled the pod down
in place (to unboost its CPU resources) and the update failed (see the
[scenarios](https://github.com/kubernetes/autoscaler/blob/0a34bf5d3a71b486bdaa440f1af7f8d50dc8e391/vertical-pod-autoscaler/enhancements/4016-in-place-updates-support/README.md?plain=1#L164-L169) where the VPA
updater will consider that the update failed). This is to avoid an eviction
loop:

1. A pod is created and has its CPU resources boosted
1. The pod meets the conditions to be unboosted. VPA Updater tries to downscale
the pod in-place and it fails.
1. VPA Updater evicts the pod. Logic flow goes back to (1).

### Feature Enablement and Rollback

#### How can this feature be enabled / disabled in a live cluster?

* Feature gates name: `CPUStartupBoost`
* Components depending on the feature gates:
  * admission-controller
  * updater

Enabling of feature gates `CPUStartupBoost` will cause the following to happen:
  * admission-controller to **accept** new VPA objects being created with
`StartupBoost` configured.
  * admission-controller to **boost** CPU resources.
  * updater to register pod event handlers and start boost worker goroutines to
  reactively **unboost** CPU resources.

Disabling of feature gates `CPUStartupBoost` will cause the following to happen:
  * admission-controller to **reject** new VPA objects being created with
  `StartupBoost` configured.
    * A descriptive error message should be returned to the user letting them
    know that they are using a feature gated feature.
  * admission-controller **to not** boost CPU resources, should it encounter a
  VPA configured with a `StartupBoost` config.
  * updater **to not** register pod event handlers or start boost workers. Pods
  with existing boost annotations will not be unboosted.

The updater also accepts the following flag when `CPUStartupBoost` is enabled:
  * `--concurrent-cpu-startup-boost-syncs` (default: `1`): The number of worker
  goroutines processing CPU startup boost unboosting concurrently.

### Kubernetes Version Compatibility

Similarly to [AEP-4016](https://github.com/kubernetes/autoscaler/tree/master/vertical-pod-autoscaler/enhancements/4016-in-place-updates-support#kubernetes-version-compatibility),
`StartupBoost` configuration is built assuming that VPA will be running on a
Kubernetes 1.33+ with the beta version of
[KEP-1287: In-Place Update of Pod Resources](https://github.com/kubernetes/enhancements/issues/1287)
enabled. If this is not the case, VPA's attempt to unboost pods may fail and the
pods may remain boosted for their whole lifecycle.

## Test Plan

Other than comprehensive unit tests, we will also add the following scenarios to
our e2e tests:

* CPU Startup Boost recommendation is applied to pod controlled by VPA until it
becomes `Ready` and `StartupBoost.CPU.DurationSeconds` has elapsed. Then, the pod is
scaled back down in-place. We'll also test the following sub-cases:
  * Boost is applied to all containers of a pod.
  * Boost is applied only to a subset of containers in a pod.
  * Combinations of probes + `StartupBoost.CPU.DurationSeconds`:
    * No probes and no `StartupBoost.CPU.DurationSeconds` specified: unboost will
    likely happen immediately.
    * No probes and a 60s `StartupBoost.CPU.DurationSeconds`: unboost will likely
    happen after 60s.
    * A readiness/startup probe and no `StartupBoost.CPU.DurationSeconds` specified:
    unboost will likely as soon as the pod becomes `Ready`.
    *  A readiness/startup probe and a 60s `StartupBoost.CPU.DurationSeconds`
    specified: unboost will likely happen 60s **after** the pod becomes `Ready`.

* Pod is not evicted if the in-place update fails when scaling the pod back
down.

For `Percentage`, cover:

* CRD validation accepts `100` and `10000`, and rejects a missing percentage,
  values outside the range, and fields from another boost type.
* The Admission Controller divides the percentage by 100 and applies the
  resulting multiplier to the VPA-recommended CPU request, falling back to the
  original CPU request when no recommendation is available.
* `Percentage: 150` produces a 1.5x boost; the maximum CPU boost cap, limit
  handling, and unboosting behavior remain unchanged.

## Examples

Here are some examples of the VPA CR incorporating CPU boosting for different
scenarios.

### Per-pod configurations (`startupBoost` configured in `VerticalPodAutoscalerSpec`)

#### Startup CPU Boost Enabled & VPA Disabled

```yaml
apiVersion: "autoscaling.k8s.io/v1"
kind: VerticalPodAutoscaler
metadata:
  name: example-vpa
spec:
  targetRef:
    apiVersion: "apps/v1"
    kind: Deployment
    name: example
  updatePolicy:
    # This only disables VPA actuations. It doesn't disable
    # startup boost configurations.
    updateMode: "Off"
  startupBoost:
    cpu:
      type: "Factor"
      factor: 3
      durationSeconds: 10
```

#### Startup CPU Boost Disabled & VPA Enabled

```yaml
apiVersion: "autoscaling.k8s.io/v1"
kind: VerticalPodAutoscaler
metadata:
  name: example-vpa
spec:
  targetRef:
    apiVersion: "apps/v1"
    kind: Deployment
    name: example
  updatePolicy:
    updateMode: "Auto"
```

#### Startup CPU Boost Enabled & VPA Enabled

This configuration boosts each container's recommended CPU request by 3x.
If no recommendation is available, the original CPU request is used as the
base.

```yaml
apiVersion: "autoscaling.k8s.io/v1"
kind: VerticalPodAutoscaler
metadata:
  name: example-vpa
spec:
  targetRef:
    apiVersion: "apps/v1"
    kind: Deployment
    name: example
  updatePolicy:
    updateMode: "Auto"
  startupBoost:
    cpu:
      type: "Factor"
      factor: 3
      durationSeconds: 10
```

This configuration boosts each container's recommended CPU request by 50%.
If no recommendation is available, the original CPU request is used as the
base.

```yaml
apiVersion: "autoscaling.k8s.io/v1"
kind: VerticalPodAutoscaler
metadata:
  name: example-vpa
spec:
  targetRef:
    apiVersion: "apps/v1"
    kind: Deployment
    name: example
  updatePolicy:
    updateMode: "Auto"
  startupBoost:
    cpu:
      type: "Percentage"
      percentage: 150
      durationSeconds: 10
```

### Per-container configurations (`startupBoost` configured in `ContainerPolicies`)

#### Startup CPU Boost Enabled & VPA Disabled

All containers under `example` deployment will receive "regular" VPA updates
(VPA is in `"Auto"` mode in this example), **except for**
`boosted-container-name`. `boosted-container-name` will only be CPU
boosted/unboosted (`StartupBoost` is enabled and VPA `Mode` is set to `Off`).

```yaml
apiVersion: "autoscaling.k8s.io/v1"
kind: VerticalPodAutoscaler
metadata:
  name: example-vpa
spec:
  targetRef:
    apiVersion: "apps/v1"
    kind: Deployment
    name: example
  resourcePolicy:
    containerPolicies:
      - containerName: "boosted-container-name"
        # VPA mode is set to Off, so it never changes pod resources for this
        # container. This setting is independent from the startup boost mode.
        # CPU startup boost changes will still be applied.
        mode: "Off"
        startupBoost:
          cpu:
            type: "Quantity"
            quantity: "2"
```

#### Startup CPU Boost Disabled & VPA Enabled

All containers under `example` deployment will receive "regular" VPA updates
and be CPU boosted/unboosted, except for `disable-cpu-boost-for-this-container`.
It has a `containerPolicy` `startupBoost` overriding the global VPA config that
sets the boost factor to 1.

```yaml
apiVersion: "autoscaling.k8s.io/v1"
kind: VerticalPodAutoscaler
metadata:
  name: example-vpa
spec:
  targetRef:
    apiVersion: "apps/v1"
    kind: Deployment
    name: example
  startupBoost:
    cpu:
      type: "Factor"
      factor: 2
  resourcePolicy:
    containerPolicies:
      - containerName: "disable-cpu-boost-for-this-container"
        startupBoost:
          cpu:
            type: "Factor"
            factor: 1
```

#### Startup CPU Boost Enabled & VPA Enabled

All containers under `example` deployment will receive "regular" VPA updates,
**including** `boosted-container-name`. Additionally, `boosted-container-name`
will be CPU boosted/unboosted, because it has a `StartupBoost` config in its
container policy.

```yaml
apiVersion: "autoscaling.k8s.io/v1"
kind: VerticalPodAutoscaler
metadata:
  name: example-vpa
spec:
  targetRef:
    apiVersion: "apps/v1"
    kind: Deployment
    name: example
  resourcePolicy:
    containerPolicies:
      - containerName: "boosted-container-name"
        minAllowed:
          cpu: "250m"
          memory: "100Mi"
        maxAllowed:
          cpu: "500m"
          memory: "600Mi"
        # The CPU boosted resources can go beyond maxAllowed.
        startupBoost:
          cpu:
            type: "Quantity"
            quantity: "4"
```

## Implementation History

* 2026-12-12: Add the `Percentage` CPU startup boost type in addition to the existing "Factor" or "Quantity".
* 2026-08-11: Replace synchronous unboosting in `RunOnce` with a reactive, event-driven workqueue processed by dedicated boost worker goroutines.
* 2026-02-02: Change `startupBoost.cpu.duration` to `startupBoost.cpu.durationSeconds` and its type from string to int32 (seconds).
* 2025-10-04: Update `startupBoost.cpu.type` field to correctly indicate it is a required field, not optional. The field has no default value and must be explicitly set to either "Factor" or "Quantity".
* 2025-08-05: Make some API changes and clarify behavior during and after boost period in the workflow section.
* 2025-06-23: Decouple Startup CPU Boost from InPlaceOrRecreate mode, allow
users to specify a `startupBoost` config in `VerticalPodAutoscalerSpec` and in
`ContainerPolicies` to make the API simpler and add more yaml examples.
* 2025-03-20: Initial version.
