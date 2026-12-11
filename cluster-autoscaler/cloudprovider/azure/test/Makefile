REPO_ROOT:=$(shell git rev-parse --show-toplevel)
CAS_ROOT:=$(REPO_ROOT)/cluster-autoscaler

BUILD_TAGS=azure

include $(CAS_ROOT)/Makefile

CLUSTER_AUTOSCALER_NAMESPACE?=default
CLUSTER_AUTOSCALER_SERVICEACCOUNT_NAME?=cluster-autoscaler

.PHONY: build-e2e
build-e2e:
	$(MAKE) -C $(CAS_ROOT) build-arch-$(GOARCH) make-image-arch-$(GOARCH) BUILD_TAGS=${BUILD_TAGS}
	docker push $(IMAGE)-$(GOARCH):$(TAG)

ARTIFACTS?=_artifacts

.PHONY: test-e2e
test-e2e: build-e2e
	go run github.com/onsi/ginkgo/v2/ginkgo --tags e2e -v --trace --output-dir "$(ARTIFACTS)" --junit-report="junit.e2e_suite.1.xml" e2e -- \
		-resource-group="$$(KUBECONFIG= kubectl get managedclusters -n default -o jsonpath='{.items[0].status.nodeResourceGroup}')" \
		-cluster-name="$$(KUBECONFIG= kubectl get cluster -n default -o jsonpath='{.items[0].metadata.name}')" \
		-client-id="$$(KUBECONFIG= kubectl get userassignedidentities -n default -o jsonpath='{.items[0].status.clientId}')" \
		-cas-namespace="$(CLUSTER_AUTOSCALER_NAMESPACE)" \
		-cas-serviceaccount-name="$(CLUSTER_AUTOSCALER_SERVICEACCOUNT_NAME)" \
		-cas-image-repository="$(IMAGE)-$(GOARCH)" \
		-cas-image-tag="$(TAG)"

.PHONY: test-e2e-autoscaling
test-e2e-autoscaling: build-e2e ## CI: run upstream Standard and DRA autoscaling tests on AKS
	# The autoscaler resizes the agent pool VMSS directly, but ASO periodically re-PUTs the
	# ManagedCluster and its agent pools, and each PUT makes AKS reset the VMSS to the stale
	# agent pool count it has recorded, adding or deleting nodes in the middle of a test.
	# Stop ASO from writing to Azure for the rest of the run. Teardown is unaffected:
	# deleting the (still managed) ResourceGroup deletes the AKS cluster with it.
	KUBECONFIG= kubectl annotate --overwrite --all --namespace default \
		managedclusters.containerservice.azure.com,managedclustersagentpools.containerservice.azure.com \
		serviceoperator.azure.com/reconcile-policy=skip
	AZURE_RESOURCE_GROUP="$$(KUBECONFIG= kubectl get managedclusters -n default -o jsonpath='{.items[0].status.nodeResourceGroup}')" \
		CLUSTER_AUTOSCALER_CLIENT_ID="$$(KUBECONFIG= kubectl get userassignedidentities -n default -o jsonpath='{.items[0].status.clientId}')" \
		ARTIFACTS="$(ARTIFACTS)" \
		bash "$(CAS_ROOT)/hack/e2e/run-e2e-azure.sh" "$(IMAGE)-$(GOARCH)" "$(TAG)"
