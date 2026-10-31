# Moustique Makefile
# Build server and CLI for multiple platforms

# Version info
VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo "dev")
BUILD_TIME := $(shell date -u '+%Y-%m-%d_%H:%M:%S')
LDFLAGS := -ldflags "-X main.Version=$(VERSION) -X main.BuildTime=$(BUILD_TIME)"

# Directories
BUILD_DIR := build
DIST_DIR := dist

# Targets
.PHONY: all clean server cli install help \
	server-linux server-darwin server-windows \
	cli-linux cli-darwin cli-windows cli-arm \
	dist-all test deploy-rostock deploy-bmon02 deploy-bp01

# Default target
all: server cli

help:
	@echo "Moustique Build System"
	@echo ""
	@echo "Targets:"
	@echo "  make all           - Build server and CLI for current platform"
	@echo "  make server        - Build server for current platform"
	@echo "  make cli           - Build CLI for current platform"
	@echo "  make install       - Install server and CLI to /usr/local/bin"
	@echo "  make dist-all      - Build all binaries for all platforms"
	@echo "  make clean         - Remove build artifacts"
	@echo "  make test          - Run Go unit tests"
	@echo "  make test-clients  - Run client integration tests (requires running server)"
	@echo ""
	@echo "Platform-specific builds:"
	@echo "  make server-linux  - Build server for Linux (amd64, arm64)"
	@echo "  make server-darwin - Build server for macOS (amd64, arm64)"
	@echo "  make cli-linux     - Build CLI for Linux (amd64, arm64, arm)"
	@echo "  make cli-darwin    - Build CLI for macOS (amd64, arm64)"
	@echo "  make cli-windows   - Build CLI for Windows (amd64)"
	@echo ""
	@echo "Remote deploy (systemd service 'moustique', /usr/local/Applications/moustique):"
	@echo "  make deploy-rostock - Korskompilerar för ARM64 och driftsätter på rostock"
	@echo "  make deploy-bmon02  - Korskompilerar för AMD64 och driftsätter på bmon02"
	@echo "  make deploy-bp01  - Korskompilerar för AMD64 och driftsätter på bokpiwik01"

# Build server for current platform
server:
	@echo "Building Moustique server..."
	go build $(LDFLAGS) -o moustique .

# Build CLI for current platform
cli:
	@echo "Building Moustique CLI..."
	go build $(LDFLAGS) -o moustique-cli ./cmd/moustique-cli

# Install to /usr/local/bin
install: server cli
	@echo "Installing to /usr/local/bin..."
	sudo cp moustique /usr/local/bin/
	sudo cp moustique-cli /usr/local/bin/
	@echo "Installed successfully!"

# Clean build artifacts
clean:
	@echo "Cleaning build artifacts..."
	rm -f moustique moustique-cli
	rm -rf $(BUILD_DIR) $(DIST_DIR)
	@echo "Clean complete!"

# Run Go unit tests
test:
	@echo "Running Go unit tests..."
	go test -v ./...

# Run client integration tests
test-clients:
	@echo "Running client integration tests..."
	@./tests/test_all_clients.sh

# ============================================================================
# Remote deploy targets
#
# Both hosts run the server as systemd service "moustique", working directory
# /usr/local/Applications/moustique, config at /etc/moustique/config.yaml.
# ============================================================================

## deploy-rostock: Korskompilerar för ARM64 och driftsätter på rostock via SSH
deploy-rostock:
	@echo "Building for rostock (linux/arm64)..."
	CGO_ENABLED=1 CC=aarch64-linux-gnu-gcc GOOS=linux GOARCH=arm64 go build -ldflags '-X main.Version=$(VERSION) -X main.BuildTime=$(BUILD_TIME) -linkmode external -extldflags "-static"' -o moustique-arm64 .
	scp moustique-arm64 mikael@rostock:/tmp/moustique
	ssh mikael@rostock "sudo systemctl stop moustique && mv /tmp/moustique /usr/local/Applications/moustique/moustique && chmod +x /usr/local/Applications/moustique/moustique && sudo systemctl start moustique"
	rm -f moustique-arm64
	@echo "✓ Driftsatt på rostock"

## deploy-bmon02: Bygger för AMD64 och driftsätter på bmon02 via SSH
deploy-bmon02:
	@echo "Building for bmon02 (linux/amd64)..."
	CGO_ENABLED=1 GOOS=linux GOARCH=amd64 go build $(LDFLAGS) -o moustique-amd64 .
	scp moustique-amd64 mikbre@bmon02:/tmp/moustique
	ssh mikbre@bmon02 "sudo systemctl stop moustique && sudo cp /tmp/moustique /usr/local/Applications/moustique/moustique && sudo chown mikbre:mikbre /usr/local/Applications/moustique/moustique && sudo chmod +x /usr/local/Applications/moustique/moustique && rm -f /tmp/moustique && sudo systemctl start moustique"
	rm -f moustique-amd64
	@echo "✓ Driftsatt på bmon02"

## deploy-bp01: Bygger för AMD64 och driftsätter på bp01 via SSH
deploy-bp01:
	@echo "Building for bp01 (linux/amd64)..."
	CGO_ENABLED=1 GOOS=linux GOARCH=amd64 go build $(LDFLAGS) -o moustique-amd64 .
	scp moustique-amd64 mikbre@bp01:/tmp/moustique
	ssh mikbre@bp01 "sudo systemctl stop moustique && sudo cp /tmp/moustique /usr/local/Applications/moustique/moustique && sudo chown mikbre:mikbre /usr/local/Applications/moustique/moustique && sudo chmod +x /usr/local/Applications/moustique/moustique && rm -f /tmp/moustique && sudo systemctl start moustique"
	rm -f moustique-amd64
	@echo "✓ Driftsatt på bp01"


# ============================================================================
# Cross-compilation targets
# ============================================================================

# Create build directories
$(BUILD_DIR):
	mkdir -p $(BUILD_DIR)

$(DIST_DIR):
	mkdir -p $(DIST_DIR)

# Server builds
server-linux: $(BUILD_DIR)
	@echo "Building server for Linux AMD64..."
	GOOS=linux GOARCH=amd64 go build $(LDFLAGS) -o $(BUILD_DIR)/moustique-linux-amd64 .
	@echo "Building server for Linux ARM64..."
	GOOS=linux GOARCH=arm64 go build $(LDFLAGS) -o $(BUILD_DIR)/moustique-linux-arm64 .

server-darwin: $(BUILD_DIR)
	@echo "Building server for macOS AMD64..."
	GOOS=darwin GOARCH=amd64 go build $(LDFLAGS) -o $(BUILD_DIR)/moustique-darwin-amd64 .
	@echo "Building server for macOS ARM64 (M1/M2)..."
	GOOS=darwin GOARCH=arm64 go build $(LDFLAGS) -o $(BUILD_DIR)/moustique-darwin-arm64 .

server-windows: $(BUILD_DIR)
	@echo "Building server for Windows AMD64..."
	GOOS=windows GOARCH=amd64 go build $(LDFLAGS) -o $(BUILD_DIR)/moustique-windows-amd64.exe .

# CLI builds
cli-linux: $(BUILD_DIR)
	@echo "Building CLI for Linux AMD64..."
	GOOS=linux GOARCH=amd64 go build $(LDFLAGS) -o $(BUILD_DIR)/moustique-cli-linux-amd64 ./cmd/moustique-cli
	@echo "Building CLI for Linux ARM64..."
	GOOS=linux GOARCH=arm64 go build $(LDFLAGS) -o $(BUILD_DIR)/moustique-cli-linux-arm64 ./cmd/moustique-cli
	@echo "Building CLI for Linux ARM (32-bit)..."
	GOOS=linux GOARCH=arm GOARM=7 go build $(LDFLAGS) -o $(BUILD_DIR)/moustique-cli-linux-arm ./cmd/moustique-cli

cli-darwin: $(BUILD_DIR)
	@echo "Building CLI for macOS AMD64..."
	GOOS=darwin GOARCH=amd64 go build $(LDFLAGS) -o $(BUILD_DIR)/moustique-cli-darwin-amd64 ./cmd/moustique-cli
	@echo "Building CLI for macOS ARM64 (M1/M2)..."
	GOOS=darwin GOARCH=arm64 go build $(LDFLAGS) -o $(BUILD_DIR)/moustique-cli-darwin-arm64 ./cmd/moustique-cli

cli-windows: $(BUILD_DIR)
	@echo "Building CLI for Windows AMD64..."
	GOOS=windows GOARCH=amd64 go build $(LDFLAGS) -o $(BUILD_DIR)/moustique-cli-windows-amd64.exe ./cmd/moustique-cli

cli-arm: $(BUILD_DIR)
	@echo "Building CLI for Raspberry Pi (ARM)..."
	GOOS=linux GOARCH=arm GOARM=7 go build $(LDFLAGS) -o $(BUILD_DIR)/moustique-cli-rpi ./cmd/moustique-cli

# Build everything and create distribution archives
dist-all: $(DIST_DIR) server-linux server-darwin server-windows cli-linux cli-darwin cli-windows
	@echo "Creating distribution archives..."
	cd $(BUILD_DIR) && tar -czf ../$(DIST_DIR)/moustique-server-linux-amd64.tar.gz moustique-linux-amd64
	cd $(BUILD_DIR) && tar -czf ../$(DIST_DIR)/moustique-server-linux-arm64.tar.gz moustique-linux-arm64
	cd $(BUILD_DIR) && tar -czf ../$(DIST_DIR)/moustique-server-darwin-amd64.tar.gz moustique-darwin-amd64
	cd $(BUILD_DIR) && tar -czf ../$(DIST_DIR)/moustique-server-darwin-arm64.tar.gz moustique-darwin-arm64
	cd $(BUILD_DIR) && zip ../$(DIST_DIR)/moustique-server-windows-amd64.zip moustique-windows-amd64.exe
	cd $(BUILD_DIR) && tar -czf ../$(DIST_DIR)/moustique-cli-linux-amd64.tar.gz moustique-cli-linux-amd64
	cd $(BUILD_DIR) && tar -czf ../$(DIST_DIR)/moustique-cli-linux-arm64.tar.gz moustique-cli-linux-arm64
	cd $(BUILD_DIR) && tar -czf ../$(DIST_DIR)/moustique-cli-linux-arm.tar.gz moustique-cli-linux-arm
	cd $(BUILD_DIR) && tar -czf ../$(DIST_DIR)/moustique-cli-darwin-amd64.tar.gz moustique-cli-darwin-amd64
	cd $(BUILD_DIR) && tar -czf ../$(DIST_DIR)/moustique-cli-darwin-arm64.tar.gz moustique-cli-darwin-arm64
	cd $(BUILD_DIR) && zip ../$(DIST_DIR)/moustique-cli-windows-amd64.zip moustique-cli-windows-amd64.exe
	@echo "Distribution archives created in $(DIST_DIR)/"
	@echo ""
	@echo "Built binaries:"
	@ls -lh $(BUILD_DIR)/
	@echo ""
	@echo "Distribution archives:"
	@ls -lh $(DIST_DIR)/
