CLAB_VERSION ?= 0.70.1
KIND_VERSION ?= v0.20.0
GNMIC_VERSION ?= 0.47.0
KUBECTL_VERSION ?= v1.31.0
TEST_CLUSTER_NAME ?= test-kind
CERT_MANAGER_VERSION ?= v1.19.3
NETBOX_TEST_PORT ?= 8082


.PHONY: install-kubectl
install-kubectl: ## Install kubectl if not present
	@if ! command -v kubectl >/dev/null 2>&1; then \
		echo "kubectl not found, installing..."; \
		curl -LO "https://dl.k8s.io/release/$$(curl -Ls https://dl.k8s.io/release/stable.txt)/bin/linux/amd64/kubectl"; \
		chmod +x kubectl; \
		sudo mv kubectl /usr/local/bin/; \
	else \
		echo "kubectl is already installed."; \
	fi

.PHONY: install-kind
install-kind: ## Install kind if not present
	@if ! command -v kind >/dev/null 2>&1; then \
		echo "kind not found, installing..."; \
		curl -Lo ./kind https://kind.sigs.k8s.io/dl/$(KIND_VERSION)/kind-linux-amd64; \
		chmod +x ./kind; \
		sudo mv ./kind /usr/local/bin/; \
	else \
		echo "kind is already installed."; \
	fi

.PHONY: install-gnmic
install-gnmic: ## Install gnmic if not present
	@if ! command -v gnmic >/dev/null 2>&1; then \
		echo "gnmic not found, installing..."; \
		bash -c "$$(curl -sSL https://get-gnmic.openconfig.net)" -- -v $(GNMIC_VERSION); \
		echo "Adding gnmic to PATH"; \
		echo "PATH: $$PATH"; \
		if [ -f $$HOME/bin/gnmic ]; then \
			export PATH="$$HOME/bin:$$PATH"; \
		elif [ -f /usr/local/bin/gnmic ]; then \
			export PATH="/usr/local/bin:$$PATH"; \
		fi; \
		gnmic version || echo "gnmic not found in PATH after install"; \
	else \
		echo "gnmic is already installed."; \
	fi

.PHONY: install-containerlab
install-containerlab: ## Install containerlab if not present
	@if ! command -v containerlab >/dev/null 2>&1; then \
		echo "containerlab not found, installing..."; \
		curl -sSL https://github.com/srl-labs/containerlab/releases/download/v$(CLAB_VERSION)/containerlab_$(CLAB_VERSION)_linux_amd64.tar.gz -o containerlab.tar.gz; \
		tar -xzf containerlab.tar.gz containerlab; \
		chmod +x containerlab; \
		sudo mv containerlab /usr/local/bin/; \
		rm -f containerlab.tar.gz; \
		containerlab version; \
	else \
		echo "containerlab is already installed."; \
	fi

.PHONY: deploy-test-cluster
deploy-test-cluster: ## Deploy a kind cluster for testing
	kind create cluster --name $(TEST_CLUSTER_NAME)

.PHONY: install-test-cluster-dependencies
install-test-cluster-dependencies: ## Install the dependencies for the test cluster
	kubectl apply -f https://github.com/cert-manager/cert-manager/releases/download/$(CERT_MANAGER_VERSION)/cert-manager.yaml
	echo "waiting for cert manager to be ready..."
	kubectl wait --namespace cert-manager --for=condition=Available deployment --all --timeout=180s
	echo "cert manager ready"

.PHONY: undeploy-test-cluster
undeploy-test-cluster: ## Delete a kind cluster for testing
	kind delete cluster --name $(TEST_CLUSTER_NAME) || true

.PHONY: load-test-image
load-test-image: ## Load the test image into the test cluster
	kind load docker-image $(IMG) --name $(TEST_CLUSTER_NAME)

.PHONY: wait-test-operator
wait-test-operator: ## Wait for the operator deployment (and thus webhooks) to be ready
	echo "waiting for gnmic-controller-manager to be available..."
	kubectl wait --namespace gnmic-system --for=condition=Available deployment/gnmic-controller-manager --timeout=180s
	echo "gnmic-controller-manager ready"

.PHONY: deploy-test-topology
deploy-test-topology: ## Deploy a test topology for testing
	sudo containerlab deploy -t test/integration/t1.clab.yaml -c

.PHONY: undeploy-test-topology
undeploy-test-topology: ## Undeploy a test topology for testing
	sudo containerlab destroy -t test/integration/t1.clab.yaml -c

.PHONY: deploy-test-http-server
deploy-test-http-server: ## Deploy a test http pod with a static file inventory for testing
	kubectl apply -f test/integration/http/resources/

.PHONY: undeploy-test-http-server
undeploy-test-http-server: ## Undeploy the http pod for testing
	kubectl delete -f test/integration/http/resources/

.PHONY: create-secrets-for-apiserver
create-secrets-for-apiserver: ## Create the secret the TargetSource webhook verifies HMAC signatures against
	kubectl create secret generic gnmic-signature --from-literal=signature=1879

.PHONY: refresh-targetsource
refresh-targetsource: ## Ask the http-ts TargetSource for an immediate run through the webhook, signed with HMAC-SHA512, and require a 202
	@SIG_SECRET=$$(kubectl get secret gnmic-signature -o jsonpath='{.data.signature}' | base64 --decode); \
	BODY='{"event":"integration-test"}'; \
	SIGNATURE=$$(printf '%s' "$$BODY" | openssl dgst -sha512 -hmac "$$SIG_SECRET" | awk '{print $$NF}'); \
	kubectl port-forward -n gnmic-system svc/gnmic-controller-manager-api 8082:8082 --address=0.0.0.0 >/dev/null 2>&1 & \
	sleep 3; \
	CODE=$$(curl -s -o /dev/stderr -w '%{http_code}' --retry 3 --retry-delay 1 --retry-connrefused -X POST \
		"http://localhost:8082/api/v1/namespaces/default/targetsources/http-ts/refresh" \
		-H "Content-Type: application/json" \
		-H "x-hook-signature: $$SIGNATURE" \
		-d "$$BODY"); \
	echo; echo "refresh returned HTTP $$CODE"; \
	test "$$CODE" = "202"

.PHONY: deploy-test-netbox-instance
deploy-test-netbox-instance: NETBOX_CLUSTER_NAME=$(TEST_CLUSTER_NAME) ## Deploy the test netbox instance for testing
deploy-test-netbox-instance: NETBOX_PASSWORD=Netbox123
deploy-test-netbox-instance: netbox-setup

.PHONY: deploy-test-netbox-topology
deploy-test-netbox-topology: ## Deploy the netbox test topology for testing
	sudo containerlab deploy -t test/integration/netbox/netbox.clab.yaml -c
	kubectl port-forward svc/netbox $(NETBOX_TEST_PORT):80 -n netbox --context kind-$(TEST_CLUSTER_NAME) --address=0.0.0.0 >/dev/null 2>&1 &

.PHONY: sync-netbox-test-data
sync-test-netbox-data: NETBOX_CLUSTER_NAME=$(TEST_CLUSTER_NAME) ## Sync the netbox instance with the test topology for testing
sync-test-netbox-data: NETBOX_URL=http://localhost:$(NETBOX_TEST_PORT)
sync-test-netbox-data: NETBOX_INIT=test/integration/netbox/initializers
sync-test-netbox-data: netbox-sync-data

.PHONY: undeploy-test-netbox-instance
undeploy-test-netbox-instance: NETBOX_CLUSTER_NAME=$(TEST_CLUSTER_NAME) ## Undeploy the netbox instance from the test cluster
undeploy-test-netbox-instance: netbox-delete

.PHONY: undeploy-test-netbox-topology
undeploy-test-netbox-topology: ## Undeploy the netbox test topology for testing
	sudo containerlab destroy -t test/integration/netbox/netbox.clab.yaml -c

.PHONY: apply-test-targetsources
apply-test-targetsources: ## Apply the test targetsources for testing
	kubectl apply -f test/integration/resources/targetsources

.PHONY: apply-test-targets
apply-test-targets: ## Apply the test targets for testing
	kubectl apply -f test/integration/resources/targets/profile
	kubectl apply -f test/integration/resources/targets

.PHONY: apply-test-subscriptions
apply-test-subscriptions: ## Apply the test subscriptions for testing
	kubectl apply -f test/integration/resources/subscriptions

.PHONY: apply-test-outputs
apply-test-outputs: ## Apply the test outputs for testing
	kubectl apply -f test/integration/resources/outputs

.PHONY: apply-test-inputs
apply-test-inputs: ## Apply the test inputs for testing
	kubectl apply -f test/integration/resources/inputs

.PHONY: apply-test-processors
apply-test-processors: ## Apply the test processors for testing
	kubectl apply -f test/integration/resources/processors

.PHONY: apply-test-pipelines
apply-test-pipelines: ## Apply the test pipelines for testing
	kubectl apply -f test/integration/resources/pipelines

.PHONY: apply-test-clusters
apply-test-clusters: ## Apply the test clusters for testing
	kubectl apply -f test/integration/resources/clusters

.PHONY: apply-test-resources
apply-test-resources: apply-test-targets apply-test-subscriptions apply-test-outputs apply-test-pipelines apply-test-clusters apply-test-targetsources

##@ Integration Suite

# The assertion-driven suite under test/integration/suite, backed by simulated
# devices. It runs on its own kind cluster so it never contends with
# run-integration-tests for a cluster name, a topology, or a port; the two can
# run at the same time.

IT_CLUSTER_NAME ?= gnmic-it
IT_CONTEXT      := kind-$(IT_CLUSTER_NAME)
IT_KUBECTL      := kubectl --context $(IT_CONTEXT)
# Tagged from the tree so the image in the cluster says what it was built from
# (`-dirty` when uncommitted changes are included). The tag is for traceability
# only: integration-deploy-operator restarts the Deployment regardless, because
# a rebuilt image loaded under an unchanged tag is otherwise never run.
IT_OPERATOR_IMG ?= gnmic-operator:$(shell git describe --always --dirty 2>/dev/null || echo integration)
GNMIGEN_IMAGE   ?= registry.kmrd.dev/gnmic/gnmigen:0.0.0
# Collector image for the v2 suites. v0.48.0 (latest release) predates
# openconfig/gnmic#995, the collector's northbound gNMI server, which
# 011-gnmi-server exercises; an older collector accepts the gnmi-server section
# and starts nothing. Until that lands in a release, build from the #995 merge
# commit (which also carries #926, the subscription-reader fix Cluster007 needs).
# Clear GNMIC_GIT_REF and set GNMIC_IMAGE to a registry tag to use a release
# instead.
GNMIC_GIT_REF   ?= ddf12965f72f24d67844bb9734f3654fd82fea45
GNMIC_IMAGE     ?= gnmic:ddf12965f72f
# gnmic's Dockerfile takes its base images as build args, normally supplied by
# its versions.env. These mirror that file at GNMIC_GIT_REF.
GNMIC_GO_VERSION     ?= 1.26.5
GNMIC_ALPINE_VERSION ?= latest
# A second pinned tag, so rollout tests can prove an image change took effect.
GNMIC_IMAGE_ALT ?= ghcr.io/openconfig/gnmic:0.47.0-amd64
IT_SUITE_DIR    := test/integration/suite
IT_TIMEOUT      ?= 30m
IT_PARALLEL     ?= 2

export GNMIGEN_IMAGE
export GNMIC_IMAGE
export GNMIC_IMAGE_ALT

.PHONY: integration-env-up
integration-env-up: install-kind ## Create the integration kind cluster and deploy the operator into it
	@if kind get clusters 2>/dev/null | grep -qx "$(IT_CLUSTER_NAME)"; then \
		echo "kind cluster $(IT_CLUSTER_NAME) already exists"; \
	else \
		kind create cluster --name $(IT_CLUSTER_NAME); \
	fi
	$(MAKE) integration-cert-manager
	$(MAKE) integration-images
	$(MAKE) integration-deploy-operator

.PHONY: integration-cert-manager
integration-cert-manager:
	$(IT_KUBECTL) apply -f https://github.com/cert-manager/cert-manager/releases/download/$(CERT_MANAGER_VERSION)/cert-manager.yaml
	@echo "waiting for cert-manager..."
	$(IT_KUBECTL) wait --namespace cert-manager --for=condition=Available deployment --all --timeout=180s

.PHONY: gnmic-image
gnmic-image: ## Build GNMIC_IMAGE from GNMIC_GIT_REF, or pull it when the ref is unset
ifdef GNMIC_GIT_REF
	@docker image inspect $(GNMIC_IMAGE) >/dev/null 2>&1 || \
		DOCKER_BUILDKIT=1 docker build -t $(GNMIC_IMAGE) \
			--build-arg GO_VERSION=$(GNMIC_GO_VERSION) --build-arg ALPINE_VERSION=$(GNMIC_ALPINE_VERSION) \
			https://github.com/openconfig/gnmic.git#$(GNMIC_GIT_REF)
else
	@docker image inspect $(GNMIC_IMAGE) >/dev/null 2>&1 || docker pull $(GNMIC_IMAGE)
endif

# CI reads the pins from here rather than repeating them in the workflow, so
# the collector the suites run against is the same locally and in CI. One
# key=value per line, in $GITHUB_OUTPUT form.
.PHONY: integration-pins
integration-pins: ## Print the collector image pins (key=value lines, for CI)
	@echo "gnmic_git_ref=$(GNMIC_GIT_REF)"
	@echo "gnmic_image=$(GNMIC_IMAGE)"
	@echo "gnmic_go_version=$(GNMIC_GO_VERSION)"
	@echo "gnmic_alpine_version=$(GNMIC_ALPINE_VERSION)"

.PHONY: integration-images
integration-images: gnmic-image ## Build the operator image and load it, gnmi-gen and gnmic into the integration cluster
	$(MAKE) docker-build IMG=$(IT_OPERATOR_IMG)
	kind load docker-image $(IT_OPERATOR_IMG) --name $(IT_CLUSTER_NAME)
	@for img in $(GNMIGEN_IMAGE) $(GNMIC_IMAGE_ALT); do \
		docker image inspect $$img >/dev/null 2>&1 || docker pull $$img; \
	done
	@for img in $(GNMIGEN_IMAGE) $(GNMIC_IMAGE) $(GNMIC_IMAGE_ALT); do \
		kind load docker-image $$img --name $(IT_CLUSTER_NAME); \
	done

# `make deploy` runs `kustomize edit set image`, which rewrites
# config/manager/kustomization.yaml in place. Restore it so running the
# integration suite never leaves a diff in the working tree.
define it_deploy
	$(MAKE) deploy IMG=$(IT_OPERATOR_IMG) KUBECTL="$(IT_KUBECTL)"; \
	status=$$?; \
	git checkout -- config/manager/kustomization.yaml 2>/dev/null || true; \
	exit $$status
endef

# `kubectl apply` with an unchanged image tag changes nothing, so a rebuilt image
# loaded under the same tag would keep the old pod running and every suite would
# test stale code. The deploy therefore restarts the Deployment unconditionally;
# on a fresh cluster the rollout is a no-op.
.PHONY: integration-deploy-operator
integration-deploy-operator: ## Deploy (or redeploy) the operator into the integration cluster and roll it
	@$(it_deploy)
	$(IT_KUBECTL) -n gnmic-system rollout restart deployment/gnmic-controller-manager
	$(IT_KUBECTL) -n gnmic-system rollout status deployment/gnmic-controller-manager --timeout=180s

.PHONY: integration-env-refresh
integration-env-refresh: ## Rebuild the operator image and redeploy it, without recreating the cluster
	$(MAKE) integration-images
	$(MAKE) integration-deploy-operator

.PHONY: integration-env-down
integration-env-down: ## Delete the integration kind cluster
	kind delete cluster --name $(IT_CLUSTER_NAME) || true

.PHONY: integration-env-check
integration-env-check: ## Fail fast with an actionable message if the integration environment is not ready
	@kind get clusters 2>/dev/null | grep -qx "$(IT_CLUSTER_NAME)" || \
		{ echo "kind cluster $(IT_CLUSTER_NAME) not found. Run: make integration-env-up"; exit 1; }
	@$(IT_KUBECTL) get deployment/gnmic-controller-manager -n gnmic-system >/dev/null 2>&1 || \
		{ echo "operator not deployed in $(IT_CLUSTER_NAME). Run: make integration-env-up"; exit 1; }
	@$(IT_KUBECTL) wait --namespace gnmic-system --for=condition=Available deployment/gnmic-controller-manager --timeout=60s

.PHONY: integration-test
integration-test: integration-env-check ## Run every integration suite
	go test -tags=integration -count=1 -p $(IT_PARALLEL) -timeout $(IT_TIMEOUT) -v ./$(IT_SUITE_DIR)/...

# Run one suite by directory name, e.g. make integration-test-000-spike
.PHONY: integration-test-%
integration-test-%: integration-env-check ## Run a single suite, e.g. make integration-test-001-cluster
	go test -tags=integration -count=1 -timeout $(IT_TIMEOUT) -v ./$(IT_SUITE_DIR)/$*/...

.PHONY: integration-suites
integration-suites: ## List the available integration suites
	@ls -1 $(IT_SUITE_DIR)

# CI entrypoint: create the gnmic-it cluster, run every suite, always tear down.
# Suites share no cluster with run-integration-tests, so the two jobs can run
# in parallel. Serialize suites (-p 1) so namespace teardown cannot race.
# 013-scale, 014-upgrade and 015-chaos are skipped unless RUN_SCALE=1 / RUN_UPGRADE=1 /
# RUN_CHAOS=1 (their TestMain exits immediately).
.PHONY: run-integration-tests-v2
run-integration-tests-v2: ## Bring up the gnmi-gen suite env, run all suites, tear down
	$(MAKE) integration-env-up
	@status=0; \
	$(MAKE) integration-test IT_PARALLEL=1 || status=$$?; \
	$(MAKE) integration-env-down; \
	exit $$status

# The upgrade suite installs, upgrades and rolls back the operator itself, with Helm, so
# it has a cluster of its own. UPGRADE_FROM is the last release; raise it with each one.
UPGRADE_FROM         ?= 0.6.0
UPGRADE_FROM_CHART   ?= oci://ghcr.io/gnmic/operator/charts/gnmic-operator
UPGRADE_CLUSTER_NAME ?= gnmic-upgrade
.PHONY: run-upgrade-tests
run-upgrade-tests: ## Test the upgrade from the last release to this tree, and the rollback
	$(MAKE) upgrade-env-up IT_CLUSTER_NAME=$(UPGRADE_CLUSTER_NAME)
	@status=0; \
	$(MAKE) upgrade-test IT_CLUSTER_NAME=$(UPGRADE_CLUSTER_NAME) || status=$$?; \
	$(MAKE) integration-env-down IT_CLUSTER_NAME=$(UPGRADE_CLUSTER_NAME); \
	exit $$status

.PHONY: upgrade-env-up
upgrade-env-up: install-kind
	kind create cluster --name $(IT_CLUSTER_NAME)
	$(MAKE) integration-cert-manager integration-images

.PHONY: upgrade-test
upgrade-test:
	RUN_UPGRADE=1 IT_CONTEXT=$(IT_CONTEXT) \
	UPGRADE_FROM=$(UPGRADE_FROM) UPGRADE_FROM_CHART=$(UPGRADE_FROM_CHART) UPGRADE_TO_IMAGE=$(IT_OPERATOR_IMG) \
	go test -tags=integration -count=1 -timeout $(IT_TIMEOUT) -v ./$(IT_SUITE_DIR)/014-upgrade/...

# The chaos suite kills the operator and the API server, so it has a cluster of its own.
# Override e.g. CHAOS_ROUNDS=40, or CHAOS_SEED=... to repeat the faults of an earlier run.
CHAOS_CLUSTER_NAME ?= gnmic-chaos
CHAOS_ROUNDS       ?= 12
# The pinned GNMIC_IMAGE never retries a device that was down when the collector started;
# gNMIc does since 0.49.1.
CHAOS_GNMIC_IMAGE  ?= ghcr.io/openconfig/gnmic:0.49.1
CHAOS_SEED         ?=
.PHONY: run-chaos-tests
run-chaos-tests: ## Break a running cluster in random ways and check that it recovers
	$(MAKE) integration-env-up IT_CLUSTER_NAME=$(CHAOS_CLUSTER_NAME)
	@status=0; \
	$(MAKE) chaos-test IT_CLUSTER_NAME=$(CHAOS_CLUSTER_NAME) || status=$$?; \
	$(MAKE) integration-env-down IT_CLUSTER_NAME=$(CHAOS_CLUSTER_NAME); \
	exit $$status

.PHONY: chaos-test
chaos-test:
	@docker image inspect $(CHAOS_GNMIC_IMAGE) >/dev/null 2>&1 || docker pull $(CHAOS_GNMIC_IMAGE)
	kind load docker-image $(CHAOS_GNMIC_IMAGE) --name $(IT_CLUSTER_NAME)
	RUN_CHAOS=1 GNMIC_IMAGE=$(CHAOS_GNMIC_IMAGE) IT_CONTEXT=$(IT_CONTEXT) CHAOS_NODE=$(IT_CLUSTER_NAME)-control-plane \
	CHAOS_ROUNDS=$(CHAOS_ROUNDS) CHAOS_SEED=$(CHAOS_SEED) \
	go test -tags=integration -count=1 -timeout 60m -v ./$(IT_SUITE_DIR)/015-chaos/...

# Fuzz each target for FUZZTIME. Without this they only run their seeds, as part of make test.
# A failing input is written to testdata/fuzz of the package; commit it with the fix.
FUZZTIME     ?= 60s
FUZZ_WORKERS ?= 4
.PHONY: fuzz
fuzz: ## Fuzz admission, the plan builder, discovery and naming
	@set -e; for pkg in $$(grep -rl '^func Fuzz' --include='*_test.go' internal | xargs -n1 dirname | sort -u); do \
		for name in $$(grep -rhoE '^func Fuzz[A-Za-z]+' $$pkg/*_test.go | sed 's/^func //'); do \
			echo "== $$pkg $$name"; \
			go test -run '^$$' -fuzz "^$$name\$$" -fuzztime $(FUZZTIME) -parallel $(FUZZ_WORKERS) ./$$pkg; \
		done; \
	done

# Nightly / local-only fleet suite. Not wired into CI.
# Override e.g. SCALE_TARGETS=50 SCALE_REPLICAS=2 SCALE_CPU_LIMIT=1 make integration-test-scale
SCALE_TARGETS ?= 200
SCALE_REPLICAS ?= 4
SCALE_CPU_REQUEST ?= 500m
SCALE_CPU_LIMIT ?= 2
SCALE_MEMORY_REQUEST ?= 512Mi
SCALE_MEMORY_LIMIT ?= 2Gi
.PHONY: integration-test-scale
integration-test-scale: integration-env-check ## Run 013-scale (sets RUN_SCALE=1)
	RUN_SCALE=1 \
	SCALE_TARGETS=$(SCALE_TARGETS) \
	SCALE_REPLICAS=$(SCALE_REPLICAS) \
	SCALE_CPU_REQUEST=$(SCALE_CPU_REQUEST) \
	SCALE_CPU_LIMIT=$(SCALE_CPU_LIMIT) \
	SCALE_MEMORY_REQUEST=$(SCALE_MEMORY_REQUEST) \
	SCALE_MEMORY_LIMIT=$(SCALE_MEMORY_LIMIT) \
	go test -tags=integration -count=1 -timeout 45m -v ./$(IT_SUITE_DIR)/013-scale/...

