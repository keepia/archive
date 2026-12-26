# syntax=docker/dockerfile:1

# Build stages run on the native build platform; the Go stage cross-compiles,
# so arm64 images (Apple Silicon) build quickly without emulation.
#
# The base images are pinned by the digest of their multi-platform index, so
# a build does not change with a moved tag. Dependabot raises tag and digest
# together.

# Web UI (React). Its output is embedded into the Go binary.
FROM --platform=$BUILDPLATFORM node:26-alpine@sha256:5f34ae846dc28d3666d2929d94301a3cf79ca946c36f467525ee869dfb171e33 AS web
WORKDIR /src/web
# Node 25+ no longer bundles corepack. It installs pnpm in the exact version
# and hash from package.json ("packageManager").
RUN npm install -g corepack@0.36.0 && corepack enable
# The Carbon and IBM Plex packages report usage to IBM after install.
# pnpm-workspace.yaml blocks their install scripts (without it, the install
# would ignore that list); the variable is a second guard.
ENV IBM_TELEMETRY_DISABLED=true
COPY web/package.json web/pnpm-lock.yaml web/pnpm-workspace.yaml web/.npmrc ./
# @pklnx/design-system comes from GitHub Packages and needs a token with
# read:packages. It arrives as the build secret node_auth_token (docker build
# --secret id=node_auth_token,env=NODE_AUTH_TOKEN; CI passes the job's
# GITHUB_TOKEN) and exists only while this RUN runs: no ARG or ENV, so it is in
# no layer and no image history. pnpm reads no credentials from the project
# .npmrc, so pnpm_config__auth hands it the token, scoped to @pklnx on
# npm.pkg.github.com; pnpm expands the placeholder, the shell does not.
RUN --mount=type=secret,id=node_auth_token,env=NODE_AUTH_TOKEN,required=true \
    pnpm_config__auth='{"https://npm.pkg.github.com":{"@pklnx":{"authToken":"${NODE_AUTH_TOKEN}"}}}' \
    pnpm install --frozen-lockfile
# The licence and NOTICE files of the production packages (those in the built
# UI) for /usr/share/doc/archivum/licenses/npm/; it fails on a licence
# outside the allow list (scripts/licenses.sh, THIRD_PARTY_NOTICES.md).
COPY scripts/licenses.sh /src/scripts/
RUN pnpm licenses list --prod --json > /tmp/npm-licenses.json \
 && sh /src/scripts/licenses.sh npm /tmp/npm-licenses.json /out/licenses
COPY web/ ./
RUN pnpm build

# Keep the golang tag equal to the `toolchain` line in go.mod (a toolchain bump
# changes both together): the image sets GOTOOLCHAIN=local, so a floating tag
# could silently build with an older patch release. The check below fails the
# image build on a mismatch. It covers image builds only, not host builds
# (`make build`, scripts that run `go build` on the host).
FROM --platform=$BUILDPLATFORM golang:1.27.5-alpine@sha256:8a75a689dd0c842764e6df05ff6d8a06fd2c2824f3668352f747bef28e6b39fa AS build
ARG TARGETOS
ARG TARGETARCH
ARG VERSION=dev
WORKDIR /src
COPY go.mod go.sum ./
COPY scripts/check-go-toolchain.sh ./scripts/
RUN sh scripts/check-go-toolchain.sh go.mod \
 && go mod download && go mod verify
COPY . .
COPY --from=web /src/internal/web/ui/dist ./internal/web/ui/dist
# main.defaultDataDir makes /data (the volume below) the data directory
# when no variable sets one; an ENV with the variable would conflict with
# `docker run -e` of its other name (old or new, #585).
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH \
    go build -trimpath -ldflags="-s -w -X main.version=${VERSION} -X main.defaultDataDir=/data" \
    -o /out/bin/archivum ./cmd/archivum \
 && ln -s archivum /out/bin/keepia-archive \
 && ln -s archivum /out/bin/mail-archive \
 && mkdir -p /out/data
# /usr/share/doc/archivum/: our licence and notices, and the licence
# and NOTICE files of every Go module in the binary (`go version -m`, from the
# module cache above), those in the folders of its linked packages included
# (`go list -deps` with the build's settings), and of the web UI's production
# packages. The go mode fails on a licence outside the allow list, as the npm
# mode does above.
# /usr/share/doc/keepia-archive, its path in 1.7 to 1.10, is a relative link
# to it until 2.0, for scripts that read it there.
COPY --from=web /out/licenses/ /out/doc/archivum/licenses/
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH \
    go list -deps -f '{{with .Module}}{{.Path}} {{$.ImportPath}}{{end}}' ./cmd/archivum > /tmp/go-packages.txt \
 && sh scripts/licenses.sh go /out/bin/archivum /tmp/go-packages.txt /out/doc/archivum/licenses \
 && cp LICENSE NOTICE THIRD_PARTY_NOTICES.md BRAND-ASSETS.md /out/doc/archivum/ \
 && ln -s archivum /out/doc/keepia-archive

FROM gcr.io/distroless/static-debian12:nonroot@sha256:afa5c872c891853ca7fcf1f12c3edb23f7eeef36189728842dd51042ff57f7ab
# archivum, and keepia-archive (1.7 to 1.10) and mail-archive (until 1.6),
# its old names (relative links, kept until 2.0), for scripts that run the
# binary by those names. A directory copy keeps the links.
COPY --from=build /out/bin/ /usr/local/bin/
COPY --from=build --chown=65532:65532 /out/data /data
COPY --from=build /out/doc/ /usr/share/doc/
VOLUME ["/data"]
USER 65532:65532
ENTRYPOINT ["/usr/local/bin/archivum"]
CMD ["--help"]
