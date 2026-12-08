.PHONY: build test check lab integration demo clean
build:
	CGO_ENABLED=0 go build -trimpath -o bin/agentbox ./cmd/agentbox
test:
	go test -race -count=1 ./...
check:
	go vet ./...
	test -z "$$(gofmt -l cmd internal tests)"
lab:
	bash scripts/prepare-lab.sh
integration: build
	bash scripts/integration.sh
demo: build
	bash scripts/demo.sh
clean:
	rm -rf bin
