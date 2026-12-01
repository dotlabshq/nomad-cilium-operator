# nomad-cilium-operator tasks. Run `just` for the list.

repo   := "dotlabshq/nomad-cilium-operator"
name   := "nomad-cilium-operator"
pkg    := "./cmd/nomad-cilium-operator"
arches := "amd64 arm64"

# Version stamped into local builds: the nearest tag plus the commit.
version := `git describe --tags --always --dirty 2>/dev/null || echo dev`

[private]
default:
    @just --list

# Build for this machine into ./bin.
build:
    CGO_ENABLED=0 go build -trimpath -ldflags '-s -w -X main.version={{version}}' -o bin/{{name}} {{pkg}}

# Build Linux binaries for every release architecture into ./dist.
build-linux:
    #!/usr/bin/env bash
    set -euo pipefail
    mkdir -p dist
    for arch in {{arches}}; do
      CGO_ENABLED=0 GOOS=linux GOARCH="$arch" go build -trimpath \
        -ldflags '-s -w -X main.version={{version}}' -o "dist/{{name}}-linux-$arch" {{pkg}}
    done
    (cd dist && shasum -a 256 {{name}}-linux-* > SHA256SUMS && cat SHA256SUMS)

# Unit tests with the race detector.
test:
    go test -race -count=1 ./...

# go vet, and fail if any file is not gofmt-formatted.
check:
    go vet ./...
    @test -z "$(gofmt -l .)" || { gofmt -l .; echo "run: just fmt"; exit 1; }

# Format the code.
fmt:
    gofmt -l -w .

# Conformance test in a throwaway OrbStack VM (macOS). See docs/testing.md.
conformance *args:
    ./test/conformance/run-orbstack.sh {{args}}

# Remove build output.
clean:
    rm -rf bin dist

# Without the tag, it tags HEAD (which must be main, clean and pushed) and
# pushes the tag. With an existing tag, it releases that tag. The binaries are
# always built from a clean checkout of the tag, never from the working tree.
#
# Publish a GitHub release with Linux amd64/arm64 binaries: just release v0.2.0
release tag:
    #!/usr/bin/env bash
    set -euo pipefail
    tag="{{tag}}"
    [[ "$tag" =~ ^v[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.]+)?$ ]] || { echo "the tag must look like v1.2.3"; exit 1; }
    if gh release view "$tag" -R {{repo}} >/dev/null 2>&1; then echo "release $tag already exists"; exit 1; fi

    git fetch -q --tags origin
    if ! git rev-parse -q --verify "refs/tags/$tag" >/dev/null; then
      [ "$(git rev-parse --abbrev-ref HEAD)" = main ] || { echo "tag from main only"; exit 1; }
      [ -z "$(git status --porcelain)" ] || { echo "the working tree is not clean"; exit 1; }
      git fetch -q origin main
      [ "$(git rev-parse HEAD)" = "$(git rev-parse origin/main)" ] || { echo "HEAD is not origin/main; push or pull first"; exit 1; }
      just check test
      git tag -a "$tag" -m "$tag"
      git push origin "$tag"
    fi
    git ls-remote --exit-code --tags origin "refs/tags/$tag" >/dev/null || { echo "the tag $tag is not on origin; push it first"; exit 1; }

    work=$(mktemp -d)
    trap 'git worktree remove --force "$work/src" >/dev/null 2>&1 || true; rm -rf "$work"' EXIT
    git worktree add -q --detach "$work/src" "$tag"
    mkdir "$work/out"
    (
      cd "$work/src"
      go test -count=1 ./...
      for arch in {{arches}}; do
        CGO_ENABLED=0 GOOS=linux GOARCH="$arch" go build -trimpath -buildvcs=false \
          -ldflags "-s -w -X main.version=$tag" -o "$work/out/{{name}}-linux-$arch" {{pkg}}
      done
    )
    (cd "$work/out" && shasum -a 256 {{name}}-linux-* > SHA256SUMS && cat SHA256SUMS)

    notes="$work/notes.md"
    {
      echo "Linux binaries for amd64 and arm64. Static, no dependencies."
      echo
      echo '```sh'
      echo "arch=\$(dpkg --print-architecture 2>/dev/null || uname -m | sed 's/x86_64/amd64/;s/aarch64/arm64/')"
      echo "base=https://github.com/{{repo}}/releases/download/$tag"
      echo "curl -fsSLO \"\$base/{{name}}-linux-\$arch\" -fsSLO \"\$base/SHA256SUMS\""
      echo "sha256sum --check --ignore-missing SHA256SUMS"
      echo "install -m 0755 {{name}}-linux-\$arch /usr/local/bin/{{name}}"
      echo '```'
      echo
      echo "Then follow [deploy/README.md](https://github.com/{{repo}}/blob/$tag/deploy/README.md)."
      echo
      prev=$(git describe --tags --abbrev=0 "$tag^" 2>/dev/null || true)
      if [ -n "$prev" ]; then
        echo "## Changes since $prev"
        echo
        git log --no-merges --format='- %s' "$prev..$tag"
      else
        echo "## Changes"
        echo
        git log --no-merges --format='- %s' "$tag"
      fi
    } > "$notes"

    gh release create "$tag" -R {{repo}} --verify-tag --title "$tag" --notes-file "$notes" \
      "$work/out/{{name}}-linux-amd64" "$work/out/{{name}}-linux-arm64" "$work/out/SHA256SUMS"
    echo "published: https://github.com/{{repo}}/releases/tag/$tag"
