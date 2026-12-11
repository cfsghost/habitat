VERSION ?= dev
COMMIT  := $(shell git rev-parse --short HEAD 2>/dev/null || echo unknown)
PKG     := github.com/cfsghost/habitat/internal/version
LDFLAGS := -X $(PKG).Version=$(VERSION) -X $(PKG).Commit=$(COMMIT)
IMAGE   ?= habitat:dev

.PHONY: all cli image test vet

all: cli image

# The host CLI, built for this machine.
cli:
	go build -ldflags "$(LDFLAGS)" -o bin/habitat ./cmd/habitat

# The Habitat container image.
image:
	docker build -f images/habitat/Dockerfile --build-arg VERSION=$(VERSION) --build-arg COMMIT=$(COMMIT) -t $(IMAGE) .

test:
	go test ./...

vet:
	go vet ./...
