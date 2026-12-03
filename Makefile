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

GO ?= GOEXPERIMENT=none GOTOOLCHAIN=local go
BIN_DIR := bin
MOCK_ADDR_A ?= 127.0.0.1:18441
MOCK_ADDR_B ?= 127.0.0.1:18442
CTRL_ADDR ?= 127.0.0.1:18080
ADMIN_ADDR ?= 127.0.0.1:19090

.PHONY: all build test demo run-mock run-controller-sim clean

all: build

build:
	@mkdir -p $(BIN_DIR)
	CGO_ENABLED=0 $(GO) build -trimpath -ldflags="-s -w" -o $(BIN_DIR)/controller ./cmd/controller
	CGO_ENABLED=0 $(GO) build -trimpath -ldflags="-s -w" -o $(BIN_DIR)/wait-for-fw ./cmd/wait-for-fw
	CGO_ENABLED=0 $(GO) build -trimpath -ldflags="-s -w" -o $(BIN_DIR)/mock-panos ./cmd/mock-panos
	CGO_ENABLED=0 $(GO) build -trimpath -ldflags="-s -w" -o $(BIN_DIR)/demo ./cmd/demo

test:
	$(GO) test -race -v ./...

demo:
	$(GO) run ./cmd/demo

run-mock:
	$(GO) run ./cmd/mock-panos --addr-a=$(MOCK_ADDR_A) --addr-b=$(MOCK_ADDR_B) --api-key=poc-panos-api-key

run-controller-sim:
	PAN_API_KEY=poc-panos-api-key $(GO) run ./cmd/controller \
		--mode=sim \
		--cluster=gke-prod-app-01 \
		--peer-a-url=http://$(MOCK_ADDR_A) \
		--peer-b-url=http://$(MOCK_ADDR_B) \
		--ha-audit-interval=5s \
		--ha-heal-mode=push-passive \
		--listen-addr=$(CTRL_ADDR) \
		--admin-listen-addr=$(ADMIN_ADDR) \
		--enable-debug-state=true

clean:
	rm -rf $(BIN_DIR)
