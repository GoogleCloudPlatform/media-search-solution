# Copyright 2025 Google LLC
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.
#
# Author: kingman (Charlie Wang)

# Stage 1: The Builder
# This stage uses a Go image, installs Bazel, and builds our application.
FROM golang:1.21-bookworm AS builder

# Install Bazel via Bazelisk (pinned + checksum-verified). Bazelisk downloads the
# exact Bazel release named in .bazelversion. The previous apt-based install broke
# when https://bazel.build/bazel-release.pub.gpg started returning 404.
ARG BAZELISK_VERSION=v1.31.0
ARG BAZELISK_SHA256=37c6c243a5a0d2cb6a16a74012c108c47ae9eb5c0455251881e66e7f393a4ce1
RUN apt-get update && apt-get install -y --no-install-recommends ca-certificates curl build-essential && \
    curl -fsSL -o /usr/local/bin/bazel "https://github.com/bazelbuild/bazelisk/releases/download/${BAZELISK_VERSION}/bazelisk-linux-amd64" && \
    echo "${BAZELISK_SHA256}  /usr/local/bin/bazel" | sha256sum -c - && \
    chmod +x /usr/local/bin/bazel && \
    rm -rf /var/lib/apt/lists/*

# Set the working directory inside the container
WORKDIR /src

# Copy the entire project context into the container.
# For more optimized builds, you could copy only necessary files (WORKSPACE, BUILD, go.mod, etc.) first.
COPY . .

# Record the Bazel version actually used (resolved from .bazelversion).
RUN bazel --version

# Build the api_server binary for a Linux environment.
# This command produces a statically-linked binary.
RUN bazel build //web/apps/api_server --config=linux


# Stage 2: The Final Image
# This stage uses a minimal "distroless" image for a small and secure footprint.
FROM gcr.io/distroless/base-debian12

# Set the working directory
WORKDIR /app

# Copy the compiled binary from the builder stage.
# The path comes from how Bazel structures its output: bazel-bin/path/to/package/target_
COPY --from=builder /src/bazel-bin/web/apps/api_server/api_server_/api_server .

# Copy the static assets built by the media-search app.
COPY --from=builder /src/bazel-bin/web/apps/media-search/dist/ web/apps/media-search/dist/

# The api_server listens on port 8080
EXPOSE 8080

# The command to run when the container starts.
ENTRYPOINT ["/app/api_server"]
