GO ?= go
OUT ?= bin/atg-control
CONTAINER_ENGINE ?= podman
WORKER_INPUTS_IMAGE ?= localhost/atg-worker-inputs:local
WORKER_INPUTS_ARCH ?= $(shell $(GO) env GOARCH)
WORKER_PREPARE_IMAGE ?= localhost/atg-worker-prepare:local
WORKER_MAVEN_FIXTURE_IMAGE ?= localhost/atg-maven-offline-fixture:local
CONTROL_IMAGE ?= localhost/atg-control:local
CONTROL_ARCH ?= $(shell $(GO) env GOARCH)
GOFILES := $(shell $(GO) list -f '{{.Dir}}/*.go' ./...)

# Use repository fixtures by default when running from a full checkout.
ifneq ($(wildcard ../../workers/generation/policy-pydantic.example.json),)
export ATG_TEST_REPOSITORY_ASSETS ?= $(abspath ../..)
endif

.PHONY: check fmt test test-integration test-s3-integration test-prepare-container test-kind-verifier test-kind-maven test-offline-maven-fixture race vet build package control-linux control-image worker-inputs-image worker-prepare-image worker-inputs-linux worker-maven-fixture-image clean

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

test-prepare-container:
	@test -n "$${ATG_TEST_S3_ENDPOINT:-}" || { printf '%s\n' 'ATG_TEST_S3_ENDPOINT must point to a disposable loopback S3 service'; exit 2; }
	ATG_TEST_WORKER_PREPARE_IMAGE=$(WORKER_PREPARE_IMAGE) ATG_TEST_CONTAINER_ENGINE=$(CONTAINER_ENGINE) $(GO) test -count=1 -v ./internal/materialization -run '^TestPrepareContainerWithPinnedSource$$'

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

control-linux:
	mkdir -p bin/control-image
	CGO_ENABLED=0 GOOS=linux GOARCH=$(CONTROL_ARCH) $(GO) build -trimpath -o bin/control-image/atg-control ./cmd/atg-control

control-image: control-linux
	$(CONTAINER_ENGINE) build --platform linux/$(CONTROL_ARCH) --file Containerfile --tag $(CONTROL_IMAGE) .

worker-inputs-linux:
	CGO_ENABLED=0 GOOS=linux GOARCH=$(WORKER_INPUTS_ARCH) $(GO) build -trimpath -o bin/worker-inputs-image/atg-worker-inputs ./cmd/atg-worker-inputs

worker-inputs-image: worker-inputs-linux
	$(CONTAINER_ENGINE) build --platform linux/$(WORKER_INPUTS_ARCH) -f ../../workers/attempt-inputs/Containerfile -t $(WORKER_INPUTS_IMAGE) bin/worker-inputs-image

worker-prepare-image: worker-inputs-linux
	$(CONTAINER_ENGINE) build --platform linux/$(WORKER_INPUTS_ARCH) -f ../../workers/attempt-inputs/Containerfile.prepare -t $(WORKER_PREPARE_IMAGE) bin/worker-inputs-image

worker-maven-fixture-image:
	$(CONTAINER_ENGINE) build --platform linux/$(WORKER_INPUTS_ARCH) -f ../../workers/java17-maven/Containerfile.offline-fixture -t $(WORKER_MAVEN_FIXTURE_IMAGE) ../../workers/java17-maven

test-offline-maven-fixture: worker-maven-fixture-image
	ATG_TEST_MAVEN_FIXTURE_IMAGE=$(WORKER_MAVEN_FIXTURE_IMAGE) ATG_TEST_CONTAINER_ENGINE=$(CONTAINER_ENGINE) $(GO) test -count=1 -v ./internal/provider/kubejob -run '^TestOfflineMavenFixtureImage$$'

test-kind-maven: worker-maven-fixture-image
	ATG_TEST_KIND_MAVEN=1 KIND_EXPERIMENTAL_PROVIDER=$(CONTAINER_ENGINE) ATG_TEST_MAVEN_FIXTURE_IMAGE=$(WORKER_MAVEN_FIXTURE_IMAGE) $(GO) test -count=1 -v ./internal/provider/kubejob -run '^TestMavenJobKindOneShot$$'

clean:
	rm -rf bin dist
