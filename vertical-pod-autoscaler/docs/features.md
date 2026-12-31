# Features

## Contents

<!-- toc -->
- [Limits control](#limits-control)
- [Memory Value Humanization](#memory-value-humanization)
- [CPU Recommendation Rounding](#cpu-recommendation-rounding)
- [Memory Recommendation Rounding](#memory-recommendation-rounding)
- [In-Place Updates (<code>InPlaceOrRecreate</code>)](#in-place-updates-inplaceorrecreate)
  - [Usage](#usage)
  - [Behavior](#behavior)
  - [Skipping Disruption Budget for Non-Disruptive Updates](#skipping-disruption-budget-for-non-disruptive-updates)
    - [When Disruption Budgets Are Still Respected](#when-disruption-budgets-are-still-respected)
  - [Requirements:](#requirements)
  - [Limitations](#limitations)
  - [Fallback Behavior](#fallback-behavior)
  - [Monitoring](#monitoring)
- [Eviction-Free In-Place Updates (<code>InPlace</code>)](#eviction-free-in-place-updates-inplace)
  - [Usage](#usage-1)
  - [Behavior](#behavior-1)
  - [Infeasible Attempt Tracking](#infeasible-attempt-tracking)
  - [Requirements](#requirements-1)
  - [Limitations](#limitations-1)
  - [Monitoring](#monitoring-1)
- [CPU Startup Boost](#cpu-startup-boost)
  - [Usage](#usage-2)
  - [Behavior](#behavior-2)
  - [Requirements](#requirements-2)
  - [Configuration](#configuration)
- [Initial Delay](#initial-delay)
  - [Usage](#usage-3)
  - [Behavior](#behavior-3)
  - [Requirements](#requirements-3)
  - [Monitoring](#monitoring-2)
- [DRA Node Allocatable Resources](#dra-node-allocatable-resources)
  - [Behavior](#behavior-4)
  - [Requirements](#requirements-4)
  - [Configuration](#configuration-1)
  - [Limitations](#limitations-2)
<!-- /toc -->

## Limits control

When setting limits VPA will conform to
[resource policies](https://github.com/kubernetes/autoscaler/blob/vertical-pod-autoscaler-1.2.1/vertical-pod-autoscaler/pkg/apis/autoscaling.k8s.io/v1/types.go#L95-L103).
It will maintain limit to request ratio specified for all containers.

VPA will try to cap recommendations between min and max of
[limit ranges](https://kubernetes.io/docs/concepts/policy/limit-range/). If limit range conflicts
with VPA resource policy, VPA will follow VPA policy (and set values outside the limit
range).

To disable getting VPA recommendations for an individual container, set `mode` to `"Off"` in `containerPolicies`.

## Memory Value Humanization

> [!WARNING]
> DEPRECATED: This feature is deprecated as of VPA v1.5.0 and will be removed in a future version. Use `--round-memory-bytes` instead for memory recommendation formatting.

> [!NOTE]
> This feature was added in v1.3.0.


VPA can present memory recommendations in human-readable binary units (KiB, MiB, GiB, TiB) instead of raw bytes, making resource recommendations easier to understand. This feature is controlled by the `--humanize-memory` flag in the recommender component.

When enabled, memory values in recommendations will be:
- Converted to the most appropriate binary unit (KiB, MiB, GiB, or TiB)
- Displayed with up to 2 decimal places for precision
- Applied to target, lower bound, and upper bound recommendations

For example, instead of seeing a memory recommendation of `262144000` bytes, you would see `250.00Mi`.

Note: Due to the conversion to binary units and decimal place rounding, the humanized values may be slightly higher than the raw byte recommendations. For example, 1537 bytes would be shown as "1.50Ki" (1536 bytes). Consider this small difference when doing precise capacity planning.

To enable this feature, set the `--humanize-memory` flag to true when running the VPA recommender:
```bash
--humanize-memory=true
```

## CPU Recommendation Rounding

VPA can provide CPU recommendations rounded up to user-specified values, making it easier to interpret and configure resources. This feature is controlled by the `--round-cpu-millicores` flag in the recommender component.

When enabled, CPU recommendations will be:
- Rounded up to the nearest multiple of the specified millicore value
- Applied to target, lower bound, and upper bound recommendations

For example, with `--round-cpu-millicores=50`, a CPU recommendation of `79m` would be rounded up to `100m`, and a recommendation of `34m` would be rounded up to `50m`.

To enable this feature, set the --round-cpu-millicores flag when running the VPA recommender:

```bash
--round-cpu-millicores=50
```

## Memory Recommendation Rounding

VPA can provide Memory recommendations rounded up to user-specified values, making it easier to interpret and configure resources. This feature is controlled by the `--round-memory-bytes` flag in the recommender component.

When enabled, Memory recommendations will be:
- Rounded up to the nearest multiple of the specified bytes value
- Applied to target, lower bound, and upper bound recommendations

For example, with `--round-memory-bytes=134217728`, a memory recommendation of `200Mi` would be rounded up to `256Mi`, and a recommendation of `80Mi` would be rounded up to `128Mi`.

To enable this feature, set the `--round-memory-bytes` flag when running the VPA recommender:

```bash
--round-memory-bytes=134217728
```

## In-Place Updates (`InPlaceOrRecreate`)

> [!NOTE]
> FEATURE STATE:
> - VPA v1.4.0 [alpha]
> - VPA v1.5.0 [beta]
> - VPA v1.6.0 [ga]

VPA supports in-place updates to reduce disruption when applying resource recommendations. This feature leverages Kubernetes' in-place update capabilities (which is in beta as of Kubernetes 1.33) to modify container resources without requiring pod recreation.
For more information, see [AEP-4016: Support for in place updates in VPA](https://github.com/kubernetes/autoscaler/tree/master/vertical-pod-autoscaler/enhancements/4016-in-place-updates-support)

### Usage

To use in-place updates, set the VPA's `updateMode` to `InPlaceOrRecreate`:
```yaml
apiVersion: autoscaling.k8s.io/v1
kind: VerticalPodAutoscaler
metadata:
  name: my-vpa
spec:
  updatePolicy:
    updateMode: "InPlaceOrRecreate"
```

### Behavior

When using `InPlaceOrRecreate` mode, VPA will first attempt to apply updates in-place, if in-place update fails, VPA will fall back to pod recreation.
Updates are attempted when:
* Container requests are outside the recommended bounds
* Quick OOM occurs
* For long-running pods (>12h), when recommendations differ significantly (>10%)

Important Notes

* Disruption Possibility: While in-place updates aim to minimize disruption, they cannot guarantee zero disruption as the container runtime is responsible for the actual resize operation.

* Memory Limit Downscaling: In the beta version, memory limit downscaling is not supported for pods with resizePolicy: PreferNoRestart. In such cases, VPA will fall back to pod recreation.

### Skipping Disruption Budget for Non-Disruptive Updates

By default, VPA respects disruption budgets (eviction tolerance, min replicas) even for in-place updates. However, when an in-place update doesn't require container restarts, it's truly non-disruptive and these checks may be unnecessarily restrictive.

The `--in-place-skip-disruption-budget` flag (default: `false`) allows VPA to skip disruption budget checks for in-place updates when all containers in the pod have `NotRequired` resize policy for both CPU and memory or no resize policy is defined.

#### When Disruption Budgets Are Still Respected

Even with this flag enabled, disruption budgets are enforced when:
* Any container has `RestartContainer` resize policy for any resource
* The update would result in pod eviction/recreation (fallback scenarios)


### Requirements:

* Kubernetes 1.33+ with `InPlacePodVerticalScaling` feature gate enabled
* VPA version 1.4.0 requires the `InPlaceOrRecreate` feature gate to be enabled. Starting from VPA version 1.5.0, the feature gate is enabled by default, and in VPA version 1.7.0, the feature gate was removed.

### Limitations

* All containers in a pod are updated together (partial updates not supported)
* Memory downscaling requires careful consideration to prevent OOMs
* Updates still respect VPA's standard update conditions and timing restrictions
* In-place updates will fail if they would result in a change to the pod's QoS class

### Fallback Behavior

VPA will fall back to pod recreation in the following scenarios:

* In-place update is [infeasible](https://github.com/kubernetes/enhancements/blob/master/keps/sig-node/1287-in-place-update-pod-resources/README.md#resize-status) (node resources, etc.)
* Update is [deferred](https://github.com/kubernetes/enhancements/blob/master/keps/sig-node/1287-in-place-update-pod-resources/README.md#resize-status) for more than 5 minutes
* Update is in progress for more than 1 hour
* [Pod QoS](https://kubernetes.io/docs/concepts/workloads/pods/pod-qos/) class would change due to the update
* Memory limit downscaling is required with [PreferNoRestart policy](https://github.com/kubernetes/enhancements/blob/master/keps/sig-node/1287-in-place-update-pod-resources/README.md#container-resize-policy)

### Monitoring

VPA provides metrics to track in-place update operations:

* `vpa_updater_in_place_updatable_pods_total`: Number of pods matching in-place update criteria
* `vpa_updater_in_place_updated_pods_total`: Number of pods successfully updated in-place
* `vpa_updater_vpas_with_in_place_updatable_pods_total`: Number of VPAs with pods eligible for in-place updates
* `vpa_updater_vpas_with_in_place_updated_pods_total`: Number of VPAs with successfully in-place updated pods
* `vpa_updater_failed_in_place_update_attempts_total`: Number of failed attempts to update pods in-place.

## Eviction-Free In-Place Updates (`InPlace`)

> [!WARNING]
> FEATURE STATE: VPA v1.7.0 [alpha]

VPA supports an eviction-free in-place update mode for workloads where any disruption is unacceptable. Unlike `InPlaceOrRecreate`, this mode will never evict pods — it only attempts in-place updates and retries when cluster conditions change.
For more information, see [AEP-8818: Eviction-Free In-Place Updates in VPA](https://github.com/kubernetes/autoscaler/tree/master/vertical-pod-autoscaler/enhancements/8818-in-place-only)

### Usage

To use eviction-free in-place updates, enable the `InPlace` feature gate and set the VPA's `updateMode` to `InPlace`:

```bash
--feature-gates=InPlace=true
```

```yaml
apiVersion: autoscaling.k8s.io/v1
kind: VerticalPodAutoscaler
metadata:
  name: my-vpa
spec:
  updatePolicy:
    updateMode: "InPlace"
```

### Behavior

When using `InPlace` mode, VPA will attempt to apply resource updates in-place and never fall back to pod eviction. If an update cannot be applied, VPA defers and retries in subsequent reconciliation loops.

The updater evaluates each pod through the `CanInPlaceUpdate` function, which returns one of the following decisions:

| Decision | Meaning |
|---|---|
| `InPlaceApproved` | Pod can be in-place updated |
| `InPlaceDeferred` | Pod cannot be updated right now; will retry next loop |
| `InPlaceInfeasible` | Update is infeasible; stores the attempt for tracking |
| `InPlaceInfeasibleCached` | Previously cached infeasibility; skips without re-checking |

When a pod is currently undergoing a resize, VPA checks the resize status reported by kubelet:

| Resize Status | Action |
|---|---|
| `ResizeDeferred` | Wait for kubelet to proceed |
| `ResizeInProgress` | Wait for completion |
| `ResizeInfeasible` | Store as infeasible, skip pod |
| `ResizeError` | Transient kubelet error; defer and retry next loop |
| `ResizeNone` | No resize pending, proceed with update evaluation |

### Infeasible Attempt Tracking

VPA tracks infeasible resize attempts to prevent infinite retry loops. When an update is determined to be infeasible (either via kubelet resize status or API server patch rejection), VPA stores the attempted resource values. The pod is only retried when the recommendation changes to have at least one resource value lower than the stored infeasible attempt.

### Requirements

* Kubernetes 1.33+ with `InPlacePodVerticalScaling` feature gate enabled
* VPA version 1.7.0+ with `InPlace` feature gate enabled

### Limitations

* Resizes are never guaranteed to succeed — node capacity constraints may prevent in-place resizes indefinitely
* Memory limit downsizing carries a risk of OOMKill if current usage exceeds the new limit (this is inherent to in-place updates, not VPA-specific)
* The infeasible attempts map is stored in-memory; updater restarts will cause one retry of previously-infeasible attempts

### Monitoring

The same in-place update metrics used for `InPlaceOrRecreate` apply to `InPlace` mode:

* `vpa_updater_in_place_updatable_pods_total`: Number of pods matching in-place update criteria
* `vpa_updater_in_place_updated_pods_total`: Number of pods successfully updated in-place
* `vpa_updater_vpas_with_in_place_updatable_pods_total`: Number of VPAs with pods eligible for in-place updates
* `vpa_updater_vpas_with_in_place_updated_pods_total`: Number of VPAs with successfully in-place updated pods
* `vpa_updater_failed_in_place_update_attempts_total`: Number of failed attempts to update pods in-place

## CPU Startup Boost

> [!WARNING]
> FEATURE STATE: VPA v1.7.0 [alpha]

The CPU Startup Boost feature allows VPA to temporarily increase CPU requests and limits for containers during pod startup. This can help workloads that have high CPU demands during their initialization phase, such as Java applications, to start faster. Once the pod is considered `Ready` and an optional duration has passed, VPA scales the CPU resources back down to their normal levels using an in-place resize.

For more details, see [AEP-7862: CPU Startup Boost](https://github.com/kubernetes/autoscaler/tree/master/vertical-pod-autoscaler/enhancements/7862-cpu-startup-boost).

### Usage

CPU Startup Boost is configured via the `startupBoost` field in the `VerticalPodAutoscalerSpec` or within the per-container `containerPolicies`. This allows for both global and per-container boost configurations.

This example enables a startup boost for all containers in the targeted deployment. The CPU will be multiplied by a factor of 3 for 10 seconds after the pod becomes ready.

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
    updateMode: "Recreate"
  startupBoost:
    cpu:
      type: "Factor"
      factor: 3
      durationSeconds: 10
```

### Behavior

1.  When a pod managed by the VPA is created, the VPA Admission Controller applies the CPU boost.
2.  The VPA Updater monitors the pod. Once the pod's condition is `Ready` and the `startupBoost.cpu.durationSeconds` has elapsed, it scales the CPU resources down in-place.
3.  The scale-down/unboost target is either the VPA recommendation (if VPA is enabled for the container) or the original CPU resources defined in the pod spec.
4.  A container is only boosted when there is a CPU value to boost from: a VPA recommendation or a CPU request in the pod spec. Containers with neither (for example when `updateMode` is `Off` and the pod does not request CPU) are left untouched, because a CPU request added at admission could not be removed again by an in-place resize.
5.  The boosted CPU request and limit are capped at the CPU `max` of the container `LimitRange` in the pod's namespace. When the boosted limit is capped, the boosted request is lowered as well to keep the original request to limit ratio.

### Requirements

*   Kubernetes 1.33+ with the `InPlacePodVerticalScaling` feature gate enabled.
*   VPA version 1.7.0+ with the `CPUStartupBoost` feature gate enabled.

### Configuration

Enable the feature by setting the `CPUStartupBoost` feature gate in the VPA admission-controller and updater components:

```bash
--feature-gates=CPUStartupBoost=true
```

The `startupBoost` field contains a `cpu` field with the following sub-fields:
*   `type`: (Required) The type of boost. Can be `Factor` to multiply the CPU, or `Quantity` to add a specific CPU value.
*   `factor`: (Optional) The multiplier to apply if `type` is `Factor` (e.g., 2 for 2x CPU). Required if `type` is `Factor`.
*   `quantity`: (Optional) The amount of CPU to add if `type` is `Quantity` (e.g., "500m"). Required if `type` is `Quantity`.
*   `durationSeconds`: (Optional) How long to keep the boost active *after* the pod becomes `Ready`. Defaults to `0`.

## Initial Delay

> [!WARNING]
> FEATURE STATE: VPA v1.9.0 [alpha]

`spec.updatePolicy.initialDelaySeconds` delays actuation of recommendations for a period after the VPA is created, giving the recommender time to collect usage data for a new workload. See [AEP-9936](../enhancements/9936-vpa-observation-window/README.md) for the design.

### Usage

```yaml
apiVersion: autoscaling.k8s.io/v1
kind: VerticalPodAutoscaler
metadata:
  name: web-vpa
spec:
  targetRef:
    apiVersion: apps/v1
    kind: Deployment
    name: web
  updatePolicy:
    updateMode: Recreate
    initialDelaySeconds: 21600   # 6 hours
```

### Behavior

* The window starts at the VPA's `creationTimestamp` and lasts `initialDelaySeconds` seconds. Changing `initialDelaySeconds` moves the end of the window.
* During the window the Updater and Admission Controller treat the VPA as if `updateMode` were `Off`, and the Recommender keeps publishing recommendations to `status.recommendation`.
* CPU Startup Boost still applies during the window. A boost that expires during the window is scaled back to the pod's original resources.
* After the window, the configured `updateMode` takes effect.

### Requirements

* VPA version 1.9.0+ with the `VPAInitialDelay` feature gate enabled on the admission-controller, updater and recommender:

```bash
--feature-gates=VPAInitialDelay=true
```

The admission-controller and updater enforce the window, and the recommender reports it in the `InitialDelayActive` condition.

### Monitoring

* The `InitialDelayActive` condition on the VPA is `True` while the window is active and `False` after it ends. It's set by the recommender, so it can lag the end of the window by up to one recommender loop (1 minute by default).
* The updater exports `vpa_updater_vpas_in_initial_delay_total{vpa_size_log2, update_mode}`, the number of VPAs in their initial delay window.

## DRA Node Allocatable Resources

> [!WARNING]
> FEATURE STATE: VPA v1.9.0 [alpha]

With [KEP-5517](https://github.com/kubernetes/enhancements/issues/5517), a pod can get CPU and memory from the devices of its [Dynamic Resource Allocation](https://kubernetes.io/docs/concepts/scheduling-eviction/dynamic-resource-allocation/) claims. The node reserves the resources allocated through claims, listed in `pod.status.extraNodeAllocatableResources`, on top of the requests in the pod spec. VPA recommends requests that cover all the usage of a container, so the usage that a claim already covers is reserved twice.

With the `ExtraNodeAllocatableResources` feature gate enabled, VPA recommends only what a container has to request on top of the resources allocated through its claims.

### Behavior

1.  The recommender computes how much CPU and memory a container needs from its usage, with the usual safety margin, and then subtracts the resources allocated through claims. This applies to the target and to the lower and upper bound.
2.  The resources allocated to a container through claims are those of the devices it uses. A device that several containers of a pod share is divided among them, because the node reserves it only once.
3.  VPA has one recommendation for all pods of a workload, and it sets the requests of a new pod before the scheduler allocates its devices. The recommender therefore subtracts the amount allocated through claims.

As an example, take a container that requests 2 CPUs in its spec, gets 4 CPUs through a claim and uses 6 CPUs. With the safety margin it needs about 6.9 CPUs:

|                       | Request in the spec | Allocated through the claim | Reserved on the node |
|-----------------------|---------------------|-----------------------------|----------------------|
| Without VPA           | 2                   | 4                           | 6                    |
| VPA, feature disabled | about 6.9           | 4                           | about 10.9           |
| VPA, feature enabled  | about 2.9           | 4                           | about 6.9            |

### Requirements

*   Kubernetes 1.38+ with the `DRANodeAllocatableResources` feature gate enabled.
*   VPA version 1.9.0+ with the `ExtraNodeAllocatableResources` feature gate enabled.

VPA needs no additional permissions. Workloads without resources allocated through claims are not affected.

### Configuration

Enable the feature by setting the `ExtraNodeAllocatableResources` feature gate in the VPA recommender:

```bash
--feature-gates=ExtraNodeAllocatableResources=true
```

### Limitations

*   The recommender subtracts one amount for all pods of a workload: the smallest amount that a running pod gets through its claims. The pods normally get the same amount. If they do not, for example because their nodes have different devices, the pods with more than the smallest amount request more than they need. With one pod that gets 4 CPUs and another that gets 2, the recommender subtracts 2 CPUs for both, and the first pod requests 2 CPUs more than it needs. A new pod that gets less than every running pod starts with too little; the recommendation is corrected once that pod is running.
*   While no pod of a workload is running, nothing is subtracted. Pods that are created then, for example by a CronJob or when scaling up from zero, get the full recommendation.
*   In-place updates can raise the limits of a container more than intended, with or without this feature gate, because the kubelet reports its current limits with the resources allocated through claims included.
