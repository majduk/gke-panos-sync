# syntax=docker/dockerfile:1.7
# Copyright 2026 Michal Ajduk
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

FROM golang:1.24-alpine AS builder
WORKDIR /src

COPY go.mod go.sum ./
RUN go mod download

COPY cmd/ ./cmd/
COPY internal/ ./internal/

RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o /out/controller ./cmd/controller && \
    CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o /out/wait-for-fw ./cmd/wait-for-fw && \
    CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o /out/mock-panos ./cmd/mock-panos

# Target 1: Production controller (pin base images by @sha256 digest & sign via Binary Authorization in CI)
FROM gcr.io/distroless/static-debian12:nonroot AS controller
COPY --from=builder /out/controller /controller
EXPOSE 8080 9090
USER 65532:65532
ENTRYPOINT ["/controller"]

# Target 2: Init-container readiness gate (docker build --target wait-for-fw -t pan-dag-wait-for-fw:poc .)
FROM gcr.io/distroless/static-debian12:nonroot AS wait-for-fw
COPY --from=builder /out/wait-for-fw /wait-for-fw
USER 65532:65532
ENTRYPOINT ["/wait-for-fw"]

# Target 3: Mock PAN-OS HA simulator for kind/sandbox demos
FROM gcr.io/distroless/static-debian12:nonroot AS mock-panos
COPY --from=builder /out/mock-panos /mock-panos
EXPOSE 8441 8442
USER 65532:65532
ENTRYPOINT ["/mock-panos"]
