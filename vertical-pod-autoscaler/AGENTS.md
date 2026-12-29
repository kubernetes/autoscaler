# Vertical Pod Autoscaler

VPA sets container CPU and memory requests based on observed usage. It lives in the `kubernetes/autoscaler` monorepo. Paths and commands below are relative to `vertical-pod-autoscaler/`. Keep changes inside this directory unless the task says otherwise.

## Communication Preferences

- Dry, concise, low-key humor. No flattery, no forced memes. Skip preambles and postambles.
- Comments explain "why", not "what". Do not add comments when the code itself is easily understood.
- Error messages: actionable and specific. No vague "something went wrong" output.

## Layout

- `pkg/recommender`: computes recommendations and writes them to the VPA status and checkpoints.
- `pkg/updater`: evicts pods, or resizes them in place, when their requests drift from the recommendation.
- `pkg/admission-controller`: webhook that sets requests on new pods.
- `pkg/apis`: API types.
- `pkg/features`: feature gates.
- `pkg/target`: resolves a VPA's `targetRef` to its controller and pod selector.
- `pkg/utils`: helpers shared by the components.
- `deploy/`: plain manifests. RBAC and component arg changes usually need the same change in `charts/`.
- `charts/`: Helm chart.
- `test/`: e2e, integration and benchmark code, in its own Go module.
- `enhancements/`: AEPs (Autoscaling Enhancement Proposals), the VPA equivalent of KEPs.

See `docs/components.md` for how the components work together.

## Constraints

- **Generated files are read-only.** Change the source, then run the generator:

  | Changed | Run | Regenerates |
  |---|---|---|
  | API types in `pkg/apis` | `hack/update-codegen.sh` | `zz_generated.deepcopy.go`, `pkg/client` |
  | API types in `pkg/apis` | `hack/generate-crd-yaml.sh` | `vpa-v1-crd-gen.yaml` in `deploy/` and `charts/` |
  | API types in `pkg/apis` | `hack/generate-api-docs.sh` | `docs/api.md` |
  | Component flags | `hack/generate-flags.sh` | `docs/flags.md` |
  | Markdown headings | `hack/update-toc.sh` | Tables of contents |
  | Chart `values.yaml` or `README.md.gotmpl` | `helm-docs` | Chart `README.md` |

- **Three Go modules:** `.`, `test/` and `hack/tools/`. After a dependency change, run `go mod tidy` in each affected one.
- **Boilerplate required.** New `.go` files need the license header from `../hack/boilerplate/boilerplate.go.txt`, without a year.
- **API compatibility.** Follow the Kubernetes API conventions and deprecation policy. Do not remove, rename or retype released API fields or flags.
- **Feature gates.** New behavior that needs a gate starts as alpha, off by default. Add it to both `features.go` and `versioned_features.go` in `pkg/features`, in alphabetical order, and list the components that use it.
- **Significant features and API changes need an AEP.** Start from `enhancements/NNNN-aep-template/README.md`.

## Contributor Guidelines

- Before starting, search open and closed PRs and issues for the same work. Report any overlap instead of duplicating it.
- Keep changes focused and reviewable
- Add or update relevant tests. Do not add trivial unit tests just for the sake of code coverage.
- Update `docs/` when user-facing behavior changes.
- Follow the [Kubernetes AI guidance](https://www.kubernetes.dev/docs/guide/contributing/#ai-guidance). Disclose AI use in the PR or issue description and briefly describe how it was used.
- Remind the human author that they are responsible for all submitted changes, must be able to explain them, and must answer reviewers themselves. Refer them to `../CONTRIBUTING.md`.
- AI-generated commit messages are not allowed. Leave the wording to the human author.
- No `@mentions`, `fixes #...` keywords, or AI trailers (`Co-authored-by:`, `Assisted-by:` and similar) in commit messages. Issue references go in the PR description.
- When responding to a review, squash fixes back into the commits they are fixing. Never push a PR containing known-incorrect commits followed by fixups to those commits.

## Commands

There is no top-level Makefile.

```
go test ./pkg/recommender/...                 # Unit tests (one component)
../hack/go-unit-tests-vpa.sh                  # All unit tests with -race, also compiles e2e
(cd test && go test ./integration/...)        # Integration tests, needs etcd in PATH
hack/run-e2e-locally.sh <suite>               # E2E tests, run without arguments to list suites
golangci-lint run                             # Lint, version in .golangci-lint-version
helm unittest charts/vertical-pod-autoscaler  # Helm chart tests
hack/verify-all.sh -v                         # All verification checks
```

`hack/run-e2e-locally.sh` deletes the existing `kind` cluster and creates a new one. Ask before running it.

## Style

- Packages: lowercase, single word, match directory. Existing exceptions stay as they are.
- Logging: structured klog only (`klog.InfoS`, `klog.ErrorS`, `klog.V(n).InfoS`), not `Infof` or `Errorf`.
- Errors: standard `errors` and `fmt.Errorf` with `%w`. `github.com/pkg/errors` is blocked by the linter.
- Imports: standard library, third-party, then `k8s.io/autoscaler/vertical-pod-autoscaler`. Aliases such as `corev1` and `metav1` are enforced by `.golangci.yaml`.
- Tests: prefer table-driven tests.
