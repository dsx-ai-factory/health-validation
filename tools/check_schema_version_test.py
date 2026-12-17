# SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
# SPDX-License-Identifier: Apache-2.0

import json
import subprocess
import sys
import tempfile
import unittest
from pathlib import Path

SCRIPT = Path(__file__).with_name("check_schema_version.py").absolute()


class SchemaVersionTest(unittest.TestCase):
    def setUp(self):
        directory = tempfile.TemporaryDirectory()
        self.addCleanup(directory.cleanup)
        self.repo = Path(directory.name)
        self.schema = self.repo / "catalog/health/node-verdict.schema.json"
        self.schema.parent.mkdir(parents=True)
        self.git("init", "-q")
        self.git("config", "user.name", "Test")
        self.git("config", "user.email", "test@example.com")
        self.git("config", "commit.gpgsign", "false")
        self.git("config", "tag.gpgsign", "false")

    def git(self, *args):
        subprocess.run(["git", *args], cwd=self.repo, check=True, capture_output=True)

    def commit(self, version, title, **formatting):
        schema = {"title": title, "properties": {"schema_version": {"const": version}}}
        self.schema.write_text(json.dumps(schema, **formatting))
        self.git("add", ".")
        self.git("commit", "-qm", title)

    def check(self, base="main", *, fails=False):
        result = subprocess.run(
            [sys.executable, SCRIPT, base],
            cwd=self.repo,
            text=True,
            stdout=subprocess.PIPE,
            stderr=subprocess.STDOUT,
        )
        self.assertEqual(result.returncode, 1 if fails else 0, result.stdout)
        return result.stdout

    def test_release_cycle(self):
        self.commit("0.7", "original")
        self.git("tag", "v0.4.0")
        self.git("update-ref", "refs/remotes/origin/main", "HEAD")
        self.commit("0.7", "original", sort_keys=True, indent=2)
        self.check()
        self.commit("0.7", "first change")
        self.assertIn("must bump", self.check(fails=True))
        self.commit("0.8", "first change")
        self.check()
        self.git("update-ref", "refs/remotes/origin/main", "HEAD")
        self.commit("0.8", "second change")
        self.check()
        self.commit("0.9", "second change")
        self.assertNotIn("::warning", self.check())
        self.git("tag", "v0.5.0")
        self.commit("0.9", "third change")
        self.assertIn("after v0.5.0", self.check(fails=True))

    def test_schema_version_order(self):
        self.commit("0.8", "released")
        self.git("tag", "v0.4.0")
        self.git("update-ref", "refs/remotes/origin/main", "HEAD")
        self.commit("0.7", "downgrade")
        self.assertIn("higher than 0.8", self.check(fails=True))

        self.commit("0.9", "next release")
        self.git("tag", "v0.5.0")
        self.git("update-ref", "refs/remotes/origin/main", "HEAD")
        self.commit("0.10", "two-digit minor")
        self.check()
        self.commit("1.0", "new major")
        self.check()

    def test_readme_pr_opened_before_release(self):
        self.commit("0.7", "original")
        self.git("tag", "v0.4.0")
        self.commit("0.8", "first change")
        self.git("branch", "docs")
        self.commit("0.8", "second change")
        self.git("tag", "v0.5.0")
        self.git("update-ref", "refs/remotes/origin/main", "HEAD")

        self.git("checkout", "-q", "docs")
        (self.repo / "README.md").write_text("Updated docs")
        self.git("add", "README.md")
        self.git("commit", "-qm", "docs only")
        self.check()
        self.commit("0.8", "third change")
        self.assertIn("after v0.5.0", self.check(fails=True))

    def test_release_branch_before_first_final(self):
        self.commit("0.7", "previous release")
        self.git("tag", "v0.4.0")
        self.git("tag", "v0.6.0-rc.1")
        self.git("update-ref", "refs/remotes/origin/release/v0.6", "HEAD")
        self.commit("0.7", "changed during QA")
        self.git("tag", "v0.10.0")
        self.assertIn("after v0.4.0", self.check("release/v0.6", fails=True))
        self.commit("0.8", "bumped during QA")
        self.check("release/v0.6")

    def test_release_lines(self):
        self.commit("0.6", "patch")
        self.git("tag", "v0.9.2")
        self.git("update-ref", "refs/remotes/origin/release/v0.9", "HEAD")
        self.commit("0.7", "final")
        self.git("tag", "v0.10.0")
        self.git("checkout", "-q", "v0.9.2")
        self.git("update-ref", "refs/remotes/origin/main", "HEAD")
        self.commit("0.7", "main")
        for tag in ("v0.11.0-rc.1", "catalog/v1.0.0", "v1.0"):
            self.git("tag", tag)
        self.assertIn("after v0.10.0", self.check(fails=True))
        self.assertIn("v0.9.2", self.check("release/v0.9"))

    def test_first_release(self):
        self.git("commit", "--allow-empty", "-qm", "before schema")
        self.git("update-ref", "refs/remotes/origin/main", "HEAD")
        self.commit("0.1", "initial schema")
        self.assertIn("No final release", self.check())
        self.git("tag", "v0.1.0", "HEAD~1")
        self.assertIn("No final release", self.check())
        self.commit("", "missing version")
        self.assertIn("Invalid schema_version", self.check(fails=True))


if __name__ == "__main__":
    unittest.main()
