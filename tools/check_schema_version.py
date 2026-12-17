# SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
# SPDX-License-Identifier: Apache-2.0

"""Check the PR's verdict schema against the last final release."""

import json
import re
import subprocess
import sys

SCHEMA = "catalog/health/node-verdict.schema.json"
FINAL_TAG = re.compile(r"v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)")


def git(*args):
    return subprocess.check_output(["git", *args], text=True).strip()


def has_schema(ref):
    return bool(git("ls-tree", "--name-only", ref, "--", SCHEMA))


def major_minor(version):
    """Return the numeric major and minor, ignoring any patch number."""
    major, minor = version.split(".")[:2]
    return int(major), int(minor)


def latest_release(base):
    """Find the newest final tag with a schema on or below the target line."""
    branch = re.fullmatch(r"release/v([0-9]+\.[0-9]+)", base)
    limit = major_minor(branch[1]) if branch else None

    # Finals are tagged on release branches and may be unreachable from main.
    for tag in git("tag", "--sort=-v:refname", "--list", "v*").splitlines():
        if not FINAL_TAG.fullmatch(tag):
            continue
        if limit and major_minor(tag[1:]) > limit:
            continue
        if has_schema(tag):
            return tag
    return None


def schema_at(ref):
    """Return the normalized schema JSON and its version at this revision."""
    schema = json.loads(git("show", f"{ref}:{SCHEMA}"))
    version = schema["properties"]["schema_version"]["const"]
    if not isinstance(version, str) or not re.fullmatch(r"[0-9]+\.[0-9]+", version):
        sys.exit(f"Invalid schema_version in {ref}:{SCHEMA}")
    return json.dumps(schema, sort_keys=True), version


def check(base):
    """Require a higher version when a PR changes the released schema."""
    merge_base = git("merge-base", f"refs/remotes/origin/{base}", "HEAD")
    proposed, version = schema_at("HEAD")
    if has_schema(merge_base) and proposed == schema_at(merge_base)[0]:
        print("This PR does not change the verdict schema.")
        return

    tag = latest_release(base)
    if not tag:
        print(f"No final release with a verdict schema for {base} yet.")
        return

    released, released_version = schema_at(tag)
    print(f"schema_version at {tag}: {released_version}, PR: {version}")
    if proposed != released and major_minor(version) <= major_minor(released_version):
        sys.exit(
            f"::error file={SCHEMA}::The first schema change after {tag} must bump "
            f"schema_version to a value higher than {released_version}. Update "
            "health.NodeVerdictSchemaVersion and properties.schema_version.const. "
            "Later PRs can reuse the new version."
        )


if __name__ == "__main__":
    check(sys.argv[1])
