.PHONY: fmt vet test race build build-product build-lab build-check portability vuln

OUT ?= out

fmt:
	test -z "$$(gofmt -l $$(find . -name '*.go' -not -path './.git/*'))"

vet:
	go vet ./...

test:
	go test ./...

race:
	go test -race -timeout 45m ./...

build: build-product build-lab

build-product:
	mkdir -p "$(OUT)"
	go build -o "$(OUT)/minerva" ./cmd/minerva

build-lab:
	mkdir -p "$(OUT)"
	go build -o "$(OUT)/minerva-lab" ./cmd/minerva-lab

build-check:
	go build ./...

portability:
	CGO_ENABLED=0 go build ./...

vuln:
	go run golang.org/x/vuln/cmd/govulncheck@v1.9.0 ./...
