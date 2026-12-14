# Code runtime volume for e2e tests only. It is not published.
#
# It holds Node.js and the test runtime in runtime.cjs, in the layout of
# docs/code-runtime-volume.md. The build exports the volume as runtime.tar.
# Build it from the repository root:
#
#   docker buildx build -f e2e/code-runtime/Dockerfile --output type=local,dest=<dir> e2e/code-runtime

# The code base image is Debian bookworm. This Node.js binary links its glibc.
FROM node:24-bookworm-slim AS volume

WORKDIR /volume
COPY runtimes.json runtime.cjs ./
RUN install -D -m 0755 /usr/local/bin/node bin/node \
    && chmod 0644 runtimes.json runtime.cjs \
    && tar --create --file /runtime.tar --format=ustar --sort=name --mtime=@0 \
        --owner=0 --group=0 --numeric-owner bin runtime.cjs runtimes.json

FROM scratch
COPY --from=volume /runtime.tar /
