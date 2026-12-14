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
from pathlib import Path
from unittest import mock

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))

import waiting_on_author as woa  # noqa: E402

try:
    from python.runfiles import runfiles
except ImportError:  # run with python3 directly, outside Bazel
    runfiles = None


def workflow_text() -> str:
    name = ".github/workflows/waiting-on-author.yml"
    # Create() returns None outside Bazel even when the package imports.
    r = runfiles.Create() if runfiles else None
    path = r.Rlocation(f"_main/{name}") if r else None
    return Path(path or Path(__file__).resolve().parents[2] / name).read_text(
        encoding="utf-8"
    )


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


def unlabeled(at: datetime, name: str = woa.LABEL) -> dict:
    return {**labeled(at, name), "event": "unlabeled"}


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
                later + woa.WAIT,
                woa.CLOSE,
            ),
            (
                "a reopen is matched on its actor, not a user field",
                issue(),
                [
                    labeled(),
                    {**reopened("maintainer", later), "user": {"login": "reporter"}},
                ],
                later + woa.WAIT,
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
                "a label removed after the run listed the issue is not closed",
                issue(),
                [labeled(), unlabeled(later)],
                DUE,
                woa.SKIP,
            ),
            (
                "a label removed and applied again counts from the new label",
                issue(),
                [labeled(), unlabeled(later), labeled(later + timedelta(days=1))],
                DUE + timedelta(days=3),
                woa.CLOSE,
            ),
            (
                "a label applied again in the same second as its removal stays on",
                issue(),
                [labeled(), unlabeled(later), labeled(later)],
                later + woa.WAIT,
                woa.CLOSE,
            ),
            (
                "a removal in the same second as the label takes it off",
                issue(),
                [labeled(), labeled(later), unlabeled(later)],
                later + woa.WAIT,
                woa.SKIP,
            ),
            (
                "removing another label does not count",
                issue(),
                [labeled(), unlabeled(later, name="needs-triage")],
                DUE,
                woa.CLOSE,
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
                "lifecycle/frozen skips an issue before it is due too",
                issue(labels=(woa.LABEL, woa.FROZEN_LABEL)),
                [labeled()],
                DUE - timedelta(days=1),
                woa.SKIP,
            ),
            (
                "a maintainer reopening a closed issue restarts the wait",
                issue(),
                [labeled(), reopened("maintainer", DUE + timedelta(days=5))],
                DUE + timedelta(days=6),
                woa.WAITING,
            ),
            (
                "a reopen before the label does not shorten the wait",
                issue(),
                [reopened("maintainer", LABELED_AT - timedelta(days=1)), labeled()],
                DUE - timedelta(hours=12),
                woa.WAITING,
            ),
            (
                "a reply before the due date removes the label",
                issue(),
                [labeled(), commented("reporter", later)],
                later + timedelta(hours=1),
                woa.UNLABEL,
            ),
            (
                "a locked issue is not closed",
                {**issue(), "locked": True},
                [labeled()],
                DUE,
                woa.SKIP,
            ),
            (
                "a locked issue still reports the wait",
                {**issue(), "locked": True},
                [labeled()],
                DUE - timedelta(days=1),
                woa.WAITING,
            ),
            (
                "an issue with no reporter record still decides",
                {**issue(), "user": None},
                [labeled()],
                DUE,
                woa.CLOSE,
            ),
        ]
        for name, item, events, now, action in rows:
            with self.subTest(name):
                self.assertEqual(woa.decide(item, events, now).action, action)

    def test_reasons(self):
        rows = [
            ([labeled()], DUE, issue(), "no reply since 2026-11-01"),
            ([labeled()], LABELED_AT, issue(), "due 2026-12-01 10:00 UTC"),
            (
                [labeled()],
                DUE,
                {**issue(), "locked": True},
                "the conversation is locked",
            ),
            ([], DUE, issue(), "no record of when the label was applied"),
            ([labeled(), unlabeled(DUE)], DUE, issue(), "the label was removed"),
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
            "#4: Waiting: due 2026-12-31 10:00 UTC\n"
            "#5: Skipped: has the lifecycle/frozen label\n",
        )

    def test_dry_run_changes_nothing(self):
        decisions, out = self.run_tool(dry_run=True)
        self.assertEqual(len(decisions), 4)
        self.assertEqual(self.client.sent(), [])
        self.assertEqual(
            out,
            "#1: Would close: no reply since 2026-11-01\n"
            "#3: Would remove the label: the reporter replied\n"
            "#4: Waiting: due 2026-12-31 10:00 UTC\n"
            "#5: Skipped: has the lifecycle/frozen label\n",
        )

    def test_decides_at_the_time_it_is_given(self):
        client = FakeClient(issues=[issue(1)], timelines={1: [labeled()]})
        with contextlib.redirect_stdout(io.StringIO()):
            decisions = woa.run(client, "o/r", DUE - timedelta(seconds=1), True)
        self.assertEqual([d.action for d in decisions], [woa.WAITING])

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


class FailingClient(FakeClient):
    """Fails every write to the issues in `broken` with the given error."""

    def __init__(self, issues, timelines, broken, error):
        super().__init__(issues, timelines)
        self.broken = broken
        self.error = error

    def send(self, method, path, body=None):
        if int(path.split("/")[5]) in self.broken:
            raise self.error
        super().send(method, path, body)


def http_error(code: int) -> woa.urllib.error.HTTPError:
    return woa.urllib.error.HTTPError("u", code, "err", {}, None)


class FailureTest(unittest.TestCase):
    def run_tool(self, client):
        with contextlib.redirect_stdout(io.StringIO()) as out:
            decisions = woa.run(client, "o/r", DUE, False)
        return decisions, out.getvalue()

    def test_a_failed_issue_is_reported_and_the_rest_still_run(self):
        client = FailingClient(
            issues=[issue(1), issue(2)],
            timelines={1: [labeled()], 2: [labeled()]},
            broken={1},
            error=http_error(403),
        )
        decisions, out = self.run_tool(client)
        self.assertEqual(
            [(d.number, d.action) for d in decisions],
            [(1, woa.FAILED), (2, woa.CLOSE)],
        )
        self.assertIn("#1: Failed: HTTP Error 403: err\n", out)
        self.assertNotIn("#1: Closed", out)
        self.assertEqual(
            [c[1] for c in client.sent()],
            ["/repos/o/r/issues/2/comments", "/repos/o/r/issues/2"],
        )

    def test_a_failed_timeline_read_is_reported(self):
        class BrokenTimeline(FakeClient):
            def paginate(self, path, params):
                if path.endswith("/timeline"):
                    raise woa.urllib.error.URLError("timed out")
                return super().paginate(path, params)

        decisions, out = self.run_tool(BrokenTimeline([issue(1)], {}))
        self.assertEqual([d.action for d in decisions], [woa.FAILED])
        self.assertIn("#1: Failed: <urlopen error timed out>\n", out)

    def test_a_label_already_removed_counts_as_removed(self):
        replied = [labeled(), commented("reporter", DUE)]
        client = FailingClient([issue(1)], {1: replied}, {1}, http_error(404))
        decisions, _ = self.run_tool(client)
        self.assertEqual([d.action for d in decisions], [woa.UNLABEL])

    def test_other_errors_removing_the_label_fail_the_issue(self):
        replied = [labeled(), commented("reporter", DUE)]
        client = FailingClient([issue(1)], {1: replied}, {1}, http_error(500))
        decisions, _ = self.run_tool(client)
        self.assertEqual([d.action for d in decisions], [woa.FAILED])

    def test_a_404_on_close_is_a_failure(self):
        client = FailingClient([issue(1)], {1: [labeled()]}, {1}, http_error(404))
        decisions, _ = self.run_tool(client)
        self.assertEqual([d.action for d in decisions], [woa.FAILED])


CLOSED = {"state": "closed", "state_reason": "not_planned"}


class ChangingClient(FakeClient):
    """Serves `after` as an issue's timeline once the job has closed it.

    With `label_gone`, removing the label answers 404, as it does when the
    reply job removed it first.
    """

    def __init__(self, issues, timelines, after, label_gone=False):
        super().__init__(issues, timelines)
        self.after = after
        self.label_gone = label_gone

    def send(self, method, path, body=None):
        if method == "DELETE" and self.label_gone:
            raise http_error(404)
        super().send(method, path, body)
        if body == CLOSED:
            self.timelines.update(self.after)


CLOSE_THEN_REOPEN = [
    ("POST", "/repos/o/r/issues/1/comments", {"body": woa.CLOSE_MESSAGE}),
    ("PATCH", "/repos/o/r/issues/1", CLOSED),
    ("PATCH", "/repos/o/r/issues/1", {"state": "open"}),
    ("DELETE", "/repos/o/r/issues/1/labels/waiting%20on%20author", None),
]


class CloseRaceTest(unittest.TestCase):
    def run_tool(self, client):
        with contextlib.redirect_stdout(io.StringIO()) as out:
            decisions = woa.run(client, "o/r", DUE, False)
        return decisions, out.getvalue()

    def test_a_reply_during_the_close_reopens_the_issue(self):
        after = {1: [labeled(), commented("reporter", DUE)]}
        client = ChangingClient([issue(1)], {1: [labeled()]}, after)
        decisions, out = self.run_tool(client)
        self.assertEqual(
            decisions,
            [woa.Decision(1, woa.REOPENED, "the reporter replied during the close")],
        )
        self.assertEqual(client.sent(), CLOSE_THEN_REOPEN)
        self.assertEqual(out, "#1: Reopened: the reporter replied during the close\n")

    def test_a_reply_the_reply_job_already_unlabeled_still_reopens(self):
        after = {1: [labeled(), commented("reporter", DUE), unlabeled(DUE)]}
        client = ChangingClient([issue(1)], {1: [labeled()]}, after, label_gone=True)
        decisions, _ = self.run_tool(client)
        self.assertEqual([d.action for d in decisions], [woa.REOPENED])
        self.assertEqual(client.sent(), CLOSE_THEN_REOPEN[:3])

    def test_a_label_removed_during_the_close_reopens_the_issue(self):
        after = {1: [labeled(), unlabeled(DUE)]}
        client = ChangingClient([issue(1)], {1: [labeled()]}, after, label_gone=True)
        decisions, _ = self.run_tool(client)
        self.assertEqual(
            decisions,
            [woa.Decision(1, woa.REOPENED, "the label was removed during the close")],
        )

    def test_a_label_reapplied_during_the_close_reopens_and_keeps_it(self):
        relabeled = DUE - timedelta(minutes=1)
        after = {1: [labeled(), unlabeled(relabeled), labeled(relabeled)]}
        client = ChangingClient([issue(1)], {1: [labeled()]}, after)
        decisions, _ = self.run_tool(client)
        self.assertEqual(
            decisions,
            [woa.Decision(1, woa.REOPENED, "the 30 days restarted during the close")],
        )
        self.assertEqual(client.sent(), CLOSE_THEN_REOPEN[:3])

    def test_a_reopen_during_the_close_keeps_the_label(self):
        reopened = {
            "event": "reopened",
            "actor": {"login": "maintainer"},
            "created_at": stamp(DUE),
        }
        after = {1: [labeled(), reopened]}
        client = ChangingClient([issue(1)], {1: [labeled()]}, after)
        decisions, _ = self.run_tool(client)
        self.assertEqual([d.action for d in decisions], [woa.REOPENED])
        self.assertEqual(client.sent(), CLOSE_THEN_REOPEN[:3])

    def test_a_close_with_no_reply_since_stands(self):
        after = {1: [labeled(), commented("maintainer", DUE)]}
        client = ChangingClient([issue(1)], {1: [labeled()]}, after)
        decisions, _ = self.run_tool(client)
        self.assertEqual([d.action for d in decisions], [woa.CLOSE])
        self.assertEqual(
            [c[0] for c in client.calls if c[0] not in ("list", "listed")],
            ["timeline", "POST", "PATCH", "timeline"],
        )

    def test_a_failed_check_after_the_close_says_it_closed(self):
        class SecondReadFails(FakeClient):
            def paginate(self, path, params):
                closed = any(c[0] == "PATCH" for c in self.calls)
                if path.endswith("/timeline") and closed:
                    raise woa.urllib.error.URLError("timed out")
                return super().paginate(path, params)

        decisions, out = self.run_tool(SecondReadFails([issue(1)], {1: [labeled()]}))
        self.assertEqual([d.action for d in decisions], [woa.FAILED])
        self.assertIn(
            "#1: Failed: closed, but checking for a late reply failed: "
            "<urlopen error timed out>\n",
            out,
        )


class HelperTest(unittest.TestCase):
    def test_login_of_tolerates_missing_records(self):
        for user in (None, {}, {"login": None}):
            with self.subTest(user):
                self.assertEqual(woa.login_of(user), "")
        self.assertEqual(woa.login_of({"login": "Octo"}), "octo")

    def test_label_applied_at_takes_the_latest_whatever_the_order(self):
        later = LABELED_AT + timedelta(days=1)
        self.assertEqual(woa.label_applied_at([labeled(later), labeled()]), later)

    def test_close_message_invites_the_reporter_to_reply(self):
        self.assertIn(f"{woa.WAIT.days} days", woa.CLOSE_MESSAGE)
        self.assertIn("If you opened it", woa.CLOSE_MESSAGE)
        self.assertIn("add a comment", woa.CLOSE_MESSAGE)
        self.assertIn("reopen", woa.CLOSE_MESSAGE)

    def test_close_message_ends_with_a_hidden_marker(self):
        self.assertTrue(woa.CLOSE_MESSAGE.endswith("\n\n" + woa.CLOSE_MARKER))
        self.assertRegex(woa.CLOSE_MARKER, r"^<!-- \S+ -->$")

    def test_the_reply_job_reopens_only_on_the_marker(self):
        self.assertIn(f'contains("{woa.CLOSE_MARKER}")', workflow_text())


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

    def test_paginate_follows_next_links(self):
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
                "https://api.example/items?labels=waiting+on+author",
                "https://api.example/next?page=2",
            ],
        )
        request = op.call_args_list[0].args[0]
        self.assertEqual(request.get_header("Authorization"), "Bearer secret")
        self.assertEqual(request.get_header("Accept"), "application/vnd.github+json")
        self.assertEqual(request.get_header("X-github-api-version"), "2022-11-28")
        self.assertEqual(op.call_args_list[0].kwargs["timeout"], 30)

    def test_paginate_reads_a_single_page_without_a_link_header(self):
        with mock.patch.object(
            woa.urllib.request, "urlopen", return_value=FakeResponse(b'[{"number": 1}]')
        ) as op:
            got = list(self.client.paginate("/i", {"per_page": "100"}))
        self.assertEqual(got, [{"number": 1}])
        self.assertEqual(op.call_count, 1)

    def test_paginate_finds_next_among_other_links(self):
        pages = [
            FakeResponse(b"[1]", '<https://api.example/i?page=2>; rel="next"'),
            FakeResponse(
                b"[2]",
                '<https://api.example/i?page=1>; rel="prev", '
                '<https://api.example/i?page=3>; rel="next", '
                '<https://api.example/i?page=3>; rel="last", '
                '<https://api.example/i?page=1>; rel="first"',
            ),
            FakeResponse(b"[3]", '<https://api.example/i?page=2>; rel="prev"'),
        ]
        with mock.patch.object(woa.urllib.request, "urlopen", side_effect=pages) as op:
            got = list(self.client.paginate("/i", {"per_page": "1"}))
        self.assertEqual(got, [1, 2, 3])
        self.assertEqual(
            [c.args[0].full_url for c in op.call_args_list],
            [
                "https://api.example/i?per_page=1",
                "https://api.example/i?page=2",
                "https://api.example/i?page=3",
            ],
        )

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
        self.assertEqual(client.headers["Authorization"], "Bearer t")
        self.assertFalse(dry_run)
        self.assertEqual(now.tzinfo, timezone.utc)
        self.assertLess(abs(now - datetime.now(timezone.utc)), timedelta(minutes=1))
        self.assertIn("### Open issues labeled `waiting on author`", out)

    def test_a_failed_issue_fails_the_run_after_the_summary(self):
        failed = [woa.Decision(1, woa.FAILED, "HTTP Error 502")]
        env = {"GITHUB_REPOSITORY": "o/r", "GITHUB_TOKEN": "t"}
        with mock.patch.object(woa, "run", return_value=failed):
            with (
                mock.patch.dict(os.environ, env, clear=True),
                contextlib.redirect_stdout(io.StringIO()) as out,
            ):
                code = woa.main([])
        self.assertEqual(code, 1)
        self.assertIn("| #1 | Failed | HTTP Error 502 |", out.getvalue())


if __name__ == "__main__":
    unittest.main()
