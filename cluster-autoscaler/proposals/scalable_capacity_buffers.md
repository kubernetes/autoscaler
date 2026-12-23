# Cluster Autoscaler Proposal: Scalable Capacity Buffers

**Author:** Konrad Kurdej ([@kkonrad](http://github.com/kkonrad)) \
**Contributors:** Krzysztof Siedlecki ([@krzysied](http://github.com/krzysied)),
Luiz Oliveira ([@laoj2](http://github.com/laoj2)) \
**Status:** Draft / Proposed \
**Target Repository:**
[kubernetes/autoscaler](https://github.com/kubernetes/autoscaler/tree/master/cluster-autoscaler/proposals)

--------------------------------------------------------------------------------

## 1. Executive Summary

Existing `CapacityBuffer` resources do a great job at declaratively defining
extra cluster capacity. This mechanism works well for cluster administrators by
guaranteeing immediate headroom for scheduled workloads, but those static
buffers incur extra infrastructure costs. We can minimize those costs
significantly if we adjust buffers properly over time.

This proposal introduces **`ScalableCapacityBuffer`** as a first-class,
Kubernetes-native API extension for the Cluster Autoscaler (CA). The core design
principle of `ScalableCapacityBuffer` is **strict architectural decoupling**:

*   The buffer resource defines **what** capacity to reserve (Pod resource
    shapes, tolerations) and **how many** units are currently reserved
    (`.spec.replicas`).
*   All dynamic sizing and scaling decisions are completely delegated to
    external, standardized Kubernetes autoscalers (such as
    `HorizontalPodAutoscaler` (HPA), KEDA, or custom controllers) via standard
    implementation of the Kubernetes `/scale` subresource.

Furthermore, this proposal establishes automated **label selector derivation**
to satisfy upstream Kubernetes HPA validation contracts and enable seamless,
automated capacity claim rate ($C_r$) metric collection.

--------------------------------------------------------------------------------

## 2. Motivation and Use Cases

### 2.1 Reducing Buffer Costs During Constant or Decreasing Load

In standard Kubernetes clusters, infrastructure elasticity is typically
reactive: when workloads scale up, pods enter the `Pending` state, triggering
Cluster Autoscaler (CA) to provision new worker nodes. Because cloud provider VM
provisioning and node bootstrapping take time, latency-sensitive workloads
experience degraded startup times.

To mitigate this startup latency, operators run static capacity buffers.
However, static buffers present a fundamental economic problem:

*   **Idle Waste During Steady State:** When cluster load is constant, a static
    buffer pool sits unutilized, incurring continuous cloud infrastructure
    costs.
*   **Overpayment During Decreasing Load:** When application traffic declines
    and workloads scale down, static buffers remain at full size, exacerbating
    cluster waste just when compute demand is dropping.

#### Step-by-Step Simulation: Fixed Replicas vs. Scalable Capacity Buffer

The following simulation compares a **fixed replicas Capacity Buffer** (fixed at 3 pods) against a **Scalable Capacity Buffer** (HPA scaling between 1 and 3 pods) over 12 time steps.

```
Legend:
  █ = Workload Pod (1 pod per block)
  ░ = Available Buffer Headroom (1 pod per symbol)
```

```
Time  Workload  Phase         fixed replicas Capacity Buffer      Scalable Capacity Buffer (HPA 1..3)
Step  Demand                  [Workload Need] + [Buffer Avail]    [Workload Need] + [Buffer Avail]
──────────────────────────────────────────────────────────────────────────────────────────────────────────────────────────────────────────────
 t=0    10      Initial       ██████████░░░ (13 pods)             ██████████░   (11 pods)  [Save 2]
 t=1    13      Ramp Up (+3)  █████████████ (13 pods)             █████████████ (13 pods)* <-- *Note: 2 pods had slow start due to no buffer available
 t=2    13      Pause         █████████████░░░ (16 pods)          █████████████░░░ (16 pods)  <-- Buffer fully re-creates to 3 pods!
 t=3    16      Ramp Up (+3)  ████████████████ (16 pods)          ████████████████ (16 pods)  <-- All 3 pods absorbed instantly (buffer -> 0)
 t=4    16      Pause         ████████████████░░░ (19 pods)       ████████████████░░░ (19 pods)  <-- Buffer fully re-creates to 3 pods!
 t=5    19      Ramp Up (+3)  ███████████████████ (19 pods)       ███████████████████ (19 pods)  <-- All 3 pods absorbed instantly (buffer -> 0)
 t=6    19      Stable        ███████████████████░░░ (22 pods)    ███████████████████░░░ (22 pods) (Pods arrive; HPA detects steady state)
 t=7    19      Stable        ███████████████████░░░ (22 pods)    ███████████████████░ (20 pods)  [Save 2] <-- Scales down to 1 pod
 t=8    16      Ramp Down(-3) ████████████████░░░ (19 pods)       ████████████████░ (17 pods)  [Save 2]
 t=9    13      Ramp Down(-3) █████████████░░░ (16 pods)          █████████████░   (14 pods)  [Save 2]
 t=10   10      Ramp Down(-3) ██████████░░░ (13 pods)             ██████████░     (11 pods)  [Save 2]
 t=11   10      Stable        ██████████░░░ (13 pods)             ██████████░     (11 pods)  [Save 2]
```

### 2.2 Mathematical Sizing: $B = C_r \times L_r$

To eliminate idle cost while guaranteeing rapid burst absorption, buffer
headroom must adapt dynamically to scheduling velocity. The optimal buffer size
($B$) at any point in time is governed by the **Capacity Claim Rate** ($C_r$,
net new incoming pods per second) and the **Node Refill Latency** ($L_r$,
seconds required for Cluster Autoscaler to provision a new ready node or extra
capacity in general):

$$B = C_r \times L_r$$

*   **Net Extra Capacity Consumed ($C_r$):** It is important to clarify that
    $C_r$ measures net extra capacity consumed. In a rolling replacement
    scenario where an existing pod is deleted and a new pod of the same size is
    created, the net capacity claim rate is equal to 0 because no additional
    cluster headroom is demanded.
*   **Idealized Metric Representation:** The $B = C_r \times L_r$ equation
    describes an idealized metric working in a perfect scenario. While this
    design outlines how to observe and compute part of this rate automatically,
    the decoupled `ScalableCapacityBuffer` architecture can work with any other
    metrics (such as queue depth, concurrency targets, or application telemetry)
    that might better correlate with cluster load.

--------------------------------------------------------------------------------

## 3. Limitations of Current Capacity Buffers

Before detailing the recommended architecture, it is critical to examine why
existing Capacity Buffer implementations cannot be used effectively in the
mentioned use cases.

### 3.1 Conflict of Authority (Monolithic Coupling)

Current capacity buffer designs attempt to embed autoscaling rules, percentage
calculations, and metric evaluation loops directly inside the buffer Custom
Resource Definition (CRD) and controller. This creates an architectural
**conflict of authority**:

*   If a `CapacityBuffer` internally calculates its own target replicas based on
    internal rules, cluster administrators cannot use standard Kubernetes
    tooling (`HorizontalPodAutoscaler`, KEDA, or VPA) to govern headroom.
*   Integrating custom scaling logic or external metrics adapters becomes
    impossible without modifying the core capacity buffer controller code.

### 3.2 Inability to Leverage Standard HPA Ecosystem Capabilities

Standard Kubernetes `HorizontalPodAutoscaler` (`autoscaling/v2`) provides
battle-tested, highly configurable scaling behavior controls:

*   **Stabilization Windows:**
    `.spec.behavior.scaleDown.stabilizationWindowSeconds` prevents thrashing and
    premature node de-provisioning during transient traffic dips.
*   **Rate Limits and Hysteresis:** Configurable scale-up/scale-down velocity
    limits (`policies.type: Percent` or `Replicas`).
*   **Multi-Metric Evaluation:** Simultaneously evaluating CPU, memory, external
    metrics (e.g., queue depth or claim rate), and object metrics.

Current capacity buffers lack these mature mechanisms and force engineering
teams to endlessly reimplement complex scaling heuristics inside the capacity
reservation controller.

### 3.3 Upstream HPA `/scale` Subresource Validation Mismatch

Standard Kubernetes HPA controllers enforce a strict API contract: the target
resource's `/scale` subresource **must** return a valid, non-empty serialized
label selector in `.status.selector`, and that selector is further validated by
HPA's **ambiguous selector check** to prevent multiple HPAs from targeting the
same set of pods. Legacy buffer primitives that represent purely virtual,
in-memory capacity lack concrete pods matching a label selector in the
Kubernetes API server, causing standard HPA controllers to reject them, flag
overlapping selectors when the buffered workload also uses an HPA, or
miscalculate pod readiness states (see Section 4.4 for detailed caveats and
potential upstream changes).

--------------------------------------------------------------------------------

## 4. Recommended Approach: `ScalableCapacityBuffer` (with Label Selectors)

To overcome these limitations, we recommend introducing
**`ScalableCapacityBuffer`** as a clean, decoupled API layer that implements the
Kubernetes `/scale` subresource and features deterministic label selector
derivation.

`ScalableCapacityBuffer` is designed to resemble the GA `CapacityBuffer`
(`autoscaling.x-k8s.io/v1`) API as closely as possible, preserving familiar
configuration patterns. However, there are four intentional schema modifications
that distinguish it:

1.  **Lack of `percentage` Field:** Proportional scaling rules are omitted
    because dynamic replica calculations are handled externally by HPA or custom
    autoscalers.
2.  **Lack of `limits` Field:** Upper and lower scaling boundaries
    (`minReplicas`, `maxReplicas`) are managed directly inside the HPA
    configuration rather than embedded in the buffer definition.
3.  **Defaulting `spec.replicas` to `1`:** Matching built-in Kubernetes
    scalable workloads (`Deployment`, `StatefulSet`, `ReplicaSet`),
    `.spec.replicas` defaults to `1` (`+kubebuilder:default=1`, with
    `+kubebuilder:validation:Minimum=0` still allowing explicit `0`).
    API-server defaulting guarantees `.spec.replicas` always exists on stored
    objects so `GET /scale` (`ScaleREST.Get` in `apiextensions-apiserver`) never
    fails with HTTP 500 (`the spec replicas field ".spec.replicas" does not
    exist`)—something `CapacityBuffer` cannot safely add without breaking
    `limits`-only buffers (`min(1, limitsReplicas) == 1`), zero-target
    `percentage`-only buffers (`max(1, 0) == 1`), and `AtLeastOneOf` validation.
    Defaulting to `1` rather than `0` is also required for HPA bootstrap: when a
    newly created HPA observes `spec.replicas == 0` without a prior
    `ScaledToZero=True` condition, it treats the target as manually paused and
    sets `ScalingActive=False (ScalingDisabled)` (even on Kubernetes v1.37+ with
    `HPAScaleToZero` enabled and `minReplicas: 0`). Starting at `1` allows HPA
    to evaluate metrics immediately and—when `minReplicas: 0` is configured—to
    scale `1 -> 0` itself, recording `ScaledToZero=True` so subsequent `0 -> N`
    scale-ups work. Operators who intentionally want a paused buffer or a
    dormant KEDA-managed target can still explicitly set `spec.replicas: 0`
    (note that omitting `spec.replicas` will request 1 buffer unit until an
    attached HPA scales it down after `scaleDown.stabilizationWindowSeconds`).
4.  **Selector Fields & Aligned Status:** Adds optional `.spec.selector` and
    `.status.selector` to satisfy the Kubernetes `/scale` subresource contract,
    while keeping the remaining `.status` fields (`replicas`, `readyReplicas`,
    `podTemplateRef`, `podTemplateGeneration`, `provisioningStrategy`, and
    `conditions`) aligned with `CapacityBuffer` `v1`.

### 4.1 Core API Specification

```go
// +groupName=autoscaling.x-k8s.io
package v1alpha1

import (
    metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// ScalableCapacityBufferSpec defines the desired state of ScalableCapacityBuffer.
// +kubebuilder:validation:ExactlyOneOf=podTemplateRef;scalableRef
type ScalableCapacityBufferSpec struct {
    // Replicas is the desired number of buffer units.
    // This field is mutated directly by external controllers (HPA/KEDA) via the /scale subresource.
    // Defaults to 1 (matching Deployment/StatefulSet/ReplicaSet) so .spec.replicas always exists
    // on stored objects (avoiding GET /scale HTTP 500 when omitted) and HPA can bootstrap cleanly
    // instead of entering ScalingDisabled at 0 replicas. Explicit 0 remains valid for paused or
    // KEDA-managed dormant buffers.
    // +kubebuilder:default=1
    // +kubebuilder:validation:Minimum=0
    // +optional
    Replicas *int32 `json:"replicas,omitempty"`

    // PodTemplateRef references a standalone PodTemplate resource in the same namespace
    // defining the shape (CPU, memory, GPU, tolerations) of a single buffer unit.
    // Exactly one of `podTemplateRef`, `scalableRef` must be specified.
    // +optional
    PodTemplateRef *LocalObjectRef `json:"podTemplateRef,omitempty"`

    // ScalableRef references an existing Kubernetes workload (Deployment, StatefulSet, ReplicaSet)
    // in the same namespace. The controller extracts its Pod shape (.spec.template) and label selector.
    // Exactly one of `podTemplateRef`, `scalableRef` must be specified.
    // +optional
    ScalableRef *ScalableRef `json:"scalableRef,omitempty"`

    // Selector is an optional explicit label selector identifying the real workload pods
    // intended to consume this capacity buffer. Overrides automatic derivation.
    // +optional
    Selector *metav1.LabelSelector `json:"selector,omitempty"`

    // ProvisioningStrategy defines how infrastructure capacity is backed.
    // This field is immutable after creation.
    // Defaults to "buffer.x-k8s.io/active-capacity" (matching CapacityBuffer) so the field
    // always exists on stored objects and the self == oldSelf CEL transition rule applies
    // even when omitted at creation (preventing an omitted -> set bypass).
    // +kubebuilder:default="buffer.x-k8s.io/active-capacity"
    // +kubebuilder:validation:MinLength=1
    // +kubebuilder:validation:XValidation:rule="self == oldSelf",message="ProvisioningStrategy is immutable"
    // +optional
    ProvisioningStrategy string `json:"provisioningStrategy,omitempty"`
}

// LocalObjectRef contains the name of the object being referred to.
type LocalObjectRef struct {
    // +kubebuilder:validation:Required
    // +kubebuilder:validation:MinLength=1
    Name string `json:"name"`
}

// ScalableRef contains name, kind, and API group of an object that can be scaled
// (matching CapacityBuffer v1).
type ScalableRef struct {
    // APIGroup of the scalable object. Empty string for the core API group.
    // +optional
    APIGroup string `json:"apiGroup,omitempty"`
    // +kubebuilder:validation:Required
    // +kubebuilder:validation:MinLength=1
    Kind string `json:"kind"`
    // +kubebuilder:validation:Required
    // +kubebuilder:validation:MinLength=1
    Name string `json:"name"`
}

// ScalableCapacityBufferStatus mirrors CapacityBufferStatus with an added Selector field
// for the /scale subresource.
type ScalableCapacityBufferStatus struct {
    // PodTemplateRef is the observed reference to the PodTemplate used to provision the buffer.
    // +optional
    PodTemplateRef *LocalObjectRef `json:"podTemplateRef,omitempty"`

    // Replicas is the actual number of buffer chunks targeted for provisioning.
    // +optional
    Replicas *int32 `json:"replicas,omitempty"`

    // ReadyReplicas is the number of buffer chunks schedulable on existing nodes.
    // +optional
    ReadyReplicas *int32 `json:"readyReplicas,omitempty"`

    // PodTemplateGeneration is the observed generation of the PodTemplate referenced by status.podTemplateRef.
    // +optional
    PodTemplateGeneration *int64 `json:"podTemplateGeneration,omitempty"`

    // ProvisioningStrategy is the observed provisioning strategy used for the buffer.
    // +optional
    ProvisioningStrategy *string `json:"provisioningStrategy,omitempty"`

    // Selector is the serialized label selector served by the /scale subresource.
    // Required to satisfy the Kubernetes /scale subresource contract for HPA compatibility.
    // +optional
    Selector string `json:"selector,omitempty"`

    // Conditions provide a standard mechanism for reporting the buffer's state.
    // +optional
    // +patchMergeKey=type
    // +patchStrategy=merge
    // +listType=map
    // +listMapKey=type
    Conditions []metav1.Condition `json:"conditions,omitempty" patchStrategy:"merge" patchMergeKey:"type"`
}
```

### 4.2 `/scale` Subresource Exposure

The CRD schema exposes the `/scale` subresource via standard Kubebuilder / CRD
markers:

```go
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:subresource:scale:specpath=.spec.replicas,statuspath=.status.replicas,selectorpath=.status.selector
```

### 4.3 Deterministic Label Selector Derivation Pipeline

To satisfy HPA validation contracts and provide an unambiguous query target for
metrics collectors measuring the Capacity Claim Rate ($C_r$), the controller
reconciles `.status.selector` using a strict four-stage hierarchy:

```mermaid
flowchart TD
    Start[Reconcile ScalableCapacityBuffer] --> CheckSpec{Is spec.selector provided?}
    CheckSpec -- Yes --> FormatSpec[Format LabelSelector to string] --> SetStatus[Set status.selector]
    CheckSpec -- No --> CheckRef{Is scalableRef set?}
    CheckRef -- Yes --> ExtractWorkload[Extract .spec.selector from Workload] --> FormatWorkload[Format selector] --> SetStatus
    CheckRef -- No --> ExtractTemplate[Extract labels from PodTemplate.template.metadata.labels]
    ExtractTemplate --> StripHash[Strip ephemeral rollout hash labels] --> FormatTemplate[Format selector] --> SetStatus
```

1.  **Stage 1 (Explicit Override):** If `.spec.selector` is explicitly defined,
    format and populate `.status.selector`.
2.  **Stage 2 (Workload Extraction):** If referencing a workload via
    `.spec.scalableRef` (e.g., `Deployment`), extract its `.spec.selector` and
    format to string.
3.  **Stage 3 (PodTemplate Synthesis):** If referencing a `PodTemplate`,
    synthesize a label selector from `.template.metadata.labels`.
    System-injected ephemeral labels (e.g., `pod-template-hash`,
    `controller-revision-hash`) are stripped so the selector remains invariant
    across application rollouts.
4.  **Stage 4 (Fallback):** Populate empty string `""` if no labels exist (see
    Section 4.4 for the HPA empty-selector caveat and synthetic-selector
    option).

By populating `.status.selector`, external metrics collectors can automatically
watch pod creation events matching that selector to compute real-time claim rate
metrics (`capacity_buffer_claim_rate`) without manual metric configuration.

### 4.4 Open Caveats and Potential Required Changes in HPA (TODO / Community Feedback)

> **TODO / Request for Community Feedback:** While deriving `.status.selector`
> from the buffered workload satisfies HPA's non-empty selector contract and
> enables automated claim-rate ($C_r$) metric collection, it introduces an
> important interaction with upstream HPA validation that we plan to address
> soon and would like to brainstorm with the community.

1.  **HPA Ambiguous Selector Check (Overlapping Selectors):** In upstream
    Kubernetes, the HPA controller validates `.status.selector` not only for
    non-emptiness, but also to ensure that **multiple HPAs do not select an
    overlapping set of pods** (the *ambiguous selector check*, designed to
    prevent two HPAs from fighting over the replica count of the same workload).
    *   If a workload (e.g., `Deployment/my-app`) is already scaled by its own
        HPA (`HPA-1`), and a `ScalableCapacityBuffer` for that workload is
        scaled by a second HPA (`HPA-2`), deriving the workload's pod label
        selector in `ScalableCapacityBuffer.status.selector` causes both `HPA-1`
        and `HPA-2` to report identical or overlapping pod selectors.
    *   Even though `HPA-1` and `HPA-2` scale completely distinct
        `scaleTargetRef` objects (`Deployment` vs. `ScalableCapacityBuffer`) and
        do not conflict on `.spec.replicas`, upstream HPA's ambiguous selector
        check will flag them as conflicting unless that check is relaxed,
        scoped, or disabled for buffer resources.
    *   Similarly, if a `ScalableCapacityBuffer` represents generic cluster-wide
        headroom without workload labels (falling back to `""` in Stage 4),
        upstream HPA will reject the empty selector.
2.  **Pod Lister Queries vs. `External` `AverageValue` Metrics:** Upstream HPA
    uses `.status.selector` to list live pods and filter out unready or missing
    pods when computing Resource/Pod metrics or `External` metrics with
    `target.type: Value`. Because `ScalableCapacityBuffer` replicas represent
    virtual, unclaimed headroom rather than running pods, live pod counts do not
    match buffer `.status.replicas` (and may be `0` before a workload scales
    up). Using `External` metrics with `target.type: AverageValue` avoids
    querying the pod lister for replica calculation
    (`desiredReplicas = ceil(metricValue / targetAverageValue)`), relying only
    on `.status.replicas` from the `/scale` subresource.
3.  **Potential Paths Forward to Brainstorm:**
    *   **Option A — Scope or Relax the Ambiguous Selector Check in HPA:**
        Update upstream HPA validation so that overlapping `.status.selector`
        values are only treated as ambiguous when multiple HPAs target
        controllers that manage actual running pods, or allow virtual capacity
        resources to bypass pod-overlap validation.
    *   **Option B — Separate `/scale` Selector from Workload Claim Selector:**
        Populate `.status.selector` (mapped to `/scale`) with a unique,
        buffer-scoped synthetic selector (e.g.,
        `buffer.x-k8s.io/buffer-name=<name>`) so HPA's non-empty and
        non-overlapping selector validation passes out of the box across all
        existing Kubernetes versions (when using `External` `AverageValue`
        metrics), while exposing the derived workload selector in a dedicated
        status field (e.g., `.status.workloadSelector`) for the claim-rate
        ($C_r$) metrics collector.
    *   **Option C — Other Community Approaches:** We welcome feedback from
        `sig-autoscaling` on whether relaxing HPA's ambiguous selector check or
        decoupling the `/scale` selector is preferred.

--------------------------------------------------------------------------------

## 5. Concrete Configuration Examples (YAML)

Below is an end-to-end Kubernetes-native configuration demonstrating a decoupled
hardware shape, scalable buffer reservation, and HPA policy.

### 5.1 Step 1: The Shape Template (`PodTemplate`)

```yaml
apiVersion: v1
kind: PodTemplate
metadata:
  name: batch-worker-shape
  namespace: data-processing
template:
  metadata:
    labels:
      app.kubernetes.io/name: batch-worker
      tier: heavy-compute
  spec:
    containers:
    - name: reserve
      image: registry.k8s.io/pause:3.9
      resources:
        requests:
          cpu: "8"
          memory: "32Gi"
```

### 5.2 Step 2: The Scalable Buffer (`ScalableCapacityBuffer`)

```yaml
apiVersion: autoscaling.x-k8s.io/v1alpha1
kind: ScalableCapacityBuffer
metadata:
  name: batch-worker-buffer
  namespace: data-processing
spec:
  replicas: 2 # Dynamically mutated by HPA
  podTemplateRef:
    name: batch-worker-shape
  provisioningStrategy: buffer.x-k8s.io/active-capacity
```

### 5.3 Step 3: The Scaling Policy (`HorizontalPodAutoscaler`)

```yaml
apiVersion: autoscaling/v2
kind: HorizontalPodAutoscaler
metadata:
  name: batch-worker-buffer-hpa
  namespace: data-processing
spec:
  scaleTargetRef:
    apiVersion: autoscaling.x-k8s.io/v1alpha1
    kind: ScalableCapacityBuffer
    name: batch-worker-buffer
  minReplicas: 0 # Scales to 0 during zero pod scheduling activity (requires HPAScaleToZero)
  maxReplicas: 50
  metrics:
  - type: External
    external:
      metric:
        name: capacity_buffer_claim_rate # Measured rate of matching Pod creations (pods/sec)
        selector:
          matchLabels:
            buffer_name: batch-worker-buffer
      target:
        # AverageValue computes desiredReplicas = ceil(metricValue / averageValue) directly
        # without querying live pods via status.selector (see Section 4.4).
        # Here averageValue = 1 / L_r (e.g. 1 / 60s ≈ 0.0167 pods/sec per buffer unit),
        # where L_r accounts for VM boot latency and DaemonSet initialization time.
        type: AverageValue
        averageValue: "0.0167"
  behavior:
    scaleUp:
      stabilizationWindowSeconds: 0 # Instant scale-up upon claim surges
      policies:
      - type: Percent
        value: 100
        periodSeconds: 15
    scaleDown:
      stabilizationWindowSeconds: 600 # 10-minute cooldown prevents node churn
      policies:
      - type: Replicas
        value: 1
        periodSeconds: 60
```

--------------------------------------------------------------------------------

## 6. Why `CapacityBuffer` Primitives Are Still Needed

While `ScalableCapacityBuffer` acts as the user-facing, autoscaler-compatible
facade, core foundational **`CapacityBuffer`** primitives remain essential in
the architecture for three key reasons:

### 6.1 Supporting Broader Provisioning Strategies and Buffer Modes

A standardized buffer execution engine must support diverse infrastructure
provisioning models and lifecycle modes. Furthermore, there are provisioning
strategies and buffer modes that are not a good fit for being scaled
dynamically—for example, one-shot/`refillStrategy` buffers (#10108) that
provision a fixed block of capacity once and latch on consumption, or capped
buffers. A core `CapacityBuffer` primitive cleanly abstracts these varied
execution mechanics away from the scaling facade.

### 6.2 Handling Percentage-of-Workload Scaling

While HPA excels at metric-driven scaling ($B = C_r \times L_r$), many cluster
administrators require baseline proportional buffering (e.g., *“Maintain buffer
headroom equal to exactly 15% of the active replica count of
`deployment/web-app`”*). Standard Kubernetes HPA does not natively support
scaling target $A$ as a percentage of target $B$'s replicas without complex
external metric bridges. A lower-level `CapacityBuffer` primitive can natively
implement percentage-to-replica translation loops for proportional baseline
headroom.

### 6.3 Serving as the Execution Backbone for `ScalableCapacityBuffer`

`ScalableCapacityBuffer` acts as an architectural wrapper. It delegates the
complex infrastructure realization (interacting with Cluster Autoscaler
simulation, scheduler predicates, and node provisioning) to core
`CapacityBuffer` mechanics.

--------------------------------------------------------------------------------

## 7. Implementation Architecture (Cluster Autoscaler & Karpenter)

Because `ScalableCapacityBuffer` maps 1:1 to a `replicas`-only `CapacityBuffer`
`v1`, we evaluate two architectural implementation options for backing it in
Cluster Autoscaler (CA) and other `CapacityBuffer` consumers such as Karpenter.

```mermaid
graph TD
    subgraph Control Plane
        HPA[HPA / KEDA] -->|PUT/PATCH /scale replicas| SCB[ScalableCapacityBuffer API]
    end

    subgraph Option 1: In-Memory Injection
        SCB -->|Watched directly| CA_Loop1[Autoscaler Control Loop]
        CA_Loop1 -->|Computes virtual in-memory CBs| CASim1[Node Provisioning Simulation]
    end

    subgraph Option 2: Shared Thin Controller over CapacityBuffer v1
        SCB -->|Reconciles 1:1 replicas-only CB| Ctrl[Shared SCB Controller]
        Ctrl -->|Creates/updates CapacityBuffer v1| K8sAPI[Kubernetes API Server]
        K8sAPI -->|Watched natively| Backends[Cluster Autoscaler / Karpenter]
    end
```

### 7.1 Option 1: In-Memory Virtual Injection

In this approach, the autoscaler directly watches `ScalableCapacityBuffer`
resources from the Kubernetes API server. When reconciling cluster headroom, it
translates each `ScalableCapacityBuffer` into a **virtual, in-memory
`CapacityBuffer`** fed directly into the existing provisioning core. No
intermediate `CapacityBuffer` objects are persisted to the Kubernetes API
server.

*   **Primary Advantages:**
    *   **Minimal API Server Strain:** Eliminates write amplification.
        High-frequency HPA/KEDA scaling events update only `.spec.replicas` on
        the single `ScalableCapacityBuffer` object without cascading writes to a
        secondary CRD.
    *   **Zero Synchronization Latency:** Updates to buffer sizes take effect
        immediately in the next reconciliation loop without waiting for a
        secondary controller watch hop.
    *   **Single-Object Lifecycle:** No secondary child objects to mirror status
        from or garbage collect.
*   **Trade-offs:**
    *   **Per-Backend Integration:** Each autoscaler backend (Cluster
        Autoscaler, Karpenter, etc.) needs to wire `ScalableCapacityBuffer`
        watchers and status updates into its own buffer subsystem, even though
        it reuses the same underlying provisioning core.

### 7.2 Option 2: Shared Thin Controller (Persisted `CapacityBuffer` `v1` Objects)

In this approach, a standalone, backend-agnostic `ScalableCapacityBuffer`
controller reconciles each `ScalableCapacityBuffer` 1:1 into a `replicas`-only
`CapacityBuffer` (`autoscaling.x-k8s.io/v1`) owned via standard Kubernetes
`ownerReferences`, and mirrors the child's status back. Cluster Autoscaler and
Karpenter consume the resulting `CapacityBuffer` `v1` objects natively with zero
changes to their core reconcilers.

*   **Primary Advantages:**
    *   **Single Shared Implementation Across Backends:** One thin controller
        serves both Cluster Autoscaler and Karpenter (and any future
        `CapacityBuffer` `v1` consumer) without duplicating reconcilers or
        adding a second CRD watcher to every backend—parameterized only by any
        provider-specific `provisioningStrategy` validation if needed.
    *   **Fast `v1alpha1` Iteration:** Keeps `ScalableCapacityBuffer` decoupled
        from core autoscaler release cycles while `/scale` and selector
        semantics mature.
*   **Trade-offs:**
    *   **Extra API Server Writes:** Scaling events result in an additional
        `CapacityBuffer` update and status mirror cycle on the API server.
    *   **Reconciliation Hop Latency:** Adds one controller watch/reconcile hop
        between HPA/KEDA `/scale` updates and autoscaler observation (typically
        small relative to node provisioning latency).
    *   **Additional Control Plane Component:** Requires running the thin
        controller alongside the autoscaler (though garbage collection is
        handled cleanly via same-namespace `ownerReferences`).

**Comparison / Starting Point:** Both options are viable and share identical API
semantics. Starting with **Option 2 (Shared Thin Controller)** is attractive for
`v1alpha1` because it lets both Cluster Autoscaler and Karpenter support
`ScalableCapacityBuffer` on top of GA `CapacityBuffer` `v1` without duplicating
reconciler work, while **Option 1 (In-Memory Virtual Injection)** remains a
natural optimization for backends that prefer to avoid secondary CRD writes and
the extra watch hop at high scale. We welcome feedback from `sig-autoscaling`
and Karpenter maintainers on which path to prioritize first.

--------------------------------------------------------------------------------

## 8. Not Recommended Alternatives

For completeness, we briefly document alternative architectural patterns
evaluated during the design phase and explain why they are **not recommended**.

### 8.1 Monolithic `CapacityBuffer` with Internal Autoscaling Engine

*   **Concept:** Adding metric thresholds, percentage math, claim-rate ($C_r$)
    scaling fields, and scaling intervals directly into a monolithic
    `CapacityBuffer` CRD executed internally within the capacity buffer
    controller or Cluster Autoscaler control loop.
*   **Why Rejected:** Violates core Kubernetes modularity design principles.
    Duplicates core HPA functionality, confines scaling heuristics to internal
    control loops, conflicts with external scalers (KEDA/VPA), and forces the
    controller to maintain complex hysteresis and cooldown algorithms.

### 8.2 Proxy / Wrapper CRD Layer (`ScalingWrapperForCB`)

*   **Concept:** Retaining non-scalable `CapacityBuffer` objects and introducing
    a separate proxy CRD (`ScalingWrapperForCB`) that implements `/scale` and
    translates HPA calls into mutations on the underlying buffer.
*   **Why Rejected:** Introduces confusing double-indirection for cluster
    operators (`HPA` $\rightarrow$ `ScalingWrapperForCB` $\rightarrow$
    `CapacityBuffer`). Creates unnecessary control plane boilerplate without any
    functional benefit over a clean unified `ScalableCapacityBuffer` API.

### 8.3 `ScalableCapacityBuffer` Without Label Selector

*   **Concept:** Omitting the label selector derivation pipeline and returning
    an empty string in `.status.selector`.
*   **Why Rejected:** Standard Kubernetes `HorizontalPodAutoscaler` controllers
    enforce strict validation requiring a non-empty, valid label selector on
    target scale subresources, and metrics collectors calculating $C_r$ need a
    deterministic selector to identify which incoming pods consume the buffer.
    Returning an empty selector would fail HPA validation out of the box and
    leave metrics collectors without a target selector (note that interaction
    with HPA's overlapping/ambiguous selector check still requires addressing as
    detailed in Section 4.4).

### 8.4 Adjusting Existing `CapacityBuffer` to be a Scalable Subresource

*   **Concept:** Instead of introducing a new `ScalableCapacityBuffer` CRD,
    mutate the existing `CapacityBuffer` CRD to implement the `/scale`
    subresource (`.spec.replicas` / `.status.replicas`) so standard HPA can
    target it directly. Several variations of this approach were evaluated:
    *   **Option 1A (Drop Percentage for HPA):** Make `CapacityBuffer` a
        scalable resource, remove `.spec.percentage` from the API definition,
        and rely strictly on HPA for scaling.
    *   **Option 1B (Drop Percentage + Deployment Replica Metric):** Make
        `CapacityBuffer` scalable and drop `.spec.percentage`, while introducing
        a deployment/controller replica count metric so HPA can reproduce
        proportional buffer sizing.
    *   **Option 4 (Coexisting Percentage and `/scale`):** Make `CapacityBuffer`
        scalable while attempting to adjust controller semantics to allow both
        internal `percentage` calculations and HPA mutations.
    *   **Option A (Mode-Guarded Scalability — `spec.scalingMode: External` + Conditional `status.selector`):**
        Keep a single `CapacityBuffer` CRD with `/scale`, add an immutable
        opt-in field (e.g., `spec.scalingMode: External`) paired with CEL rules
        forbidding incompatible fields (`percentage`, `limits`, and future
        one-shot/`refillStrategy` or capped modes), and populate
        `status.selector` only on buffers that opted in and are scalable.
*   **Why Rejected:**
    *   **Backward Incompatibility (Options 1A / 1B):** Dropping
        `.spec.percentage` or `.spec.limits` from GA `CapacityBuffer` `v1` is a
        breaking change for existing users who rely on declarative proportional
        or resource-capped headroom.
    *   **Conflict of Authority (Option 4):** Although the `CapacityBuffer`
        controller does not mutate `.spec.replicas`, it computes
        `.status.replicas` as `max(spec.replicas, percentage * target.replicas)`
        capped by `.spec.limits`. When `.spec.percentage` or `.spec.limits`
        coexists with `/scale` (`.spec.replicas`) without strict mutual
        exclusion, `.spec.replicas` and `.status.replicas` diverge—for example,
        HPA writes `.spec.replicas = 2` while the controller reports
        `.status.replicas = 5` from `.spec.percentage`, or HPA scales
        `.spec.replicas` above the ceiling enforced by `.spec.limits`. This
        silently overrides HPA/KEDA control actions, fights configured
        `minReplicas`/`maxReplicas` bounds, and can induce unpredictable scaling
        oscillations or stalled states.
    *   **CRD-Wide `/scale` and Admission Limitations on GA `CapacityBuffer` `v1` (Option A):**
        Because Kubernetes exposes `/scale` per CRD version rather than per
        object, forbidding `scalingMode: External` on incompatible buffers does
        not prevent `/scale` calls against them:
        *   **Unset `spec.replicas` (`percentage`-only / `limits`-only buffers):**
            `GET /scale` returns HTTP 500 (`the spec replicas field
            ".spec.replicas" does not exist`), while default `kubectl scale`
            (`PATCH /scale`) and `PUT /scale` bypass `GET /scale`, pass CEL
            (since `scalingMode` is unset), and silently inject `spec.replicas`.
            Unlike Karpenter's static/dynamic `NodePool` CEL lock
            (`has(self.replicas) == has(oldSelf.replicas)`), GA `CapacityBuffer`
            `v1` already allows combining and transitioning between `replicas`,
            `percentage`, and `limits`, so `spec.replicas` cannot be
            retroactively locked or defaulted without breaking existing `v1`
            buffers and `AtLeastOneOf` validation (#10923).
        *   **Incompatible buffers with `spec.replicas` set** (mixed
            `replicas`+`percentage`/`limits`, or future one-shot/`refillStrategy`
            #10108 / capped buffers): Leaving `status.selector` empty does not
            block `/scale`. HPA clamps non-zero `spec.replicas` outside
            `[minReplicas, maxReplicas]` before checking `status.selector`, and
            direct `/scale` writes by `kubectl scale` and KEDA
            (activation/deactivation, idle/min floors, `paused-replicas`,
            restore-on-delete) ignore `status.selector`. CRD CEL cannot
            distinguish `/scale` writes from normal spec updates, and `/scale`
            admission only sees the projected `autoscaling/v1.Scale` object
            (without `spec.scalingMode` or labels/annotations; gating on
            `status.selector` via an external `ValidatingAdmissionPolicy` cannot
            be bundled in the CRD and breaks while async status is unset).
        *   **GA `v1` Schema Complexity, RBAC, and Immutability:** Adding
            `scalingMode: External` onto freshly-GA `CapacityBuffer` `v1`
            introduces a growing conditional-CEL matrix across `percentage`,
            `limits`, and future `refillStrategy`/capped fields, widens
            `capacitybuffers/scale` RBAC to non-scalable buffers (since RBAC
            cannot filter by `spec.scalingMode`), and—because `scalingMode` must
            be immutable—does not enable in-place conversion anyway.
    *   **Preserving Primitive Responsibility:** Maintaining `CapacityBuffer` as
        a stable, non-scalable foundational primitive (Section 6) allows it to
        cleanly act as the underlying hardware provisioning backbone for diverse
        strategies and lifecycle modes (including one-shot and capped buffers),
        while `ScalableCapacityBuffer` serves as the dedicated `v1alpha1`
        autoscaling facade.

### 8.5 Dedicated `CapacityBufferAutoscaler` (`CBA`) CRD

*   **Concept:** Retain `CapacityBuffer` as a static reservation primitive and
    introduce a new, dedicated `CapacityBufferAutoscaler` (`CBA`) CRD analogous
    to `HorizontalPodAutoscaler`. A dedicated CBA controller would watch `CBA`
    objects, execute evaluation loops, perform validation, and scale
    `CapacityBuffer` replicas directly. To minimize control plane overhead, an
    alternative implementation shortcut evaluated injecting virtual "Fake HPA"
    objects directly into the core HPA controller reconciliation loop.
*   **Primary Advantages:** Provides an API explicitly tailored to capacity
    buffers, enabling custom `workloadPercentage` scaling alongside standard HPA
    metrics without conflicts, while requiring no breaking changes to
    `CapacityBuffer`.
*   **Why Rejected:**
    *   **Requires Modifications to Current Capacity Buffers:** Doing this
        cleanly still requires modifications to current `CapacityBuffer`
        resources (specifically, the removal or deprecation of internal
        percentage mode) to prevent conflicting scaling mechanisms and redundant
        percentage loops.
    *   **Ecosystem Isolation:** A custom autoscaler CRD does not benefit from
        wider Kubernetes tooling (such as KEDA, VPA, GitOps metric visualizers,
        and standardized HPA status reporting) that natively integrates with
        `/scale`-enabled resources.
