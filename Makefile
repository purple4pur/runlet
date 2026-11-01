VERSION ?= $(shell git describe --tags --always --dirty)
# docker image tag: no v prefix (v0.1.0 -> 0.1.0)
IMAGE_TAG ?= $(VERSION:v%=%)
# container engine: override with CONTAINER=podman
CONTAINER ?= docker

.PHONY: build test vet docker

build:
	CGO_ENABLED=0 go build -ldflags "-X main.version=$(VERSION)" -o runlet .

test:
	go test ./...

vet:
	go vet ./...

docker:
	$(CONTAINER) build --build-arg VERSION=$(VERSION) -t runlet:$(IMAGE_TAG) .
	$(CONTAINER) tag runlet:$(IMAGE_TAG) runlet:latest
