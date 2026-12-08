SHELL = bash
DATE = $(shell date "+%Y-%m-%d")
LAST_COMMIT = $(shell git --no-pager log -1 --pretty=%h)
VERSION ?= $(DATE)-$(LAST_COMMIT)
LDFLAGS := -X github.com/navikt/nada-backend/backend/version.Revision=$(shell git rev-parse --short HEAD) -X github.com/navikt/nada-backend/backend/version.Version=$(VERSION)

METABASE_VERSION := $(shell cat .metabase_version)
MOCKS_VERSION := v0.0.5
DVH_VERSION := v0.0.5
TEST_QUOTA_PROJECT ?= nada-metabase-tests

TARGET_ARCH := amd64
TARGET_OS   := linux

IMAGE_URL        := europe-north1-docker.pkg.dev
IMAGE_REPOSITORY := nada-prod-6977/nada-north
NAIS_IMAGE_REPOSITORY := nais-management-233d/nada

COMPOSE_DEPS_FULLY_LOCAL := wonderwall redis texas db adminer gcs metabase smtp4dev bq tk nc sa ws swp crm
COMPOS_DEPS_ONLINE_LOCAL := wonderwall redis texas db adminer gcs metabase smtp4dev dvh

APP = nada-backend

# https://riverqueue.com/docs/pro/getting-started#quick-start
RIVER_PRO_SECRET ?=

ifndef RIVER_PRO_SECRET
RIVER_PRO_SECRET := $(shell nais secret get -t nada -e dev-gcp river -o json --reason "local dev of the app" --with-values | jq -r '.data[] | select(.key == "license") | .value')
endif

GOPROXY   := https://proxy.golang.org,https://river:$(RIVER_PRO_SECRET)@riverqueue.com/goproxy,direct
GONOSUMDB := riverqueue.com/riverpro,$(GONOSUMDB)

# A template function for installing binaries
define install-binary
	 @if ! command -v $(1) &> /dev/null; then \
		  echo "$(1) not found, installing..."; \
		  GOPROXY=$(GOPROXY) GONOSUMDB=$(GONOSUMDB) go install $(2); \
	 fi
endef

# Get the currently used golang install path (in GOPATH/bin, unless GOBIN is set)
ifeq (,$(shell go env GOBIN))
GOBIN=$(shell go env GOPATH)/bin
else
GOBIN=$(shell go env GOBIN)
endif

STATICCHECK          ?= $(shell command -v staticcheck || echo "$(GOBIN)/staticcheck")
STATICCHECK_VERSION  := v0.6.1
SQLC                 ?= $(shell command -v sqlc || echo "$(GOBIN)/sqlc")
SQLC_VERSION         := v1.30.0
GOFUMPT			     ?= $(shell command -v gofumpt || echo "$(GOBIN)/gofumpt")
GOFUMPT_VERSION	     := v0.6.0
GOLANGCILINT         ?= $(shell command -v golangci-lint || echo "$(GOBIN)/golangci-lint")
GOLANGCILINT_VERSION := v2.15.0
GOTEST               ?= $(shell command -v gotest || echo "$(GOBIN)/gotest")
GOTEST_VERSION       := v0.0.6
TYGO                 ?= $(shell command -v tygo || echo "$(GOBIN)/tygo")
TYGO_VERSION         := v0.2.17
HUMANLOG             ?= $(shell command -v humanlog || echo "$(GOBIN)/humanlog")
HUMANLOG_VERSION     := v0.7.8
RIVERPRO			 ?= $(shell command -v riverpro || echo "$(GOBIN)/riverpro")
RIVERPRO_VERSION     := v0.11.0

NAIS_PROXY_PID_FILE  := .nais-proxy.pid

$(SQLC):
	$(call install-binary,sqlc,github.com/sqlc-dev/sqlc/cmd/sqlc@$(SQLC_VERSION))

$(STATICCHECK):
	$(call install-binary,staticcheck,honnef.co/go/tools/cmd/staticcheck@$(STATICCHECK_VERSION))

$(GOFUMPT):
	$(call install-binary,gofumpt,mvdan.cc/gofumpt@$(GOFUMPT_VERSION))

$(GOLANGCILINT):
	$(call install-binary,golangci-lint,github.com/golangci/golangci-lint/v2/cmd/golangci-lint@$(GOLANGCILINT_VERSION))

$(GOTEST):
	$(call install-binary,gotest,github.com/rakyll/gotest@$(GOTEST_VERSION))

$(TYGO):
	$(call install-binary,tygo,github.com/gzuidhof/tygo@$(TYGO_VERSION))

$(HUMANLOG):
	$(call install-binary,humanlog,github.com/humanlogio/humanlog/cmd/humanlog@$(HUMANLOG_VERSION))

$(RIVERPRO):
	$(call install-binary,riverpro,riverqueue.com/riverpro/cmd/riverpro@$(RIVERPRO_VERSION))

# Directories
#
# All of the following directories can be
# overwritten. If this is done, it is
# only recommended to change the BUILD_DIR
# option.
BUILD_DIR     := build-output
RELEASE_DIR   := $(BUILD_DIR)/release

$(BUILD_DIR):
	-mkdir $(BUILD_DIR)

$(RELEASE_DIR): | $(BUILD_DIR)
	-mkdir $(RELEASE_DIR)

GOPATH  := $(shell go env GOPATH)
GOCACHE := $(shell go env GOCACHE)
GOBIN   ?= $(GOPATH)/bin

GO := $(shell command -v go 2> /dev/null)
ifndef GO
$(error go is required, please install)
endif

DOCKER_COMPOSE := $(shell if command -v docker-compose > /dev/null 2>&1; then echo "docker-compose"; elif command -v docker > /dev/null 2>&1 && docker compose version > /dev/null 2>&1; then echo "docker compose"; else echo ""; fi)

ifndef DOCKER_COMPOSE
$(error "Neither docker-compose nor docker compose command is available, please install Docker")
endif

-include .env

upgrade-deps:
	GOPROXY=$(GOPROXY) GONOSUMDB=$(GONOSUMDB) $(GO) get -u ./...
	GOPROXY=$(GOPROXY) GONOSUMDB=$(GONOSUMDB) $(GO) mod tidy
.PHONY: upgrade-deps

tidy:
	@echo "Running go mod tidy..."
	GOPROXY=$(GOPROXY) GONOSUMDB=$(GONOSUMDB) $(GO) mod tidy
.PHONY: tidy

test: | pull-all $(GOTEST)
	METABASE_VERSION=$(METABASE_VERSION) CGO_ENABLED=1 CXX=clang++ CC=clang \
		CGO_CXXFLAGS=-Wno-everything CGO_LDFLAGS=-Wno-everything \
		GOOGLE_CLOUD_QUOTA_PROJECT="$(TEST_QUOTA_PROJECT)" \
			GOPROXY=$(GOPROXY) GONOSUMDB=$(GONOSUMDB) $(GOTEST) -timeout 30m -v ./...
.PHONY: test

cover: | pull-all $(GOTEST)
	METABASE_VERSION=$(METABASE_VERSION) CGO_ENABLED=1 CXX=clang++ CC=clang \
		CGO_CXXFLAGS=-Wno-everything CGO_LDFLAGS=-Wno-everything \
		GOOGLE_CLOUD_QUOTA_PROJECT="$(TEST_QUOTA_PROJECT)" \
			GOPROXY=$(GOPROXY) GONOSUMDB=$(GONOSUMDB) $(GOTEST) -cover -coverprofile=coverage.txt -timeout 30m -v ./...
.PHONY: cover

staticcheck: $(STATICCHECK)
	GOPROXY=$(GOPROXY) GONOSUMDB=$(GONOSUMDB) $(STATICCHECK) ./...

gofumpt: $(GOFUMPT)
	GOPROXY=$(GOPROXY) GONOSUMDB=$(GONOSUMDB) $(GOFUMPT) -w .

lint: $(GOLANGCILINT)
	GOPROXY=$(GOPROXY) GONOSUMDB=$(GONOSUMDB) $(GOLANGCILINT) run
.PHONY: lint

check: | gofumpt lint staticcheck test
.PHONY: check

compile: $(RELEASE_DIR)
	@echo "Compiling cmd applications..."
	@GOPROXY=$(GOPROXY) GONOSUMDB=$(GONOSUMDB) CGO_ENABLED=1 CXX=clang++ CC=clang $(GO) mod tidy
	@for d in cmd/*; do \
		app=$$(basename $$d); \
		echo "Compiling $$app..."; \
		GOPROXY=$(GOPROXY) GONOSUMDB=$(GONOSUMDB) CGO_ENABLED=1 CXX=clang++ CC=clang CGO_CXXFLAGS=-Wno-everything CGO_LDFLAGS=-Wno-everything $(GO) build -o $(RELEASE_DIR)/$$app ./$$d; \
	done
	@echo "Compile complete. Binaries are located in $(RELEASE_DIR)"
.PHONY: compile

generate-ts: | $(TYGO)
	$(TYGO) generate
.PHONY: generate-ts

generate: $(SQLC)
	cd pkg && $(SQLC) generate
.PHONY: generate

release:
	GOPROXY=$(GOPROXY) GONOSUMDB=$(GONOSUMDB) GOOS=linux GOARCH=amd64 CGO_EMABLED=0 $(GO) build -o $(APP) \
		-ldflags '-linkmode "external" -extldflags "-static" -w -s $(LDFLAGS)' ./cmd/nada-backend/main.go
.PHONY: release

SECRET_NAME := nada-backend-secret

env: test-sa metabase-sa
	@echo "Re-creating .env file..."
	@echo "NADA_OAUTH_CLIENT_ID=$(shell nais secret get -t nada -e dev-gcp $(SECRET_NAME) -o json --reason "local dev of the app" --with-values | jq -r '.data[] | select(.key == "NADA_OAUTH_CLIENT_ID") | .value')" > .env
	@echo "NADA_OAUTH_CLIENT_SECRET=$(shell nais secret get -t nada -e dev-gcp $(SECRET_NAME) -o json --reason "local dev of the app" --with-values | jq -r '.data[] | select(.key == "AZURE_APP_CLIENT_SECRET") | .value')" >> .env
	@echo "NADA_OAUTH_TENANT_ID=$(shell nais secret get -t nada -e dev-gcp $(SECRET_NAME) -o json --reason "local dev of the app" --with-values | jq -r '.data[] | select(.key == "NADA_OAUTH_TENANT_ID") | .value')" >> .env
	@echo "AZURE_APP_JWK=$(shell nais secret get -t nada -e dev-gcp $(SECRET_NAME) -o json --reason "local dev of the app" --with-values | jq -r '.data[] | select(.key == "AZURE_APP_JWK") | .value' | sed 's/"/\\"/g')" >> .env
	@echo "AZURE_OPENID_CONFIG_ISSUER=$(shell nais secret get -t nada -e dev-gcp $(SECRET_NAME) -o json --reason "local dev of the app" --with-values | jq -r '.data[] | select(.key == "AZURE_OPENID_CONFIG_ISSUER") | .value')" >> .env
	@echo "AZURE_OPENID_CONFIG_TOKEN_ENDPOINT=$(shell nais secret get -t nada -e dev-gcp $(SECRET_NAME) -o json --reason "local dev of the app" --with-values | jq -r '.data[] | select(.key == "AZURE_OPENID_CONFIG_TOKEN_ENDPOINT") | .value')" >> .env
	@echo "AZURE_OPENID_CONFIG_JWKS_URI=$(shell nais secret get -t nada -e dev-gcp $(SECRET_NAME) -o json --reason "local dev of the app" --with-values | jq -r '.data[] | select(.key == "AZURE_OPENID_CONFIG_JWKS_URI") | .value')" >> .env
	@echo "AZURE_APP_CLIENT_ID=$(shell nais secret get -t nada -e dev-gcp $(SECRET_NAME) -o json --reason "local dev of the app" --with-values | jq -r '.data[] | select(.key == "NADA_OAUTH_CLIENT_ID") | .value')" >> .env
	@echo "NADA_NAIS_CONSOLE_API_KEY=\"$(shell nais secret get -t nada -e dev-gcp $(SECRET_NAME) -o json --reason "local dev of the app" --with-values | jq -r '.data[] | select(.key == "NADA_NAIS_CONSOLE_API_KEY") | .value')\"" >> .env
	@echo "NADA_SLACK_WEBHOOK_URL=$(shell nais secret get -t nada -e dev-gcp $(SECRET_NAME) -o json --reason "local dev of the app" --with-values | jq -r '.data[] | select(.key == "NADA_SLACK_WEBHOOK_URL") | .value')" >> .env
	@echo "NADA_SLACK_TOKEN=$(shell nais secret get -t nada -e dev-gcp $(SECRET_NAME) -o json --reason "local dev of the app" --with-values | jq -r '.data[] | select(.key == "NADA_SLACK_TOKEN") | .value')" >> .env
	@echo "NADA_GOOGLE_CLIENT_ID=$(shell nais secret get -t nada -e dev-gcp $(SECRET_NAME) -o json --reason "local dev of the app" --with-values | jq -r '.data[] | select(.key == "NADA_GOOGLE_CLIENT_ID") | .value')" >> .env
	@echo "NADA_GOOGLE_CLIENT_SECRET=$(shell nais secret get -t nada -e dev-gcp $(SECRET_NAME) -o json --reason "local dev of the app" --with-values | jq -r '.data[] | select(.key == "NADA_GOOGLE_CLIENT_SECRET") | .value')" >> .env
	@echo "NADA_GOOGLE_HMAC_KEY=$(shell nais secret get -t nada -e dev-gcp $(SECRET_NAME) -o json --reason "local dev of the app" --with-values | jq -r '.data[] | select(.key == "NADA_GOOGLE_HMAC_KEY") | .value')" >> .env
	@echo "ARTIFACT_KEEPER_API_TOKEN=$(shell nais secret get -t nada -e dev-gcp artifact-keeper-api-token -o json --reason "local dev of the app" --with-values | jq -r '.data[] | select(.key == "ARTIFACT_KEEPER_API_TOKEN") | .value')" >> .env

    # Fetch metabase enterprise edition embedding token, so we get metabase ee locally
    # - https://www.metabase.com/docs/v0.49/configuring-metabase/environment-variables#mb_premium_embedding_token
	@echo "MB_PREMIUM_EMBEDDING_TOKEN=$(shell nais secret get -t nada -e dev-gcp metabase -o json --reason "local dev of the app" --with-values | jq -r '.data[] | select(.key == "MB_PREMIUM_EMBEDDING_TOKEN") | .value')" >> .env
.PHONY: env

metabase-integration-test-sa:
	@echo "Fetching metabase integration tests all-users service account credentials..."
	$(shell nais secret get -t nada -e dev-gcp nada-metabase-tests -o json --reason "local dev of the app" --with-values | jq -r '.data[] | select(.key == "all-users-sa-creds.json") | .value' > tests-metabase-all-users-sa-creds.json)
.PHONY: metabase-integration-test-sa

test-sa:
	@echo "Fetching service account credentials..."
	$(shell nais secret get -t nada -e dev-gcp $(SECRET_NAME) -o json --reason "local dev of the app" --with-values | jq -r '.data[] | select(.key == "sa.json") | .value' > test-sa.json)
.PHONY: test-sa

metabase-sa:
	@echo "Fetching metabase service account credentials..."
	$(shell nais secret get -t nada -e dev-gcp $(SECRET_NAME) -o json --reason "local dev of the app" --with-values | jq -r '.data[] | select(.key == "meta_creds.json") | .value' > test-metabase-sa.json)
.PHONY: metabase-sa

setup-metabase:
	./resources/scripts/configure_metabase.sh
.PHONY: setup-metabase

run-online: | $(HUMANLOG) onprem-map start-run-online-deps setup-metabase start-nais-proxy
	@echo "Sourcing environment variables..."
	trap '$(MAKE) -s stop-nais-proxy' EXIT; \
		set -a && source ./.env && set +a && \
		GOPROXY=$(GOPROXY) GONOSUMDB=$(GONOSUMDB) $(GO) run ./cmd/nada-backend --config ./config-local-online.yaml | $(HUMANLOG) --truncate=false
.PHONY: run-online

run-online-dbg: | start-run-online-deps setup-metabase start-nais-proxy
	@echo "Sourcing environment variables..."
	GOPROXY=$(GOPROXY) GONOSUMDB=$(GONOSUMDB) $(GO) build -gcflags="all=-N -l" -o $(APP) ./cmd/nada-backend
	trap '$(MAKE) -s stop-nais-proxy' EXIT; \
		set -a && source ./.env && set +a && \
		STORAGE_EMULATOR_HOST=http://localhost:8082/storage/v1/ ./$(APP) --config ./config-local-online.yaml

start-run-online-deps: | docker-login pull-all
	@echo "Starting dependencies with docker compose... (online)"
	@echo "Metabase version: $(METABASE_VERSION)"
	DVH_VERSION=$(DVH_VERSION) MOCKS_VERSION=$(MOCKS_VERSION) METABASE_VERSION=$(METABASE_VERSION) $(DOCKER_COMPOSE) up -d $(COMPOS_DEPS_ONLINE_LOCAL)
.PHONY: start-run-online-deps

start-nais-proxy:
	@echo "Starting nais api proxy on localhost:4242..."
	@echo "dummy-local-token" > /tmp/nais-api-token
	@if [ -f $(NAIS_PROXY_PID_FILE) ] && kill -0 $$(cat $(NAIS_PROXY_PID_FILE)) 2>/dev/null; then \
		echo "nais api proxy already running (PID $$(cat $(NAIS_PROXY_PID_FILE)))"; \
	else \
		nais api proxy > /tmp/nais-proxy.log 2>&1 & echo $$! > $(NAIS_PROXY_PID_FILE); \
		sleep 1; \
		echo "nais api proxy started (PID $$(cat $(NAIS_PROXY_PID_FILE)))"; \
	fi
.PHONY: start-nais-proxy

stop-nais-proxy:
	@if [ -f $(NAIS_PROXY_PID_FILE) ]; then \
		kill $$(cat $(NAIS_PROXY_PID_FILE)) 2>/dev/null || true; \
		rm -f $(NAIS_PROXY_PID_FILE); \
		echo "nais api proxy stopped"; \
	fi
.PHONY: stop-nais-proxy

run: | start-run-deps setup-metabase
	@echo "Sourcing environment variables..."
	set -a && source ./.env && set +a && \
		GOPROXY=$(GOPROXY) GONOSUMDB=$(GONOSUMDB) GOOGLE_CLOUD_PROJECT=test STORAGE_EMULATOR_HOST=http://localhost:8082/storage/v1/ $(GO) run ./cmd/nada-backend --config ./config-local.yaml
.PHONY: run

start-run-deps: | docker-login pull-all
	@echo "Starting dependencies with docker compose... (fully local)"
	@echo "Mocks version: $(MOCKS_VERSION)"
	@echo "Metabase version: $(METABASE_VERSION)"
	@echo "dummy-local-token" > /tmp/nais-api-token
	set -a && source ./.env && set +a 
	MOCKS_VERSION=$(MOCKS_VERSION) METABASE_VERSION=$(METABASE_VERSION) $(DOCKER_COMPOSE) up -d $(COMPOSE_DEPS_FULLY_LOCAL)
.PHONY: start-run-deps

docker-login:
	@echo "Logging in to Google Cloud..."
	gcloud auth configure-docker $(IMAGE_URL)
.PHONY: docker-login

build-push-all: | build-all push-all
.PHONY: build-push-all

pull-all: | pull-metabase pull-dvh-mock pull-deps
.PHONY: pull-all

onprem-map:
	@echo "Fetching onprem firewall map from gcs..."
	gsutil cp gs://onprem-hostmap/onprem-firewall-map.yaml ./resources/gcs/onprem-firewall-map.yaml
.PHONY: onprem-map

pull-metabase:
	@echo "Pulling metabase docker image from registry..."
	docker pull $(IMAGE_URL)/$(IMAGE_REPOSITORY)/metabase:$(METABASE_VERSION)
.PHONY: pull-metabase

pull-dvh-mock:
	@echo "Pulling dvh-mock docker image from registry..."
	docker pull $(IMAGE_URL)/$(IMAGE_REPOSITORY)/dvh-mock:$(DVH_VERSION)
.PHONY: pull-dvh-mock

pull-deps:
	@echo "Pulling nada-backend mocks docker image from registry..."
	docker pull $(IMAGE_URL)/$(IMAGE_REPOSITORY)/nada-backend-mocks:$(MOCKS_VERSION)
.PHONY: pull-deps

build-all: | build-metabase build-dvh-mock build-deps
.PHONY: build-all

build-metabase:
	@echo "Building original metabase docker image, for version: $(METABASE_VERSION)"
	docker image build --platform $(TARGET_OS)/$(TARGET_ARCH) --tag $(IMAGE_URL)/$(IMAGE_REPOSITORY)/metabase:$(METABASE_VERSION) \
		--build-arg METABASE_VERSION=$(METABASE_VERSION) --file resources/images/metabase/Dockerfile-local .
.PHONY: build-metabase

build-dvh-mock:
	@echo "Building dvh mock docker image, for version: $(DVH_VERSION)"
	docker image build --platform $(TARGET_OS)/$(TARGET_ARCH) --tag $(IMAGE_URL)/$(IMAGE_REPOSITORY)/dvh-mock:$(DVH_VERSION) \
		--file resources/images/dvh-mock/Dockerfile .
	docker tag $(IMAGE_URL)/$(IMAGE_REPOSITORY)/dvh-mock:$(DVH_VERSION) $(IMAGE_URL)/$(NAIS_IMAGE_REPOSITORY)/dvh-mock:$(DVH_VERSION)
.PHONY: build-dvh-mock

build-deps:
	@echo "Building nada-backend mocks..."
	docker image build --platform $(TARGET_OS)/$(TARGET_ARCH) --tag $(IMAGE_URL)/$(IMAGE_REPOSITORY)/nada-backend-mocks:$(MOCKS_VERSION) \
		--file resources/images/nada-backend/Dockerfile-mocks .
.PHONY: build-deps

push-all: | push-metabase push-deps push-dvh-mock
.PHONY: push-all

push-metabase:
	@echo "Pushing metabase docker image to registry..."
	docker push $(IMAGE_URL)/$(IMAGE_REPOSITORY)/metabase:$(METABASE_VERSION)
.PHONY: push-metabase

push-dvh-mock:
	@echo "Pushing dvh-mock docker image to registry..."
	docker push $(IMAGE_URL)/$(IMAGE_REPOSITORY)/dvh-mock:$(DVH_VERSION)
	docker push $(IMAGE_URL)/$(NAIS_IMAGE_REPOSITORY)/dvh-mock:$(DVH_VERSION)
.PHONY: push-dvh-mock

push-deps:
	@echo "Pushing nada-backend mocks docker image to registry..."
	docker push $(IMAGE_URL)/$(IMAGE_REPOSITORY)/nada-backend-mocks:$(MOCKS_VERSION)
.PHONY: push-deps

check-images:
	@./resources/scripts/check_images.sh $(IMAGE_URL)/$(IMAGE_REPOSITORY) metabase:$(METABASE_VERSION) dvh-mock:$(DVH_VERSION) nada-backend-mocks:$(MOCKS_VERSION)
.PHONY: check-images
