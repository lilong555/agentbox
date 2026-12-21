.PHONY: build test check lab integration tasks demo clean
build:
	CGO_ENABLED=0 go build -trimpath -o bin/agentbox ./cmd/agentbox
	CGO_ENABLED=0 go build -trimpath -o bin/task-runner ./cmd/task-runner
test:
	go test -race -count=1 ./...
check:
	go vet ./...
	test -z "$$(gofmt -l cmd internal tests)"
lab:
	bash scripts/prepare-lab.sh
integration: build
	bash scripts/integration.sh
tasks:
	bash scripts/task-lab.sh
demo: build
	bash scripts/demo.sh
clean:
	rm -rf bin
