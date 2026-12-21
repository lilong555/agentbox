.PHONY: build test check evidence report lab integration tasks coding flask replay demo clean
build:
	CGO_ENABLED=0 go build -trimpath -o bin/agentbox ./cmd/agentbox
	CGO_ENABLED=0 go build -trimpath -o bin/task-runner ./cmd/task-runner
	CGO_ENABLED=0 go build -trimpath -o bin/agentbox-mcp ./cmd/agentbox-mcp
test:
	go test -race -count=1 ./...
check:
	go vet ./...
	test -z "$$(gofmt -l cmd internal tests)"
	python3 -m unittest discover -s tests -p 'test_*.py'
evidence:
	python3 tests/check_evidence.py
report: evidence
	python3 scripts/report.py
lab:
	bash scripts/prepare-lab.sh
integration: build
	bash scripts/integration.sh
tasks:
	bash scripts/task-lab.sh
coding:
	bash scripts/coding-lab.sh
flask:
	bash scripts/coding-lab.sh --flask
replay:
	bash scripts/coding-lab.sh --flask --attempts 3 --replay docs/evidence/coding/issue
	bash scripts/coding-lab.sh --flask --attempts 3 --replay docs/evidence/coding/regression --with-regressions
demo: build
	bash scripts/demo.sh
clean:
	rm -rf bin
