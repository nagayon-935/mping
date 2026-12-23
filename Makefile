BINARY := mping
BUILD_CMD := go build -o $(BINARY) ./cmd/main/

# Analyzer settings for `make lint`. golangci-lint is taken from PATH (CI pins
# v2.15.0); govulncheck tracks latest like the CI action. Override to reproduce
# a specific run, e.g. make lint GOVULNCHECK_VERSION=v1.1.4
GOLANGCI_LINT ?= golangci-lint
GOVULNCHECK_VERSION ?= latest

.PHONY: build install clean test integration coverage lint

build:
	$(BUILD_CMD)

# The binary is installed as root, but completion is set up in the invoking
# user's shell startup file, so that step runs without sudo (and the root step
# is told not to print its manual instructions).
install: build
	sudo env MPING_NO_COMPLETION=1 ./install.sh
	./install.sh --enable-completion

test:
	go test ./...

# integration sends real ICMP echo requests to the loopback addresses, so the
# test binary runs as root; it is built as the invoking user first.
integration:
	go test -c -tags integration -o pinger-integration.test ./internal/pinger
	sudo ./pinger-integration.test -test.run Integration -test.v

coverage:
	go test -coverprofile=coverage.out ./...
	go tool cover -html=coverage.out

# lint mirrors the CI lint job: golangci-lint (config in .golangci.yml, which
# also checks gofmt), then govulncheck.
# Needs golangci-lint v2 on PATH (the version CI pins is in ci.yml), e.g.
#   go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.15.0
#
# CI selects its Go toolchain from go.mod. Match that version locally when
# reproducing govulncheck results; standard-library advisories depend on the
# toolchain used to build the code.
lint:
	$(GOLANGCI_LINT) run ./...
	go run golang.org/x/vuln/cmd/govulncheck@$(GOVULNCHECK_VERSION) ./...

clean:
	rm -f $(BINARY) coverage.out *.test cmd/*/*.test internal/*/*.test
