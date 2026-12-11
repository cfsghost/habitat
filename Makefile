VERSION ?= dev
COMMIT  := $(shell git rev-parse --short HEAD 2>/dev/null || echo unknown)
PKG     := github.com/cfsghost/habitat/internal/version
LDFLAGS := -X $(PKG).Version=$(VERSION) -X $(PKG).Commit=$(COMMIT)
IMAGE   ?= habitat:dev
BASE    ?= habitat-base:dev

.PHONY: all cli image base base-multiarch test integration vet

all: cli image base

# The host CLI, built for this machine.
cli:
	go build -ldflags "$(LDFLAGS)" -o bin/habitat ./cmd/habitat

# The Habitat container image.
image:
	docker build -f images/habitat/Dockerfile --build-arg VERSION=$(VERSION) --build-arg COMMIT=$(COMMIT) -t $(IMAGE) .

# The base image for Environment containers, for this machine's architecture.
base:
	docker build -f images/base/Dockerfile -t $(BASE) images/base

# Checks that the base image builds for both supported architectures and that
# its tools run on each: the build itself runs images/base/smoke-test.sh.
# The result stays in the build cache; nothing is tagged.
base-multiarch:
	docker build --platform linux/amd64,linux/arm64 -f images/base/Dockerfile images/base

test:
	go test ./...

# End-to-end test against the local Docker engine. Each run uses resources with
# a random name of its own and removes only those.
integration: all
	sh test/integration.sh

vet:
	go vet ./...
