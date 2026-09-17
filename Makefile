SHELL := /usr/bin/env bash

NODE_DEPS := testdata/node/node_modules

# Rebuilds yrs.wasm from rust/ in the pinned Docker image. The committed
# module is what the release workflow produces; this target exists for
# iterating on the crate and yields the same bytes.
.PHONY: wasm
wasm:
	./scripts/build-wasm.sh

# The conformance suite is only worth what its reference implementation
# is pinned to, so the helper's dependencies come from the committed
# lock file rather than from a fresh resolution. Nothing else needs
# node: build, vet and lint do not depend on this target.
.PHONY: node-deps
node-deps: $(NODE_DEPS)

$(NODE_DEPS): testdata/node/package.json testdata/node/package-lock.json
	cd testdata/node && npm ci
	@touch $@

.PHONY: test
test: node-deps
	go test ./...

.PHONY: build
build:
	CGO_ENABLED=0 go build -o /dev/null ./...

.PHONY: vet
vet:
	go vet ./...

.PHONY: lint
lint:
	golangci-lint run

.PHONY: clean
clean:
	rm -rf rust/target $(NODE_DEPS)
