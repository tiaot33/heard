BINARY := heard
DIST_DIR := bin
LDFLAGS := -s -w
BUILD_FLAGS := -trimpath -ldflags="$(LDFLAGS)"

.PHONY: build build-linux-amd64 build-linux-arm64 build-darwin-arm64 test vet

build:
	@mkdir -p $(DIST_DIR)
	CGO_ENABLED=0 go build $(BUILD_FLAGS) -o $(DIST_DIR)/$(BINARY) ./cmd/heard

build-linux-amd64:
	@mkdir -p $(DIST_DIR)
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build $(BUILD_FLAGS) -o $(DIST_DIR)/$(BINARY)-linux-amd64 ./cmd/heard

build-linux-arm64:
	@mkdir -p $(DIST_DIR)
	CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build $(BUILD_FLAGS) -o $(DIST_DIR)/$(BINARY)-linux-arm64 ./cmd/heard

build-darwin-arm64:
	@mkdir -p $(DIST_DIR)
	CGO_ENABLED=0 GOOS=darwin GOARCH=arm64 go build $(BUILD_FLAGS) -o $(DIST_DIR)/$(BINARY)-darwin-arm64 ./cmd/heard

test:
	go test -race -count=1 ./...

vet:
	go vet ./...
