# SPDX-FileCopyrightText: Copyright (c) 2026, NVIDIA CORPORATION & AFFILIATES. All rights reserved.
# SPDX-License-Identifier: Apache-2.0

import contextlib
import copy
import dataclasses
import io
import json
import os
import sys
import tempfile
import tomllib
import unittest
from datetime import datetime, timedelta, timezone
from pathlib import Path
from unittest import mock
from zoneinfo import ZoneInfo

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))

import sla_digest as sd  # noqa: E402

PT = ZoneInfo("America/Los_Angeles")

RAW_CONFIG = {
    "timezone": "America/Los_Angeles",
    "business_days": ["Mon", "Tue", "Wed", "Thu", "Fri"],
    "maintainers": {
        "associations": ["OWNER", "MEMBER", "COLLABORATOR"],
        "users": ["Outside-Maintainer", "Team-Dev"],
        "ignore_comment_patterns": [r"^\s*/ok to test\b"],
    },
    "pr_first_response": {"duration": 4, "unit": "business_days", "due_soon": 1},
    "issue_priority": {
        "field": "Priority",
        "levels": {
            "Urgent/High": ["Urgent", "High"],
            "Medium": ["Medium"],
            "Low": ["Low"],
        },
        "duration": 7,
        "unit": "calendar_days",
        "due_soon": 2,
    },
    "issue_fix": {
        "clock_starts": "priority_set",
        "targets": {
            "Urgent/High": {"duration": 30, "unit": "calendar_days", "due_soon": 7},
            "Medium": {
                "duration": 6,
                "unit": "months",
                "due_soon": 30,
                "due_soon_unit": "calendar_days",
            },
        },
    },
    "digest": {"title": "Test Repo", "max_items_per_section": 25},
}


def config(**overrides) -> sd.Config:
    raw = copy.deepcopy(RAW_CONFIG)
    for key, value in overrides.items():
        raw[key] = value
    return sd.parse_config(raw)


def pt(*args: int) -> datetime:
    return datetime(*args, tzinfo=PT)


def iso(dt: datetime) -> str:
    return dt.astimezone(timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ")


def user(login: str, bot: bool = False) -> dict:
    return {"login": login, "type": "Bot" if bot else "User"}


def comment(
    login: str,
    at: datetime,
    association: str = "MEMBER",
    body: str = "lgtm",
    bot: bool = False,
) -> dict:
    return {
        "event": "commented",
        "created_at": iso(at),
        "user": user(login, bot),
        "author_association": association,
        "body": body,
    }


def review(login: str, at: datetime, state: str, association: str = "MEMBER") -> dict:
    return {
        "event": "reviewed",
        "submitted_at": iso(at),
        "user": user(login),
        "author_association": association,
        "state": state,
        "body": "",
    }


def actor_event(event: str, login: str, at: datetime, **extra) -> dict:
    return {"event": event, "created_at": iso(at), "actor": user(login), **extra}


def field_changed(at: datetime) -> dict:
    return actor_event("issue_field_changed", "maint", at)


def priority_field(value: str, name: str = "Priority") -> list[dict]:
    return [
        {
            "issue_field_name": name,
            "data_type": "single_select",
            "single_select_option": {"name": value},
        }
    ]


def xref(
    number: int,
    at: datetime,
    state: str = "open",
    merged: bool = False,
    author: str = "dev",
    repo: str = "o/r",
    comments: int = 2,
) -> dict:
    return {
        "event": "cross-referenced",
        "created_at": iso(at),
        "source": {
            "type": "issue",
            "issue": {
                "number": number,
                "html_url": f"https://github.com/{repo}/pull/{number}",
                "state": state,
                "draft": False,
                "comments": comments,
                "updated_at": iso(at),
                "user": user(author),
                "repository": {"full_name": repo},
                "pull_request": {"merged_at": iso(at) if merged else None},
            },
        },
    }


def pr(number: int = 1, opened: datetime = pt(2026, 11, 16, 10), **extra) -> dict:
    return {
        "number": number,
        "html_url": f"https://github.com/o/r/pull/{number}",
        "title": f"feat: change {number}",
        "created_at": iso(opened),
        "user": user("author"),
        "draft": False,
        "requested_reviewers": [user("rev")],
        "requested_teams": [],
        "assignees": [],
        **extra,
    }


def issue(
    number: int = 10, opened: datetime = pt(2026, 11, 10, 10), priority="", **extra
) -> dict:
    return {
        "number": number,
        "html_url": f"https://github.com/o/r/issues/{number}",
        "title": f"[Bug]: problem {number}",
        "created_at": iso(opened),
        "user": user("reporter"),
        "labels": [],
        "assignees": [],
        "issue_field_values": priority_field(priority) if priority else [],
        **extra,
    }


def evaluate_pr(
    p: dict, events: list[dict], now: datetime, cfg: sd.Config | None = None
):
    return sd.evaluate_pr(p, sd.parse_timeline(events, "o/r"), cfg or config(), now)


def evaluate_issue(
    i: dict, events: list[dict], now: datetime, cfg: sd.Config | None = None
):
    return sd.evaluate_issue(i, sd.parse_timeline(events, "o/r"), cfg or config(), now)


class CalendarTest(unittest.TestCase):
    def setUp(self):
        self.cal = config().calendar

    def test_business_days_skip_weekends(self):
        self.assertEqual(
            self.cal.shift(pt(2026, 11, 16, 10), 4, "business_days"),
            pt(2026, 11, 20, 10),
        )
        self.assertEqual(
            self.cal.shift(pt(2026, 11, 19, 10), 4, "business_days"),
            pt(2026, 11, 25, 10),
        )

    def test_weekend_start_counts_from_next_business_day(self):
        # Opened Saturday: Monday through Thursday are the four business days.
        self.assertEqual(
            self.cal.shift(pt(2026, 11, 14, 10), 4, "business_days"),
            pt(2026, 11, 20, 0),
        )

    def test_negative_shift(self):
        self.assertEqual(
            self.cal.shift(pt(2026, 11, 20, 10), -1, "business_days"),
            pt(2026, 11, 19, 10),
        )
        self.assertEqual(
            self.cal.shift(pt(2026, 11, 16, 10), -1, "business_days"),
            pt(2026, 11, 13, 10),
        )

    def test_months_clamp_to_month_end(self):
        self.assertEqual(
            self.cal.shift(pt(2027, 1, 31, 10), 1, "months"), pt(2027, 2, 28, 10)
        )
        self.assertEqual(
            self.cal.shift(pt(2026, 6, 1, 10), 6, "months"), pt(2026, 12, 1, 10)
        )


class PullRequestTest(unittest.TestCase):
    def test_unanswered_pr_is_queued_with_its_deadline(self):
        q = evaluate_pr(pr(), [], pt(2026, 11, 18, 11))
        self.assertEqual(q.missing, sd.NO_REPLY)
        self.assertEqual(q.due, pt(2026, 11, 20, 10))
        self.assertEqual(q.status, "")
        self.assertEqual((q.owner, q.author), ("none", "author"))

    def test_status_tracks_the_deadline(self):
        self.assertEqual(
            evaluate_pr(pr(), [], pt(2026, 11, 19, 11)).status, sd.DUE_SOON
        )
        self.assertEqual(
            evaluate_pr(pr(), [], pt(2026, 11, 23, 11)).status, sd.BREACHED
        )

    def test_owner_is_the_assignees(self):
        p = pr(assignees=[user("a"), user("b")])
        self.assertEqual(evaluate_pr(p, [], pt(2026, 11, 18)).owner, "a, b")

    def test_non_responses_do_not_stop_the_clock(self):
        events = [
            comment("copy-pr-bot[bot]", pt(2026, 11, 16, 11), "NONE", bot=True),
            comment("coderabbitai", pt(2026, 11, 16, 11), "NONE", bot=True),
            comment("author", pt(2026, 11, 16, 12), "MEMBER"),
            comment("maint", pt(2026, 11, 16, 13), "MEMBER", body="/ok to test abc123"),
            comment("drive-by", pt(2026, 11, 16, 14), "NONE"),
        ]
        self.assertEqual(
            evaluate_pr(pr(), events, pt(2026, 11, 23, 11)).missing, sd.NO_REPLY
        )

    def test_maintainer_comment_or_review_is_a_response(self):
        now = pt(2026, 11, 23, 11)
        self.assertIsNone(
            evaluate_pr(pr(), [comment("maint", pt(2026, 11, 17, 9))], now)
        )
        self.assertIsNone(
            evaluate_pr(pr(), [review("maint", pt(2026, 11, 17, 9), "commented")], now)
        )

    def test_listed_user_counts_regardless_of_association(self):
        events = [comment("outside-maintainer", pt(2026, 11, 17, 9), "NONE")]
        self.assertIsNone(evaluate_pr(pr(), events, pt(2026, 11, 23, 11)))

    def test_drafts_are_excluded(self):
        self.assertIsNone(evaluate_pr(pr(draft=True), [], pt(2026, 11, 30, 11)))

    def test_clock_starts_when_marked_ready(self):
        p = pr(opened=pt(2026, 11, 2, 10))
        events = [actor_event("ready_for_review", "author", pt(2026, 11, 19, 10))]
        q = evaluate_pr(p, events, pt(2026, 11, 20, 11))
        self.assertEqual(
            (q.entered, q.due), (pt(2026, 11, 19, 10), pt(2026, 11, 25, 10))
        )

    def test_draft_replies_are_not_a_first_reply(self):
        p = pr(opened=pt(2026, 11, 2, 10))
        events = [
            comment("maint", pt(2026, 11, 3, 10)),
            actor_event("ready_for_review", "author", pt(2026, 11, 19, 10)),
        ]
        q = evaluate_pr(p, events, pt(2026, 11, 20, 11))
        self.assertEqual(
            (q.missing, q.entered, q.due),
            (sd.NO_REPLY, pt(2026, 11, 19, 10), pt(2026, 11, 25, 10)),
        )
        events.append(comment("maint", pt(2026, 11, 20, 9)))
        self.assertIsNone(evaluate_pr(p, events, pt(2026, 11, 20, 11)))

    def test_team_prs_have_the_same_deadline(self):
        for author, teammate in (
            ("outside-maintainer", "Team-Dev"),
            ("Team-Dev", "outside-maintainer"),
        ):
            with self.subTest(author):
                p = pr(user=user(author))
                q = evaluate_pr(p, [], pt(2026, 11, 23, 11))
                self.assertEqual(
                    (q.missing, q.due, q.status),
                    (sd.NO_REPLY, pt(2026, 11, 20, 10), sd.BREACHED),
                )
                other = [comment(teammate, pt(2026, 11, 17, 9), "NONE")]
                self.assertIsNone(evaluate_pr(p, other, pt(2026, 11, 23, 11)))

    def test_authors_own_replies_never_count(self):
        for author in ("author", "Team-Dev"):
            own = [
                comment(author.upper(), pt(2026, 11, 17, 9), "MEMBER"),
                comment(author, pt(2026, 11, 17, 10), "MEMBER", "@coderabbitai review"),
                review(author, pt(2026, 11, 17, 11), "commented"),
            ]
            with self.subTest(author):
                q = evaluate_pr(pr(user=user(author)), own, pt(2026, 11, 23, 11))
                self.assertEqual(q.missing, sd.NO_REPLY)
                q, _ = evaluate_issue(issue(user=user(author)), own, pt(2026, 11, 18))
                self.assertTrue(q.no_reply)
                _, p = evaluate_issue(
                    issue(user=user(author), priority="Medium"),
                    own,
                    pt(2026, 11, 18),
                )
                self.assertIsNone(p.last_reply)


class IssueTest(unittest.TestCase):
    def test_unprioritized_issue_is_queued(self):
        q, p = evaluate_issue(issue(), [], pt(2026, 11, 12, 11))
        self.assertIsNone(p)
        self.assertEqual(q.missing, sd.NO_PRIORITY)
        self.assertEqual(q.due, pt(2026, 11, 17, 10))
        self.assertEqual(q.status, "")
        self.assertEqual(
            evaluate_issue(issue(), [], pt(2026, 11, 15, 11))[0].status, sd.DUE_SOON
        )
        self.assertEqual(
            evaluate_issue(issue(), [], pt(2026, 11, 17, 11))[0].status, sd.BREACHED
        )

    def test_unprioritized_issue_without_a_reply_is_flagged(self):
        now = pt(2026, 11, 12, 11)
        q, _ = evaluate_issue(issue(), [comment("reporter", pt(2026, 11, 11))], now)
        self.assertTrue(q.no_reply)
        self.assertEqual(sd.waiting_for(q), "Priority + first reply")
        self.assertIn(
            "No priority · No maintainer reply", sd.queue_line(q, report(), sd.MARKDOWN)
        )
        replied, _ = evaluate_issue(issue(), [comment("maint", pt(2026, 11, 11))], now)
        self.assertFalse(replied.no_reply)
        self.assertEqual(sd.waiting_for(replied), "Priority")
        unknown, _ = evaluate_issue(issue(priority="Someday"), [], now)
        self.assertEqual(sd.waiting_for(unknown), "Fix priority + first reply")

    def test_team_issues_have_the_same_deadlines(self):
        for login in ("outside-maintainer", "Team-Dev"):
            with self.subTest(login):
                q, _ = evaluate_issue(issue(user=user(login)), [], pt(2026, 11, 20, 11))
                self.assertEqual(q.missing, sd.NO_PRIORITY)
                self.assertEqual(q.due, pt(2026, 11, 17, 10))
                self.assertEqual(q.status, sd.BREACHED)
                self.assertTrue(q.no_reply)

    def test_low_has_no_fix_commitment(self):
        self.assertEqual(
            evaluate_issue(issue(priority="Low"), [], pt(2027, 6, 1)), (None, None)
        )

    def test_fix_clock_starts_when_the_priority_is_set(self):
        i = issue(opened=pt(2026, 9, 1, 10), priority="High")
        events = [
            actor_event("issue_field_added", "maint", pt(2026, 9, 20, 10)),
            field_changed(pt(2026, 10, 1, 10)),
            comment("maint", pt(2026, 10, 2, 9)),
            comment("reporter", pt(2026, 10, 3, 9)),
        ]
        q, p = evaluate_issue(i, events, pt(2026, 11, 17, 11))
        self.assertIsNone(q)
        self.assertEqual(p.priority, "Urgent/High")
        self.assertEqual(p.set_at, pt(2026, 10, 1, 10))
        self.assertEqual(p.due, pt(2026, 10, 31, 10))
        self.assertEqual(p.status, sd.BREACHED)
        self.assertEqual(p.last_reply, pt(2026, 10, 2, 9))

    def test_field_values_share_a_level(self):
        for value in ("Urgent", "High"):
            with self.subTest(value):
                _, p = evaluate_issue(issue(priority=value), [], pt(2026, 11, 12))
                self.assertEqual(p.priority, "Urgent/High")
        _, p = evaluate_issue(issue(priority="Medium"), [], pt(2026, 11, 12))
        self.assertEqual(p.priority, "Medium")

    def test_labels_and_other_fields_are_not_a_priority(self):
        labeled = issue(labels=[{"name": "priority/P0"}])
        other = issue(issue_field_values=priority_field("High", name="Effort"))
        for i in (labeled, other):
            q, _ = evaluate_issue(i, [], pt(2026, 11, 12))
            self.assertEqual(q.missing, sd.NO_PRIORITY)

    def test_unknown_field_value_is_misprioritized(self):
        i = issue(priority="Someday")
        q, p = evaluate_issue(i, [], pt(2026, 11, 12, 11))
        self.assertIsNone(p)
        self.assertEqual(q.missing, "Misprioritized (Someday)")
        self.assertEqual(q.due, pt(2026, 11, 17, 10))
        row = cell_texts(tables(sd.to_slack(report([q]))["blocks"])[0]["rows"][1])
        self.assertEqual(row[3], "Fix priority + first reply")

    def test_fix_clock_can_start_when_opened(self):
        raw_fix = copy.deepcopy(RAW_CONFIG["issue_fix"])
        raw_fix["clock_starts"] = "opened"
        i = issue(opened=pt(2026, 9, 1, 10), priority="Urgent")
        events = [field_changed(pt(2026, 10, 1, 10))]
        cfg = config(issue_fix=raw_fix)
        _, p = evaluate_issue(i, events, pt(2026, 11, 17, 11), cfg)
        self.assertEqual(p.due, pt(2026, 10, 1, 10))

    def test_medium_months_with_day_warning(self):
        i = issue(opened=pt(2026, 5, 1, 10), priority="Medium")
        events = [field_changed(pt(2026, 6, 1, 10))]
        _, p = evaluate_issue(i, events, pt(2026, 11, 17, 11))
        self.assertEqual((p.due, p.status), (pt(2026, 12, 1, 10), sd.DUE_SOON))
        self.assertEqual(evaluate_issue(i, events, pt(2026, 10, 17, 11))[1].status, "")

    def test_linked_prs(self):
        events = [
            xref(5, pt(2026, 11, 11), state="closed", merged=True),
            xref(7, pt(2026, 11, 12), author="fixer"),
            xref(7, pt(2026, 11, 13), author="fixer", comments=4),
            xref(8, pt(2026, 11, 12), repo="other/repo"),
            {
                "event": "cross-referenced",
                "created_at": iso(pt(2026, 11, 12)),
                "source": {"type": "issue", "issue": {"number": 9, "state": "open"}},
            },
        ]
        q, _ = evaluate_issue(issue(), events, pt(2026, 11, 14))
        self.assertEqual([p.number for p in q.open_prs], [7])
        self.assertEqual(q.open_prs[0].comments, 4)
        self.assertEqual(q.owner, "fixer")

        i = issue(priority="Medium", assignees=[user("owner")])
        _, p = evaluate_issue(i, events, pt(2026, 11, 14))
        self.assertEqual(
            [(x.number, x.state) for x in p.linked], [(5, "merged"), (7, "open")]
        )
        self.assertEqual(p.owner, "owner")


def queued(n: int, due: datetime | None, entered: datetime, **extra) -> sd.QueueItem:
    return sd.QueueItem(
        ref=f"PR #{n}",
        url=f"https://github.com/o/r/pull/{n}",
        title=f"change {n}",
        author="author",
        owner="none",
        missing=sd.NO_REPLY,
        entered=entered,
        due=due,
        **extra,
    )


def prioritized(n: int, due: datetime, **extra) -> sd.PriorityItem:
    fields = dict(
        priority="Medium",
        ref=f"Issue #{n}",
        url=f"https://github.com/o/r/issues/{n}",
        title=f"problem {n}",
        owner="owner",
        set_at=pt(2026, 10, 27, 9),
        due=due,
        status="",
        last_reply=pt(2026, 10, 23, 9),
        linked=(),
    )
    fields.update(extra)
    return sd.PriorityItem(**fields)


def report(
    queue=(),
    priority=(),
    now=pt(2026, 11, 24, 9),
    cfg=None,
    activity=(),
    pr_counts=sd.PRCounts(awaiting=8, feedback=6),
) -> sd.Report:
    cfg = cfg or config()
    start, _, window = sd.activity_window(cfg.calendar, now)
    return sd.build_report(
        cfg,
        "o/r",
        now,
        start,
        window,
        [sd.IssuePriority(level=p) for p in ("Medium", "Low", "Low", None)],
        19,
        5,
        list(queue),
        list(priority),
        list(activity),
        pr_counts=pr_counts,
    )


FIX_URL = (
    "https://github.com/o/r/issues?q="
    "is%3Aissue+is%3Aopen+field.priority%3AUrgent%2CHigh%2CMedium"
)


def tables(blocks: list[dict]) -> list[dict]:
    return [b for b in blocks if b["type"] == "table"]


def cell_texts(row: list[dict]) -> list[str]:
    """A table row as text, with links written as `text <url>`."""

    def text(cell: dict) -> str:
        if cell["type"] == "raw_text":
            return cell["text"]
        parts = cell["elements"][0]["elements"]
        return "".join(
            f"{p['text']} <{p['url']}>" if p["type"] == "link" else p["text"]
            for p in parts
        )

    return [text(c) for c in row]


class ReportTest(unittest.TestCase):
    def test_all_clear(self):
        r = report()
        self.assertFalse(r.needs_attention)
        self.assertEqual(r.heading, "Test Repo daily digest: Tue Nov 24")
        self.assertIn(sd.ALL_CLEAR, sd.to_markdown(r))
        blocks = sd.to_slack(r)["blocks"]
        self.assertEqual(
            blocks[0]["text"]["text"], "📊 Test Repo — Daily Summary · Tue Nov 24"
        )
        self.assertEqual(blocks[1], {"type": "divider"})
        self.assertEqual(blocks[2]["text"]["text"], sd.ALL_CLEAR)
        self.assertIn("- Nothing needs action.", sd.to_markdown(r))
        self.assertIn("- No open issues with a fix deadline.", sd.to_markdown(r))

    def test_priority_queries(self):
        cfg = config()
        self.assertEqual(
            sd.field_query(cfg, ["Urgent/High"]), "field.priority:Urgent,High"
        )
        self.assertEqual(
            sd.field_query(cfg, sd.fix_levels(cfg)),
            "field.priority:Urgent,High,Medium",
        )
        self.assertEqual(sd.unset_query(cfg), "-field.priority:Urgent,High,Medium,Low")
        self.assertEqual(report().priority_query, "field.priority:Urgent,High,Medium")

    def test_far_off_priority_is_not_attention(self):
        self.assertFalse(
            report(priority=[prioritized(1, pt(2027, 4, 27, 9))]).needs_attention
        )
        due_soon = prioritized(1, pt(2026, 12, 1), status=sd.DUE_SOON)
        self.assertTrue(report(priority=[due_soon]).needs_attention)

    def test_open_now_and_summary(self):
        queue = [
            queued(1, pt(2026, 11, 20, 10), pt(2026, 11, 16), status=sd.BREACHED),
            queued(2, pt(2026, 11, 24, 17), pt(2026, 11, 18)),
            queued(3, pt(2026, 11, 27, 10), pt(2026, 11, 21)),
            queued(4, pt(2026, 11, 28, 10), pt(2026, 11, 22)),
            queued(5, None, pt(2026, 11, 22)),
        ]
        r = report(queue, [prioritized(9, pt(2026, 11, 26))])
        markdown = sd.to_markdown(r)
        issues = "https://github.com/o/r/issues?q=is%3Aissue+is%3Aopen"
        pulls = "https://github.com/o/r/pulls?q=is%3Apr+is%3Aopen"
        self.assertIn(
            f"- [Issues 4]({issues}) ("
            f"[Urgent/High 0]({issues}+field.priority%3AUrgent%2CHigh) · "
            f"[Medium 1]({issues}+field.priority%3AMedium) · "
            f"[Low 2]({issues}+field.priority%3ALow) · "
            f"[no priority 1]({issues}"
            "+-field.priority%3AUrgent%2CHigh%2CMedium%2CLow)) · "
            f"[PRs 19]({pulls}) ([5 drafts]({pulls}+is%3Adraft) · "
            f"[14 ready for review]({pulls}+-is%3Adraft): 8 awaiting first reply · "
            "6 with reviewer feedback) · Total 23",
            markdown,
        )
        self.assertIn(f"<{pulls}+is%3Adraft|5 drafts>", str(sd.to_slack(r)))

    def test_queue_order_and_new_items(self):
        queue = [
            queued(5, None, pt(2026, 11, 23, 12)),
            queued(3, pt(2026, 11, 27), pt(2026, 11, 23, 10)),
            queued(1, pt(2026, 11, 25), pt(2026, 11, 19)),
        ]
        r = report(queue)
        self.assertEqual([q.ref for q in r.queue], ["PR #1", "PR #3", "PR #5"])
        new = r.activity[-1]
        self.assertEqual(new.name, "New in queue")
        self.assertEqual([x.ref for x in new.items], ["PR #3", "PR #5"])
        self.assertEqual([q.new for q in r.queue], [False, True, True])
        rows = tables(sd.to_slack(r)["blocks"])[0]["rows"]
        self.assertEqual(
            [cell_texts(row)[1] for row in rows[1:3]],
            [
                "#1 <https://github.com/o/r/pull/1>",
                "🆕 #3 <https://github.com/o/r/pull/3>",
            ],
        )

    def test_since_last_report(self):
        merged = sd.Tally(
            "PRs merged",
            (sd.Ref("PR #300", "https://github.com/o/r/pull/300"),),
            3,
        )
        closed = sd.Tally("Issues closed", (), 0)
        markdown = sd.to_markdown(report(activity=[closed, merged]))
        self.assertIn(
            "### Last 24 hours (Mon Nov 23, 9:00 PST to Tue Nov 24, 9:00 PST)", markdown
        )
        self.assertIn(
            "- Issues closed 0 · PRs merged 3 · New in queue 0",
            markdown,
        )
        self.assertIn(
            "- PRs merged: [PR #300](https://github.com/o/r/pull/300), +2 more",
            markdown,
        )
        self.assertNotIn("Issues closed:", markdown)

    def test_slack_summary(self):
        def ref(kind: str, n: int) -> sd.Ref:
            page = "pull" if kind == "PR" else "issues"
            return sd.Ref(f"{kind} #{n}", f"https://github.com/o/r/{page}/{n}")

        closed = sd.Tally("Issues closed", (ref("Issue", 369),), 1)
        merged = sd.Tally("PRs merged", tuple(ref("PR", n) for n in range(1, 12)), 11)
        unmerged = sd.Tally("PRs closed without merging", (), 0)
        queue = [queued(7, None, pt(2026, 11, 23, 12))]
        r = report(queue, activity=[closed, merged, unmerged])
        blocks = sd.to_slack(r)["blocks"][1:]
        texts = [b["text"]["text"] for b in blocks if b["type"] == "section"]
        issues = "https://github.com/o/r/issues?q=is%3Aissue+is%3Aopen"
        pulls = "https://github.com/o/r/pulls?q=is%3Apr+is%3Aopen"
        self.assertEqual(
            texts[0],
            "*Open now: 23*\n"
            f"*<{issues}|4 issues>*  ·  "
            f"🔴 <{issues}+field.priority%3AUrgent%2CHigh|0 Urgent/High>  ·  "
            f"🟠 <{issues}+field.priority%3AMedium|1 Medium>  ·  "
            f"🟡 <{issues}+field.priority%3ALow|2 Low>  ·  "
            f"⚪ <{issues}+-field.priority%3AUrgent%2CHigh%2CMedium%2CLow"
            "|1 not prioritized>\n"
            f"*<{pulls}|19 PRs>*  ·  📝 <{pulls}+is%3Adraft|5 drafts>  ·  "
            f"👀 <{pulls}+-is%3Adraft|14 ready for review>",
        )
        self.assertEqual(
            texts[1],
            "*Last 24h* (Mon Nov 23 09:00 → Tue Nov 24 09:00 PST)\n"
            "✅ <https://github.com/o/r/issues?q=is%3Aissue+is%3Aclosed+closed%3A"
            "2026-11-23T09%3A00%3A00-08%3A00..2026-11-24T09%3A00%3A00-08%3A00"
            "|Closed issues 1>   "
            "🚀 <https://github.com/o/r/pulls?q=is%3Apr+is%3Amerged+merged%3A"
            "2026-11-23T09%3A00%3A00-08%3A00..2026-11-24T09%3A00%3A00-08%3A00"
            "|Merged PRs 11>   "
            "🆕 New in queue 1 (0 issues · 1 PR)",
        )

    def test_slack_summary_quiet_monday(self):
        r = report(now=pt(2026, 11, 30, 9))
        texts = [b["text"]["text"] for b in sd.to_slack(r)["blocks"] if "text" in b]
        activity = next(t for t in texts if t.startswith("*Since Friday*"))
        self.assertTrue(
            activity.startswith(
                "*Since Friday* (Fri Nov 27 09:00 → Mon Nov 30 09:00 PST)\n"
            )
        )
        self.assertIn("|Merged PRs 0>   🆕 New in queue 0 (0 issues · 0 PRs)", activity)

    def test_needs_action_line(self):
        linked = sd.LinkedPR(7, "https://github.com/o/r/pull/7", "dev", "open", 2, None)
        q = queued(
            1,
            pt(2026, 11, 20, 10),
            pt(2026, 11, 16),
            status=sd.BREACHED,
            open_prs=(linked,),
        )
        unprioritized = sd.QueueItem(
            "Issue #3",
            "u3",
            "idea",
            "lead",
            "none",
            sd.NO_PRIORITY,
            pt(2026, 11, 23),
            due=pt(2026, 11, 30),
        )
        blocks = sd.to_slack(report([q, unprioritized]))["blocks"]
        self.assertIn(sd.mrkdwn("*Needs action (2)*"), blocks)
        needs = tables(blocks)[0]
        self.assertEqual(needs["column_settings"], [{}, {}, {"is_wrapped": True}])
        self.assertEqual(
            [cell_texts(row) for row in needs["rows"]],
            [
                list(sd.QUEUE_HEADER),
                [
                    "PR",
                    "🔴 #1 <https://github.com/o/r/pull/1>",
                    "change 1",
                    "First reply",
                    "11-20",
                    "author",
                    "—",
                    "#7 <https://github.com/o/r/pull/7>",
                ],
                [
                    "Issue",
                    "#3 <u3>",
                    "idea",
                    "Priority",
                    "11-30",
                    "lead",
                    "—",
                    "—",
                ],
            ],
        )

    def test_priority_line(self):
        linked = tuple(
            sd.LinkedPR(n, f"u{n}", "dev", "merged", 1, pt(2026, 10, n))
            for n in range(1, 7)
        ) + (sd.LinkedPR(20, "u20", "dev", "open", 3, pt(2026, 9, 1)),)
        p = prioritized(226, pt(2027, 4, 27, 9), linked=linked)
        markdown = sd.to_markdown(report(priority=[p]))
        self.assertIn(
            "- Medium · [Issue #226](https://github.com/o/r/issues/226) problem 226 · "
            "owner: owner · priority set 10-27 · fix due 2027-04-27 (154 days left) · "
            "last team reply 10-23 · linked PRs: [PR #20](u20) (open, 3 comments, "
            "last activity 09-01), [PR #6](u6) (merged, 1 comment, last activity 10-06), "
            "[PR #5](u5) (merged, 1 comment, last activity 10-05), "
            "[PR #4](u4) (merged, 1 comment, last activity 10-04), "
            "[PR #3](u3) (merged, 1 comment, last activity 10-03), +2 more",
            markdown,
        )

    def test_priority_table(self):
        linked = (
            sd.LinkedPR(20, "u20", "dev", "open", 3, pt(2026, 9, 1)),
            sd.LinkedPR(5, "u5", "dev", "merged", 1, pt(2026, 10, 5)),
            sd.LinkedPR(6, "u6", "dev", "merged", 1, pt(2026, 10, 6)),
        )
        far = prioritized(226, pt(2027, 4, 27, 9), linked=linked)
        late = prioritized(3, pt(2026, 11, 21, 9), status=sd.BREACHED, last_reply=None)
        blocks = sd.to_slack(report(priority=[far, late]))["blocks"]
        self.assertIn(sd.mrkdwn("*Fix deadlines*"), blocks)
        self.assertIn(sd.mrkdwn(f"2 open · <{FIX_URL}|View issues>"), blocks)
        rows = [cell_texts(row) for row in tables(blocks)[-1]["rows"]]
        self.assertEqual(rows[0], list(sd.PRIORITY_HEADER))
        self.assertEqual(
            rows[1],
            [
                "🔴 Medium",
                "#3 <https://github.com/o/r/issues/3>",
                "problem 3",
                "owner",
                "11-21",
                "overdue 3d",
                "⚠️ none",
                "none",
            ],
        )
        self.assertEqual(
            rows[2],
            [
                "Medium",
                "#226 <https://github.com/o/r/issues/226>",
                "problem 226",
                "owner",
                "2027-04-27",
                "154",
                "10-23",
                "#20 <u20> · 2 merged",
            ],
        )

    def test_empty_tables(self):
        blocks = sd.to_slack(report())["blocks"]
        self.assertEqual(tables(blocks), [])
        self.assertIn(sd.mrkdwn("Nothing needs action."), blocks)
        self.assertIn(sd.mrkdwn("No open issues with a fix deadline."), blocks)

    def test_priority_due_within(self):
        cfg = config(digest=dict(RAW_CONFIG["digest"], priority_due_within=30))
        late = prioritized(3, pt(2026, 11, 21, 9), status=sd.BREACHED)
        edge = prioritized(1, pt(2026, 12, 24, 9))
        far = prioritized(2, pt(2026, 12, 25, 9))
        r = report(priority=[far, edge, late], cfg=cfg)
        self.assertEqual(r.priority_shown, (late, edge))

        blocks = sd.to_slack(r)["blocks"]
        self.assertIn(sd.mrkdwn("*Fix deadlines*"), blocks)
        self.assertIn(
            sd.mrkdwn(
                "1 overdue · 1 due within 30 calendar days · 1 due later · "
                f"<{FIX_URL}|View issues>"
            ),
            blocks,
        )
        rows = [cell_texts(row) for row in tables(blocks)[-1]["rows"]]
        self.assertEqual([row[1].split()[0] for row in rows[1:]], ["#3", "#1"])

        markdown = sd.to_markdown(r)
        self.assertIn(
            "### Fix deadlines\n"
            "- 1 overdue · 1 due within 30 calendar days · 1 due later · "
            f"[View issues]({FIX_URL})\n",
            markdown,
        )
        self.assertNotIn("Issue #2]", markdown)

    def test_overdue_is_not_counted_as_due_within(self):
        cfg = config(digest=dict(RAW_CONFIG["digest"], priority_due_within=30))
        late = [
            prioritized(n, pt(2026, 11, day, 9), status=sd.BREACHED)
            for n, day in ((3, 20), (4, 1))
        ]
        far = prioritized(2, pt(2027, 5, 25, 9))
        r = report(priority=[*late, far], cfg=cfg)
        self.assertEqual(
            sd.priority_summary(r, sd.MARKDOWN),
            "2 overdue · None due within 30 calendar days · 1 due later · "
            f"[View issues]({FIX_URL})",
        )

    def test_nothing_due_within(self):
        cfg = config(digest=dict(RAW_CONFIG["digest"], priority_due_within=7))
        far = prioritized(2, pt(2026, 12, 25, 9))
        r = report(priority=[far], cfg=cfg)
        self.assertFalse(r.needs_attention)
        blocks = sd.to_slack(r)["blocks"]
        summary = (
            f"None due within 7 calendar days · 1 due later · <{FIX_URL}|View issues>"
        )
        self.assertIn(sd.mrkdwn(summary), blocks)
        self.assertEqual(len(tables(blocks)), 0)
        self.assertIn(
            f"- None due within 7 calendar days · 1 due later · [View issues]({FIX_URL})",
            sd.to_markdown(r),
        )

        # A hidden issue that is already due soon still counts against all clear.
        r = report(priority=[dataclasses.replace(far, status=sd.DUE_SOON)], cfg=cfg)
        self.assertTrue(r.needs_attention)

    def test_priority_due_within_unit_is_calendar_days(self):
        digest = dict(RAW_CONFIG["digest"], priority_due_within=30)
        config(digest=dict(digest, priority_due_within_unit="calendar_days"))
        with self.assertRaises(sd.ConfigError):
            config(digest=dict(digest, priority_due_within_unit="business_days"))

    def test_priority_due_within_must_not_be_negative(self):
        with self.assertRaises(sd.ConfigError):
            config(digest=dict(RAW_CONFIG["digest"], priority_due_within=-1))

    def test_overdue_fix(self):
        r = report()
        self.assertEqual(
            sd.fix_due(prioritized(1, pt(2026, 11, 21, 9)), r),
            "fix due 11-21 (overdue by 3 days)",
        )
        self.assertEqual(
            sd.fix_due(prioritized(1, pt(2026, 11, 24, 8)), r),
            "fix due 11-24 (overdue)",
        )
        self.assertEqual(
            sd.fix_due(prioritized(1, pt(2026, 11, 25, 8)), r),
            "fix due 11-25 (1 day left)",
        )

    def test_sections_are_capped(self):
        raw_digest = dict(RAW_CONFIG["digest"], max_items_per_section=2)
        queue = [queued(n, pt(2026, 11, 25, n), pt(2026, 11, 19)) for n in range(1, 5)]
        markdown = sd.to_markdown(report(queue, cfg=config(digest=raw_digest)))
        self.assertIn("### Needs action (4)", markdown)
        self.assertIn("- …and 2 more", markdown)
        self.assertNotIn("PR #3]", markdown)

    def test_slack_tables_are_capped_with_links_to_the_rest(self):
        raw_digest = dict(RAW_CONFIG["digest"], max_items_per_section=2)
        queue = [queued(n, pt(2026, 11, 25, n), pt(2026, 11, 19)) for n in range(1, 5)]
        priority = [prioritized(n, pt(2027, 1, n)) for n in range(10, 13)]
        blocks = sd.to_slack(report(queue, priority, cfg=config(digest=raw_digest)))[
            "blocks"
        ]
        needs, fixes = tables(blocks)
        self.assertEqual(len(needs["rows"]), 3)
        self.assertEqual(len(fixes["rows"]), 3)
        texts = [b["text"]["text"] for b in blocks if b["type"] == "section"]
        self.assertIn(
            "…and 2 more. Full lists: "
            "<https://github.com/o/r/issues?q=is%3Aissue+is%3Aopen|open issues> · "
            "<https://github.com/o/r/pulls?q=is%3Apr+is%3Aopen|open PRs>",
            texts,
        )
        self.assertIn("…and 1 more not shown.", texts)

    def test_slack_stays_under_its_limits(self):
        queue = [
            sd.QueueItem(
                ref=f"PR #{n}",
                url=f"https://github.com/o/r/pull/{n}",
                title="<!channel> & " + "x" * 200,
                author="a" * 39,
                owner="none",
                missing=sd.NO_REPLY,
                entered=pt(2026, 11, 19),
            )
            for n in range(1, 120)
        ]
        payload = sd.to_slack(
            report(
                queue,
                cfg=config(digest={"max_items_per_section": 100}),
            )
        )
        blocks = payload["blocks"]
        texts = [b["text"]["text"] for b in blocks if b["type"] == "section"]
        self.assertTrue(all(len(t) <= 3000 for t in texts))
        self.assertFalse(any("<!channel>" in t for t in texts))
        self.assertLessEqual(len(blocks), 50)
        self.assertLessEqual(sd.table_chars(blocks), sd.SLACK_TABLE_LIMIT)
        self.assertLessEqual(len(tables(blocks)[0]["rows"]), 100)

    def test_slack_tables_stay_under_the_row_limit(self):
        queue = [queued(n, None, pt(2026, 11, 19)) for n in range(1, 121)]
        priority = [prioritized(n, pt(2027, 1, 1)) for n in range(200, 320)]
        r = report(queue, priority, cfg=config(digest={"max_items_per_section": 100}))
        blocks = sd.table_blocks(r, r.max_items)
        needs, fixes = tables(blocks)
        self.assertEqual((len(needs["rows"]), len(fixes["rows"])), (100, 100))
        texts = [b["text"]["text"] for b in blocks if b["type"] == "section"]
        self.assertEqual(sum(t.startswith("…and 21 more") for t in texts), 2)

    def test_markdown_escapes_titles(self):
        q = sd.QueueItem(
            "PR #1", "u", "[x] <b>", "a", "none", sd.NO_REPLY, pt(2026, 11, 19)
        )
        self.assertIn("[PR #1](u) \\[x\\] &lt;b&gt;", sd.to_markdown(report([q])))

    def test_activity_window_is_the_last_24_hours_on_weekdays(self):
        cal = config().calendar
        start, end, label = sd.activity_window(cal, pt(2026, 11, 19, 9, 0, 41))
        self.assertEqual(
            (start, end), (pt(2026, 11, 18, 9, 0, 41), pt(2026, 11, 19, 9, 0, 41))
        )
        self.assertEqual(
            label, "Last 24 hours (Wed Nov 18, 9:00 PST to Thu Nov 19, 9:00 PST)"
        )

    def test_activity_window_on_monday_covers_the_weekend(self):
        start, _, label = sd.activity_window(config().calendar, pt(2026, 11, 23, 9))
        self.assertEqual(start, pt(2026, 11, 20, 9))
        self.assertEqual(
            label, "Since Friday (Fri Nov 20, 9:00 PST to Mon Nov 23, 9:00 PST)"
        )

    def test_activity_window_for_weekend_manual_runs(self):
        cal = config().calendar
        start, _, label = sd.activity_window(cal, pt(2026, 11, 21, 14))
        self.assertEqual(start, pt(2026, 11, 20, 14))
        self.assertTrue(label.startswith("Last 24 hours"))
        start, _, label = sd.activity_window(cal, pt(2026, 11, 22, 14))
        self.assertEqual(start, pt(2026, 11, 20, 14))
        self.assertTrue(label.startswith("Since Friday"))

    def test_activity_window_across_daylight_saving(self):
        # Clocks went back on Sun Nov 1, 2026; Friday 9:00 PDT is still the start.
        start, _, label = sd.activity_window(config().calendar, pt(2026, 11, 2, 9))
        self.assertEqual(start, pt(2026, 10, 30, 9))
        self.assertEqual(
            label, "Since Friday (Fri Oct 30, 9:00 PDT to Mon Nov 2, 9:00 PST)"
        )

    def test_activity_window_drops_fractional_seconds(self):
        now = datetime(2026, 11, 19, 17, 0, 41, 123456, tzinfo=timezone.utc)
        start, end, _ = sd.activity_window(config().calendar, now)
        self.assertEqual((start.microsecond, end.microsecond), (0, 0))


def search_item(n: int, pr: bool = True) -> dict:
    return {
        "number": n,
        "html_url": f"https://github.com/o/r/{'pull' if pr else 'issues'}/{n}",
        **({"pull_request": {}} if pr else {}),
    }


class FakeClient:
    def __init__(self, pulls, issues, timelines, results=None, reviews=None):
        self.pulls = pulls
        self.issues = issues
        self.timelines = timelines
        self.results = results or {}
        self.reviews = reviews or {}
        self.timeline_requests = []
        self.review_requests = []
        self.searches = []

    def paginate(self, path, params):
        if path.endswith("/pulls"):
            return iter(self.pulls)
        if path.endswith("/issues"):
            return iter(self.issues)
        number = int(path.split("/")[-2])
        if path.endswith("/reviews"):
            self.review_requests.append(number)
            return iter(self.reviews.get(number, []))
        self.timeline_requests.append(number)
        return iter(self.timelines.get(number, []))

    def search(self, query, limit):
        self.searches.append((query, limit))
        for key, items in self.results.items():
            if key in query:
                return items[:limit], len(items)
        return [], 0

    def matches(self, query):
        self.searches.append((query, None))
        return self.matched.get(query)

    matched: dict = {}


class CollectTest(unittest.TestCase):
    def test_collect(self):
        now = pt(2026, 11, 23, 11)
        client = FakeClient(
            pulls=[pr(1, opened=pt(2026, 11, 21)), pr(2, draft=True), pr(3)],
            issues=[
                issue(10),
                issue(11, pt(2026, 9, 1, 10), "Urgent"),
                issue(12, priority="Low"),
                {**issue(1), "pull_request": {}},
            ],
            timelines={
                3: [comment("maint", pt(2026, 11, 21))],
                11: [field_changed(pt(2026, 10, 1, 10))],
                12: [field_changed(pt(2026, 11, 22))],
            },
            results={"is:merged": [search_item(300), search_item(301)]},
        )
        client.matched = {"repo:o/r is:pr is:open 1": {1}}
        r = sd.collect(client, "o/r", config(), now)
        self.assertEqual(
            r.new_links, (("PR", "https://github.com/o/r/pulls?q=is%3Apr+is%3Aopen+1"),)
        )
        self.assertIn(
            "(0 issues · <https://github.com/o/r/pulls?q=is%3Apr+is%3Aopen+1|1 PR>)",
            str(sd.to_slack(r)),
        )
        client.matched = {"repo:o/r is:pr is:open 1": {1, 99}}
        self.assertEqual(sd.collect(client, "o/r", config(), now).new_links, ())
        client.timeline_requests.clear()
        client.searches.clear()
        r = sd.collect(client, "o/r", config(), now)

        self.assertEqual(client.timeline_requests, [1, 3, 10, 11, 12])
        self.assertEqual(
            client.searches[1],
            (
                "repo:o/r is:pr is:merged "
                "merged:2026-11-20T11:00:00-08:00..2026-11-23T11:00:00-08:00",
                25,
            ),
        )
        self.assertEqual((r.open_prs, r.drafts), (3, 1))
        self.assertEqual(r.pr_counts, sd.PRCounts(awaiting=1, feedback=1))
        self.assertEqual(
            [(name, n) for name, n, _ in r.issue_counts],
            [("Urgent/High", 1), ("Medium", 0), ("Low", 1), ("no priority", 1)],
        )
        self.assertEqual([q.ref for q in r.queue], ["Issue #10", "PR #1"])
        self.assertEqual([p.ref for p in r.priority], ["Issue #11"])
        tallies = {t.name: [x.ref for x in t.items] for t in r.activity}
        self.assertEqual(
            tallies,
            {
                "Issues closed": [],
                "PRs merged": ["PR #300", "PR #301"],
                "PRs closed without merging": [],
                "New in queue": ["PR #1"],
            },
        )

    def test_thread_reply_reviews_count_as_replies(self):
        def api_review(review_id: int, login: str) -> dict:
            r = review(login, pt(2026, 11, 17, 9), "COMMENTED")
            return {k: v for k, v in r.items() if k != "event"} | {"id": review_id}

        client = FakeClient(
            pulls=[pr(1), pr(2), pr(3)],
            issues=[],
            timelines={
                2: [{**review("maint", pt(2026, 11, 17, 9), "commented"), "id": 7}]
            },
            reviews={1: [api_review(5, "maint")], 2: [api_review(7, "maint")]},
        )
        r = sd.collect(client, "o/r", config(), pt(2026, 11, 23, 11))
        self.assertEqual(client.review_requests, [1, 2, 3])
        self.assertEqual([q.ref for q in r.queue], ["PR #3"])
        self.assertEqual(r.pr_counts, sd.PRCounts(awaiting=1, feedback=2))

    def test_merged_links(self):
        def linked(n: int, state: str) -> sd.LinkedPR:
            return sd.LinkedPR(
                n, f"https://github.com/o/r/pull/{n}", "dev", state, 0, None
            )

        rows = [
            prioritized(1, pt(2027, 1, 1), linked=(linked(5, "merged"),)),
            prioritized(
                2,
                pt(2027, 1, 2),
                linked=(linked(7, "open"), linked(9, "merged"), linked(8, "merged")),
            ),
            prioritized(
                3, pt(2027, 1, 3), linked=(linked(4, "merged"), linked(6, "merged"))
            ),
            prioritized(4, pt(2027, 1, 4), linked=(linked(7, "open"),)),
        ]
        client = FakeClient([], [], {})
        client.matched = {
            "repo:o/r is:pr is:merged 8 9": {8, 9},
            "repo:o/r is:pr is:merged 4 6": {4, 6, 99},
        }
        r = report(priority=rows)
        merged = "https://github.com/o/r/pulls?q=is%3Apr+is%3Amerged+8+9"
        self.assertEqual(
            sd.merged_links(client, "o/r", r),
            (
                ("Issue #1", "https://github.com/o/r/pull/5"),
                ("Issue #2", merged),
                ("Issue #3", "https://github.com/o/r/issues/3"),
            ),
        )
        r = dataclasses.replace(r, merged_links=sd.merged_links(client, "o/r", r))
        cells = [
            cell_texts(row)[-1]
            for row in tables(sd.to_slack(r)["blocks"])[-1]["rows"][1:]
        ]
        self.assertEqual(
            cells,
            [
                "1 merged <https://github.com/o/r/pull/5>",
                f"#7 <https://github.com/o/r/pull/7> · 2 merged <{merged}>",
                "2 merged <https://github.com/o/r/issues/3>",
                "#7 <https://github.com/o/r/pull/7>",
            ],
        )

    def test_exempt_authors(self):
        maintainers = {
            **RAW_CONFIG["maintainers"],
            "exempt_authors": ["dependabot[bot]"],
        }
        cfg = config(maintainers=maintainers)
        bot = {"login": "dependabot[bot]", "type": "Bot"}
        client = FakeClient(
            pulls=[pr(1), pr(2, user=bot)],
            issues=[issue(10, user=bot)],
            timelines={},
        )
        r = sd.collect(client, "o/r", cfg, pt(2026, 11, 23, 11))
        self.assertEqual([q.ref for q in r.queue], ["PR #1"])
        self.assertEqual(client.timeline_requests, [1, 10])
        self.assertEqual(r.pr_counts, sd.PRCounts(awaiting=1, exempt=1))
        pulls = "https://github.com/o/r/pulls?q=is%3Apr+is%3Aopen"
        slack = str(sd.to_slack(r))
        self.assertIn(
            f"🤖 <{pulls}+-is%3Adraft+%28author%3Aapp%2Fdependabot%29|1 bot>", slack
        )
        self.assertIn(
            f"👀 <{pulls}+-is%3Adraft+-author%3Aapp%2Fdependabot|1 ready for review>",
            slack,
        )


def committed_config() -> Path:
    try:
        from python.runfiles import runfiles

        path = runfiles.Create().Rlocation("_main/.github/sla.toml")
    except ImportError:
        path = None
    return Path(path or Path(__file__).resolve().parents[2] / ".github" / "sla.toml")


class FakeSlack:
    """Serves conversations.history in pages and records every post.

    A search bounded by `latest`, for last month's thread, gets `previous`.
    Started threads, pins, and unpins are kept, so one instance can serve
    several runs.
    """

    def __init__(
        self, pages=((),), bot_id="B1", pin_error="", previous=(), unpin_error=""
    ):
        self.pages = [list(p) for p in pages]
        self.bot_id = bot_id
        self.pin_error = pin_error
        self.previous = list(previous)
        self.unpin_error = unpin_error
        self.calls = []

    def call(self, method, payload, read=False):
        self.calls.append((method, dict(payload)))
        if method == "auth.test":
            return {"ok": True, "bot_id": self.bot_id}
        if method == "conversations.history" and "latest" in payload:
            return {"ok": True, "messages": self.previous}
        if method == "conversations.history":
            page = int(payload.get("cursor", 0))
            more = page + 1 < len(self.pages)
            return {
                "ok": True,
                "messages": self.pages[page],
                "response_metadata": {"next_cursor": str(page + 1) if more else ""},
            }
        if method == "chat.postMessage":
            ts = f"{len(self.calls)}.000100"
            if "thread_ts" not in payload:
                parent = {"ts": ts, "text": payload["text"], "bot_id": self.bot_id}
                self.pages[0].insert(0, parent)
            return {"ok": True, "ts": ts}
        if method == "pins.add":
            if self.pin_error:
                if isinstance(self.pin_error, Exception):
                    raise self.pin_error
                raise RuntimeError(f"Slack pins.add failed: {self.pin_error}")
            self._set_pinned(self.pages[0], payload, True)
            return {"ok": True}
        if method == "pins.remove":
            if self.unpin_error:
                if isinstance(self.unpin_error, Exception):
                    raise self.unpin_error
                raise RuntimeError(f"Slack pins.remove failed: {self.unpin_error}")
            self._set_pinned(self.previous, payload, False)
            return {"ok": True}
        raise AssertionError(method)

    @staticmethod
    def _set_pinned(messages, payload, pinned):
        for m in messages:
            if m["ts"] == payload["timestamp"]:
                others = [c for c in m.get("pinned_to", []) if c != payload["channel"]]
                m["pinned_to"] = others + [payload["channel"]] if pinned else others

    def posts(self):
        return [p for m, p in self.calls if m == "chat.postMessage"]

    def pins(self):
        return [p for m, p in self.calls if m == "pins.add"]

    def unpins(self):
        return [p for m, p in self.calls if m == "pins.remove"]

    def previous_searches(self):
        return [
            p for m, p in self.calls if m == "conversations.history" and "latest" in p
        ]


THREAD_DIGEST = {"thread_title": ":thread: HV Digest · {month}"}


class ThreadTest(unittest.TestCase):
    def setUp(self):
        self.cfg = config(digest=dict(RAW_CONFIG["digest"], **THREAD_DIGEST))
        self.now = pt(2026, 12, 7, 9)
        self.payload = {"text": "digest", "blocks": [{"type": "divider"}]}

    def test_title_uses_the_local_month(self):
        title, oldest = sd.thread_title(self.cfg, self.now)
        self.assertEqual(title, ":thread: HV Digest · December 2026")
        self.assertEqual(oldest, pt(2026, 12, 1))
        # 23:00 on Nov 30 in Los Angeles is already December in UTC.
        late = datetime(2026, 12, 1, 7, tzinfo=timezone.utc)
        self.assertEqual(
            sd.thread_title(self.cfg, late)[0], ":thread: HV Digest · November 2026"
        )

    def test_title_without_month_searches_all_history(self):
        cfg = config(digest=dict(RAW_CONFIG["digest"], thread_title="HV Digest"))
        self.assertEqual(sd.thread_title(cfg, self.now), ("HV Digest", None))
        slack = FakeSlack()
        sd.post_in_thread(slack, "C1", cfg, self.now, self.payload)
        history = [p for m, p in slack.calls if m == "conversations.history"]
        self.assertNotIn("oldest", history[0])

    def test_starts_the_thread_when_missing(self):
        slack = FakeSlack()
        started = sd.post_in_thread(slack, "C1", self.cfg, self.now, self.payload)
        self.assertTrue(started)
        history = [p for m, p in slack.calls if m == "conversations.history"]
        self.assertEqual(history[0]["oldest"], f"{pt(2026, 12, 1).timestamp():.6f}")
        parent, reply = slack.posts()
        self.assertEqual(
            parent, {"channel": "C1", "text": ":thread: HV Digest · December 2026"}
        )
        self.assertEqual(
            reply, {**self.payload, "channel": "C1", "thread_ts": "3.000100"}
        )
        self.assertEqual(slack.pins(), [{"channel": "C1", "timestamp": "3.000100"}])

    def test_replies_in_an_existing_thread(self):
        title = ":thread: HV Digest · December 2026"
        parent = {"ts": "9.1", "text": title, "bot_id": "B1", "pinned_to": ["C1"]}
        slack = FakeSlack([[parent]])
        started = sd.post_in_thread(slack, "C1", self.cfg, self.now, self.payload)
        self.assertFalse(started)
        self.assertEqual(
            slack.posts(), [{**self.payload, "channel": "C1", "thread_ts": "9.1"}]
        )
        self.assertEqual(slack.pins(), [])

    def test_pins_an_existing_thread_that_is_not_pinned(self):
        title = ":thread: HV Digest · December 2026"
        # Pinned somewhere else, which doesn't count for this channel.
        parent = {"ts": "9.1", "text": title, "bot_id": "B1", "pinned_to": ["C2"]}
        slack = FakeSlack([[parent]])
        self.assertFalse(
            sd.post_in_thread(slack, "C1", self.cfg, self.now, self.payload)
        )
        self.assertEqual(slack.pins(), [{"channel": "C1", "timestamp": "9.1"}])

    def test_already_pinned_is_not_a_warning(self):
        slack = FakeSlack(pin_error="already_pinned")
        with contextlib.redirect_stdout(io.StringIO()) as out:
            sd.post_in_thread(slack, "C1", self.cfg, self.now, self.payload)
        self.assertEqual(out.getvalue(), "")

    def test_a_failed_pin_warns_after_the_digest_is_posted(self):
        slack = FakeSlack(pin_error="missing_scope (needs pins:write)")
        with contextlib.redirect_stdout(io.StringIO()) as out:
            started = sd.post_in_thread(slack, "C1", self.cfg, self.now, self.payload)
        self.assertTrue(started)
        self.assertEqual(len(slack.posts()), 2)
        self.assertIn(
            "::warning::Couldn't pin the Slack thread: Slack pins.add failed: "
            "missing_scope (needs pins:write)",
            out.getvalue(),
        )

    def test_a_pin_timeout_or_rate_limit_warns_after_the_digest_is_posted(self):
        for error in (
            sd.urllib.error.HTTPError("u", 429, "Too Many Requests", {}, None),
            sd.urllib.error.URLError("timed out"),
            TimeoutError("The read operation timed out"),
        ):
            with self.subTest(type(error).__name__):
                slack = FakeSlack(pin_error=error)
                with contextlib.redirect_stdout(io.StringIO()) as out:
                    started = sd.post_in_thread(
                        slack, "C1", self.cfg, self.now, self.payload
                    )
                self.assertTrue(started)
                self.assertEqual(len(slack.posts()), 2)
                self.assertIn(
                    "::warning::Couldn't pin the Slack thread: ", out.getvalue()
                )

    def november(self, pinned=True):
        """This bot's November thread, pinned in C1 unless `pinned` is False."""
        title = ":thread: HV Digest · November 2026"
        thread = {"ts": "8.1", "text": title, "bot_id": "B1"}
        if pinned:
            thread["pinned_to"] = ["C1"]
        return [{"ts": "8.2", "text": title, "user": "U1", "pinned_to": ["C1"]}, thread]

    def test_a_new_thread_unpins_last_months(self):
        slack = FakeSlack(previous=self.november())
        self.assertTrue(
            sd.post_in_thread(slack, "C1", self.cfg, self.now, self.payload)
        )
        search = slack.previous_searches()[0]
        self.assertEqual(
            (search["oldest"], search["latest"]),
            (
                f"{pt(2026, 11, 1).timestamp():.6f}",
                f"{pt(2026, 12, 1).timestamp():.6f}",
            ),
        )
        self.assertEqual(slack.unpins(), [{"channel": "C1", "timestamp": "8.1"}])

    def test_no_unpin_when_last_months_thread_is_missing_or_unpinned(self):
        for previous in ((), self.november(pinned=False)):
            with self.subTest(len(previous)):
                slack = FakeSlack(previous=previous)
                sd.post_in_thread(slack, "C1", self.cfg, self.now, self.payload)
                self.assertEqual(len(slack.previous_searches()), 1)
                self.assertEqual(slack.unpins(), [])

    def test_replying_still_unpins_last_months_thread(self):
        december = ":thread: HV Digest · December 2026"
        parent = {"ts": "9.1", "text": december, "bot_id": "B1", "pinned_to": ["C1"]}
        slack = FakeSlack([[parent]], previous=self.november())
        self.assertFalse(
            sd.post_in_thread(slack, "C1", self.cfg, self.now, self.payload)
        )
        self.assertEqual(slack.unpins(), [{"channel": "C1", "timestamp": "8.1"}])

    def test_a_fixed_title_unpins_nothing(self):
        fixed = config(digest=dict(RAW_CONFIG["digest"], thread_title="HV Digest"))
        slack = FakeSlack(previous=self.november())
        sd.post_in_thread(slack, "C1", fixed, self.now, self.payload)
        self.assertEqual(slack.previous_searches(), [])
        self.assertEqual(slack.unpins(), [])

    def test_a_failed_unpin_is_retried_on_the_next_run(self):
        slack = FakeSlack(
            previous=self.november(),
            unpin_error=TimeoutError("The read operation timed out"),
        )
        with contextlib.redirect_stdout(io.StringIO()) as out:
            self.assertTrue(
                sd.post_in_thread(slack, "C1", self.cfg, self.now, self.payload)
            )
        self.assertIn(
            "::warning::Couldn't unpin last month's Slack thread", out.getvalue()
        )

        slack.unpin_error = ""
        tomorrow = self.now + timedelta(days=1)
        self.assertFalse(
            sd.post_in_thread(slack, "C1", self.cfg, tomorrow, self.payload)
        )
        self.assertEqual(len(slack.unpins()), 2)
        self.assertEqual(slack.previous[1]["pinned_to"], [])

        # Once it is unpinned, later runs only look.
        sd.post_in_thread(slack, "C1", self.cfg, tomorrow, self.payload)
        self.assertEqual(len(slack.unpins()), 2)

    def test_unpinning_warns_only_on_real_failures(self):
        for error, warns in (("no_pin", False), ("missing_scope", True)):
            with self.subTest(error):
                slack = FakeSlack(previous=self.november(), unpin_error=error)
                with contextlib.redirect_stdout(io.StringIO()) as out:
                    sd.post_in_thread(slack, "C1", self.cfg, self.now, self.payload)
                self.assertEqual(len(slack.posts()), 2)
                self.assertEqual(
                    "::warning::Couldn't unpin last month's Slack thread"
                    in out.getvalue(),
                    warns,
                )

    def test_ignores_the_title_from_anyone_else(self):
        title = ":thread: HV Digest · December 2026"
        others = [
            {"ts": "9.1", "text": title, "user": "U1"},
            {"ts": "9.2", "text": title, "bot_id": "B2"},
        ]
        slack = FakeSlack([others])
        self.assertTrue(
            sd.post_in_thread(slack, "C1", self.cfg, self.now, self.payload)
        )

    def test_search_follows_history_pages(self):
        title = ":thread: HV Digest · December 2026"
        slack = FakeSlack(
            [
                [{"ts": "1.1", "text": "other", "bot_id": "B1"}],
                [{"ts": "2.2", "text": title, "bot_id": "B1"}],
            ]
        )
        self.assertFalse(
            sd.post_in_thread(slack, "C1", self.cfg, self.now, self.payload)
        )
        self.assertEqual(slack.posts()[0]["thread_ts"], "2.2")

    def test_search_stops_after_the_page_limit(self):
        title = ":thread: HV Digest · December 2026"
        pages = [[]] * sd.THREAD_SEARCH_PAGES + [
            [{"ts": "2.2", "text": title, "bot_id": "B1"}]
        ]
        slack = FakeSlack(pages)
        self.assertTrue(
            sd.post_in_thread(slack, "C1", self.cfg, self.now, self.payload)
        )

    def test_title_is_matched_as_slack_stores_it(self):
        cfg = config(digest=dict(RAW_CONFIG["digest"], thread_title="Q&A <digest>"))
        slack = FakeSlack(
            [[{"ts": "9.1", "text": "Q&amp;A &lt;digest&gt;", "bot_id": "B1"}]]
        )
        self.assertFalse(sd.post_in_thread(slack, "C1", cfg, self.now, self.payload))

    def test_slack_errors_name_the_method_and_scope(self):
        body = io.BytesIO(
            b'{"ok": false, "error": "missing_scope", "needed": "channels:history"}'
        )
        with mock.patch.object(sd.urllib.request, "urlopen", return_value=body):
            with self.assertRaisesRegex(
                RuntimeError,
                r"conversations.history failed: missing_scope \(needs channels:history\)",
            ):
                sd.SlackClient("xoxb-test").call(
                    "conversations.history", {"channel": "C1"}, read=True
                )

    def test_reads_use_query_parameters_and_posts_use_json(self):
        requests = []

        def urlopen(request, timeout):
            requests.append(request)
            return io.BytesIO(b'{"ok": true}')

        slack = sd.SlackClient("xoxb-test")
        with mock.patch.object(sd.urllib.request, "urlopen", side_effect=urlopen):
            slack.call("conversations.history", {"channel": "C1"}, read=True)
            slack.call("chat.postMessage", {"channel": "C1", "text": "hi"})
        read, post = requests
        self.assertEqual(
            read.full_url, "https://slack.com/api/conversations.history?channel=C1"
        )
        self.assertIsNone(read.data)
        self.assertEqual(json.loads(post.data), {"channel": "C1", "text": "hi"})
        self.assertEqual(read.get_header("Authorization"), "Bearer xoxb-test")


def pd_response(*oncalls) -> io.BytesIO:
    return io.BytesIO(json.dumps({"oncalls": list(oncalls)}).encode())


def pd_entry(name: str, level: int = 1, end: str = "2026-12-14T16:00:00Z") -> dict:
    email = f"{name.split()[0].lower()}@example.com"
    return {
        "escalation_level": level,
        "end": end,
        "user": {"name": name, "summary": name, "email": email},
    }


class OnCallTest(unittest.TestCase):
    def setUp(self):
        self.on_call = sd.OnCall(
            "Jane <Doe>", datetime(2026, 12, 14, 16, tzinfo=timezone.utc), "j@x"
        )

    def test_fetches_the_first_escalation_level(self):
        requests = []

        def urlopen(request, timeout):
            requests.append(request)
            return pd_response(pd_entry("Second Person", 2), pd_entry("Jane Doe", 1))

        with mock.patch.object(sd.urllib.request, "urlopen", side_effect=urlopen):
            on_call = sd.fetch_on_call("pd-key", "P123")
        self.assertEqual(
            on_call,
            sd.OnCall(
                "Jane Doe",
                datetime(2026, 12, 14, 16, tzinfo=timezone.utc),
                "jane@example.com",
            ),
        )
        (request,) = requests
        self.assertEqual(
            request.full_url,
            "https://api.pagerduty.com/oncalls?schedule_ids%5B%5D=P123"
            "&earliest=true&include%5B%5D=users",
        )
        self.assertEqual(request.get_header("Authorization"), "Token token=pd-key")

    def test_nobody_on_call(self):
        with mock.patch.object(
            sd.urllib.request, "urlopen", return_value=pd_response()
        ):
            self.assertIsNone(sd.fetch_on_call("pd-key", "P123"))

    def test_finds_the_slack_user_by_email(self):
        slack = mock.Mock()
        slack.call.return_value = {"ok": True, "user": {"id": "U9"}}
        with mock.patch.object(sd, "fetch_on_call", return_value=self.on_call):
            on_call = sd.find_on_call("pd-key", "P123", slack)
        self.assertEqual(on_call.slack_id, "U9")
        slack.call.assert_called_once_with(
            "users.lookupByEmail", {"email": "j@x"}, read=True
        )

    def test_a_failed_slack_lookup_keeps_the_name(self):
        slack = mock.Mock()
        slack.call.side_effect = RuntimeError(
            "Slack users.lookupByEmail failed: users_not_found"
        )
        with (
            mock.patch.object(sd, "fetch_on_call", return_value=self.on_call),
            contextlib.redirect_stdout(io.StringIO()) as out,
        ):
            on_call = sd.find_on_call("pd-key", "P123", slack)
        self.assertEqual(on_call, self.on_call)
        self.assertIn(
            "::warning::Couldn't find the on-call person in Slack", out.getvalue()
        )

    def test_a_failed_pagerduty_request_only_warns(self):
        error = sd.urllib.error.HTTPError("u", 401, "Unauthorized", {}, None)
        with (
            mock.patch.object(sd.urllib.request, "urlopen", side_effect=error),
            contextlib.redirect_stdout(io.StringIO()) as out,
        ):
            self.assertIsNone(sd.find_on_call("pd-key", "P123", None))
        self.assertIn(
            "::warning::Couldn't read the PagerDuty on-call: HTTP Error 401",
            out.getvalue(),
        )

    def test_mentions_the_on_call_at_the_end(self):
        r = dataclasses.replace(
            report(), on_call=dataclasses.replace(self.on_call, slack_id="U9")
        )
        blocks = sd.to_slack(r)["blocks"]
        self.assertEqual(blocks[-2], {"type": "divider"})
        self.assertEqual(
            blocks[-1], sd.mrkdwn("📟 On call: <@U9> (until Mon Dec 14 08:00 PST)")
        )
        self.assertTrue(
            sd.to_markdown(r).endswith(
                "📟 On call: Jane &lt;Doe&gt; (until Mon Dec 14 08:00 PST)\n"
            )
        )

    def test_without_a_slack_id_shows_the_name(self):
        r = dataclasses.replace(report(), on_call=self.on_call)
        self.assertEqual(
            sd.to_slack(r)["blocks"][-1],
            sd.mrkdwn("📟 On call: Jane &lt;Doe&gt; (until Mon Dec 14 08:00 PST)"),
        )

    def test_no_on_call_line_without_pagerduty(self):
        r = report()
        self.assertNotIn("On call", str(sd.to_slack(r)))
        self.assertNotIn("On call", sd.to_markdown(r))


class MainTest(unittest.TestCase):
    def run_main(self, env: dict, *args: str) -> tuple[int, str, str, mock.Mock]:
        base = {"GITHUB_REPOSITORY": "o/r", "GITHUB_TOKEN": "t"}
        # Bazel's runfiles lookup reads environment variables that the test clears.
        config = str(committed_config())
        with (
            tempfile.NamedTemporaryFile("r", suffix=".md") as summary,
            mock.patch.dict(
                os.environ,
                {**base, **env, "GITHUB_STEP_SUMMARY": summary.name},
                clear=True,
            ),
            mock.patch.object(sd, "collect", return_value=report()) as collect,
            mock.patch.object(sd, "post_slack"),
            contextlib.redirect_stdout(io.StringIO()) as out,
            contextlib.redirect_stderr(io.StringIO()),
        ):
            code = sd.main(["--config", config, *args])
            return code, out.getvalue(), summary.read(), collect

    def test_actions_reads_masks_and_keeps_the_team_out_of_the_summary(self):
        env = {
            "GITHUB_ACTIONS": "true",
            "SLA_TEAM_USERS": "Alice-NV, bob\ncarol",
            "SLACK_WEBHOOK_URL": "https://hooks.example/x",
        }
        code, out, summary, collect = self.run_main(env)
        self.assertEqual(code, 0)
        cfg = collect.call_args.args[2]
        self.assertEqual(cfg.users, {"alice-nv", "bob", "carol"})
        for login in ("Alice-NV", "alice-nv", "bob", "carol"):
            self.assertIn(f"::add-mask::{login}\n", out)
        self.assertEqual(
            summary,
            "Test Repo daily digest: Tue Nov 24: 0 need action, 0 with a fix deadline\n\n"
            "Posted to Slack.\n",
        )
        self.assertNotIn("##", out)

    def test_no_team_fails(self):
        code, _, summary, collect = self.run_main({"GITHUB_ACTIONS": "true"})
        self.assertEqual(code, 2)
        collect.assert_not_called()
        self.assertEqual(summary, "")

    def test_bot_token_replies_in_the_thread(self):
        env = {
            "SLA_TEAM_USERS": "alice",
            "SLACK_BOT_TOKEN": "xoxb-test",
            "SLACK_CHANNEL_ID": "C1",
            "SLACK_WEBHOOK_URL": "https://hooks.example/x",
        }
        with (
            mock.patch.object(sd, "post_in_thread", return_value=True) as post,
            mock.patch.object(sd, "post_slack") as webhook,
        ):
            code, out, _, _ = self.run_main(env)
        self.assertEqual(code, 0)
        self.assertEqual(post.call_args.args[1], "C1")
        webhook.assert_not_called()
        self.assertIn("Started the Slack thread ':thread: Health Validation", out)

    def test_pagerduty_needs_a_key_and_a_schedule(self):
        base = {"SLA_TEAM_USERS": "alice", "SLACK_BOT_TOKEN": "xoxb-test"}
        with mock.patch.object(sd, "find_on_call", return_value=None) as find:
            self.run_main({**base, "PAGERDUTY_API_KEY": "k"}, "--dry-run")
            find.assert_not_called()
            self.run_main(
                {**base, "PAGERDUTY_API_KEY": "k", "PAGERDUTY_SCHEDULE_ID": "P1"},
                "--dry-run",
            )
        key, schedule, slack = find.call_args.args
        self.assertEqual((key, schedule), ("k", "P1"))
        self.assertEqual(slack.token, "xoxb-test")

    def test_bot_token_needs_a_channel(self):
        env = {"SLA_TEAM_USERS": "alice", "SLACK_BOT_TOKEN": "xoxb-test"}
        code, _, _, collect = self.run_main(env)
        self.assertEqual(code, 2)
        collect.assert_not_called()

    def test_local_run_prints_the_full_digest(self):
        code, out, _, _ = self.run_main({"SLA_TEAM_USERS": "alice"}, "--dry-run")
        self.assertEqual(code, 0)
        self.assertIn("## Test Repo daily digest: Tue Nov 24", out)
        self.assertIn("Dry run: not posted to Slack.", out)
        self.assertNotIn("::add-mask::", out)


class ConfigTest(unittest.TestCase):
    def test_committed_config_parses(self):
        with open(committed_config(), "rb") as f:
            cfg = sd.parse_config(tomllib.load(f))
        self.assertEqual(
            cfg.pr_first_response, sd.Target(4, "business_days", 2, "business_days")
        )
        self.assertEqual(cfg.priority_levels, ("Urgent/High", "Medium", "Low"))
        self.assertEqual(set(cfg.fix_targets), {"Urgent/High", "Medium"})
        self.assertEqual(cfg.fix_clock_starts, "priority_set")
        self.assertEqual(cfg.priority_due_within, 30)
        self.assertEqual(
            sd.thread_title(cfg, pt(2026, 12, 7))[0],
            ":thread: Health Validation SLA Daily Digest · December 2026",
        )
        self.assertEqual(sd.field_values_for(cfg, ["Urgent/High"]), ["Urgent", "High"])
        self.assertEqual(cfg.associations, frozenset())
        self.assertEqual(
            cfg.users, frozenset(), "team logins belong in SLA_TEAM_USERS, not the repo"
        )

    def test_team_logins_are_case_insensitive(self):
        cfg = config()
        self.assertTrue(cfg.is_team("OUTSIDE-maintainer"))
        self.assertTrue(cfg.is_team("team-dev"))
        self.assertFalse(cfg.is_team("author"))

    def test_invalid_configs_are_rejected(self):
        cases = {
            "unit": {"pr_first_response": {"duration": 4, "unit": "weeks"}},
            "due_soon": {
                "pr_first_response": {
                    "duration": 4,
                    "unit": "business_days",
                    "due_soon": 4,
                }
            },
            "unknown keys": {"pr_first_respons": {}},
            "not one of": {
                "issue_fix": {
                    "targets": {"P9": {"duration": 1, "unit": "calendar_days"}}
                }
            },
            "timezone": {"timezone": "Mars/Olympus"},
            "business_days": {"business_days": ["Funday"]},
            "maintainers.users": {"maintainers": {"users": "someone"}},
            "issue_priority: unknown keys": {
                "issue_priority": dict(
                    RAW_CONFIG["issue_priority"], labels=["priority/P0"]
                )
            },
            "levels: expected a table": {
                "issue_priority": dict(RAW_CONFIG["issue_priority"], levels={})
            },
            "levels.Medium: expected at least one": {
                "issue_priority": dict(
                    RAW_CONFIG["issue_priority"], levels={"Medium": []}
                )
            },
            "High is already in another level": {
                "issue_priority": dict(
                    RAW_CONFIG["issue_priority"],
                    levels={"Urgent/High": ["Urgent", "High"], "Medium": ["High"]},
                )
            },
            "field: expected": {
                "issue_priority": dict(RAW_CONFIG["issue_priority"], field="")
            },
            "clock_starts: expected priority_set": {
                "issue_fix": dict(RAW_CONFIG["issue_fix"], clock_starts="label_applied")
            },
            "thread_title": {"digest": dict(RAW_CONFIG["digest"], thread_title=1)},
        }
        for message, overrides in cases.items():
            with self.subTest(message):
                with self.assertRaisesRegex(sd.ConfigError, message):
                    config(**overrides)


if __name__ == "__main__":
    unittest.main()
