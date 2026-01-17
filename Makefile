.PHONY: all build build-scheduler build-controller clean docker-build docker-push deploy undeploy test

# Variables
REGISTRY ?= deviceshare
SCHEDULER_IMAGE ?= $(REGISTRY)/scheduler
CONTROLLER_IMAGE ?= $(REGISTRY)/controller
WEBHOOK_IMAGE ?= $(REGISTRY)/webhook
TAG ?= latest

# Go parameters
GOCMD=go
GOBUILD=$(GOCMD) build
GOCLEAN=$(GOCMD) clean
GOTEST=$(GOCMD) test
GOMOD=$(GOCMD) mod

all: build

# Build binaries
build: build-scheduler build-controller build-webhook

build-scheduler:
	@echo "Building scheduler..."
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 $(GOBUILD) -o bin/scheduler ./cmd/scheduler

build-controller:
	@echo "Building controller..."
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 $(GOBUILD) -o bin/controller ./cmd/controller

build-webhook:
	@echo "Building webhook..."
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 $(GOBUILD) -o bin/webhook ./cmd/webhook

# Clean build artifacts
clean:
	@echo "Cleaning..."
	$(GOCLEAN)
	rm -rf bin/

# Docker build
docker-build: docker-build-scheduler docker-build-controller docker-build-webhook

docker-build-scheduler:
	@echo "Building scheduler Docker image..."
	docker build -t $(SCHEDULER_IMAGE):$(TAG) -f Dockerfile.scheduler .

docker-build-controller:
	@echo "Building controller Docker image..."
	docker build -t $(CONTROLLER_IMAGE):$(TAG) -f Dockerfile.controller .

docker-build-webhook:
	@echo "Building webhook Docker image..."
	docker build -t $(WEBHOOK_IMAGE):$(TAG) -f Dockerfile.webhook .

buildx:
	docker buildx build -t "$(SCHEDULER_IMAGE):$(TAG)" -f Dockerfile.scheduler . --output=type=registry --platform linux/amd64,linux/arm64
	docker buildx build -t "$(CONTROLLER_IMAGE):$(TAG)" -f Dockerfile.controller . --output=type=registry --platform linux/amd64,linux/arm64
	docker buildx build -t "$(WEBHOOK_IMAGE):$(TAG)" -f Dockerfile.webhook . --output=type=registry --platform linux/amd64,linux/arm64

# Docker push
docker-push:
	@echo "Pushing Docker images..."
	docker push $(SCHEDULER_IMAGE):$(TAG)
	docker push $(CONTROLLER_IMAGE):$(TAG)
	docker push $(WEBHOOK_IMAGE):$(TAG)

# Load image to kind
kind-load:
	@echo "Loading images to kind cluster..."
	kind load docker-image docker.io/deviceshare/controller:$(TAG) --name dev-cluster
	kind load docker-image docker.io/deviceshare/scheduler:$(TAG) --name dev-cluster
	kind load docker-image docker.io/deviceshare/webhook:$(TAG) --name dev-cluster

# Deploy to Kubernetes
deploy:
	helm upgrade --install \
	shared-device-group \
	./deploy/helm/shared-device-group \
	--namespace deviceshare-system \
	--create-namespace \
	--set scheduler.image.tag=$(TAG) \
	--set controller.image.tag=$(TAG) \
	--set webhook.image.tag=$(TAG) \
	--set webhook.replicas=1

# Undeploy from Kubernetes
undeploy:
	@echo "Removing deployment from Kubernetes..."
	helm uninstall shared-device-group -n deviceshare-system

# Go mod tidy
tidy:
	@echo "Running go mod tidy..."
	$(GOMOD) tidy

# Code generation
generate:
	@echo "Generating code..."
	go run k8s.io/code-generator/cmd/deepcopy-gen \
		--input-dirs=./pkg/apis/deviceshare/v1alpha1 \
		--output-file-base=zz_generated.deepcopy \
		-O zz_generated.deepcopy \
		--go-header-file=./hack/boilerplate.go.txt

# Label nodes for device sharing (example)
label-node:
	@echo "Labeling node for device sharing..."
	@read -p "Enter node name: " NODE_NAME; \
	kubectl label node $$NODE_NAME deviceshare.io/mode=shared --overwrite

# Help
help:
	@echo "Available targets:"
	@echo "  all                - Build all components (default)"
	@echo "  build              - Build scheduler and controller binaries"
	@echo "  build-scheduler    - Build scheduler binary"
	@echo "  build-controller   - Build controller binary"
	@echo "  build-webhook      - Build webhook binary"
	@echo "  clean              - Clean build artifacts"
	@echo "  docker-build       - Build Docker images"
	@echo "  docker-push        - Push Docker images to registry"
	@echo "  deploy             - Deploy to Kubernetes cluster"
	@echo "  undeploy           - Remove deployment from Kubernetes"
	@echo "  tidy               - Run go mod tidy"
	@echo "  generate           - Generate deepcopy code"
	@echo "  label-node         - Label a node for device sharing"
	@echo "  help               - Show this help message"
