#!/usr/bin/env bash

set -euo pipefail

cd "$(dirname "${BASH_SOURCE[0]}")/.."

REGISTRY_PORT="${REGISTRY_PORT:-5000}"
REGISTRY_NAME="${REGISTRY_NAME:-registry.localhost}"
REGISTRY_USER="${REGISTRY_USER:-test}"
REGISTRY_PASS="${REGISTRY_PASS:-test}"
KIND_CLUSTER_NAME="${KIND_CLUSTER_NAME:-e2e}"
BUILD_TYPE="${BUILD_TYPE:-pack}"
HTPASSWD_FILE="${TMPDIR:-/tmp}/kpack-e2e-${REGISTRY_NAME}.htpasswd"
RELEASE_YAML="${RELEASE_YAML:-${TMPDIR:-/tmp}/kpack-e2e-release.yaml}"
REGISTRY_URL="${REGISTRY_NAME}:${REGISTRY_PORT}"
tmp_dir=""

function usage() {
  cat <<-USAGE
e2e-local.sh [COMMAND] [OPTIONS] [-- <go test args>]

Runs kpack e2e tests locally against a Kind cluster and a local registry:2 container.

COMMANDS:
  all       Set up registry & Kind, build, deploy, and run tests (default)
  build     Ensure registry & Kind exist, then build kpack images into RELEASE_YAML
  deploy    Ensure registry & Kind exist, then deploy RELEASE_YAML to the cluster
  test      Run e2e tests against the existing cluster and registry
  cleanup   Delete the Kind cluster, registry container, and temp files

Prerequisites:
  - docker, kind, kubectl, htpasswd, kapp, ytt, and pack (or ko) installed
  - /etc/hosts entry mapping 127.0.0.1 to ${REGISTRY_NAME}

SETUP NOTES:
  - /etc/hosts:
      echo "127.0.0.1 ${REGISTRY_NAME}" | sudo tee -a /etc/hosts
  - Docker insecure-registries:
      If docker push attempts HTTPS, add "${REGISTRY_NAME}:${REGISTRY_PORT}"
      to "insecure-registries" in your Docker Engine settings and restart Docker:
        { "insecure-registries": ["${REGISTRY_NAME}:${REGISTRY_PORT}"] }
  - macOS port 5000:
      AirPlay Receiver uses port 5000 by default on macOS. Either disable it in
      System Settings -> General -> AirDrop & Handoff, or set REGISTRY_PORT=5001.

ENVIRONMENT VARIABLES:
  REGISTRY_PORT       Port for the local registry (default: 5000)
  REGISTRY_NAME       Hostname/container name for the local registry (default: registry.localhost)
  REGISTRY_USER       Username for the local registry (default: test)
  REGISTRY_PASS       Password for the local registry (default: test)
  KIND_CLUSTER_NAME   Name of the Kind cluster (default: e2e)
  BUILD_TYPE          Build tool to use: ko or pack (default: pack)
  RELEASE_YAML        Path for generated release manifest (default: ${TMPDIR:-/tmp}/kpack-e2e-release.yaml)

OPTIONS:
  -h, --help                 Print this usage message
  --build-type <ko|pack>     Override BUILD_TYPE
  --slsa                     Enable SLSA attestation generation on kpack-controller and set E2E_SLSA=true
  -- <args>                  Pass extra arguments to go test ./test/...

EXAMPLES:
  ./hack/e2e-local.sh
  REGISTRY_PORT=5001 ./hack/e2e-local.sh
  REGISTRY_PORT=5001 ./hack/e2e-local.sh test -- -run TestBuild
  ./hack/e2e-local.sh build && ./hack/e2e-local.sh deploy --slsa && ./hack/e2e-local.sh test --slsa
  ./hack/e2e-local.sh cleanup
USAGE
}

function require_cmd() {
  if ! command -v "$1" >/dev/null 2>&1; then
    echo "Error: required command '$1' not found in PATH" >&2
    exit 1
  fi
}

function ensure_env() {
  for cmd in docker kind kubectl htpasswd; do
    require_cmd "$cmd"
  done

  if ! grep -qw "${REGISTRY_NAME}" /etc/hosts; then
    echo "Error: '${REGISTRY_NAME}' is not mapped in /etc/hosts." >&2
    echo "Run the following command and re-run this script:" >&2
    echo "  echo \"127.0.0.1 ${REGISTRY_NAME}\" | sudo tee -a /etc/hosts" >&2
    exit 1
  fi

  if [[ "$(docker inspect -f '{{.State.Running}}' "${REGISTRY_NAME}" 2>/dev/null || true)" != "true" ]]; then
    if docker inspect "${REGISTRY_NAME}" >/dev/null 2>&1; then
      echo "Removing stopped registry container '${REGISTRY_NAME}'..."
      docker rm "${REGISTRY_NAME}" >/dev/null
    fi
    echo "Starting local registry '${REGISTRY_NAME}' on port ${REGISTRY_PORT}..."
    htpasswd -Bbn "${REGISTRY_USER}" "${REGISTRY_PASS}" > "${HTPASSWD_FILE}"
    docker run --detach \
      --name "${REGISTRY_NAME}" \
      -v "${HTPASSWD_FILE}:/auth/htpasswd" \
      -e "REGISTRY_HTTP_ADDR=0.0.0.0:${REGISTRY_PORT}" \
      -e "REGISTRY_AUTH=htpasswd" \
      -e "REGISTRY_AUTH_HTPASSWD_REALM=Registry Realm" \
      -e "REGISTRY_AUTH_HTPASSWD_PATH=/auth/htpasswd" \
      -e "REGISTRY_STORAGE_DELETE_ENABLED=true" \
      --publish "${REGISTRY_PORT}:${REGISTRY_PORT}" \
      registry:2
  else
    echo "Local registry '${REGISTRY_NAME}' is already running."
  fi

  if ! kind get clusters | grep -qx "${KIND_CLUSTER_NAME}"; then
    echo "Creating Kind cluster '${KIND_CLUSTER_NAME}'..."
    cat <<EOF > "${tmp_dir}/kind.yaml"
kind: Cluster
apiVersion: kind.x-k8s.io/v1alpha4
containerdConfigPatches:
- |-
  [plugins."io.containerd.grpc.v1.cri".registry.mirrors."${REGISTRY_URL}"]
    endpoint = ["http://${REGISTRY_URL}"]
  [plugins."io.containerd.grpc.v1.cri".registry.configs."${REGISTRY_URL}".auth]
    username = "${REGISTRY_USER}"
    password = "${REGISTRY_PASS}"
EOF
    kind create cluster --name "${KIND_CLUSTER_NAME}" --config "${tmp_dir}/kind.yaml"
  else
    echo "Kind cluster '${KIND_CLUSTER_NAME}' already exists."
  fi

  if ! docker network connect kind "${REGISTRY_NAME}" 2>/dev/null; then
    echo "Registry '${REGISTRY_NAME}' is already connected to 'kind' network."
  fi

  kubectl config use-context "kind-${KIND_CLUSTER_NAME}" >/dev/null
  echo "${REGISTRY_PASS}" | docker login "${REGISTRY_URL}" -u "${REGISTRY_USER}" --password-stdin
}

function cmd_build() {
  require_cmd "${BUILD_TYPE}"
  ensure_env
  echo "Building kpack images using ${BUILD_TYPE}..."
  ./hack/local.sh --build-type "${BUILD_TYPE}" --registry "${REGISTRY_URL}" --output "${RELEASE_YAML}"
}

function cmd_deploy() {
  local slsa="$1"
  require_cmd ytt
  require_cmd kapp
  ensure_env

  if [[ ! -f "${RELEASE_YAML}" ]]; then
    echo "Error: release manifest '${RELEASE_YAML}' not found. Run '$0 build' first." >&2
    exit 1
  fi

  echo "Deploying kpack to '${KIND_CLUSTER_NAME}'..."
  kubectl create namespace kpack --dry-run=client -o yaml | kubectl apply -f -
  kubectl create secret docker-registry kpack-registry-creds \
    --namespace kpack \
    --docker-server="${REGISTRY_URL}" \
    --docker-username="${REGISTRY_USER}" \
    --docker-password="${REGISTRY_PASS}" \
    --dry-run=client -o yaml | kubectl apply -f -

  cat <<EOF > "${tmp_dir}/overlay.yaml"
#@ load("@ytt:overlay", "overlay")
#@overlay/match by=overlay.subset({"metadata":{"name":"kpack-controller"}, "kind": "Deployment"})
---
spec:
  template:
    spec:
      #@overlay/match missing_ok=True
      imagePullSecrets:
        - name: kpack-registry-creds

#@overlay/match by=overlay.subset({"metadata":{"name":"kpack-webhook"}, "kind": "Deployment"})
---
spec:
  template:
    spec:
      #@overlay/match missing_ok=True
      imagePullSecrets:
        - name: kpack-registry-creds
EOF

  ytt -f "${RELEASE_YAML}" -f "${tmp_dir}/overlay.yaml" | kapp deploy -a kpack -y -f-

  if [[ "${slsa}" == "true" ]]; then
    echo "Enabling SLSA attestation generation on kpack-controller..."
    kubectl -n kpack set env deployment/kpack-controller EXPERIMENTAL_GENERATE_SLSA_ATTESTATION=true
    kubectl -n kpack rollout status deployment/kpack-controller
  fi
}

function cmd_test() {
  local slsa="$1"
  shift
  local extra_args=("$@")

  require_cmd kubectl
  kubectl config use-context "kind-${KIND_CLUSTER_NAME}" >/dev/null

  if [[ "${slsa}" == "true" ]]; then
    export E2E_SLSA="true"
  fi
  export IMAGE_REGISTRY="${REGISTRY_URL}"
  export IMAGE_REGISTRY_USERNAME="${REGISTRY_USER}"
  export IMAGE_REGISTRY_PASSWORD="${REGISTRY_PASS}"

  echo "Running e2e tests against ${IMAGE_REGISTRY}..."
  if [[ "${#extra_args[@]}" -gt 0 ]]; then
    go test --timeout=30m -v ./test/... "${extra_args[@]}"
  else
    make e2e
  fi
}

function cmd_cleanup() {
  require_cmd kind
  require_cmd docker
  echo "Deleting Kind cluster '${KIND_CLUSTER_NAME}'..."
  kind delete cluster --name "${KIND_CLUSTER_NAME}" || true
  echo "Removing registry container '${REGISTRY_NAME}'..."
  docker rm -f "${REGISTRY_NAME}" >/dev/null 2>&1 || true
  rm -f "${HTPASSWD_FILE}" "${RELEASE_YAML}"
  echo "Cleanup complete."
}

function main() {
  local command="all"
  local slsa="false"
  local extra_args=()

  if [[ "${#}" -gt 0 ]]; then
    case "$1" in
      all|build|deploy|test|cleanup)
        command="$1"
        shift
        ;;
    esac
  fi

  while [[ "${#}" -gt 0 ]]; do
    case "$1" in
      -h|--help)
        usage
        exit 0
        ;;
      --build-type)
        if [[ "${#}" -lt 2 ]]; then
          echo "Error: --build-type requires an argument (ko or pack)" >&2
          exit 1
        fi
        BUILD_TYPE="$2"
        shift 2
        ;;
      --slsa)
        slsa="true"
        shift
        ;;
      --)
        shift
        extra_args=("$@")
        break
        ;;
      *)
        echo "Error: unknown argument '$1'" >&2
        usage >&2
        exit 1
        ;;
    esac
  done

  tmp_dir="$(mktemp -d)"
  trap 'if [[ -n "${tmp_dir}" ]]; then rm -rf "${tmp_dir}"; fi' EXIT

  case "${command}" in
    all)
      cmd_build
      cmd_deploy "${slsa}"
      cmd_test "${slsa}" ${extra_args[@]+"${extra_args[@]}"}
      ;;
    build)
      cmd_build
      ;;
    deploy)
      cmd_deploy "${slsa}"
      ;;
    test)
      cmd_test "${slsa}" ${extra_args[@]+"${extra_args[@]}"}
      ;;
    cleanup)
      cmd_cleanup
      ;;
  esac
}

main "$@"
