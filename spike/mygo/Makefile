# The repository's go.work lists only the root module; this module is
# independent, so every target runs with GOWORK=off unless given.
GOWORK ?= off
export GOWORK

.PHONY: run test vet fmt build cross clean

run:
	go run .

test:
	go test ./...

vet:
	go vet ./...

fmt:
	gofmt -l .

build:
	go build .

cross:
	GOOS=windows GOARCH=amd64 go build -o /tmp/spike-windows-amd64.exe .
	GOOS=darwin GOARCH=arm64 go build -o /tmp/spike-darwin-arm64 .
	GOOS=darwin GOARCH=amd64 go build -o /tmp/spike-darwin-amd64 .
	GOOS=linux GOARCH=arm64 go build -o /tmp/spike-linux-arm64 .

clean:
	rm -f mygo
	rm -rf build
