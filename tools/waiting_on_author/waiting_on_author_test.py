# SPDX-FileCopyrightText: Copyright (c) 2026, NVIDIA CORPORATION & AFFILIATES. All rights reserved.
# SPDX-License-Identifier: Apache-2.0

import contextlib
import io
import json
import os
import sys
import tempfile
import unittest
from datetime import datetime, timedelta, timezone
from unittest import mock

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))

import waiting_on_author as woa  # noqa: E402

LABELED_AT = datetime(2026, 11, 1, 10, 0, tzinfo=timezone.utc)
DUE = LABELED_AT + timedelta(days=30)


def stamp(at: datetime) -> str:
    return at.strftime("%Y-%m-%dT%H:%M:%SZ")


def labeled(at: datetime = LABELED_AT, name: str = woa.LABEL) -> dict:
    return {
        "event": "labeled",
        "label": {"name": name},
        "actor": {"login": "maintainer"},
        "created_at": stamp(at),
    }


def commented(login: str, at: datetime) -> dict:
    return {
        "event": "commented",
        "user": {"login": login},
        "actor": {"login": login},
        "created_at": stamp(at),
    }


def reopened(login: str, at: datetime) -> dict:
    return {"event": "reopened", "actor": {"login": login}, "created_at": stamp(at)}


def issue(number: int = 7, reporter: str = "reporter", labels=(woa.LABEL,)) -> dict:
    return {
        "number": number,
        "user": {"login": reporter},
        "labels": [{"name": n} for n in labels],
    }


class DecideTest(unittest.TestCase):
    def test_decisions(self):
        later = LABELED_AT + timedelta(days=2)
        rows = [
            # name, issue, events, now, action
            ("no reply for 30 days closes", issue(), [labeled()], DUE, woa.CLOSE),
            (
                "one second short of 30 days waits",
                issue(),
                [labeled()],
                DUE - timedelta(seconds=1),
                woa.WAITING,
            ),
            (
                "a reporter comment after the label removes it",
                issue(),
                [labeled(), commented("reporter", later)],
                DUE,
                woa.UNLABEL,
            ),
            (
                "a reporter comment before the label is not a reply",
                issue(),
                [commented("reporter", LABELED_AT - timedelta(days=1)), labeled()],
                DUE,
                woa.CLOSE,
            ),
            (
                "a reporter comment in the same second as the label is not a reply",
                issue(),
                [commented("reporter", LABELED_AT), labeled()],
                DUE,
                woa.CLOSE,
            ),
            (
                "a maintainer comment does not stop the clock",
                issue(),
                [labeled(), commented("maintainer", later)],
                DUE,
                woa.CLOSE,
            ),
            (
                "the reporter reopening the issue removes the label",
                issue(),
                [labeled(), reopened("reporter", later)],
                DUE,
                woa.UNLABEL,
            ),
            (
                "someone else reopening the issue is not a reply",
                issue(),
                [labeled(), reopened("maintainer", later)],
                DUE,
                woa.CLOSE,
            ),
            (
                "a reopen is matched on its actor, not a user field",
                issue(),
                [
                    labeled(),
                    {**reopened("maintainer", later), "user": {"login": "reporter"}},
                ],
                DUE,
                woa.CLOSE,
            ),
            (
                "a comment is matched on its author, not the actor",
                issue(),
                [
                    labeled(),
                    {**commented("maintainer", later), "actor": {"login": "reporter"}},
                ],
                DUE,
                woa.CLOSE,
            ),
            (
                "logins match whatever their case",
                issue(reporter="Reporter"),
                [labeled(), commented("REPORTER", later)],
                DUE,
                woa.UNLABEL,
            ),
            (
                "the latest application of the label starts the clock",
                issue(),
                [labeled(), labeled(later)],
                DUE,
                woa.WAITING,
            ),
            (
                "a reply before the label was applied again is not a reply",
                issue(),
                [
                    labeled(),
                    commented("reporter", later),
                    labeled(later + timedelta(days=1)),
                ],
                DUE + timedelta(days=3),
                woa.CLOSE,
            ),
            (
                "the label name matches whatever its case",
                issue(),
                [labeled(name="Waiting On Author")],
                DUE,
                woa.CLOSE,
            ),
            (
                "other labels do not start the clock",
                issue(),
                [labeled(name="needs-triage")],
                DUE,
                woa.SKIP,
            ),
            (
                "lifecycle/frozen keeps a due issue open",
                issue(labels=(woa.LABEL, "Lifecycle/Frozen")),
                [labeled()],
                DUE,
                woa.SKIP,
            ),
            (
                "lifecycle/frozen does not keep the label after a reply",
                issue(labels=(woa.LABEL, woa.FROZEN_LABEL)),
                [labeled(), commented("reporter", later)],
                DUE,
                woa.UNLABEL,
            ),
            (
                "lifecycle/frozen issues still report the wait",
                issue(labels=(woa.LABEL, woa.FROZEN_LABEL)),
                [labeled()],
                DUE - timedelta(days=1),
                woa.WAITING,
            ),
        ]
        for name, item, events, now, action in rows:
            with self.subTest(name):
                self.assertEqual(woa.decide(item, events, now).action, action)

    def test_reasons(self):
        rows = [
            ([labeled()], DUE, issue(), "no reply since 2026-11-01"),
            ([labeled()], LABELED_AT, issue(), "closes on 2026-12-01 without a reply"),
            ([], DUE, issue(), "no record of when the label was applied"),
            (
                [labeled()],
                DUE,
                issue(labels=(woa.LABEL, woa.FROZEN_LABEL)),
                "has the lifecycle/frozen label",
            ),
            (
                [labeled(), commented("reporter", DUE)],
                DUE,
                issue(),
                "the reporter replied",
            ),
        ]
        for events, now, item, reason in rows:
            with self.subTest(reason):
                self.assertEqual(
                    woa.decide(item, events, now), woa.Decision(7, mock.ANY, reason)
                )


class FakeClient:
    """Records every call, in order, so tests can check what reached GitHub."""

    def __init__(self, issues, timelines):
        self.issues = issues
        self.timelines = timelines
        self.calls = []

    def paginate(self, path, params):
        if path.endswith("/issues"):
            self.calls.append(("list", path, params))
            return self._listed()
        self.calls.append(("timeline", path, params))
        return iter(self.timelines.get(int(path.split("/")[-2]), []))

    def _listed(self):
        for item in self.issues:
            self.calls.append(("listed", item["number"]))
            yield item

    def send(self, method, path, body=None):
        self.calls.append((method, path, body))

    def sent(self):
        return [c for c in self.calls if c[0] in ("POST", "PATCH", "DELETE")]


class RunTest(unittest.TestCase):
    def setUp(self):
        replied = [labeled(), commented("reporter", LABELED_AT + timedelta(days=1))]
        self.client = FakeClient(
            issues=[
                issue(1),
                {**issue(2), "pull_request": {"url": "u"}},
                issue(3),
                issue(4),
                issue(5, labels=(woa.LABEL, woa.FROZEN_LABEL)),
            ],
            timelines={1: [labeled()], 3: replied, 4: [labeled(DUE)], 5: [labeled()]},
        )

    def run_tool(self, dry_run):
        with contextlib.redirect_stdout(io.StringIO()) as out:
            decisions = woa.run(self.client, "o/r", DUE, dry_run)
        return decisions, out.getvalue()

    def test_live_run_closes_and_unlabels(self):
        decisions, out = self.run_tool(dry_run=False)
        self.assertEqual(
            [(d.number, d.action) for d in decisions],
            [(1, woa.CLOSE), (3, woa.UNLABEL), (4, woa.WAITING), (5, woa.SKIP)],
        )
        self.assertEqual(
            self.client.sent(),
            [
                ("POST", "/repos/o/r/issues/1/comments", {"body": woa.CLOSE_MESSAGE}),
                (
                    "PATCH",
                    "/repos/o/r/issues/1",
                    {"state": "closed", "state_reason": "not_planned"},
                ),
                ("DELETE", "/repos/o/r/issues/3/labels/waiting%20on%20author", None),
            ],
        )
        self.assertEqual(
            out,
            "#1: Closed: no reply since 2026-11-01\n"
            "#3: Removed the label: the reporter replied\n"
            "#4: Waiting: closes on 2026-12-31 without a reply\n"
            "#5: Skipped: has the lifecycle/frozen label\n",
        )

    def test_dry_run_changes_nothing(self):
        decisions, out = self.run_tool(dry_run=True)
        self.assertEqual(len(decisions), 4)
        self.assertEqual(self.client.sent(), [])
        self.assertIn("#1: Would close: no reply since 2026-11-01\n", out)
        self.assertIn("#3: Would remove the label: the reporter replied\n", out)

    def test_lists_open_issues_with_the_label_and_skips_pull_requests(self):
        self.run_tool(dry_run=True)
        self.assertEqual(
            self.client.calls[0],
            (
                "list",
                "/repos/o/r/issues",
                {"state": "open", "labels": "waiting on author", "per_page": "100"},
            ),
        )
        timelines = [c[1] for c in self.client.calls if c[0] == "timeline"]
        self.assertEqual(
            timelines,
            [f"/repos/o/r/issues/{n}/timeline" for n in (1, 3, 4, 5)],
        )

    def test_reads_every_page_before_changing_anything(self):
        self.run_tool(dry_run=False)
        kinds = [c[0] for c in self.client.calls]
        last_listed = max(i for i, k in enumerate(kinds) if k == "listed")
        self.assertLess(last_listed, kinds.index("timeline"))
        self.assertLess(last_listed, kinds.index("POST"))


class SummaryTest(unittest.TestCase):
    decisions = (
        woa.Decision(1, woa.CLOSE, "no reply since 2026-11-01"),
        woa.Decision(3, woa.UNLABEL, "the reporter replied"),
    )

    def test_live(self):
        self.assertEqual(
            woa.summary(self.decisions, dry_run=False),
            "### Open issues labeled `waiting on author`\n\n"
            "| Issue | Action | Reason |\n"
            "| --- | --- | --- |\n"
            "| #1 | Closed | no reply since 2026-11-01 |\n"
            "| #3 | Removed the label | the reporter replied |\n",
        )

    def test_dry_run(self):
        text = woa.summary(self.decisions, dry_run=True)
        self.assertIn("Dry run: no issue was changed.\n", text)
        self.assertIn("| #1 | Would close | no reply since 2026-11-01 |\n", text)

    def test_no_issues(self):
        self.assertEqual(
            woa.summary([], dry_run=False),
            "### Open issues labeled `waiting on author`\n\nNone.\n",
        )


class FakeResponse:
    def __init__(self, body: bytes, link: str = ""):
        self.body = body
        self.headers = {"Link": link} if link else {}

    def read(self):
        return self.body

    def __enter__(self):
        return self

    def __exit__(self, *exc):
        return False


class GitHubClientTest(unittest.TestCase):
    def setUp(self):
        self.client = woa.GitHubClient("https://api.example/", "secret")

    def test_paginate_follows_next_links_and_keeps_spaces_encoded(self):
        pages = [
            FakeResponse(
                b'[{"number": 1}]',
                '<https://api.example/next?page=2>; rel="next", '
                '<https://api.example/next?page=3>; rel="last"',
            ),
            FakeResponse(b'[{"number": 2}]', '<https://api.example/x>; rel="prev"'),
        ]
        with mock.patch.object(woa.urllib.request, "urlopen", side_effect=pages) as op:
            got = list(self.client.paginate("/items", {"labels": "waiting on author"}))
        self.assertEqual(got, [{"number": 1}, {"number": 2}])
        urls = [c.args[0].full_url for c in op.call_args_list]
        self.assertEqual(
            urls,
            [
                "https://api.example/items?labels=waiting%20on%20author",
                "https://api.example/next?page=2",
            ],
        )
        request = op.call_args_list[0].args[0]
        self.assertEqual(request.get_header("Authorization"), "Bearer secret")

    def test_send_with_a_body(self):
        with mock.patch.object(
            woa.urllib.request, "urlopen", return_value=FakeResponse(b"{}")
        ) as op:
            self.client.send("PATCH", "/repos/o/r/issues/1", {"state": "closed"})
        request = op.call_args.args[0]
        self.assertEqual(request.get_method(), "PATCH")
        self.assertEqual(request.full_url, "https://api.example/repos/o/r/issues/1")
        self.assertEqual(json.loads(request.data), {"state": "closed"})
        self.assertEqual(request.get_header("Content-type"), "application/json")

    def test_send_without_a_body(self):
        with mock.patch.object(
            woa.urllib.request, "urlopen", return_value=FakeResponse(b"")
        ) as op:
            self.client.send("DELETE", "/repos/o/r/issues/1/labels/x")
        request = op.call_args.args[0]
        self.assertEqual(request.get_method(), "DELETE")
        self.assertIsNone(request.data)
        self.assertIsNone(request.get_header("Content-type"))


class MainTest(unittest.TestCase):
    def run_main(self, env, *args):
        with (
            mock.patch.dict(os.environ, env, clear=True),
            mock.patch.object(woa, "run", return_value=[]) as run,
            contextlib.redirect_stdout(io.StringIO()) as out,
            contextlib.redirect_stderr(io.StringIO()) as err,
        ):
            code = woa.main(list(args))
        return code, run, out.getvalue(), err.getvalue()

    def test_missing_environment_fails_before_reading_github(self):
        for env in ({"GITHUB_REPOSITORY": "o/r"}, {"GITHUB_TOKEN": "t"}):
            with self.subTest(env):
                code, run, _, err = self.run_main(env)
                self.assertEqual(code, 2)
                run.assert_not_called()
                self.assertIn("GITHUB_REPOSITORY and GITHUB_TOKEN must be set", err)

    def test_dry_run_reaches_run_and_the_summary_goes_to_the_job_summary(self):
        with tempfile.NamedTemporaryFile("r", suffix=".md") as summary:
            env = {
                "GITHUB_REPOSITORY": "o/r",
                "GITHUB_TOKEN": "t",
                "GITHUB_API_URL": "https://api.example",
                "GITHUB_STEP_SUMMARY": summary.name,
            }
            code, run, out, _ = self.run_main(env, "--dry-run")
            written = summary.read()
        self.assertEqual(code, 0)
        client, repo, _, dry_run = run.call_args.args
        self.assertEqual(client.api_url, "https://api.example")
        self.assertEqual((repo, dry_run), ("o/r", True))
        self.assertIn("Dry run: no issue was changed.", written)
        self.assertEqual(out, "")

    def test_live_run_without_a_job_summary_prints_it(self):
        env = {"GITHUB_REPOSITORY": "o/r", "GITHUB_TOKEN": "t"}
        code, run, out, _ = self.run_main(env)
        self.assertEqual(code, 0)
        client, _, now, dry_run = run.call_args.args
        self.assertEqual(client.api_url, "https://api.github.com")
        self.assertFalse(dry_run)
        self.assertEqual(now.tzinfo, timezone.utc)
        self.assertIn("### Open issues labeled `waiting on author`", out)


if __name__ == "__main__":
    unittest.main()
