# Disruption Cost in Scale-Down Ordering

Author: Yuri Diachenko (YurDuiachenko)

## Background

Currently, there is no shared workload-level API for expressing disruption cost of a pod across different node autoscalers:

- Cluster Autoscaler does not consider pod disruption cost in the scale-down process, so it can pick nodes whose removal will be more disruptive than others.
- Karpenter uses its own `controller.kubernetes.io/pod-deletion-cost` and `karpenter.sh/disruption-cost` annotations for node disruption scoring.

Users can also prevent specific pods from eviction by using autoscaler-specific annotations such as `cluster-autoscaler.kubernetes.io/safe-to-evict` or `karpenter.sh/do-not-disrupt`, 
but it delays or completely blocks the scale-down process rather than ordering it.

## High level proposal

The proposal is to introduce a new cluster-scoped custom resource `PodDisruptionCost`:

```yaml
apiVersion: autoscaling.x-k8s.io/v1alpha1
kind: PodDisruptionCost
metadata:
  name: long-running
spec:
  namespaceSelector: {}
  podSelector:
    matchLabels:
      app: long-running
  cost: 100
```

Node autoscalers will match CRs to pods using label selectors, with higher values indicating a higher relative disruption cost.
Each autoscaler can use its own algorithms for aggregation and candidate selection.

Cluster Autoscaler, for example, will sum the disruption costs of the pods that need to be rescheduled and use this total as one of the scoring dimensions in its scale-down strategy.

If there are two removable nodes:

```text
node-a:
  pod api-0     disruption-cost=100
  pod worker-0  disruption-cost=20
  total cost=120

node-b:
  pod api-1     disruption-cost=5
  pod worker-1  disruption-cost=10
  total cost=15
```

`node-b` should be removed before `node-a`.

## Goals

* Allow users to express the relative disruption cost of evicting a pod.
* Define a common API that can be consumed by different node autoscalers.
* Add another layer of ordering to the scale-down process.
* Protect long-running processes from being shut down and made to start over.
* Reduce avoidable disruption to workloads that are expensive to restart.

## Non-Goals

* Define Karpenter-specific scoring, normalization, consolidation behavior, feature gates, or migration.
* Unify autoscaler-specific hard eviction controls such as `cluster-autoscaler.kubernetes.io/safe-to-evict` and `karpenter.sh/do-not-disrupt`.
* Guarantee a strict pod or node disruption order.

## Detailed design

### Use cases

#### Case #1: Long-running jobs

Disruption cost of a long-running pods should change over time


```yaml
apiVersion: autoscaling.k8s.io/v1alpha1
kind: PodDisruptionCost
metadata:
  name: training
spec:
  namespaceSelector:
    matchLabels:
      team: research
  podSelector:
    matchLabels:
      app: training
  cost: 100
  maxCost: 1000
  costChange: 50
  period: 1h
```

#### Case #2: Expensive startup

The disruption cost of a pod with an expensive startup should decrease over time.

For example, an inference service may require a considerable amount of time to download model weights and warm up its cache. 
A user wants to avoid repeated disruptions shortly after the pod starts.

```yaml
apiVersion: autoscaling.x-k8s.io/v1alpha1
kind: PodDisruptionCost
metadata:
  name: inference
spec:
  namespaceSelector:
    matchLabels:
      team: research
  podSelector:
    matchLabels:
      app: inference
  cost: 1000
  minCost: 100
  costChange: 150
  period: 5m
```

In this example, the disruption cost starts at 1000 and decreases by 150 every 5 minutes, reaching its minimum of 100 after 30 minutes.

#### Case #3: Fixed disruption cost across namespaces

A user wants to assign the same disruption cost to a group of pods across multiple namespaces, regardless of how long they have been running.

```yaml
apiVersion: autoscaling.x-k8s.io/v1alpha1
kind: PodDisruptionCost
metadata:
  name: simulation
spec:
  namespaceSelector:
    matchLabels:
      team: research
  podSelector:
    matchLabels:
      app: simulation
  cost: 100
```

All pods labeled `app=simulation` in namespaces labeled `team=research` will have a disruption cost of 100, assuming no other matching resources assign a higher cost.

### PodDisruptionCost CRD

~~The annotation is placed on Pods~~. In practice, users are expected to set it through workload pod templates.

For example:

```yaml
apiVersion: apps/v1
kind: Deployment
metadata:
  name: app
spec:
  template:
    metadata:
      annotations:
        node-autoscaling.kubernetes.io/disruption-cost: "100"
    spec:
      containers:
      - name: app
        image: example/app
```

The common annotation semantics are:

* Node autoscalers only read the annotation and never change it.
* A higher value represents that disrupting the pod is relatively more expensive.
* The annotation is a best-effort preference rather than a hard disruption constraint.

The annotation value is a unitless non-negative integer in the range `[0, MaxInt32]`, so missing, unparsable, negative or out-of-range value should be treated as the default for the autoscaler.

Examples:

| Value              | seen as                     |
| ------------------ |-----------------------------|
| missing annotation | autoscaler default          |
| `"0"`              | 0                           |
| `"10"`             | 10                          |
| `"-1"`             | invalid, treated as default |
| `"abc"`            | invalid, treated as default |
| `"10.5"`           | invalid, treated as default |
| overflow           | invalid, treated as default |

### Design choices

#### Choice of API Shape

Typed API podSpec field vs Label vs Annotation

The proposed API group is autoscaling.x-k8s.io, consistent with other node autoscaling APIs such as ProvisioningRequest and CapacityBuffer

#### Choice of Scope

On the first sight, it might appear that `PodDisruptionCost` is similar to `PodDisruptionBudget` and its true! 
But while PBD is namespaced I think PDC should be cluster-wide, heres why:

- PDB stick to pods of specific workload in a specific namespace and bounds there and PDC affect whole cluster even if it stick to the same pods as PDB

#### Choice of Status field


### Relationship to existing APIs

#### PriorityClass


#### Pod Deletion Cost

Kubernetes already defines the `controller.kubernetes.io/pod-deletion-cost` annotation, so why is it preferred to introduce a new annotation over reusing the existing one?

While both annotations are placed on pods and have similar naming, they have different shapes and consumers:

- `controller.kubernetes.io/pod-deletion-cost` is a relative ordering signal between pods that belong to the same ***ReplicaSet***. 
It is consumed by the _ReplicaSet controller_ when deciding which replica should be deleted first during scale down.

- `node-autoscaling.kubernetes.io/disruption-cost` is a relative disruption preference between potentially unrelated pods or workloads. 
It is consumed by _node autoscalers_ when comparing node removal or consolidation candidates.

Reusing `controller.kubernetes.io/pod-deletion-cost` would overload it with two independent meanings, 
while separation allows autoscalers to write or derive it for ReplicaSet coordination without overwriting the user-facing disruption preference.

#### PodDisruptionBudget and WorkloadClass


### Implementation in Cluster Autoscaler

Disruption cost should influence two stages of the Cluster Autoscaler scale-down process:

1. the order in which scale-down candidates are evaluated before removal simulation;
2. the final ordering of removable nodes.

Otherwise, CA will behave incorrectly. 
For example, consider that either node A or node B can be removed, but not both:

```text
node-a:
  total disruption cost=10

node-b:
  total disruption cost=100
```

If node B is evaluated first, the scale-down planner may determine that its pods can be moved to node A and mark node B as unneeded. 
Node A may then never be marked as unneeded. By the time final removable-node ordering is performed, node B may be the only available candidate,
leaving no alternative to prefer.

#### Candidate evaluation ordering

Candidate ordering should be applied after the existing eligibility filtering and before node-removal simulation.

In `Planner.categorizeNodes()`, Cluster Autoscaler first filters out candidates that cannot be removed:

```go
currentlyUnneededNodeNames, utilizationMap, ineligible := p.eligibilityChecker.FilterOutUnremovable(...)
```

The remaining candidates are then evaluated one by one by `SimulateNodeRemoval()`. 
The proposal adds a stable disruption cost ordering between these two steps:

```go
currentlyUnneededNodeNames = sortByPreliminaryDisruptionCost(currentlyUnneededNodeNames)

for _, node := range currentlyUnneededNodeNames {
    removable, unremovable := p.rs.SimulateNodeRemoval(...)
}
```

Candidate nodes with lower preliminary disruption cost should be evaluated first, and candidates with equal preliminary disruption cost should preserve their existing relative order.

#### Final removable-node ordering

The final logic will be implemented in `Planner.NodesToDelete()`.

After CA has already calculated removable nodes:

```go
emptyRemovableNodes, needDrainRemovableNodes, unremovableNodes := p.unneededNodes.RemovableAt(...)
```

`needDrainRemovableNodes` are ordered with `sortByRisk`:

```go
needDrainRemovableNodes = sortByRisk(needDrainRemovableNodes)
```

That ordering should be extended with disruption cost:

```go
needDrainRemovableNodes = sortByRiskAndDisruptionCost(needDrainRemovableNodes)
```

The updated function should preserve the existing `riskyNodes` and `okNodes` grouping and use disruption cost as an additional ordering signal within each group.

The total disruption cost for a node should be calculated as the sum of annotation values on pods listed in `NodeToBeRemoved.PodsToReschedule`.

### Relationship to Karpenter

Karpenter has a related use case for expressing pod disruption cost during consolidation. This proposal captures the same class of user-facing signal as an autoscaler-agnostic annotation under the `node-autoscaling.kubernetes.io` prefix, 
so workloads do not need separate autoscaler-specific annotations for the same disruption preference.

Karpenter-specific scoring, normalization, consolidation behavior, feature gates, and migration remain outside the scope of this proposal.

### Corner cases

* DaemonSet pods do not contribute to node disruption cost.
* `PodDisruptionBudget`s keep their current behavior.
* Pods with `cluster-autoscaler.kubernetes.io/safe-to-evict=false` keep blocking scale-down.
* Pods with `cluster-autoscaler.kubernetes.io/safe-to-evict=on-completion` keep delaying scale-down until completion.

#### Ownership

## Metrics

## Testing

The following unit test scenarios should be added:

* [TC1] Missing, invalid, negative, non-integer, and out-of-range annotation values are treated as absent and resolved to the autoscaler default.
* [TC2] Valid annotation values are parsed and summed for pods in `NodeToBeRemoved.PodsToReschedule`.
* [TC3] Nodes with lower total disruption cost are preferred within the same existing ordering group.
* [TC4] Existing `riskyNodes` and `okNodes` ordering is preserved.
* [TC5] Candidates with lower preliminary disruption cost are evaluated before higher-cost candidates before node-removal simulation.
* [TC6] Existing candidate order is preserved when preliminary disruption costs are equal.
* [TC7] Pods that do not require rescheduling, such as DaemonSet pods, are not included in disruption cost calculation.
* [TC8] Existing behavior is unchanged when the annotation is absent.
* [TC9] Increasing a pod's disruption cost does not make an otherwise equivalent node more preferred for removal.


## Future Work (open question!)

Proposal can be extended, if in addition to Cost semantics we will consider covering hard signals too, such as `cluster-autoscaler.kubernetes.io/safe-to-evict` and `karpenter.sh/do-not-disrupt`. See https://github.com/kubernetes/kubernetes/pull/124800.

If so, we can introduce new well-rounded `PodDisruptionPolicy` CRD. Proposal above will jist move to one of an actions section `action: SetCost`

Similar to any `Policy`, a user could define a set of rules that would be evaluated in order, with the first matching rule determining the disruption behavior for a given pod.

### Example #1: Preventing voluntary disruption

A user wants to prevent critical workloads from being disrupted by node autoscalers during scale-down.

```yaml
apiVersion: autoscaling.x-k8s.io/v1alpha1
kind: PodDisruptionPolicy
metadata:
  name: critical-workloads
spec:
  namespaceSelector: {}
  podSelector:
    matchLabels:
      tier: critical
  rules:
    - action: Protect
```

### Example #2: Time-based disruption protection

A user wants to prevent pods from being disrupted during their first 24 hours of execution. Once this period expires, the default autoscaler behavior applies.

```yaml
apiVersion: autoscaling.x-k8s.io/v1alpha1
kind: PodDisruptionPolicy
metadata:
  name: expensive-startup
spec:
  namespaceSelector: {}
  podSelector:
    matchLabels:
      app: database
  rules:
    - action: Protect
      duration: 24h
```

### Example #3: Age-based disruption cost

A user wants to gradually increase the disruption cost of long-running pods as described in this proposal.

```yaml
apiVersion: autoscaling.x-k8s.io/v1alpha1
kind: PodDisruptionPolicy
metadata:
  name: long-running
spec:
  namespaceSelector: {}
  podSelector:
    matchLabels:
      app: long-running
  rules:
    - action: SetCost
      cost: 100
      maxCost: 1000
      costChange: 50
      period: 1h
```

### Example #4: Combining soft and hard disruption controls

A user wants to prevent pods from being disrupted during their first hour of execution and gradually increase their disruption cost afterwards.

```yaml
apiVersion: autoscaling.x-k8s.io/v1alpha1
kind: PodDisruptionPolicy
metadata:
  name: model-training
spec:
  namespaceSelector: {}
  podSelector:
    matchLabels:
      app: training
  rules:
    - action: Protect
      duration: 1h
    - action: SetCost
      cost: 100
      maxCost: 1000
      costChange: 50
      period: 1h
```

For saving `safe-to-evict=true` volunteer disruption semantics `action: Disrupt` can be added like this:

```yaml
apiVersion: autoscaling.x-k8s.io/v1alpha1
kind: PodDisruptionPolicy
metadata:
  name: model-training
spec:
  namespaceSelector: {}
  podSelector:
    matchLabels:
      app: trained
  rules:
    - action: Allow
```