# make          build for this system into bin/
# make test     run all tests
# make check    what CI checks besides the tests
# make release  build for all systems into dist/

.PHONY: build test check release

build:
	scripts/build.sh "$$(go env GOOS)" "$$(go env GOARCH)" bin

test:
	go test -race ./...

check:
	@test -z "$$(gofmt -l cmd internal test)" || { gofmt -d cmd internal test; exit 1; }
	go mod tidy -diff
	go vet ./...
	GOOS=darwin GOARCH=arm64 go vet ./...
	GOOS=windows go vet ./...
	go run honnef.co/go/tools/cmd/staticcheck@v0.8.2 ./...

release:
	scripts/release.sh
