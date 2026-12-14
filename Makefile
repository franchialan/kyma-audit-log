APP_NAME     := auditlog
VERSION      := $(shell git describe --tags --always --dirty 2>/dev/null || echo "dev")
COMMIT       := $(shell git rev-parse --short HEAD 2>/dev/null || echo "unknown")
BUILD_DATE   := $(shell date -u '+%Y-%m-%dT%H:%M:%SZ')
LDFLAGS      := -s -w -X main.version=$(VERSION) -X main.commit=$(COMMIT) -X main.date=$(BUILD_DATE)

DOCKER_IMAGE := audit-log-viewer
DOCKER_TAG   := $(VERSION)

INSTALL_PATH := /usr/local/bin

.PHONY: help build run serve test lint clean docker-build docker-run docker-get docker-export compose-up compose-down compose-reset compose-logs install uninstall release

## —— Help ——————————————————————————————————————————————————————
help: ## Show this help
	@grep -E '^[a-zA-Z_-]+:.*?## .*$$' $(MAKEFILE_LIST) | awk 'BEGIN {FS = ":.*?## "}; {printf "  \033[36m%-18s\033[0m %s\n", $$1, $$2}'

## —— Development ——————————————————————————————————————————————
build: ## Build the binary
	CGO_ENABLED=0 go build -ldflags="$(LDFLAGS)" -o bin/$(APP_NAME) .
	@echo "✅ Built bin/$(APP_NAME) ($(VERSION))"

run: build ## Build and fetch logs (default time range)
	./bin/$(APP_NAME) get

serve: build ## Build and start the web server
	./bin/$(APP_NAME) serve

test: ## Run all tests
	go test ./... -v -count=1

test-short: ## Run tests (short, no verbose)
	go test ./... -count=1

lint: ## Run go vet
	go vet ./...

clean: ## Remove build artifacts
	rm -rf bin/
	@echo "🧹 Cleaned"

## —— Docker ———————————————————————————————————————————————————
docker-build: ## Build Docker image
	docker build \
		--build-arg VERSION=$(VERSION) --build-arg COMMIT=$(COMMIT) --build-arg BUILD_DATE=$(BUILD_DATE) \
		-t $(DOCKER_IMAGE):$(DOCKER_TAG) -t $(DOCKER_IMAGE):latest .
	@echo "✅ Built $(DOCKER_IMAGE):$(DOCKER_TAG)"

docker-run: docker-build ## Build and run web server in Docker
	docker run --rm -p 8080:8080 \
		-v $$(pwd)/servicebinding.json:/home/appuser/servicebinding.json:ro \
		$(DOCKER_IMAGE):latest

docker-get: docker-build ## Build and fetch logs via Docker (stdout)
	docker run --rm \
		-v $$(pwd)/servicebinding.json:/home/appuser/servicebinding.json:ro \
		$(DOCKER_IMAGE):latest get

docker-export: docker-build ## Build and export logs to local file (json)
	docker run --rm \
		-v $$(pwd)/servicebinding.json:/home/appuser/servicebinding.json:ro \
		-v $$(pwd):/data \
		$(DOCKER_IMAGE):latest get -o /data/audit-logs.json

## —— Docker Compose ———————————————————————————————————————————
compose-up: ## Build and start the web UI with docker compose (http://localhost:8080)
	VERSION=$(VERSION) COMMIT=$(COMMIT) BUILD_DATE=$(BUILD_DATE) docker compose up -d --build
	@echo "✅ Audit Log Viewer at http://localhost:$${AUDITLOG_PORT:-8080}"

compose-down: ## Stop and remove the docker compose services (keeps the database volume)
	docker compose down

compose-reset: ## Stop the services and delete the local audit log database
	docker compose down --volumes

compose-logs: ## Follow the docker compose service logs
	docker compose logs -f

## —— Install / Uninstall ——————————————————————————————————————
install: build ## Install binary to /usr/local/bin
	cp bin/$(APP_NAME) $(INSTALL_PATH)/$(APP_NAME)
	@echo "✅ Installed $(APP_NAME) to $(INSTALL_PATH)"

uninstall: ## Remove binary from /usr/local/bin
	rm -f $(INSTALL_PATH)/$(APP_NAME)
	@echo "🧹 Uninstalled $(APP_NAME)"

## —— Release ——————————————————————————————————————————————————
release: clean ## Build binaries for all platforms
	@mkdir -p bin/release
	GOOS=darwin  GOARCH=amd64 CGO_ENABLED=0 go build -ldflags="$(LDFLAGS)" -o bin/release/$(APP_NAME)-darwin-amd64 .
	GOOS=darwin  GOARCH=arm64 CGO_ENABLED=0 go build -ldflags="$(LDFLAGS)" -o bin/release/$(APP_NAME)-darwin-arm64 .
	GOOS=linux   GOARCH=amd64 CGO_ENABLED=0 go build -ldflags="$(LDFLAGS)" -o bin/release/$(APP_NAME)-linux-amd64 .
	GOOS=linux   GOARCH=arm64 CGO_ENABLED=0 go build -ldflags="$(LDFLAGS)" -o bin/release/$(APP_NAME)-linux-arm64 .
	GOOS=windows GOARCH=amd64 CGO_ENABLED=0 go build -ldflags="$(LDFLAGS)" -o bin/release/$(APP_NAME)-windows-amd64.exe .
	@echo "✅ Release binaries in bin/release/"
	@ls -lh bin/release/
