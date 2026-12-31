# VPA Sidecar Container Management

<!-- toc -->
- [Understanding VPA and Container Policies](#understanding-vpa-and-container-policies)
  - [Default Container Policies](#default-container-policies)
- [Default Behavior: Ignoring Sidecar Containers](#default-behavior-ignoring-sidecar-containers)
  - [The vpaObservedContainers Annotation](#the-vpaobservedcontainers-annotation)
  - [Webhook Ordering Importance](#webhook-ordering-importance)
  - [The Eviction Loop Problem](#the-eviction-loop-problem)
- [Customizing VPA Behavior for Sidecar Containers](#customizing-vpa-behavior-for-sidecar-containers)
  - [Option 1: Webhook Ordering](#option-1-webhook-ordering)
  - [Option 2: Webhook Reinvocation](#option-2-webhook-reinvocation)
- [Implementation Examples](#implementation-examples)
  - [Example 1: Istio Sidecar Integration](#example-1-istio-sidecar-integration)
  - [Example 2: Custom VPA Configuration with Sidecars](#example-2-custom-vpa-configuration-with-sidecars)
<!-- /toc -->

In this document, "sidecar container" refers to any additional Container that isn't the main application Container in a Pod. This is distinct from the [native Kubernetes sidecar pattern](https://kubernetes.io/docs/concepts/workloads/pods/sidecar-containers/), which makes use of `initContainers`. Our usage here applies to all additional regular `containers` only, as VPA does not support `initContainers` yet.

The Vertical Pod Autoscaler (VPA) has specific behavior when dealing with these additional containers that are injected into pods via admission webhooks.

## Understanding VPA and Container Policies

### Default Container Policies

To understand why sidecar handling is important, let's first look at how VPA manages containers by default. This default behavior is at the root of why special consideration is needed for sidecars.

When you create a VPA resource for a pod, it automatically attempts to manage ALL containers in that pod - not just the ones you explicitly configure. This happens because:

1. VPA applies a default `containerPolicy` with `mode: Auto` to any container not explicitly configured
2. This automatic inclusion means VPA will try to manage resources for every container it sees
3. Even sidecars injected into the pod will fall under VPA's management unless special steps are taken

This default "manage everything" approach can cause problems with sidecars because:
- Sidecar containers often have their own resource requirements set by their injection webhooks
- VPA's automatic management may conflict with these requirements
- Without proper handling, this can lead to problems like endless eviction loops

Example of a VPA resource that explicitly configures one container but affects all:

```yaml
apiVersion: autoscaling.k8s.io/v1
kind: VerticalPodAutoscaler
metadata:
  name: my-app-vpa
spec:
  targetRef:
    apiVersion: "apps/v1"
    kind: Deployment
    name: my-app
  updatePolicy:
    updateMode: "Auto"
  resourcePolicy:
    containerPolicies:
    - containerName: main-container
      minAllowed:
        cpu: 100m
        memory: 50Mi
# Note: Other containers will still get the default Auto mode
```

## Default Behavior: Ignoring Sidecar Containers

### The vpaObservedContainers Annotation

VPA uses a special annotation to track which containers were present in the pod before any webhook injections:

```yaml
apiVersion: v1
kind: Pod
metadata:
  annotations:
    vpaObservedContainers: "main-container,logging-sidecar"
```

This annotation is crucial because:
1. It's added by the VPA admission controller webhook
2. Only containers listed in this annotation will be managed by VPA
3. The annotation must be added before sidecar injection for the default behavior to work

### Webhook Ordering Importance

The kube-apiserver calls mutating admission webhooks one after another. It sorts the `MutatingWebhookConfiguration` objects by their object name (`metadata.name`), then calls the webhooks inside each object in the order they are listed. The `name` of an individual webhook does not change the order.

The VPA admission controller registers a `MutatingWebhookConfiguration` named `vpa-webhook-config` that holds one webhook, `vpa.k8s.io`. The Helm chart in this repository creates the configuration itself by default (`admissionController.registerWebhook=false`) and names it `<release fullname>-webhook-config`. With `admissionController.registerWebhook=true`, the admission controller registers it and the name is `vpa-webhook-config`.

For example, with these configurations the sidecar injector runs before VPA, because `istio-sidecar-injector` sorts before `vpa-webhook-config`, and `zz-other-injector` runs after VPA:

```yaml
apiVersion: admissionregistration.k8s.io/v1
kind: MutatingWebhookConfiguration
metadata:
  name: istio-sidecar-injector  # Executes first
webhooks:
- name: sidecar-injector.istio.io
---
apiVersion: admissionregistration.k8s.io/v1
kind: MutatingWebhookConfiguration
metadata:
  name: vpa-webhook-config      # Executes second
webhooks:
- name: vpa.k8s.io
---
apiVersion: admissionregistration.k8s.io/v1
kind: MutatingWebhookConfiguration
metadata:
  name: zz-other-injector       # Executes third
webhooks:
- name: other-injector.example.com
```

> [!NOTE]
> This order is how the kube-apiserver behaves today; it is not part of the Kubernetes API contract. The Kubernetes documentation advises [not to rely on a specific order of execution](https://kubernetes.io/docs/concepts/cluster-administration/admission-webhooks-good-practices/#ordering-idempotence), and webhooks that use `reinvocationPolicy: IfNeeded` can be [reordered and called again](https://kubernetes.io/docs/reference/access-authn-authz/extensible-admission-controllers/#reinvocation-policy).

### The Eviction Loop Problem

Without proper handling of sidecar containers, the following problematic sequence could occur:

1. VPA admission controller sets resources for all containers
2. Sidecar webhook reconciles the injected sidecar container to the original resource requirements
3. The pod starts with mismatched resources
4. VPA detects the mismatch and evicts the pod
5. The process repeats, creating an endless loop

## Customizing VPA Behavior for Sidecar Containers

### Option 1: Webhook Ordering

If you know that you only use sidecar injecting webhooks which _don't_ reconcile Container resources, you can choose to have VPA manage sidecar resources. For this, the VPA webhook has to run after the sidecar injectors, so the name of each injector's `MutatingWebhookConfiguration` must sort before the name of VPA's configuration (see [Webhook Ordering Importance](#webhook-ordering-importance)). Renaming the webhooks inside a configuration has no effect.

When the VPA admission controller registers its webhook itself (`--register-webhook=true`, the default of the binary and of the manifests in `deploy/`), the configuration name `vpa-webhook-config` is fixed, and the object is deleted and re-created on every start. In that case, change the injector's configuration name if your injector lets you set it:

```yaml
apiVersion: admissionregistration.k8s.io/v1
kind: MutatingWebhookConfiguration
metadata:
  name: sidecar-injector    # Executes first: "sidecar-injector" sorts before "vpa-webhook-config"
webhooks:
- name: sidecar-injector.example.com
---
apiVersion: admissionregistration.k8s.io/v1
kind: MutatingWebhookConfiguration
metadata:
  name: vpa-webhook-config  # Executes last
webhooks:
- name: vpa.k8s.io
```

This ensures:
1. Sidecars are injected first
2. VPA sees the complete pod with all sidecars
3. The `vpaObservedContainers` annotation includes all containers

To check the order in your cluster, create a pod targeted by a VPA and look at its `vpaObservedContainers` annotation: it lists the sidecar containers only if VPA ran after they were injected.

### Option 2: Webhook Reinvocation

Configure the VPA webhook to reinvoke after sidecar injection:

```yaml
apiVersion: admissionregistration.k8s.io/v1
kind: MutatingWebhookConfiguration
metadata:
  name: vpa-webhook-config
webhooks:
- name: vpa.k8s.io
  reinvocationPolicy: IfNeeded
  rules:
    - apiGroups: [""]
      apiVersions: ["v1"]
      operations: ["CREATE"]
      resources: ["pods"]
```

This configuration:
1. Allows the VPA webhook to be called multiple times
2. Ensures resource recommendations are applied after all sidecars are injected
3. Prevents the eviction loop problem

The snippet shows only the fields that matter here. It is not a complete configuration (it has no `clientConfig`, `sideEffects` or `admissionReviewVersions`, and leaves out VPA's rule for `verticalpodautoscalers`), so do not apply it as is. Keep the existing configuration and change only `reinvocationPolicy`. The example below uses `vpa-webhook-config`, the name used when the admission controller registers the webhook itself. If the Helm chart manages the configuration, it is named `<release fullname>-webhook-config` instead: find it with `kubectl get mutatingwebhookconfiguration` and use that name in the command.

```sh
kubectl patch mutatingwebhookconfiguration vpa-webhook-config --type=json \
  -p '[{"op": "add", "path": "/webhooks/0/reinvocationPolicy", "value": "IfNeeded"}]'
```

Whether the change lasts depends on who manages the configuration:

- If the admission controller registers its webhook itself (`--register-webhook=true`, the default of the binary and of the manifests in `deploy/`), it deletes and re-creates `vpa-webhook-config` on every start without `reinvocationPolicy`, so the change is lost on the next restart. To keep it, run the admission controller with `--register-webhook=false` and manage the configuration yourself, including its `caBundle` when the certificate changes.
- If the Helm chart manages it (the chart's default, `admissionController.registerWebhook=false`), the chart sets `reinvocationPolicy: Never` and has no value to change it, so the next `helm upgrade` undoes the change. To keep it, patch the chart template or use a Helm [post-renderer](https://helm.sh/docs/topics/advanced/#post-rendering).

## Implementation Examples

### Example 1: Istio Sidecar Integration

When using Istio, which injects proxy sidecars:

```yaml
# Istio sidecar injector webhook
apiVersion: admissionregistration.k8s.io/v1
kind: MutatingWebhookConfiguration
metadata:
  name: istio-sidecar-injector  # Sorts before "vpa-webhook-config", so it runs first
webhooks:
- name: sidecar-injector.istio.io
---
# VPA webhook configuration
apiVersion: admissionregistration.k8s.io/v1
kind: MutatingWebhookConfiguration
metadata:
  name: vpa-webhook-config      # Sorts after "istio-sidecar-injector", so it runs last
webhooks:
- name: vpa.k8s.io
  reinvocationPolicy: IfNeeded
```

### Example 2: Custom VPA Configuration with Sidecars

```yaml
apiVersion: autoscaling.k8s.io/v1
kind: VerticalPodAutoscaler
metadata:
  name: web-app-vpa
spec:
  targetRef:
    apiVersion: "apps/v1"
    kind: Deployment
    name: web-app
  updatePolicy:
    updateMode: "Auto"
  resourcePolicy:
    containerPolicies:
    - containerName: main-container
      minAllowed:
        cpu: 100m
        memory: 128Mi
    - containerName: logging-sidecar  # Explicitly configure sidecar
      minAllowed:
        cpu: 50m
        memory: 64Mi
```
