GO ?= go
OUT ?= bin/atg-control
CONTAINER_ENGINE ?= podman
WORKER_INPUTS_IMAGE ?= localhost/atg-worker-inputs:local
WORKER_INPUTS_ARCH ?= $(shell $(GO) env GOARCH)
GOFILES := $(shell $(GO) list -f '{{.Dir}}/*.go' ./...)

# Use repository fixtures by default when running from a full checkout.
ifneq ($(wildcard ../../workers/generation/policy-pydantic.example.json),)
export ATG_TEST_REPOSITORY_ASSETS ?= $(abspath ../..)
endif

.PHONY: check fmt test test-integration test-s3-integration test-kind-verifier race vet build package worker-inputs-image clean

check: fmt test vet build package

fmt:
	test -z "$$($(GO)fmt -l $(GOFILES))"

test:
	$(GO) test ./...

test-integration:
	@test -n "$${ATG_TEST_DATABASE_URL:-}" || { printf '%s\n' 'ATG_TEST_DATABASE_URL must point to a disposable PostgreSQL test database'; exit 2; }
	ATG_TEST_DATABASE_URL="$${ATG_TEST_DATABASE_URL}" $(GO) test -count=1 -v ./...

test-s3-integration:
	@test -n "$${ATG_TEST_S3_ENDPOINT:-}" || { printf '%s\n' 'ATG_TEST_S3_ENDPOINT must point to a disposable loopback S3 service'; exit 2; }
	$(GO) test -count=1 -v ./internal/artifact ./cmd/atg-worker-inputs -run '^Test(S3StoreIntegration|WorkerInputsS3Composition)$$'

test-kind-verifier: worker-inputs-image
	ATG_TEST_KIND=1 KIND_EXPERIMENTAL_PROVIDER=$(CONTAINER_ENGINE) ATG_TEST_WORKER_INPUTS_IMAGE=$(WORKER_INPUTS_IMAGE) $(GO) test -count=1 -v ./cmd/atg-worker-inputs -run '^TestWorkerInputsKindOneShot$$'

race:
	$(GO) test -race ./...

vet:
	$(GO) vet ./...

build:
	$(GO) build -trimpath -o $(OUT) ./cmd/atg-control
	$(GO) build -trimpath -o bin/atg-worker-inputs ./cmd/atg-worker-inputs

package: build
	mkdir -p dist
	tar -czf dist/atg-control.tar.gz -C bin atg-control
	tar -czf dist/atg-worker-inputs.tar.gz -C bin atg-worker-inputs

worker-inputs-image:
	CGO_ENABLED=0 GOOS=linux GOARCH=$(WORKER_INPUTS_ARCH) $(GO) build -trimpath -o bin/worker-inputs-image/atg-worker-inputs ./cmd/atg-worker-inputs
	$(CONTAINER_ENGINE) build --platform linux/$(WORKER_INPUTS_ARCH) -f ../../workers/attempt-inputs/Containerfile -t $(WORKER_INPUTS_IMAGE) bin/worker-inputs-image

clean:
	rm -rf bin dist
