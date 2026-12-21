# AEP-10861: Recommendations for Recurring Batch Jobs

<!-- toc -->
- [Summary](#summary)
- [Motivation](#motivation)
  - [Goals](#goals)
  - [Non-Goals](#non-goals)
- [Proposal](#proposal)
- [Design Details](#design-details)
  - [Pod group](#pod-group)
  - [What works today](#what-works-today)
  - [Remaining gaps](#remaining-gaps)
  - [Test Plan](#test-plan)
- [Implementation History](#implementation-history)
- [Alternatives](#alternatives)
<!-- /toc -->

## Summary

Recurring batch jobs create new pods for every run and delete them when the run ends, so VPA can't learn from them today. This AEP lets a VPA in `Off` mode target a group of pods by label, and keep that group's history across runs. Consumers like the Spark Operator can then read `status.recommendation` and size the next run before submit.

## Motivation

We run recurring Spark jobs. Every run creates new driver and executor pods, and they're deleted when the run ends. VPA can't learn from these today:

- There's no stable controller to put in `targetRef`. Spark executors are owned by the driver pod, and each run gets new objects. The only thing that stays the same across runs is a label.
- Memory-only history is dropped once the pods are gone ([#10211](https://github.com/kubernetes/autoscaler/issues/10211), fix in [#10213](https://github.com/kubernetes/autoscaler/pull/10213)).
- History is tied to the VPA target, which may not exist between runs.

Same problem for Flink, Ray, CI jobs and anything else that runs on a schedule and cleans up after itself.

[#3766](https://github.com/kubernetes/autoscaler/issues/3766) and [#8513](https://github.com/kubernetes/autoscaler/pull/8513) asked for the same thing. On #8513 the ask was to write an AEP first.

### Goals

- A VPA in `Off` mode can target a group of pods by label.
- The group's history is kept across runs, also while none of its pods exist.
- Consumers like the Spark Operator can read `status.recommendation` and size the next run before submit.

### Non-Goals

- Applying recommendations to batch pods. `Off` only and without startup boost, so nothing gets evicted or changed and overlapping VPAs can't fight (the main reason selectors were removed). A batch VPA still must not overlap another VPA on the same pods; like today, that's unsupported ([known limitations](../../docs/known-limitations.md)). JVM jobs need to be sized before submit anyway, since the heap is fixed at start.
- Changing how VPA works for workloads that have a controller.

## Proposal

Use the small pod-group CR suggested in [#3766](https://github.com/kubernetes/autoscaler/issues/3766). It exposes `/scale`, so it works as a normal `targetRef`.

## Design Details

### Pod group

A small namespaced CRD with no controller. It only gives a VPA a target whose `/scale` selector is a label selector:

```yaml
apiVersion: autoscaling.k8s.io/v1alpha1
kind: VerticalPodAutoscalerPodGroup # name TBD
metadata:
  name: etl-daily-executors
  namespace: data
spec:
  selector: "batch.example.com/job-signature=etl-daily,spark-role=executor"
  replicas: 0 # unused, but the scale subresource needs it
```

The CRD's scale subresource uses `labelSelectorPath: .spec.selector`, `specReplicasPath: .spec.replicas` and `statusReplicasPath: .status.replicas`. The API server serves `/scale` from these fields, so no controller is needed. `spec.replicas` defaults to 0, because `/scale` fails on GET when it is missing. `spec.selector` is immutable (a CEL rule on the CRD); to change the group, create a new pod group and a new VPA, so old checkpoints aren't reused.

A VPA targets it like any other custom resource ([FAQ](../../docs/faq.md#how-can-i-apply-vpa-to-my-custom-resource)):

```yaml
apiVersion: autoscaling.k8s.io/v1
kind: VerticalPodAutoscaler
metadata:
  name: etl-daily-executors
  namespace: data
spec:
  targetRef:
    apiVersion: autoscaling.k8s.io/v1alpha1
    kind: VerticalPodAutoscalerPodGroup
    name: etl-daily-executors
  updatePolicy:
    updateMode: "Off"
```

### What works today

- The recommender reads the selector through `/scale`. The target is valid because it has no owner.
- The recommender matches pods to a VPA by labels only. Owner references are only used to validate the target and to decide when an aggregate can be dropped.
- Aggregates are kept per label set, so each run with per-run labels gets its own aggregate. The VPA merges them by container name, so its recommendation covers every run that hasn't expired.
- Between runs the VPA has no pods. It keeps its recommendation, and its status shows `NoPodsMatched`.
- Checkpoints are kept per VPA and container, and are only deleted with the VPA, so they survive between runs.
- The admission controller and updater only act through a VPA that targets the pod's parent controller. A pod group never owns its pods, so they never act on it.

### Remaining gaps

- [#10213](https://github.com/kubernetes/autoscaler/pull/10213): without it, memory-only aggregates of deleted pods are dropped as empty. A local test with two runs that have different per-run labels, no controller and deleted pods passes with #10213 and fails on master.
- The pod group CRD itself, plus validation: a VPA that targets a pod group must use `Off` and no startup boost, or the recommender sets `ConfigUnsupported`.
- Aggregates still expire one memory aggregation window (8 days by default) after their last sample, so jobs that run less often lose their history. A per-VPA retention setting is an open question.

### Test Plan

- Unit: history across runs with per-run labels and deleted pods, and validation of the update mode and startup boost.
- E2E: create a pod group and an `Off` VPA, run labeled pods, delete them, run the next pods, and check that the recommendation and checkpoint persist.

## Implementation History

- 2026-12-19: initial version
- 2026-12-20: design details

## Alternatives

- `spec.selector` on the VPA, `Off` mode only. Simpler, but it brings back selectors.
- A custom recommender ([AEP-3919](../3919-customized-recommender-vpa/README.md)). Works, but every user rebuilds the same thing.
- Targeting the CronJob. Works for plain CronJobs, but not when a framework creates the pods directly.
