BINARY := sandbox-mcp
BUILD_DIR := bin

.PHONY: build test vet fmt clean

build:
	@mkdir -p $(BUILD_DIR)
	CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o $(BUILD_DIR)/$(BINARY) ./cmd/sandbox-mcp

test:
	go test -v -race ./...

vet:
	go vet ./...

fmt:
	gofmt -s -w .

clean:
	rm -rf $(BUILD_DIR)
