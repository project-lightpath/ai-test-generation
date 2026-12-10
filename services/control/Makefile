GO ?= go
OUT ?= bin/atg-control
GOFILES := $(shell $(GO) list -f '{{.Dir}}/*.go' ./...)

# Use repository fixtures by default when running from a full checkout.
ifneq ($(wildcard ../../workers/generation/policy-pydantic.example.json),)
export ATG_TEST_REPOSITORY_ASSETS ?= $(abspath ../..)
endif

.PHONY: check fmt test test-integration race vet build package clean

check: fmt test vet build package

fmt:
	test -z "$$($(GO)fmt -l $(GOFILES))"

test:
	$(GO) test ./...

test-integration:
	@test -n "$${ATG_TEST_DATABASE_URL:-}" || { printf '%s\n' 'ATG_TEST_DATABASE_URL must point to a disposable PostgreSQL test database'; exit 2; }
	ATG_TEST_DATABASE_URL="$${ATG_TEST_DATABASE_URL}" $(GO) test -count=1 -v ./...

race:
	$(GO) test -race ./...

vet:
	$(GO) vet ./...

build:
	$(GO) build -trimpath -o $(OUT) ./cmd/atg-control

package: build
	mkdir -p dist
	tar -czf dist/atg-control.tar.gz -C bin atg-control

clean:
	rm -rf bin dist
