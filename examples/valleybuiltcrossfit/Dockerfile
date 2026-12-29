FROM debian:trixie-slim AS toolchain
RUN apt-get update && apt-get install -y --no-install-recommends ca-certificates curl git clang sqlite3 libwebp-dev libavif-dev libheif-dev libheif-plugin-libde265 libsodium-dev libcrypt-dev libcurl4-openssl-dev libssl-dev && rm -rf /var/lib/apt/lists/*
RUN set -eu; \
    ver="0.0.26"; \
    case "$(uname -m)" in x86_64|amd64) host=linux-x86_64; want=48d8559540831112ae35d5699db990eec5176566eee8e3ac29505fd34e62c1e6 ;; aarch64|arm64) host=linux-arm64; want=5dfb7513c951b806aa32caf6c2bfedefd07e509571634624f5f27062ad219870 ;; *) exit 1 ;; esac; \
    archive="blood-$ver-$host.tar.gz"; \
    base="https://github.com/anomalyco/blood/releases/download/v$ver"; \
    tmp="$(mktemp -d)"; \
    curl -fsSL --proto =https "$base/$archive" -o "$tmp/$archive"; \
    echo "$want  $tmp/$archive" | sha256sum -c -; \
    mkdir -p /root/.blood/bin; \
    tar -xzf "$tmp/$archive" -C /root/.blood; \
    ln -sf /root/.blood/blood /root/.blood/bin/blood; \
    rm -rf "$tmp"
ENV PATH="/root/.blood/bin:/root/.blood:/usr/local/bin:/usr/bin:/bin" BLOOD_DB="/tmp/blood-store"
WORKDIR /app
COPY workspace.blood package.lock ./
COPY gantry/package.blood gantry/package.blood
COPY cli/package.blood cli/package.blood
COPY examples/blog/package.blood examples/blog/package.blood
COPY examples/valleybuiltcrossfit/package.blood examples/valleybuiltcrossfit/package.blood
RUN blood pkg fetch
COPY gantry gantry
COPY cli cli
COPY examples/blog examples/blog
COPY examples/valleybuiltcrossfit examples/valleybuiltcrossfit
RUN blood build gantry_cli.main -o /usr/local/bin/gantry

FROM toolchain AS dev
WORKDIR /app/examples/valleybuiltcrossfit
ENV GANTRY_ENV=development ADDR=0.0.0.0:8080 DATA_DIR=/data DATABASE_PATH=/data/valleybuiltcrossfit.sqlite3 SITE_HOST=valleybuiltcrossfit.localhost
CMD ["gantry", "watch", "--addr", "0.0.0.0:8080"]

FROM toolchain AS test
ENV GANTRY_ENV=test
CMD ["sh", "-c", "gantry check --strict && (cd examples/valleybuiltcrossfit && gantry check --strict) && blood check && blood test"]

FROM toolchain AS build
RUN blood build valleybuiltcrossfit.main -o /out/app && mkdir -p /out/data

FROM debian:trixie-slim AS production
RUN apt-get update && apt-get install -y --no-install-recommends ca-certificates libwebp7 libavif16 libheif1 libheif-plugin-libde265 libsodium23 libcrypt1 libcurl4t64 libssl3t64 && rm -rf /var/lib/apt/lists/*
COPY --from=build /out/app /app
COPY --from=build --chown=65532:65532 /out/data /data
COPY --from=build /app/examples/valleybuiltcrossfit/assets /assets
COPY --from=build /app/examples/valleybuiltcrossfit/db/seeds/photos /db/seeds/photos
ENV GANTRY_ENV=production ADDR=0.0.0.0:8080 DATA_DIR=/data
USER 65532:65532
EXPOSE 8080
ENTRYPOINT ["/app"]
