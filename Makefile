BIN=gcrab
LDFLAGS=-s -w

.PHONY: build test vet release clean

build:
	CGO_ENABLED=0 go build -ldflags="$(LDFLAGS)" -o $(BIN) ./cmd/gcrab

test:
	go vet ./... && go test ./...

release:
	mkdir -p dist
	CGO_ENABLED=0 GOOS=linux  GOARCH=amd64 go build -ldflags="$(LDFLAGS)" -o dist/gcrab-linux-amd64 ./cmd/gcrab
	CGO_ENABLED=0 GOOS=linux  GOARCH=arm64 go build -ldflags="$(LDFLAGS)" -o dist/gcrab-linux-arm64 ./cmd/gcrab
	CGO_ENABLED=0 GOOS=darwin GOARCH=arm64 go build -ldflags="$(LDFLAGS)" -o dist/gcrab-darwin-arm64 ./cmd/gcrab
	CGO_ENABLED=0 GOOS=windows GOARCH=amd64 go build -ldflags="$(LDFLAGS)" -o dist/gcrab-windows-amd64.exe ./cmd/gcrab

clean:
	rm -rf $(BIN) dist
