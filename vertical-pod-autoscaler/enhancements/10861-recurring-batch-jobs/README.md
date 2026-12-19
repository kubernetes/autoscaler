# AEP-10861: Recommendations for Recurring Batch Jobs

<!-- toc -->
- [Summary](#summary)
- [Motivation](#motivation)
  - [Goals](#goals)
  - [Non-Goals](#non-goals)
- [Proposal](#proposal)
- [Design Details](#design-details)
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

- Applying recommendations to batch pods. `Off` only and without startup boost, so nothing gets evicted or changed and overlapping VPAs can't fight (the main reason selectors were removed). JVM jobs need to be sized before submit anyway, since the heap is fixed at start.
- Changing how VPA works for workloads that have a controller.

## Proposal

Use the small pod-group CR suggested in [#3766](https://github.com/kubernetes/autoscaler/issues/3766). It exposes `/scale`, so it works as a normal `targetRef`.

## Design Details

To be filled in once the approach is agreed on [#10861](https://github.com/kubernetes/autoscaler/issues/10861).

## Implementation History

- 2026-12-19: initial version

## Alternatives

- `spec.selector` on the VPA, `Off` mode only. Simpler, but it brings back selectors.
- A custom recommender ([AEP-3919](../3919-customized-recommender-vpa/README.md)). Works, but every user rebuilds the same thing.
- Targeting the CronJob. Works for plain CronJobs, but not when a framework creates the pods directly.
