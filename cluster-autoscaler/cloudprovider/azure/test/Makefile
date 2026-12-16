
REPO_ROOT:=$(shell git rev-parse --show-toplevel)
CAS_ROOT:=$(REPO_ROOT)/cluster-autoscaler
DEV_DIR:=$(CAS_ROOT)/cloudprovider/azure/examples/dev

BUILD_TAGS=azure

include $(CAS_ROOT)/Makefile

ARTIFACTS?=_artifacts

# --------------------------------------------------------------------------
# CI targets (Prow — builds CAS image, discovers cluster info from CAPZ)
# --------------------------------------------------------------------------

.PHONY: build-e2e
build-e2e:
	$(MAKE) -C $(CAS_ROOT) build-arch-$(GOARCH) make-image-arch-$(GOARCH) BUILD_TAGS=${BUILD_TAGS}
	docker push $(IMAGE)-$(GOARCH):$(TAG)

.PHONY: test-e2e-autoscaling
# The role assignment runs before the image build so that it has time to propagate.
test-e2e-autoscaling: assign-e2e-autoscaler-role build-e2e ## CI: run upstream Standard and DRA autoscaling tests on AKS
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

.PHONY: assign-e2e-autoscaler-role
assign-e2e-autoscaler-role: ## CI: give the autoscaler identity Contributor on the AKS node resource group
	# Assign the role with the CI credentials that az is logged in with.
	KUBECONFIG= kubectl wait --for=condition=Ready --all --namespace default --timeout=15m \
		managedclusters.containerservice.azure.com,userassignedidentities.managedidentity.azure.com
	AZURE_NODE_RESOURCE_GROUP="$$(KUBECONFIG= kubectl get managedclusters -n default -o jsonpath='{.items[0].status.nodeResourceGroup}')" \
		CLUSTER_AUTOSCALER_PRINCIPAL_ID="$$(KUBECONFIG= kubectl get userassignedidentities -n default -o jsonpath='{.items[0].status.principalId}')" \
		bash "$(CAS_ROOT)/hack/e2e/assign-azure-autoscaler-role.sh"

# --------------------------------------------------------------------------
# Local developer targets
# --------------------------------------------------------------------------
# Prerequisites:
#   1. az login
#   2. make setup-cluster   (creates AKS + ACR + identity, one-time)
#   3. make deploy-local    (builds + deploys CAS via skaffold)

.PHONY: help
help: ## Display help
	@awk 'BEGIN {FS = ":.*##"; printf "Usage:\n  make \033[36m<target>\033[0m\n"} \
		/^[a-zA-Z_0-9-]+:.*?##/ { printf "  \033[36m%-25s\033[0m %s\n", $$1, $$2 } \
		/^##@/ { printf "\n\033[1m%s\033[0m\n", substr($$0, 5) }' $(MAKEFILE_LIST)

##@ Cluster Setup (one-time)

.PHONY: setup-cluster
setup-cluster: ## Create AKS cluster + ACR + workload identity for development
	cd $(DEV_DIR) && bash ./aks-dev-deploy.sh

##@ Build & Deploy

.PHONY: deploy-local
deploy-local: ## Build CAS and deploy to cluster via skaffold
	cd $(CAS_ROOT) && skaffold run --filename cloudprovider/azure/examples/dev/skaffold.yaml

.PHONY: deploy-local-dev
deploy-local-dev: ## Build + deploy CAS in watch mode (auto-redeploy on changes)
	cd $(CAS_ROOT) && skaffold dev --filename cloudprovider/azure/examples/dev/skaffold.yaml
