TKN ?= tkn
TKN_VERSION ?= 0.47.1
REGISTRY ?= quay.io/rh-ee-tstetson/atg-control
TAG ?= flpath-5195-atg-source-checkout-20261216
TASK := tasks/atg-source-checkout.yaml

.PHONY: test check-tkn publish

test:
	cd ../../services/control && go test ./internal/provider/tekton

check-tkn:
	@$(TKN) version | grep -F "Client version: $(TKN_VERSION)" >/dev/null

publish: check-tkn
	@test -n "$(TAG)" || (printf '%s\n' 'TAG is required' >&2; exit 2)
	$(TKN) bundle push "$(REGISTRY):$(TAG)" -f $(TASK) \
		--ctime 1970-01-01T00:00:00Z \
		--annotate org.opencontainers.image.title=ATG-source-checkout \
		--annotate org.opencontainers.image.version=1 \
		--annotate org.opencontainers.image.source=https://github.com/project-lightpath/ai-test-generation
