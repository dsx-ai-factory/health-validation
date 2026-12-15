#!/usr/bin/env bash

# SPDX-FileCopyrightText: Copyright (c) 2026, NVIDIA CORPORATION & AFFILIATES. All rights reserved.
# SPDX-License-Identifier: Apache-2.0

# Sourced by proto/hack/genproto.sh and collect/hack/genproto.sh.

# Pinned so a regeneration is reproducible. GOFUMPT_VERSION must match the
# gofumpt behind //tools/format, which is what CI's format check runs.
BUF_VERSION=v1.76.0
GOFUMPT_VERSION=v0.9.2

# genproto_install <bin dir> <protoc-gen-go version> <protoc-gen-go-grpc version>
genproto_install() {
	local bin="$1" go_version="$2" grpc_version="$3"
	GOBIN="$bin" GOWORK=off go install "github.com/bufbuild/buf/cmd/buf@${BUF_VERSION}"
	GOBIN="$bin" GOWORK=off go install "mvdan.cc/gofumpt@${GOFUMPT_VERSION}"
	GOBIN="$bin" GOWORK=off go install "google.golang.org/protobuf/cmd/protoc-gen-go@${go_version}"
	GOBIN="$bin" GOWORK=off go install "google.golang.org/grpc/cmd/protoc-gen-go-grpc@${grpc_version}"
}

# genproto_format <bin dir> <generated dir>
#
# gofumpt formats generated files only when they are named, and one pass does
# not reach a fixed point on protobuf output: grouping declarations exposes
# spacing that only the next pass fixes. Repeat until it is stable, which is
# what the format check expects.
genproto_format() {
	local bin="$1" dir="$2" pass
	for pass in 1 2 3; do
		find "$dir" -name '*.pb.go' -exec "$bin/gofumpt" -w {} +
		if [[ -z "$(find "$dir" -name '*.pb.go' -exec "$bin/gofumpt" -l {} +)" ]]; then
			return 0
		fi
	done
	echo "gofumpt did not reach a fixed point on $dir" >&2
	return 1
}
