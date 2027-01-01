BINARY := heard
DIST_DIR := bin
WEB_DIR := web
LDFLAGS := -s -w
BUILD_FLAGS := -trimpath -ldflags="$(LDFLAGS)"

.PHONY: web-install web-build web-test build build-linux-amd64 build-linux-arm64 build-darwin-arm64 test vet

web-install:
	cd $(WEB_DIR) && npm ci

web-build:
	cd $(WEB_DIR) && ([ -d node_modules ] || npm ci) && npm run build

web-test:
	cd $(WEB_DIR) && ([ -d node_modules ] || npm ci) && npm run typecheck && npm run test

build: web-build
	@mkdir -p $(DIST_DIR)
	CGO_ENABLED=0 go build $(BUILD_FLAGS) -o $(DIST_DIR)/$(BINARY) ./cmd/heard

build-linux-amd64: web-build
	@mkdir -p $(DIST_DIR)
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build $(BUILD_FLAGS) -o $(DIST_DIR)/$(BINARY)-linux-amd64 ./cmd/heard

build-linux-arm64: web-build
	@mkdir -p $(DIST_DIR)
	CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build $(BUILD_FLAGS) -o $(DIST_DIR)/$(BINARY)-linux-arm64 ./cmd/heard

build-darwin-arm64: web-build
	@mkdir -p $(DIST_DIR)
	CGO_ENABLED=0 GOOS=darwin GOARCH=arm64 go build $(BUILD_FLAGS) -o $(DIST_DIR)/$(BINARY)-darwin-arm64 ./cmd/heard

test: web-build
	go test -race -count=1 ./...

vet: web-build
	go vet ./...
