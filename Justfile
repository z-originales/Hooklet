# Version format validation regex
VERSION_REGEX := '^v[0-9]+\.[0-9]+\.[0-9]+(-rc[0-9]+)?$'

# Default shell: powershell on Windows, sh on others
# Powershell must support simple commands
# Note: Windows shell should be an array with explicit args
set windows-shell := ["powershell.exe", "-NoLogo", "-Command"]
set shell := ["sh", "-c"]

# ========================
# Release / Version Tasks
# ========================

# Validate version format
[windows]
[doc("Validate version format")]
validate VERSION:
    if (! ("{{VERSION}}" -match "{{VERSION_REGEX}}")) { exit 1 }
    Write-Host "OK: Version format {{VERSION}}"

[unix]
[doc("Validate version format")]
validate VERSION:
    echo "{{VERSION}}" | grep -Eq '{{VERSION_REGEX}}'

# Create & push a tag
# Example: just release v1.0.0-rc1
[doc("Tag a release")]
release VERSION:
    just validate {{VERSION}}
    git tag {{VERSION}}
    git push origin {{VERSION}}

# ========================
# Build Tasks (CI + Local)
# ========================

[windows]
[group("build")]
[doc("Compile both binaries")]
build:
    $VERSION = (git describe --tags --always --dirty).Trim(); go build -ldflags "-X main.Version=$VERSION" -o bin/service.exe ./cmd/service; go build -ldflags "-X main.Version=$VERSION" -o bin/cli.exe ./cmd/cli

[unix]
[group("build")]
[doc("Compile both binaries")]
build:
    VERSION=$(git describe --tags --always --dirty) && go build -ldflags "-X main.Version=$VERSION" -o bin/service ./cmd/service && go build -ldflags "-X main.Version=$VERSION" -o bin/cli ./cmd/cli

[windows]
[group("build")]
[doc("Build Docker image for service")]
docker:
    $VERSION = git describe --tags --always --dirty; docker build --build-arg VERSION=$VERSION -t hooklet:$VERSION .

[unix]
[group("build")]
[doc("Build Docker image for service")]
docker:
    VERSION=$(git describe --tags --always --dirty); docker build --build-arg VERSION=$VERSION -t hooklet:$VERSION .

# Used by the release workflow
[unix]
[group("build")]
[doc("Cross-compile release binaries and checksums into dist/")]
dist VERSION:
    #!/usr/bin/env sh
    set -eu
    rm -rf dist && mkdir dist
    export CGO_ENABLED=0
    for target in linux/amd64 linux/arm64 darwin/amd64 darwin/arm64 windows/amd64; do
        export GOOS=${target%/*} GOARCH=${target#*/}
        ext=""; if [ "$GOOS" = windows ]; then ext=.exe; fi
        for bin in service cli; do
            go build -ldflags "-X main.Version={{VERSION}}" -o "dist/$bin-$GOOS-$GOARCH$ext" "./cmd/$bin"
        done
    done
    cd dist && sha256sum * > checksums.txt

# ========================
# Code Quality (Dev)
# ========================

[group("dev")]
[doc("Format code")]
fmt:
    go fmt ./...

[group("dev")]
[doc("Vet code")]
vet:
    go vet ./...

[unix]
[group("dev")]
[doc("Run unit tests (no Docker required)")]
test:
    go test -cover $(go list ./... | grep -v 'hooklet/test/')

[windows]
[group("dev")]
[doc("Run unit tests (no Docker required)")]
test:
    go test -cover (go list ./... | Where-Object { $_ -notmatch 'hooklet/test/' })

[group("dev")]
[doc("Run integration tests (RabbitMQ client, requires Docker)")]
test-integration:
    go test -v -count=1 -timeout 3m ./test/integration/...

[group("dev")]
[doc("Run smoke e2e suite (fast, ~seconds, requires Docker)")]
test-smoke:
    go test -v -count=1 -timeout 3m ./test/e2e/smoke/...

[group("dev")]
[doc("Run heavy e2e suite (slow, requires Docker)")]
test-heavy:
    go test -v -count=1 -timeout 15m ./test/e2e/heavy/...

[group("dev")]
[doc("Run all quality checks (unit tests only)")]
check:
    just fmt
    just vet
    just test

[group("dev")]
[doc("Perform all the test")]
test-all:
    just check
    just test-integration
    just test-smoke
    just test-heavy
