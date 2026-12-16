# SPDX-FileCopyrightText: Copyright (c) 2026, NVIDIA CORPORATION & AFFILIATES. All rights reserved.
# SPDX-License-Identifier: Apache-2.0

import os
import sys
import tempfile
import unittest
from pathlib import Path

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))

from coverage_report import report  # noqa: E402


class CoverageReportTest(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.html = Path(tmp.name) / "coverage.html"

    def test_counts_each_line_once_across_tests_and_weights_files_by_line(self):
        lcov = """SF:sdk/a.go
DA:1,0
DA:2,0
end_of_record
SF:sdk/a.go
DA:1,2,checksum
DA:3,1
end_of_record
SF:modules/b.go
DA:1,1
end_of_record"""
        summary = report(lcov.splitlines(), self.html)
        self.assertEqual(summary, "75.0% (3 of 4 lines)")
        html = self.html.read_text()
        self.assertIn(summary, html)
        self.assertIn("66.7%", html)
        self.assertIn("100.0%", html)

    def test_reports_uncovered_go_and_escapes_file_names(self):
        lcov = "SF:modules/<example>.go\nDA:1,0\nend_of_record\nSF:example.js\nDA:2,1\nend_of_record"
        self.assertEqual(report(lcov.splitlines(), self.html), "0.0% (0 of 1 lines)")
        html = self.html.read_text()
        self.assertIn("modules/&lt;example&gt;.go", html)
        self.assertNotIn("example.js", html)

    def test_marks_partial_results_in_both_reports(self):
        summary = report(
            ["SF:sdk/a.go", "DA:1,1", "end_of_record"], self.html, partial=True
        )
        self.assertIn("partial", summary.lower())
        self.assertIn(summary, self.html.read_text())

    def test_does_not_report_an_empty_measurement_as_zero_coverage(self):
        for lcov in (
            "",
            "SF:sdk/a.go\nend_of_record",
            "SF:x.js\nDA:1,1\nend_of_record",
        ):
            with (
                self.subTest(lcov=lcov),
                self.assertRaisesRegex(ValueError, "no Go lines"),
            ):
                report(lcov.splitlines(), self.html)
        self.assertFalse(self.html.exists())


if __name__ == "__main__":
    unittest.main()
