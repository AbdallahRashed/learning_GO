# One command for every check CI would run. `make` = `make check`.
GO ?= go
STATICCHECK ?= $(shell $(GO) env GOPATH)/bin/staticcheck

.PHONY: check fmt vet lint test race bench cover

check: fmt vet lint race

fmt:   ## fail if any file isn't gofmt-formatted
	@out=$$(gofmt -l .); if [ -n "$$out" ]; then echo "gofmt needed:"; echo "$$out"; exit 1; fi

vet:   ## the compiler's own static checks (printf args, copied locks, ...)
	$(GO) vet ./...

lint:  ## staticcheck: go install honnef.co/go/tools/cmd/staticcheck@latest
	$(STATICCHECK) ./...

test:
	$(GO) test ./...

race:  ## tests under the race detector (ThreadSanitizer)
	$(GO) test -race ./...

bench:
	$(GO) test -run '^$$' -bench . -benchmem ./...

cover:
	$(GO) test -coverprofile=coverage.out ./... && $(GO) tool cover -html=coverage.out -o coverage.html
