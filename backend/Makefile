.PHONY: build run test clean

# Build the binary
build:
	go build -o symlinks.exe ./cmd/symlinks

# Run directly
run:
	go run ./cmd/symlinks

# Run tests
test:
	go test ./... -v -race

# Clean build artifacts
clean:
	del /Q symlinks.exe 2>nul
