.PHONY: fmt vet test race build portability vuln

fmt:
	test -z "$$(gofmt -l $$(find . -name '*.go' -not -path './.git/*'))"

vet:
	go vet ./...

test:
	go test ./...

race:
	go test -race ./...

build:
	go build ./...

portability:
	CGO_ENABLED=0 go build ./...

vuln:
	go run golang.org/x/vuln/cmd/govulncheck@v1.9.0 ./...
