# vertical-pod-autoscaler

WARNING: This chart is currently under development and is not ready for production use.

Automatically adjust resources for your workloads

![Version: 0.18.0](https://img.shields.io/badge/Version-0.18.0-informational?style=flat-square)
![Type: application](https://img.shields.io/badge/Type-application-informational?style=flat-square)
![AppVersion: 1.8.1](https://img.shields.io/badge/AppVersion-1.8.1-informational?style=flat-square)

## Introduction
The Vertical Pod Autoscaler (VPA) automatically adjusts the CPU and memory resource requests of pods to match their actual resource utilization.

## Helm Installation & upgrade

```bash
helm repo add autoscalers https://kubernetes.github.io/autoscaler
helm upgrade -i vertical-pod-autoscaler autoscalers/vertical-pod-autoscaler
```

## Maintainers

| Name | Email | Url |
| ---- | ------ | --- |
| adrianmoisey | <kubernetes-sig-autoscaling@googlegroups.com> |  |
| omerap12 | <kubernetes-sig-autoscaling@googlegroups.com> |  |

## Webhook Management
The admission controller requires a `MutatingWebhookConfiguration` and TLS certificates. This chart supports three mutually exclusive modes:

### Helm-generated certificate (default)
```yaml
admissionController:
  tls:
    create: true
```
In this mode:
- Helm generates a CA and a server certificate (valid for `tls.validityDays`, 100 years by default) and stores them in the Secret named by `tls.secretName`
- Helm creates the MutatingWebhookConfiguration and sets its `caBundle` from the same CA, so the two always match
- On `helm upgrade` the existing Secret is reused when Helm can look it up

Offline rendering, such as `helm template` or Argo CD (which renders with `helm template`), cannot look up the Secret, so a new certificate is generated on every render (the Secret and `caBundle` still match). Flux `HelmRelease` runs Helm install and upgrade against the cluster, so it can reuse the existing Secret. This mode is meant for getting started and testing. For production, supply your own certificate by setting `tls.caCert`, `tls.cert` and `tls.key` (for example from an encrypted values file), or use one of the modes below.

#### Rotating a supplied certificate
The webhook `caBundle` is updated as soon as Helm applies a change, but running admission controller pods only pick up a new serving certificate when the kubelet refreshes the mounted Secret (up to about a minute). If the new certificate is signed by a different CA, requests in that window fail verification (with `failurePolicy: Ignore` pods are admitted without VPA mutation). To avoid the gap, rotate in two upgrades: first set `tls.caCert` to the old and new CA certificates concatenated, keeping the old `cert` and `key`; then switch `cert` and `key` to the new certificate while keeping both CAs in `tls.caCert`. Remove the old CA in a later upgrade.

### Application-managed
```yaml
admissionController:
  registerWebhook: true
  tls:
    create: false
```
In this mode:
- The VPA admission controller creates and manages the webhook itself and keeps its `caBundle` in sync with the CA file
- You provide the TLS Secret named by `tls.secretName`, with the keys `ca`, `cert` and `key`

Important: You are responsible for creating the TLS secret before or after installing the chart. The admission controller will only create the `MutatingWebhookConfiguration` once the secret exists.
If the secret is created after the Helm install, you must restart the admission controller pod to trigger webhook registration.

> [!NOTE]
> The admission controller deletes and re-creates the webhook configuration named `vpa-webhook-config` on startup, so in this mode its ClusterRole can create and delete any `MutatingWebhookConfiguration`.

### cert-manager managed

Using an existing `Issuer` or `ClusterIssuer`:
```yaml
admissionController:
  registerWebhook: false
  tls:
    create: false
  certManager:
    enabled: true
    issuerRef:
      name: my-issuer
      kind: ClusterIssuer
```

Or letting the chart create a namespaced self-signed issuer:
```yaml
admissionController:
  registerWebhook: false
  tls:
    create: false
  certManager:
    enabled: true
    createSelfSignedIssuer:
      enabled: true
```
In this mode:
- Helm creates the MutatingWebhookConfiguration
- cert-manager issues and renews TLS certificates automatically
- cert-manager's cainjector injects the CA into the webhook configuration

By default, you must provide an existing `Issuer` or `ClusterIssuer` via `admissionController.certManager.issuerRef`. Alternatively, enable `admissionController.certManager.createSelfSignedIssuer.enabled: true` to let the chart create a namespaced self-signed issuer automatically.

## Custom Resource Definitions

The VPA CRDs are managed as regular chart templates and are kept in sync automatically on `helm upgrade` (set `crds.enabled: false` if you manage CRDs separately, e.g. via Argo CD or Fleet).

By default, the CRDs are annotated with `helm.sh/resource-policy: keep`, so `helm uninstall` will not remove them, protecting any existing VPA objects from being deleted. Set `crds.keep: false` to disable this.

> [!WARNING]
> If you're upgrading from a chart version before 0.12.0 (when CRDs moved from `crds/` to `templates/`) and `crds.enabled` is `true`, the upgrade will fail with an "invalid ownership metadata" error unless you use `--take-ownership` or apply the manual fix below first. If `crds.enabled` is `false`, these CRDs are not rendered by the chart. This is because Helm never took ownership of CRDs installed via the old `crds/` folder, so it refuses to adopt them without one of these steps. This only needs to be done once, on your first upgrade past 0.12.0.

If you're on Helm 3.17+, pass `--take-ownership` on that upgrade:

```bash
helm upgrade <release-name> <chart> --namespace <namespace> --take-ownership
```

On older Helm versions `--take-ownership` isn't available, so add the ownership metadata manually first:

```bash
kubectl label crd verticalpodautoscalercheckpoints.autoscaling.k8s.io app.kubernetes.io/managed-by=Helm --overwrite
kubectl annotate crd verticalpodautoscalercheckpoints.autoscaling.k8s.io meta.helm.sh/release-name=<release-name> meta.helm.sh/release-namespace=<namespace> --overwrite

kubectl label crd verticalpodautoscalers.autoscaling.k8s.io app.kubernetes.io/managed-by=Helm --overwrite
kubectl annotate crd verticalpodautoscalers.autoscaling.k8s.io meta.helm.sh/release-name=<release-name> meta.helm.sh/release-namespace=<namespace> --overwrite
```

## Extra Objects

`extraObjects` deploys additional Kubernetes manifests alongside the release, for example a `PodMonitor`, a `NetworkPolicy` or a `ConfigMap`. This avoids a separate chart or a manual `kubectl apply`, and the chart does not need to know about (or depend on the CRDs of) those resource types.

Each item in the list is either a YAML map or a multi-line string. Both forms are evaluated as templates, so `.Release`, `.Values`, `.Chart` and the named templates of this chart are available. Objects without `metadata.namespace` are created in the release namespace.

Map form:

```yaml
extraObjects:
  - apiVersion: v1
    kind: ConfigMap
    metadata:
      name: "{{ .Release.Name }}-example"
    data:
      key: value
```

String form, which you need when using pipelines such as `nindent`. This example scrapes the Recommender's metrics with the Prometheus Operator (requires its CRDs):

```yaml
extraObjects:
  - |
    apiVersion: monitoring.coreos.com/v1
    kind: PodMonitor
    metadata:
      name: {{ include "vertical-pod-autoscaler.recommender.fullname" . }}
      labels:
        {{- include "vertical-pod-autoscaler.recommender.labels" . | nindent 4 }}
    spec:
      selector:
        matchLabels:
          {{- include "vertical-pod-autoscaler.recommender.selectorLabels" . | nindent 6 }}
      podMetricsEndpoints:
        - port: prometheus
```

Because items are evaluated as templates, a literal `{{ ... }}` in a manifest (for example in a `PrometheusRule` annotation) must be escaped:

```yaml
summary: "{{`{{ $labels.pod }}`}} is restarting"
```

## Feature Gates

VPA [feature gates](https://github.com/kubernetes/autoscaler/blob/master/vertical-pod-autoscaler/docs/features.md) are set once at the top level and passed to every component as a single `--feature-gates` argument:

```yaml
featureGates:
  InPlace: true
  CPUStartupBoost: true
```

If a component's `extraArgs` already contains a `--feature-gates` argument, the chart does not add its own for that component, so you can override the gates of a single component:

```yaml
featureGates:
  InPlace: true
recommender:
  extraArgs:
    - --feature-gates=InPlace=true,CPUStartupBoost=true
```

## Probes

Each component (`admissionController`, `recommender`, `updater`) has `livenessProbe`, `readinessProbe` and `startupProbe` values. The liveness and readiness defaults call `/health-check` on the `prometheus` port. You can override single fields, for example:

```yaml
recommender:
  livenessProbe:
    initialDelaySeconds: 30
```

The startup probe is off by default. Enable it for a component that needs more time to start, for example a Recommender with a large cluster to load:

```yaml
recommender:
  startupProbe:
    httpGet:
      path: /health-check
      port: prometheus
    periodSeconds: 10
    failureThreshold: 30
```

Set a probe to `null` to remove it. Helm merges your values into the defaults, so to switch a probe to a different handler (for example `tcpSocket`), also set `httpGet: null`.

## Migration Guides

### Migrating from vpa-up.sh script
TBD

### Migrating from the certgen job to Helm-generated certificates
Earlier chart versions generated the certificate with the `kube-webhook-certgen` job (`admissionController.certGen.*`). The job and the `certGen` values have been removed.

The job created the TLS Secret (`vpa-tls-certs` by default, see `admissionController.tls.secretName`) outside of Helm. Replace `<secret-name>` below with its name; if it is not the default, also pass `--set admissionController.tls.secretName=<secret-name>`. On Helm 3.17+, let Helm adopt it with `--take-ownership`. The chart reuses the existing certificate, so the Secret and the webhook `caBundle` stay the same and nothing is disrupted:
```bash
helm upgrade <release-name> <chart> --namespace <namespace> --take-ownership
```
On older Helm versions, Helm refuses to adopt the Secret ("invalid ownership metadata"). Add Helm ownership metadata to the existing Secret before upgrading, preserving the serving certificate and avoiding a temporary mismatch with the webhook's `caBundle`:
```bash
kubectl label secret -n <namespace> <secret-name> \
  app.kubernetes.io/managed-by=Helm --overwrite

kubectl annotate secret -n <namespace> <secret-name> \
  meta.helm.sh/release-name=<release-name> \
  meta.helm.sh/release-namespace=<namespace> --overwrite

helm upgrade <release-name> <chart> --namespace <namespace>
```
If the upgrade fails with a field-ownership conflict on the webhook's `caBundle` (Helm 4, for a release that was installed with server-side apply), add `--force-conflicts`. That flag does not exist on Helm 3.

The Secret is now owned by the release, so `helm uninstall` removes it (the certgen-created Secret survived an uninstall).

If you set `admissionController.certGen.enabled: false` to use `registerWebhook` or cert-manager, also set `admissionController.tls.create: false`.

### Migrating from Application-managed to Helm-managed webhook
If you previously deployed with registerWebhook: true and want to switch to Helm-managed:
- Delete the existing webhook:
```bash
kubectl delete mutatingwebhookconfiguration vpa-webhook-config
```
- Delete the existing secret (to allow Helm to generate new certificates):
```bash
kubectl delete secret -n <namespace> <secret-name>
```
- Upgrade with the new values:
```bash
helm upgrade <release-name> <chart> \
  --set admissionController.registerWebhook=false \
  --set admissionController.tls.create=true
```

## Testing

This chart includes [helm-unittest](https://github.com/helm-unittest/helm-unittest) test suites under `tests/` that validate template rendering logic (e.g. recommender leader-election defaults). See [TESTING.md](./TESTING.md) for setup instructions, how to run the tests, and how to add new ones.

## Values

| Key | Type | Default | Description |
|-----|------|---------|-------------|
| admissionController.affinity.podAntiAffinity.preferredDuringSchedulingIgnoredDuringExecution[0].podAffinityTerm.labelSelector.matchExpressions[0].key | string | `"app.kubernetes.io/component"` |  |
| admissionController.affinity.podAntiAffinity.preferredDuringSchedulingIgnoredDuringExecution[0].podAffinityTerm.labelSelector.matchExpressions[0].operator | string | `"In"` |  |
| admissionController.affinity.podAntiAffinity.preferredDuringSchedulingIgnoredDuringExecution[0].podAffinityTerm.labelSelector.matchExpressions[0].values[0] | string | `"admission-controller"` |  |
| admissionController.affinity.podAntiAffinity.preferredDuringSchedulingIgnoredDuringExecution[0].podAffinityTerm.topologyKey | string | `"kubernetes.io/hostname"` |  |
| admissionController.affinity.podAntiAffinity.preferredDuringSchedulingIgnoredDuringExecution[0].weight | int | `100` |  |
| admissionController.annotations | object | `{}` |  |
| admissionController.certManager.annotations | object | `{}` | Annotations to add to all cert-manager resources created by Chart. |
| admissionController.certManager.createSelfSignedIssuer | object | `{"duration":"8760h","enabled":false,"renewBefore":"720h"}` | Optionally create a SelfSigned Issuer for CA generation. When enabled, a namespaced SelfSigned Issuer is created in the VPA namespace to issue the intermediate CA certificate, which in turn signs the webhook TLS certificate. |
| admissionController.certManager.createSelfSignedIssuer.duration | string | `"8760h"` | Lifetime of the intermediate CA certificate. |
| admissionController.certManager.createSelfSignedIssuer.renewBefore | string | `"720h"` | Time before expiry to renew the CA certificate. |
| admissionController.certManager.duration | string | `"168h"` | Lifetime of the webhook TLS certificate. |
| admissionController.certManager.enabled | bool | `false` | If true, cert-manager manages the webhook certificate lifecycle. cert-manager must be installed in the cluster, see https://cert-manager.io/docs/installation. Mutually exclusive with registerWebhook and tls.create. |
| admissionController.certManager.issuerRef | object | `{"group":"cert-manager.io","kind":"ClusterIssuer","name":""}` | Reference to an existing issuer for signing the webhook TLS certificate. Required when createSelfSignedIssuer.enabled is false. |
| admissionController.certManager.issuerRef.group | string | `"cert-manager.io"` | API group of the issuer. |
| admissionController.certManager.issuerRef.kind | string | `"ClusterIssuer"` | Kind of the issuer (ClusterIssuer or Issuer). |
| admissionController.certManager.issuerRef.name | string | `""` | Name of the issuer. |
| admissionController.certManager.privateKey.algorithm | string | `"RSA"` | Key algorithm for certificates (RSA, ECDSA, Ed25519). |
| admissionController.certManager.privateKey.size | int | `2048` | Key size for RSA or ECDSA. Ignored for Ed25519. |
| admissionController.certManager.renewBefore | string | `"24h"` | Time before expiry to renew the TLS certificate. |
| admissionController.enabled | bool | `true` |  |
| admissionController.extraArgs | list | `[]` |  |
| admissionController.extraEnv | list | `[]` |  |
| admissionController.hostNetwork | bool | `false` | Enable host network for the admission controller pod. Set to true when the pod needs direct access to the host's network namespace. Note: this bypasses Kubernetes network isolation and may cause port conflicts if multiple replicas run on the same node. |
| admissionController.image.pullPolicy | string | `"IfNotPresent"` |  |
| admissionController.image.repository | string | `"registry.k8s.io/autoscaling/vpa-admission-controller"` |  |
| admissionController.image.tag | string | `nil` |  |
| admissionController.livenessProbe | object | `{"failureThreshold":3,"httpGet":{"path":"/health-check","port":"prometheus","scheme":"HTTP"},"initialDelaySeconds":5,"periodSeconds":10}` | Liveness probe for the Admission Controller container. Set to `null` to remove it. |
| admissionController.logLevel | int | `4` | Log verbosity for the Admission Controller (klog -v). |
| admissionController.mutatingWebhookConfiguration.annotations | object | `{}` | Additional annotations for the MutatingWebhookConfiguration |
| admissionController.mutatingWebhookConfiguration.failurePolicy | string | `"Ignore"` | The failurePolicy for the mutating webhook. Allowed values are: Ignore, Fail |
| admissionController.mutatingWebhookConfiguration.namespaceSelector | object | `{}` | The namespaceSelector controls which namespaces are affected by the webhook |
| admissionController.mutatingWebhookConfiguration.objectSelector | object | `{}` | The objectSelector can filter objects on e.g. labels |
| admissionController.mutatingWebhookConfiguration.timeoutSeconds | int | `5` | Sets the amount of time the API server will wait on a response from the webhook service |
| admissionController.nodeSelector | object | `{}` |  |
| admissionController.podAnnotations | object | `{}` |  |
| admissionController.podDisruptionBudget.enabled | bool | `true` |  |
| admissionController.podDisruptionBudget.maxUnavailable | int or string | `nil` | Maximum number/percentage of pods that can be unavailable after the eviction. IMPORTANT: You can specify either 'minAvailable' or 'maxUnavailable', but not both. |
| admissionController.podDisruptionBudget.minAvailable | int or string | `1` | Minimum number/percentage of pods that must be available after the eviction. IMPORTANT: You can specify either 'minAvailable' or 'maxUnavailable', but not both. |
| admissionController.podDisruptionBudget.unhealthyPodEvictionPolicy | string | `"AlwaysAllow"` | Policy used to evict unhealthy pods, either 'IfHealthyBudget' or 'AlwaysAllow'. |
| admissionController.podLabels | object | `{}` |  |
| admissionController.priorityClassName | string | `nil` |  |
| admissionController.readinessProbe | object | `{"failureThreshold":3,"httpGet":{"path":"/health-check","port":"prometheus","scheme":"HTTP"},"periodSeconds":10}` | Readiness probe for the Admission Controller container. Set to `null` to remove it. |
| admissionController.registerWebhook | bool | `false` | Whether to register webhook via the application itself or via Helm. Set to false (default) when the VPA admission controller does not register the webhook itself and delegates it to Helm (tls.create or certManager). When true you must set tls.create: false and provide the TLS Secret yourself. Security issue: granting delete on mutatingwebhookconfigurations is a potential security risk as it allows the admission controller to remove any webhook configurations. |
| admissionController.replicas | int | `2` |  |
| admissionController.resources | object | `{}` |  |
| admissionController.revisionHistoryLimit | int | `10` |  |
| admissionController.service.annotations | object | `{}` |  |
| admissionController.service.name | string | `"vpa-webhook"` |  |
| admissionController.service.ports[0].port | int | `443` |  |
| admissionController.service.ports[0].protocol | string | `"TCP"` |  |
| admissionController.service.ports[0].targetPort | int | `8000` |  |
| admissionController.serviceAccount.annotations | object | `{}` |  |
| admissionController.serviceAccount.create | bool | `true` |  |
| admissionController.serviceAccount.labels | object | `{}` |  |
| admissionController.serviceAccount.name | string | `""` |  |
| admissionController.startupProbe | object | `{}` | Startup probe for the Admission Controller container. Disabled by default. Liveness and readiness probes do not run until the startup probe succeeds. |
| admissionController.strategy | object | `{}` |  |
| admissionController.tls.caCert | string | `""` | Optional PEM CA certificate. If caCert, cert and key are all set, they are used instead of generating a certificate. |
| admissionController.tls.cert | string | `""` | Optional PEM server certificate, see tls.caCert. |
| admissionController.tls.create | bool | `true` | If true (default), Helm generates a CA and server certificate with genCA/genSignedCert, stores them in the Secret named by tls.secretName and sets the webhook caBundle from the same CA. The certificate changes on every render when lookup is unavailable (offline rendering such as helm template or Argo CD); for production or GitOps set tls.caCert/cert/key, or set create to false and use registerWebhook or certManager. |
| admissionController.tls.key | string | `""` | Optional PEM server private key, see tls.caCert. |
| admissionController.tls.secretName | string | `"vpa-tls-certs"` | Name of the TLS Secret (keys: ca, cert, key). |
| admissionController.tls.validityDays | int | `36500` | Validity in days of the generated CA and server certificate (36500 is about 100 years). |
| admissionController.tolerations | list | `[]` |  |
| admissionController.topologySpreadConstraints | list | `[]` | Topology spread constraints for scheduling the Admission Controller, used to spread replicas across failure domains such as zones. |
| admissionController.volumeMounts[0].mountPath | string | `"/etc/tls-certs"` |  |
| admissionController.volumeMounts[0].name | string | `"tls-certs"` |  |
| admissionController.volumeMounts[0].readOnly | bool | `true` |  |
| admissionController.volumes[0].name | string | `"tls-certs"` |  |
| admissionController.volumes[0].secret.defaultMode | int | `420` |  |
| admissionController.volumes[0].secret.items[0].key | string | `"ca"` |  |
| admissionController.volumes[0].secret.items[0].path | string | `"caCert.pem"` |  |
| admissionController.volumes[0].secret.items[1].key | string | `"cert"` |  |
| admissionController.volumes[0].secret.items[1].path | string | `"serverCert.pem"` |  |
| admissionController.volumes[0].secret.items[2].key | string | `"key"` |  |
| admissionController.volumes[0].secret.items[2].path | string | `"serverKey.pem"` |  |
| admissionController.volumes[0].secret.secretName | string | `"{{ include \"vertical-pod-autoscaler.admissionController.tls.secretName\" . }}"` |  |
| commonLabels | object | `{}` |  |
| containerSecurityContext.allowPrivilegeEscalation | bool | `false` |  |
| containerSecurityContext.capabilities.drop[0] | string | `"ALL"` |  |
| containerSecurityContext.readOnlyRootFilesystem | bool | `true` |  |
| crds.enabled | bool | `true` | Whether to install and manage the VPA CRDs. Disable if you manage CRDs separately. |
| crds.keep | bool | `true` | Whether to add the helm.sh/resource-policy: keep annotation to the CRDs, so they are not removed by `helm uninstall`. |
| extraObjects | list | `[]` | Extra Kubernetes objects to deploy with the release, such as PodMonitors, NetworkPolicies or ConfigMaps. Each item is either a YAML map or a multi-line string, and is evaluated as a template. See the README for examples. |
| featureGates | object | `{}` | Feature gates to set on all components, as a map of gate name to boolean. Rendered as a single `--feature-gates=Name=true,Other=false` argument. Skipped for a component whose `extraArgs` already contains a `--feature-gates` argument, so per-component overrides via `extraArgs` keep working. See https://github.com/kubernetes/autoscaler/blob/master/vertical-pod-autoscaler/docs/features.md for the available gates. |
| fullnameOverride | string | `nil` |  |
| imagePullSecrets | list | `[]` |  |
| nameOverride | string | `nil` |  |
| podSecurityContext.runAsNonRoot | bool | `true` |  |
| podSecurityContext.runAsUser | int | `65534` |  |
| podSecurityContext.seccompProfile.type | string | `"RuntimeDefault"` |  |
| rbac.create | bool | `true` |  |
| rbac.extraRules | list | `[]` |  |
| recommender.affinity.podAntiAffinity.preferredDuringSchedulingIgnoredDuringExecution[0].podAffinityTerm.labelSelector.matchExpressions[0].key | string | `"app.kubernetes.io/component"` |  |
| recommender.affinity.podAntiAffinity.preferredDuringSchedulingIgnoredDuringExecution[0].podAffinityTerm.labelSelector.matchExpressions[0].operator | string | `"In"` |  |
| recommender.affinity.podAntiAffinity.preferredDuringSchedulingIgnoredDuringExecution[0].podAffinityTerm.labelSelector.matchExpressions[0].values[0] | string | `"recommender"` |  |
| recommender.affinity.podAntiAffinity.preferredDuringSchedulingIgnoredDuringExecution[0].podAffinityTerm.topologyKey | string | `"kubernetes.io/hostname"` |  |
| recommender.affinity.podAntiAffinity.preferredDuringSchedulingIgnoredDuringExecution[0].weight | int | `100` |  |
| recommender.annotations | object | `{}` |  |
| recommender.enabled | bool | `true` |  |
| recommender.extraArgs | list | `[]` |  |
| recommender.extraEnv | list | `[]` |  |
| recommender.image.pullPolicy | string | `"IfNotPresent"` |  |
| recommender.image.repository | string | `"registry.k8s.io/autoscaling/vpa-recommender"` |  |
| recommender.image.tag | string | `nil` |  |
| recommender.leaderElection.enabled | string | `nil` |  |
| recommender.leaderElection.leaseDuration | string | `"15s"` |  |
| recommender.leaderElection.renewDeadline | string | `"10s"` |  |
| recommender.leaderElection.resourceName | string | `"vpa-recommender-lease"` |  |
| recommender.leaderElection.resourceNamespace | string | `""` |  |
| recommender.leaderElection.retryPeriod | string | `"2s"` |  |
| recommender.livenessProbe | object | `{"failureThreshold":3,"httpGet":{"path":"/health-check","port":"prometheus","scheme":"HTTP"},"initialDelaySeconds":5,"periodSeconds":10}` | Liveness probe for the Recommender container. Set to `null` to remove it. |
| recommender.logLevel | int | `4` | Log verbosity for the Recommender (klog -v). |
| recommender.nodeSelector | object | `{}` |  |
| recommender.podAnnotations | object | `{}` |  |
| recommender.podDisruptionBudget.enabled | bool | `true` |  |
| recommender.podDisruptionBudget.maxUnavailable | int or string | `nil` | Maximum number/percentage of pods that can be unavailable after the eviction. IMPORTANT: You can specify either 'minAvailable' or 'maxUnavailable', but not both. |
| recommender.podDisruptionBudget.minAvailable | int or string | `nil` | Minimum number/percentage of pods that must be available after the eviction. Defaults to 1 if neither field is set. IMPORTANT: You can specify either 'minAvailable' or 'maxUnavailable', but not both. |
| recommender.podDisruptionBudget.unhealthyPodEvictionPolicy | string | `"AlwaysAllow"` | Policy used to evict unhealthy pods, either 'IfHealthyBudget' or 'AlwaysAllow'. |
| recommender.podLabels | object | `{}` |  |
| recommender.priorityClassName | string | `nil` |  |
| recommender.readinessProbe | object | `{"failureThreshold":3,"httpGet":{"path":"/health-check","port":"prometheus","scheme":"HTTP"},"periodSeconds":10}` | Readiness probe for the Recommender container. Set to `null` to remove it. |
| recommender.replicas | int | `2` |  |
| recommender.resources | object | `{}` |  |
| recommender.revisionHistoryLimit | int | `10` |  |
| recommender.serviceAccount.annotations | object | `{}` |  |
| recommender.serviceAccount.create | bool | `true` |  |
| recommender.serviceAccount.labels | object | `{}` |  |
| recommender.serviceAccount.name | string | `""` |  |
| recommender.startupProbe | object | `{}` | Startup probe for the Recommender container. Disabled by default. Liveness and readiness probes do not run until the startup probe succeeds. |
| recommender.strategy | object | `{}` |  |
| recommender.tolerations | list | `[]` |  |
| recommender.topologySpreadConstraints | list | `[]` | Topology spread constraints for scheduling the Recommender, used to spread replicas across failure domains such as zones. |
| updater.affinity.podAntiAffinity.preferredDuringSchedulingIgnoredDuringExecution[0].podAffinityTerm.labelSelector.matchExpressions[0].key | string | `"app.kubernetes.io/component"` |  |
| updater.affinity.podAntiAffinity.preferredDuringSchedulingIgnoredDuringExecution[0].podAffinityTerm.labelSelector.matchExpressions[0].operator | string | `"In"` |  |
| updater.affinity.podAntiAffinity.preferredDuringSchedulingIgnoredDuringExecution[0].podAffinityTerm.labelSelector.matchExpressions[0].values[0] | string | `"updater"` |  |
| updater.affinity.podAntiAffinity.preferredDuringSchedulingIgnoredDuringExecution[0].podAffinityTerm.topologyKey | string | `"kubernetes.io/hostname"` |  |
| updater.affinity.podAntiAffinity.preferredDuringSchedulingIgnoredDuringExecution[0].weight | int | `100` |  |
| updater.annotations | object | `{}` |  |
| updater.enabled | bool | `true` |  |
| updater.extraArgs[0] | string | `"--in-place-skip-disruption-budget=true"` |  |
| updater.extraEnv | list | `[]` |  |
| updater.image.pullPolicy | string | `"IfNotPresent"` |  |
| updater.image.repository | string | `"registry.k8s.io/autoscaling/vpa-updater"` |  |
| updater.image.tag | string | `nil` |  |
| updater.leaderElection.enabled | string | `nil` |  |
| updater.leaderElection.leaseDuration | string | `"15s"` |  |
| updater.leaderElection.renewDeadline | string | `"10s"` |  |
| updater.leaderElection.resourceName | string | `"vpa-updater-lease"` |  |
| updater.leaderElection.resourceNamespace | string | `""` |  |
| updater.leaderElection.retryPeriod | string | `"2s"` |  |
| updater.livenessProbe | object | `{"failureThreshold":3,"httpGet":{"path":"/health-check","port":"prometheus","scheme":"HTTP"},"initialDelaySeconds":5,"periodSeconds":10}` | Liveness probe for the Updater container. Set to `null` to remove it. |
| updater.logLevel | int | `4` | Log verbosity for the Updater (klog -v). |
| updater.nodeSelector | object | `{}` |  |
| updater.podAnnotations | object | `{}` |  |
| updater.podDisruptionBudget.enabled | bool | `true` |  |
| updater.podDisruptionBudget.maxUnavailable | int or string | `nil` | Maximum number/percentage of pods that can be unavailable after the eviction. IMPORTANT: You can specify either 'minAvailable' or 'maxUnavailable', but not both. |
| updater.podDisruptionBudget.minAvailable | int or string | `1` | Minimum number/percentage of pods that must be available after the eviction. IMPORTANT: You can specify either 'minAvailable' or 'maxUnavailable', but not both. |
| updater.podDisruptionBudget.unhealthyPodEvictionPolicy | string | `"AlwaysAllow"` | Policy used to evict unhealthy pods, either 'IfHealthyBudget' or 'AlwaysAllow'. |
| updater.podLabels | object | `{}` |  |
| updater.priorityClassName | string | `nil` |  |
| updater.readinessProbe | object | `{"failureThreshold":3,"httpGet":{"path":"/health-check","port":"prometheus","scheme":"HTTP"},"periodSeconds":10}` | Readiness probe for the Updater container. Set to `null` to remove it. |
| updater.replicas | int | `2` |  |
| updater.resources | object | `{}` |  |
| updater.revisionHistoryLimit | int | `10` |  |
| updater.serviceAccount.annotations | object | `{}` |  |
| updater.serviceAccount.create | bool | `true` |  |
| updater.serviceAccount.labels | object | `{}` |  |
| updater.serviceAccount.name | string | `""` |  |
| updater.startupProbe | object | `{}` | Startup probe for the Updater container. Disabled by default. Liveness and readiness probes do not run until the startup probe succeeds. |
| updater.strategy | object | `{}` |  |
| updater.tolerations | list | `[]` |  |
| updater.topologySpreadConstraints | list | `[]` | Topology spread constraints for scheduling the Updater, used to spread replicas across failure domains such as zones. |
| vpaObjectNamespace | string | `""` | Restrict all VPA components to VerticalPodAutoscaler objects and their workloads in this namespace. When set, every component gets `--vpa-object-namespace`, the component ClusterRoles are bound with RoleBindings in this namespace instead of ClusterRoleBindings, and the webhook only receives pods from this namespace unless `admissionController.mutatingWebhookConfiguration.namespaceSelector` is set. Requires `admissionController.registerWebhook: false`. |
