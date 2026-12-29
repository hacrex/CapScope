#!/usr/bin/env bash
# Build only committed source. Leave the registry and the local image store alone.
set -euo pipefail
out=$(realpath -m "${1:?supply a new output directory}")
if [[ -e $out ]]; then
    echo "Use a new directory for the bundle" >&2
    exit 1
fi
sha=$(git rev-parse --verify HEAD)
version=$(git show "$sha:VERSION")
[[ $version =~ ^v[0-9]+\.[0-9]+\.[0-9]+$ ]] || { echo "Invalid VERSION" >&2; exit 1; }
case ${2:-} in
    "") suffix="-preview.g${sha:0:12}" ;;
    --release) suffix="" ;;
    *) echo "Expected an optional --release flag" >&2; exit 1 ;;
esac
version="$version$suffix"
image="ghcr.io/hacrex/capscope:$version"
tmp=$(mktemp -d)
trap 'rm -rf -- "$tmp"' EXIT
mkdir "$tmp/src" "$tmp/files"
git archive "$sha" .dockerignore Dockerfile VERSION go.mod go.sum cmd internal deploy/charts/capscope \
    LICENSE docs/RELEASE.md | tar -xf - -C "$tmp/src"
(
    cd "$tmp/src"
    export CGO_ENABLED=0 GOOS=linux GOWORK=off
    for arch in amd64 arm64; do
        GOARCH=$arch go build -mod=readonly -trimpath -buildvcs=false \
            -tags "sqlite_omit_load_extension fts5" -ldflags="-s -w -X main.version=$version" \
            -o "$tmp/files/capscope-linux-$arch" ./cmd/capscope
    done
    chart=deploy/charts/capscope
    chart_version="$(awk '/^version:/ {print $2}' "$chart/Chart.yaml")$suffix"
    helm lint "$chart"
    helm package "$chart" --version "$chart_version" --app-version "$version" --destination "$tmp/files"
    helm template capscope "$tmp/files/capscope-$chart_version.tgz" > "$tmp/rendered.yaml"
    grep -Fq "image: \"$image\"" "$tmp/rendered.yaml"
    # A stock Docker builder cannot export an archive to a file. Give this
    # run a dedicated builder without changing the user's selected builder.
    builder=$(docker buildx create --driver docker-container)
    trap 'docker buildx rm "$builder" >/dev/null || true' EXIT
    docker buildx build --builder "$builder" --platform linux/amd64 --provenance=false \
        --build-arg "VERSION=$version" --tag "$image" --output "type=docker,dest=$tmp/image.tar" .
    gzip -n -1 < "$tmp/image.tar" > "$tmp/files/capscope-linux-amd64.docker.tar.gz"
    cp LICENSE docs/RELEASE.md "$tmp/files/"
    printf '%s\n' "$version" > "$tmp/files/VERSION"
    printf 'commit %s\nimage %s\nchart %s\n' "$sha" "$image" "$chart_version" > "$tmp/files/BUILD-INFO"
    go version >> "$tmp/files/BUILD-INFO"
    helm version --short >> "$tmp/files/BUILD-INFO"
)
(
    cd "$tmp/files"
    sha256sum BUILD-INFO LICENSE RELEASE.md VERSION capscope-* > SHA256SUMS
    sha256sum --check SHA256SUMS
)
mkdir -p "$(dirname "$out")"
mv -T "$tmp/files" "$out"
echo "Built $version in $out"
