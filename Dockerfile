# The toolchain for working on gantry itself (bin/go): Go, templ and sqlc.
# An app's Dockerfile has the same stage, then its dev, test and production.
# Images are pinned by digest; internal/pins has them, and its test holds
# these copies to it.
FROM golang:1.27-bookworm@sha256:d545147393d9f53226bb60624f0f53a6173493c9d3eb456ec800e15b9152036e AS toolchain
COPY --from=sqlc/sqlc:1.32.0@sha256:49581261b60f244c19f4f60396036fa3f488b6c859ef3a1c07015fe4f1b08ca0 /workspace/sqlc /usr/local/bin/sqlc
# Match generated Postgres apps: integration tests dump and compare schemas.
RUN apt-get update && apt-get install -y --no-install-recommends postgresql-common \
 && /usr/share/postgresql-common/pgdg/apt.postgresql.org.sh -y \
 && apt-get install -y --no-install-recommends postgresql-client-17 \
 && rm -rf /var/lib/apt/lists/*
ENV CGO_ENABLED=1 CGO_CFLAGS="-O2 -g -DSQLITE_SOUNDEX -DSQLITE_LIKE_DOESNT_MATCH_BLOBS -DSQLITE_ENABLE_OFFSET_SQL_FUNC -DSQLITE_ENABLE_DBPAGE_VTAB -DSQLITE_ENABLE_GEOPOLY" \
    GOFLAGS="-buildvcs=false -tags=nodynamic,timetzdata,netgo,osusergo,sqlite_omit_load_extension,sqlite_fts5,sqlite_math_functions,sqlite_dbstat,sqlite_stat4"
RUN go install github.com/a-h/templ/cmd/templ@v0.3.1118
WORKDIR /src

# Release CLIs. bin/gantry downloads gantry-$os-$arch from the GitHub Release
# and checks it against SHA256SUMS. The workflow exports this stage.
FROM golang:1.27-bookworm@sha256:d545147393d9f53226bb60624f0f53a6173493c9d3eb456ec800e15b9152036e AS release-build
# The release's tag, which the binaries say they are (main.releaseVersion): gantry
# new writes it into an app's go.mod, and bin/gantry downloads that release.
ARG VERSION
ENV CGO_ENABLED=0 GOFLAGS="-buildvcs=false"
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN mkdir -p /dist && for os in darwin linux; do for arch in arm64 amd64; do \
      GOOS=$os GOARCH=$arch go build -trimpath -ldflags "-X main.releaseVersion=$VERSION" \
        -o /dist/gantry-$os-$arch ./cmd/gantry || exit 1; \
    done; done

FROM scratch AS release
COPY --from=release-build /dist/ /
