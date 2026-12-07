.PHONY: build test build-ui dev tidy

build:
	go build ./...

test:
	go test -v -race ./...

build-ui:
	cd ui && pnpm install && pnpm build

dev:
	go run ./examples/demo

tidy:
	go mod tidy
