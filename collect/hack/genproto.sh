#!/usr/bin/env bash

# SPDX-FileCopyrightText: Copyright (c) 2026, NVIDIA CORPORATION & AFFILIATES. All rights reserved.
# SPDX-License-Identifier: Apache-2.0

set -euo pipefail

root="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd)"
tools="$(mktemp -d)"
trap 'rm -rf "$tools"' EXIT

# shellcheck source=../../tools/genproto_lib.sh
source "$root/../tools/genproto_lib.sh"

genproto_install "$tools" v1.36.11 v1.5.1

(
	cd "$root"
	PATH="$tools:$PATH" buf generate
)

genproto_format "$tools" "$root/proto/go"
