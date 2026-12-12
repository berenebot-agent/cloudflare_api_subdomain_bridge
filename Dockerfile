FROM golang:1.26-bookworm AS builder
RUN apt-get update && apt-get install -y --no-install-recommends libsqlite3-dev ca-certificates && rm -rf /var/lib/apt/lists/*
WORKDIR /src
COPY go.mod ./
COPY cmd ./cmd
RUN CGO_ENABLED=1 go build -trimpath -ldflags='-s -w' -o /out/bridge ./cmd/bridge \
 && mkdir -p /out/data && chmod 0700 /out/data \
 && cp -L "$(ldconfig -p | awk '/libsqlite3\.so\.0/{print $NF; exit}')" /out/libsqlite3.so.0

# Distroless glibc base: supplies the loader/libc the cgo binary links
# against. There is no shell or package manager in the runtime image;
# libsqlite3 and the CA bundle are copied in explicitly from the builder
# (the ldconfig lookup keeps this correct on both amd64 and arm64).
# UID 10001 is preserved so existing data directories keep working; the
# bridge never looks users up by name, so no /etc/passwd entry is needed.
FROM gcr.io/distroless/base-debian12
COPY --from=builder /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=builder /out/libsqlite3.so.0 /usr/local/lib/libsqlite3.so.0
ENV LD_LIBRARY_PATH=/usr/local/lib
COPY --from=builder --chown=10001:10001 --chmod=0700 /out/data /data
COPY --from=builder /out/bridge /usr/local/bin/bridge
USER 10001:10001
WORKDIR /data
EXPOSE 8080
VOLUME /data
ENTRYPOINT ["/usr/local/bin/bridge"]
