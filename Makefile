.PHONY: build build-noui build-demo test test-demo build-ui dev tidy

build:
	go build ./...

build-noui:
	go build -tags agentkit_noui ./...

build-demo:
	cd examples/demo && go build -o ../../bin/agentkit-demo .

test:
	go test -v -race ./...

test-demo:
	cd examples/demo && go test -v -race ./...

build-ui:
	cd ui && pnpm install && pnpm build

dev:
	cd examples/demo && go run .

tidy:
	go mod tidy
	cd examples/demo && go mod tidy
