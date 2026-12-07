#!/usr/bin/env bash

# SPDX-FileCopyrightText: Copyright (c) 2026, NVIDIA CORPORATION & AFFILIATES. All rights reserved.
# SPDX-License-Identifier: Apache-2.0

# Fails when the checked-in protobuf Go code differs from what the generator
# scripts produce, so a .proto edit cannot land without its regenerated code.
# Needs Go and network access; the scripts install pinned buf, gofumpt, and
# protoc plugins.

set -euo pipefail

root="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$root"

generated=(proto/go collect/proto/go)

if [[ -n "$(git status --porcelain -- "${generated[@]}")" ]]; then
	echo "error: uncommitted changes in ${generated[*]}; commit or discard them first" >&2
	exit 1
fi

bash proto/hack/genproto.sh
bash collect/hack/genproto.sh

if [[ -n "$(git status --porcelain -- "${generated[@]}")" ]]; then
	git --no-pager diff -- "${generated[@]}"
	git status --short -- "${generated[@]}"
	echo "error: generated protobuf code is out of date. Run" >&2
	echo "  bash proto/hack/genproto.sh && bash collect/hack/genproto.sh" >&2
	echo "and commit the result." >&2
	exit 1
fi
echo "generated protobuf code is up to date"
