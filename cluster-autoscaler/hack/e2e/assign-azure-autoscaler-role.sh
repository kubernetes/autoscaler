#!/usr/bin/env bash

# Copyright 2026 The Kubernetes Authors.
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

# Gives the cluster autoscaler's workload identity Contributor on the AKS node
# resource group, using the Azure CLI login of the caller. Safe to re-run.

set -o nounset
set -o pipefail
set -o errexit

: "${AZURE_SUBSCRIPTION_ID:?AZURE_SUBSCRIPTION_ID must be set}"
: "${AZURE_NODE_RESOURCE_GROUP:?AZURE_NODE_RESOURCE_GROUP must be the AKS node resource group}"
: "${CLUSTER_AUTOSCALER_PRINCIPAL_ID:?CLUSTER_AUTOSCALER_PRINCIPAL_ID must be the object ID of the autoscaler workload identity}"

AZ="${AZ:-az}"
ROLE="Contributor"
GROUP_WAIT_TIMEOUT="${ROLE_ASSIGNMENT_GROUP_WAIT_TIMEOUT:-900}"
ATTEMPTS="${ROLE_ASSIGNMENT_ATTEMPTS:-30}"
RETRY_INTERVAL="${ROLE_ASSIGNMENT_RETRY_INTERVAL:-10}"
if [[ ! "${CLUSTER_AUTOSCALER_PRINCIPAL_ID}" =~ ^[0-9a-fA-F]{8}-([0-9a-fA-F]{4}-){3}[0-9a-fA-F]{12}$ ]]; then
  echo "ERROR: CLUSTER_AUTOSCALER_PRINCIPAL_ID must be a GUID, got '${CLUSTER_AUTOSCALER_PRINCIPAL_ID}'" >&2
  exit 1
fi
if [[ ! "${GROUP_WAIT_TIMEOUT}" =~ ^[1-9][0-9]*$ || ! "${ATTEMPTS}" =~ ^[1-9][0-9]*$ || ! "${RETRY_INTERVAL}" =~ ^[0-9]+$ ]]; then
  echo "ERROR: role assignment timeout, attempts and retry interval must be positive integers (the retry interval may be zero)" >&2
  exit 1
fi

echo "Waiting up to ${GROUP_WAIT_TIMEOUT}s for node resource group ${AZURE_NODE_RESOURCE_GROUP}"
if ! "${AZ}" group wait --exists --subscription "${AZURE_SUBSCRIPTION_ID}" \
  --name "${AZURE_NODE_RESOURCE_GROUP}" --interval 10 --timeout "${GROUP_WAIT_TIMEOUT}"; then
  echo "ERROR: node resource group ${AZURE_NODE_RESOURCE_GROUP} does not exist after ${GROUP_WAIT_TIMEOUT}s" >&2
  exit 1
fi
SCOPE="$("${AZ}" group show --subscription "${AZURE_SUBSCRIPTION_ID}" \
  --name "${AZURE_NODE_RESOURCE_GROUP}" --query id --output tsv)"
if [[ -z "${SCOPE}" ]]; then
  echo "ERROR: could not read the ID of node resource group ${AZURE_NODE_RESOURCE_GROUP}" >&2
  exit 1
fi

EXISTING="$("${AZ}" role assignment list --subscription "${AZURE_SUBSCRIPTION_ID}" \
  --scope "${SCOPE}" --role "${ROLE}" \
  --query "length([?principalId=='${CLUSTER_AUTOSCALER_PRINCIPAL_ID}'])" --output tsv)"
if [[ "${EXISTING}" != 0 ]]; then
  echo "${CLUSTER_AUTOSCALER_PRINCIPAL_ID} already has ${ROLE} on ${SCOPE}"
  exit 0
fi

# A newly created identity can take a while to replicate to every Entra ID
# region; until it has, ARM rejects the assignment with PrincipalNotFound.
for (( attempt = 1; attempt <= ATTEMPTS; attempt++ )); do
  if output="$("${AZ}" role assignment create --subscription "${AZURE_SUBSCRIPTION_ID}" \
    --assignee-object-id "${CLUSTER_AUTOSCALER_PRINCIPAL_ID}" \
    --assignee-principal-type ServicePrincipal \
    --role "${ROLE}" --scope "${SCOPE}" --output none 2>&1)"; then
    echo "Assigned ${ROLE} on ${SCOPE} to ${CLUSTER_AUTOSCALER_PRINCIPAL_ID}"
    exit 0
  fi
  if [[ "${output}" == *RoleAssignmentExists* ]]; then
    echo "${CLUSTER_AUTOSCALER_PRINCIPAL_ID} already has ${ROLE} on ${SCOPE}"
    exit 0
  fi
  echo "${output}" >&2
  if [[ "${output}" != *PrincipalNotFound* ]]; then
    echo "ERROR: failed to assign ${ROLE} on ${SCOPE} to ${CLUSTER_AUTOSCALER_PRINCIPAL_ID}" >&2
    exit 1
  fi
  if (( attempt < ATTEMPTS )); then
    echo "Principal ${CLUSTER_AUTOSCALER_PRINCIPAL_ID} not found yet (attempt ${attempt}/${ATTEMPTS}); retrying in ${RETRY_INTERVAL}s" >&2
    sleep "${RETRY_INTERVAL}"
  fi
done
echo "ERROR: principal ${CLUSTER_AUTOSCALER_PRINCIPAL_ID} was still not found after ${ATTEMPTS} attempts" >&2
exit 1
