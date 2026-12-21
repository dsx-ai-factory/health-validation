# SPDX-FileCopyrightText: Copyright (c) 2026, NVIDIA CORPORATION & AFFILIATES. All rights reserved.
# SPDX-License-Identifier: Apache-2.0

"""Post a daily Slack digest of pull requests and issues measured against SLAs."""

from __future__ import annotations

import argparse
import calendar
import json
import os
import re
import sys
import tomllib
import urllib.error
import urllib.parse
import urllib.request
from collections.abc import Callable, Iterable, Iterator
from dataclasses import dataclass, replace
from datetime import date, datetime, time, timedelta, timezone
from zoneinfo import ZoneInfo

UNITS = ("business_days", "calendar_days", "months")
WEEKDAYS = ("Mon", "Tue", "Wed", "Thu", "Fri", "Sat", "Sun")

BREACHED = "overdue"
DUE_SOON = "due soon"

NO_REPLY = "No maintainer reply"
NO_PRIORITY = "No priority"
MISPRIORITIZED = "Misprioritized"

# Linked pull requests listed per issue with a fix deadline.
LINKED_LIMIT = 5

# Slack rejects a message whose table cells add up to more than 10,000 characters
SLACK_TABLE_LIMIT = 9500
# Slack allows 100 rows per table, including the header row.
SLACK_TABLE_ROWS = 99
BLANK = "—"

# Environment variable holding the team's logins, separated by spaces, commas, or new lines.
TEAM_USERS_ENV = "SLA_TEAM_USERS"


class ConfigError(ValueError):
    pass


@dataclass(frozen=True)
class Target:
    duration: int
    unit: str
    due_soon: int = 0
    due_soon_unit: str = ""


@dataclass(frozen=True)
class BusinessCalendar:
    tz: ZoneInfo
    days: frozenset[int]

    def is_business_day(self, d: date) -> bool:
        return d.weekday() in self.days

    def shift(self, at: datetime, n: int, unit: str) -> datetime:
        """Move `at` by n units, in local wall-clock time."""
        local = at.astimezone(self.tz)
        if unit == "calendar_days":
            return local + timedelta(days=n)
        if unit == "months":
            return add_months(local, n)
        # A clock that starts on a non-business day, such as a Saturday, starts
        # at the beginning of the next business day.
        if n >= 0 and not self.is_business_day(local.date()):
            d = local.date()
            while not self.is_business_day(d):
                d += timedelta(days=1)
            local = datetime.combine(d, time(), self.tz)
        step = timedelta(days=1 if n >= 0 else -1)
        remaining = abs(n)
        while remaining:
            local += step
            if self.is_business_day(local.date()):
                remaining -= 1
        return local


@dataclass(frozen=True)
class Config:
    calendar: BusinessCalendar
    associations: frozenset[str]
    users: frozenset[str]
    exempt_authors: frozenset[str]
    ignore_comment_patterns: tuple[re.Pattern[str], ...]
    pr_first_response: Target
    # Most urgent first.
    priority_levels: tuple[str, ...]
    priority_field: str
    # Priority field value to the level it sets.
    field_priorities: dict[str, str]
    issue_priority: Target
    fix_clock_starts: str
    fix_targets: dict[str, Target]
    title: str
    post_when_empty: bool
    max_items: int
    # Calendar days ahead of today that fix deadlines are listed; 0 lists all.
    priority_due_within: int = 0
    # Title of the Slack thread the digest replies in; "" posts to the channel.
    thread_title: str = ""
    # Calendar days of resolved external PRs counted, and the age past which an
    # open one is stale.
    external_window_days: int = 14
    stale_after_days: int = 14

    def is_team(self, login: str) -> bool:
        login = login.lower()
        return login in self.users

    def is_exempt(self, login: str) -> bool:
        return login.lower() in self.exempt_authors

    def is_external(self, item: dict) -> bool:
        """Whether a PR's author is outside the team: not listed, not a bot,
        not exempt, and without a counted association."""
        author = item.get("user") or {}
        login = author.get("login", "")
        if not login or is_bot(author) or self.is_exempt(login):
            return False
        if self.is_team(login):
            return False
        return (item.get("author_association") or "") not in self.associations


@dataclass(frozen=True)
class LinkedPR:
    number: int
    url: str
    author: str
    state: str  # open, draft, merged, closed
    comments: int
    updated: datetime | None

    @property
    def is_open(self) -> bool:
        return self.state in ("open", "draft")


@dataclass(frozen=True)
class Activity:
    kind: str  # comment, review, ready, field, xref
    at: datetime
    login: str = ""
    association: str = ""
    bot: bool = False
    state: str = ""
    body: str = ""
    linked: LinkedPR | None = None


@dataclass(frozen=True)
class QueueItem:
    """A pull request or issue waiting on the team."""

    ref: str
    url: str
    title: str
    author: str
    owner: str
    missing: str
    entered: datetime
    due: datetime | None = None
    status: str = ""
    open_prs: tuple[LinkedPR, ...] = ()
    # An issue that also has no team reply yet.
    no_reply: bool = False
    # Started waiting within this digest's time window (marked 🆕).
    new: bool = False


@dataclass(frozen=True)
class PriorityItem:
    """An open issue whose priority has a fix deadline."""

    priority: str
    ref: str
    url: str
    title: str
    owner: str
    set_at: datetime
    due: datetime
    status: str
    last_reply: datetime | None
    linked: tuple[LinkedPR, ...]


@dataclass(frozen=True)
class Ref:
    ref: str
    url: str


@dataclass(frozen=True)
class Tally:
    name: str
    items: tuple[Ref, ...]
    total: int


@dataclass(frozen=True)
class PRCounts:
    """Open, non-draft pull requests by where they stand."""

    awaiting: int = 0  # PRs with no team reply yet
    feedback: int = 0  # PRs the team has replied to
    exempt: int = 0  # PRs by exempt authors, such as bots


@dataclass(frozen=True)
class ExternalStats:
    """External PRs resolved (merged or closed) in the trailing window, and the
    open, non-draft ones by whether the team has replied."""

    window_days: int
    merged: int = 0
    closed: int = 0
    # Average calendar days from opened to merged or closed; None if none.
    average_days: float | None = None
    open_awaiting: int = 0  # no team reply yet
    open_feedback: int = 0  # the team has replied

    @property
    def resolved(self) -> int:
        return self.merged + self.closed

    @property
    def still_open(self) -> int:
        return self.open_awaiting + self.open_feedback

    @property
    def total(self) -> int:
        """External PRs open at some point in the window."""
        return self.resolved + self.still_open


@dataclass(frozen=True)
class StaleItem:
    """An open, non-draft external PR older than the stale threshold."""

    ref: str
    url: str
    title: str
    author: str
    owner: str
    opened: datetime
    last_activity: datetime


@dataclass(frozen=True)
class OnCall:
    """Who is on call in the PagerDuty schedule when the digest runs."""

    name: str
    until: datetime | None
    email: str = ""
    slack_id: str = ""


@dataclass(frozen=True)
class Report:
    title: str
    heading: str
    now: datetime
    tz: ZoneInfo
    window: str
    since: datetime
    web_url: str
    # (name, count, search qualifier for exactly those issues, or "" if none)
    issue_counts: tuple[tuple[str, int, str], ...]
    open_prs: int
    drafts: int
    pr_counts: PRCounts
    exempt_logins: tuple[str, ...]
    queue: tuple[QueueItem, ...]
    # Whether any priority level has a fix deadline.
    has_fix_targets: bool
    priority: tuple[PriorityItem, ...]
    activity: tuple[Tally, ...]
    max_items: int
    # (kind, search URL for exactly the new items of that kind)
    new_links: tuple[tuple[str, str], ...] = ()
    # (issue ref, URL for exactly its merged PRs)
    merged_links: tuple[tuple[str, str], ...] = ()
    priority_within: int = 0
    # Search qualifier for exactly the issues with a fix deadline.
    priority_query: str = ""
    on_call: OnCall | None = None
    external: ExternalStats | None = None
    stale: tuple[StaleItem, ...] = ()
    stale_after_days: int = 14

    @property
    def needs_attention(self) -> bool:
        return bool(self.queue) or any(p.status for p in self.priority)

    @property
    def priority_shown(self) -> tuple[PriorityItem, ...]:
        """Fix deadlines within `priority_within` days, overdue ones included."""
        if not self.priority_within:
            return self.priority
        return tuple(
            p for p in self.priority if days_until(p.due, self) <= self.priority_within
        )

    @property
    def priority_later(self) -> int:
        return len(self.priority) - len(self.priority_shown)


def plural(n: int, noun: str) -> str:
    return f"{n} {noun}" if n == 1 else f"{n} {noun}s"


def add_months(at: datetime, n: int) -> datetime:
    year, month = divmod(at.month - 1 + n, 12)
    year += at.year
    month += 1
    day = min(at.day, calendar.monthrange(year, month)[1])
    return at.replace(year=year, month=month, day=day)


def parse_time(value: str) -> datetime:
    return datetime.fromisoformat(value.replace("Z", "+00:00"))


def _table(raw: dict, key: str, allowed: set[str]) -> dict:
    value = raw.get(key, {})
    if not isinstance(value, dict):
        raise ConfigError(f"{key}: expected a table")
    unknown = set(value) - allowed
    if unknown:
        raise ConfigError(f"{key}: unknown keys {sorted(unknown)}")
    return value


def _int(value: object, name: str, minimum: int) -> int:
    if not isinstance(value, int) or isinstance(value, bool) or value < minimum:
        raise ConfigError(f"{name}: expected an integer >= {minimum}")
    return value


def _strings(value: object, name: str) -> tuple[str, ...]:
    if not isinstance(value, list) or not all(isinstance(v, str) for v in value):
        raise ConfigError(f"{name}: expected a list of strings")
    return tuple(value)


def _logins(value: object, name: str) -> frozenset[str]:
    return frozenset(u.lower() for u in _strings(value, name))


def _target(raw: object, name: str, extra: frozenset[str] = frozenset()) -> Target:
    if not isinstance(raw, dict):
        raise ConfigError(f"{name}: expected a table")
    unknown = set(raw) - {"duration", "unit", "due_soon", "due_soon_unit"} - extra
    if unknown:
        raise ConfigError(f"{name}: unknown keys {sorted(unknown)}")
    duration = _int(raw.get("duration"), f"{name}.duration", 1)
    unit = raw.get("unit")
    if unit not in UNITS:
        raise ConfigError(f"{name}.unit: expected one of {', '.join(UNITS)}")
    due_soon = _int(raw.get("due_soon", 0), f"{name}.due_soon", 0)
    due_soon_unit = raw.get("due_soon_unit", unit)
    if due_soon_unit not in UNITS:
        raise ConfigError(f"{name}.due_soon_unit: expected one of {', '.join(UNITS)}")
    if due_soon_unit == unit and due_soon >= duration:
        raise ConfigError(f"{name}.due_soon: must be less than the duration")
    return Target(duration, unit, due_soon, due_soon_unit)


def parse_config(raw: dict) -> Config:
    top = {
        "timezone",
        "business_days",
        "maintainers",
        "pr_first_response",
        "issue_priority",
        "issue_fix",
        "digest",
        "external_prs",
    }
    unknown = set(raw) - top
    if unknown:
        raise ConfigError(f"unknown keys {sorted(unknown)}")

    try:
        tz = ZoneInfo(raw.get("timezone", "UTC"))
    except (KeyError, ValueError) as e:
        raise ConfigError(f"timezone: {e}") from e

    day_names = _strings(raw.get("business_days", list(WEEKDAYS[:5])), "business_days")
    if not day_names or any(d not in WEEKDAYS for d in day_names):
        raise ConfigError(f"business_days: expected a non-empty subset of {WEEKDAYS}")
    cal = BusinessCalendar(tz, frozenset(WEEKDAYS.index(d) for d in day_names))

    m = _table(
        raw,
        "maintainers",
        {
            "associations",
            "users",
            "exempt_authors",
            "ignore_comment_patterns",
        },
    )
    try:
        patterns = tuple(
            re.compile(p, re.IGNORECASE)
            for p in _strings(
                m.get("ignore_comment_patterns", []),
                "maintainers.ignore_comment_patterns",
            )
        )
    except re.error as e:
        raise ConfigError(f"maintainers.ignore_comment_patterns: {e}") from e

    if "pr_first_response" not in raw:
        raise ConfigError("pr_first_response: required")
    if "issue_priority" not in raw:
        raise ConfigError("issue_priority: required")
    pr_target = _target(raw["pr_first_response"], "pr_first_response")
    ip = raw["issue_priority"]
    priority_target = _target(ip, "issue_priority", frozenset({"field", "levels"}))
    field = ip.get("field", "")
    if not isinstance(field, str) or not field:
        raise ConfigError("issue_priority.field: expected the priority field's name")
    levels_raw = ip.get("levels", {})
    if not isinstance(levels_raw, dict) or not levels_raw:
        raise ConfigError("issue_priority.levels: expected a table of levels")
    field_priorities: dict[str, str] = {}
    for level, values in levels_raw.items():
        name = f"issue_priority.levels.{level}"
        values = _strings(values, name)
        if not values:
            raise ConfigError(f"{name}: expected at least one field value")
        for value in values:
            if value in field_priorities:
                raise ConfigError(f"{name}: {value} is already in another level")
            field_priorities[value] = level
    levels = tuple(levels_raw)

    fix = _table(raw, "issue_fix", {"clock_starts", "targets"})
    clock_starts = fix.get("clock_starts", "priority_set")
    if clock_starts not in ("priority_set", "opened"):
        raise ConfigError("issue_fix.clock_starts: expected priority_set or opened")
    targets_raw = fix.get("targets", {})
    if not isinstance(targets_raw, dict):
        raise ConfigError("issue_fix.targets: expected a table")
    targets = {}
    for level, value in targets_raw.items():
        if level not in levels:
            raise ConfigError(
                f"issue_fix.targets.{level}: not one of issue_priority.levels"
            )
        targets[level] = _target(value, f"issue_fix.targets.{level}")

    d = _table(
        raw,
        "digest",
        {
            "title",
            "post_when_empty",
            "max_items_per_section",
            "priority_due_within",
            "priority_due_within_unit",
            "thread_title",
        },
    )
    post_when_empty = d.get("post_when_empty", True)
    if not isinstance(post_when_empty, bool):
        raise ConfigError("digest.post_when_empty: expected true or false")
    thread_title = d.get("thread_title", "")
    if not isinstance(thread_title, str):
        raise ConfigError("digest.thread_title: expected a string")
    ext = _table(raw, "external_prs", {"window_days", "stale_after_days"})

    # "Calendar days left" in the Fix deadlines table counts calendar days, so the window
    # must too.
    if d.get("priority_due_within_unit", "calendar_days") != "calendar_days":
        raise ConfigError('digest.priority_due_within_unit: expected "calendar_days"')

    return Config(
        calendar=cal,
        associations=frozenset(
            _strings(
                m.get("associations", []),
                "maintainers.associations",
            )
        ),
        users=_logins(m.get("users", []), "maintainers.users"),
        exempt_authors=_logins(
            m.get("exempt_authors", []), "maintainers.exempt_authors"
        ),
        ignore_comment_patterns=patterns,
        pr_first_response=pr_target,
        priority_levels=levels,
        priority_field=field,
        field_priorities=field_priorities,
        issue_priority=priority_target,
        fix_clock_starts=clock_starts,
        fix_targets=targets,
        title=str(d.get("title", "")),
        post_when_empty=post_when_empty,
        max_items=_int(
            d.get("max_items_per_section", 25), "digest.max_items_per_section", 1
        ),
        priority_due_within=_int(
            d.get("priority_due_within", 0),
            "digest.priority_due_within",
            0,
        ),
        thread_title=thread_title.strip(),
        external_window_days=_int(
            ext.get("window_days", 14), "external_prs.window_days", 1
        ),
        stale_after_days=_int(
            ext.get("stale_after_days", 14), "external_prs.stale_after_days", 1
        ),
    )


def is_bot(user: dict | None) -> bool:
    if not user:
        return False
    return user.get("type") == "Bot" or user.get("login", "").endswith("[bot]")


def linked_pr(source: dict, repo: str) -> LinkedPR | None:
    """Return the same-repository pull request a cross-reference came from."""
    item = source.get("issue") or {}
    pull = item.get("pull_request")
    if source.get("type") != "issue" or pull is None or not item.get("number"):
        return None
    full_name = (item.get("repository") or {}).get("full_name", "")
    if full_name.lower() != repo.lower():
        return None
    if pull.get("merged_at"):
        state = "merged"
    elif item.get("state") == "closed":
        state = "closed"
    else:
        state = "draft" if item.get("draft") else "open"
    updated = item.get("updated_at")
    return LinkedPR(
        number=item["number"],
        url=item.get("html_url", ""),
        author=(item.get("user") or {}).get("login", ""),
        state=state,
        comments=int(item.get("comments") or 0),
        updated=parse_time(updated) if updated else None,
    )


def parse_timeline(events: Iterable[dict], repo: str = "") -> list[Activity]:
    kinds = {
        "ready_for_review": "ready",
        # These events do not say which field changed or to what.
        "issue_field_added": "field",
        "issue_field_changed": "field",
    }
    out = []
    for e in events:
        event = e.get("event")
        if event in ("commented", "reviewed"):
            when = (
                e.get("created_at") if event == "commented" else e.get("submitted_at")
            )
            if not when:
                continue  # A pending review has no submission time.
            user = e.get("user") or {}
            out.append(
                Activity(
                    kind="comment" if event == "commented" else "review",
                    at=parse_time(when),
                    login=user.get("login", ""),
                    association=e.get("author_association") or "",
                    bot=is_bot(user),
                    state=(e.get("state") or "").lower(),
                    body=e.get("body") or "",
                )
            )
        elif event == "committed" and (e.get("committer") or {}).get("date"):
            out.append(Activity(kind="commit", at=parse_time(e["committer"]["date"])))
        elif event == "cross-referenced" and e.get("created_at"):
            linked = linked_pr(e.get("source") or {}, repo)
            if linked:
                out.append(
                    Activity(kind="xref", at=parse_time(e["created_at"]), linked=linked)
                )
        elif event in kinds and e.get("created_at"):
            actor = e.get("actor") or {}
            out.append(
                Activity(
                    kind=kinds[event],
                    at=parse_time(e["created_at"]),
                    login=actor.get("login", ""),
                    bot=is_bot(actor),
                )
            )
    out.sort(key=lambda a: a.at)
    return out


def linked_prs(acts: Iterable[Activity]) -> tuple[LinkedPR, ...]:
    by_number = {a.linked.number: a.linked for a in acts if a.linked}
    return tuple(by_number[n] for n in sorted(by_number))


def is_response(a: Activity, author: str, cfg: Config) -> bool:
    if a.kind not in ("comment", "review") or a.bot or not a.login:
        return False
    login = a.login.lower()
    if login == author.lower():
        return False
    if not cfg.is_team(login) and a.association not in cfg.associations:
        return False
    if a.kind == "comment" and any(
        p.search(a.body) for p in cfg.ignore_comment_patterns
    ):
        return False
    return True


def maintainer_responses(
    acts: Iterable[Activity], author: str, cfg: Config
) -> list[Activity]:
    return [a for a in acts if is_response(a, author, cfg)]


def deadline(cal: BusinessCalendar, target: Target, start: datetime) -> datetime:
    return cal.shift(start, target.duration, target.unit)


def sla_status(
    cal: BusinessCalendar, target: Target, due: datetime, now: datetime
) -> str:
    if now >= due:
        return BREACHED
    if target.due_soon and now >= cal.shift(
        due, -target.due_soon, target.due_soon_unit
    ):
        return DUE_SOON
    return ""


def login_of(item: dict) -> str:
    return (item.get("user") or {}).get("login", "")


def assignees(item: dict) -> list[str]:
    return [u["login"] for u in item.get("assignees") or [] if u.get("login")]


def pr_start(pr: dict, acts: list[Activity]) -> datetime:
    """When the first-response clock starts: opened, or last marked ready."""
    ready = [a.at for a in acts if a.kind == "ready"]
    return ready[-1] if ready else parse_time(pr["created_at"])


def evaluate_pr(
    pr: dict, acts: list[Activity], cfg: Config, now: datetime
) -> QueueItem | None:
    author = login_of(pr)
    if pr.get("draft"):
        return None
    start = pr_start(pr, acts)

    def item(missing: str, entered: datetime, **extra) -> QueueItem:
        return QueueItem(
            ref=f"PR #{pr['number']}",
            url=pr["html_url"],
            title=pr.get("title", ""),
            author=author,
            owner=", ".join(assignees(pr)) or "none",
            missing=missing,
            entered=entered,
            **extra,
        )

    responses = maintainer_responses(acts, author, cfg)
    # A reply to the draft doesn't count as the first reply to the finished PR.
    if any(a.at >= start for a in responses):
        return None
    due = deadline(cfg.calendar, cfg.pr_first_response, start)
    status = sla_status(cfg.calendar, cfg.pr_first_response, due, now)
    return item(NO_REPLY, start, due=due, status=status)


@dataclass(frozen=True)
class IssuePriority:
    level: str | None  # the level the priority field sets, if any
    field: str = ""  # the priority field value on the issue, if any

    @property
    def misprioritized(self) -> str:
        """A field value that is not in any level."""
        return self.field if self.level is None else ""


def field_value(issue: dict, name: str) -> str:
    for v in issue.get("issue_field_values") or []:
        if v.get("issue_field_name") == name:
            return (v.get("single_select_option") or {}).get("name") or ""
    return ""


def issue_priority(issue: dict, cfg: Config) -> IssuePriority:
    value = field_value(issue, cfg.priority_field)
    return IssuePriority(level=cfg.field_priorities.get(value), field=value)


def evaluate_issue(
    issue: dict, acts: list[Activity], cfg: Config, now: datetime
) -> tuple[QueueItem | None, PriorityItem | None]:
    opened = parse_time(issue["created_at"])
    resolved = issue_priority(issue, cfg)
    priority = resolved.level
    linked = linked_prs(acts)
    open_prs = tuple(p for p in linked if p.is_open)
    owners = assignees(issue) or list(dict.fromkeys(p.author for p in open_prs))
    owner = ", ".join(o for o in owners if o) or "none"
    ref = f"Issue #{issue['number']}"
    url = issue["html_url"]
    title = issue.get("title", "")

    if priority is None:
        author = login_of(issue)
        due = deadline(cfg.calendar, cfg.issue_priority, opened)
        queued = QueueItem(
            ref=ref,
            url=url,
            title=title,
            author=author,
            owner=owner,
            missing=(
                f"{MISPRIORITIZED} ({resolved.misprioritized})"
                if resolved.misprioritized
                else NO_PRIORITY
            ),
            entered=opened,
            open_prs=open_prs,
            due=due,
            status=sla_status(cfg.calendar, cfg.issue_priority, due, now),
            no_reply=not maintainer_responses(acts, author, cfg),
        )
        return queued, None
    target = cfg.fix_targets.get(priority)
    if target is None:
        return None, None

    # GitHub doesn't record which field changed, so use the latest change to any field.
    changed = [a.at for a in acts if a.kind == "field"]
    set_at = changed[-1] if changed else opened
    start = set_at if cfg.fix_clock_starts == "priority_set" else opened
    due = deadline(cfg.calendar, target, start)
    replies = maintainer_responses(acts, login_of(issue), cfg)
    return None, PriorityItem(
        priority=priority,
        ref=ref,
        url=url,
        title=title,
        owner=owner,
        set_at=set_at,
        due=due,
        status=sla_status(cfg.calendar, target, due, now),
        last_reply=replies[-1].at if replies else None,
        linked=linked,
    )


def last_activity(pr: dict, acts: list[Activity]) -> datetime:
    """The latest comment, review, ready-for-review or commit by a person."""
    times = [
        a.at
        for a in acts
        if a.kind in ("comment", "review", "ready", "commit") and not a.bot
    ]
    return max([parse_time(pr["created_at"]), *times])


def stale_item(
    pr: dict, acts: list[Activity], cfg: Config, now: datetime
) -> StaleItem | None:
    """The PR as a stale external PR, or None if it isn't one."""
    if pr.get("draft") or not cfg.is_external(pr):
        return None
    opened = parse_time(pr["created_at"])
    # Whole days, matching the ages shown, so no row reads "14d" under ">14 days".
    if (now - opened).days <= cfg.stale_after_days:
        return None
    return StaleItem(
        ref=f"PR #{pr['number']}",
        url=pr["html_url"],
        title=pr.get("title", ""),
        author=login_of(pr),
        owner=", ".join(assignees(pr)) or "none",
        opened=opened,
        last_activity=last_activity(pr, acts),
    )


def external_stats(items: Iterable[dict], cfg: Config) -> ExternalStats:
    """Merged and closed counts and the average time to resolve, for the
    external PRs among `items` (closed PRs from search)."""
    merged = closed = 0
    days: list[float] = []
    for item in items:
        if not cfg.is_external(item) or not item.get("closed_at"):
            continue
        if (item.get("pull_request") or {}).get("merged_at"):
            merged += 1
        else:
            closed += 1
        span = parse_time(item["closed_at"]) - parse_time(item["created_at"])
        days.append(span.total_seconds() / 86400)
    average = sum(days) / len(days) if days else None
    return ExternalStats(cfg.external_window_days, merged, closed, average)


def resolved_query(repo: str, since: datetime) -> str:
    return f"repo:{repo} is:pr is:closed closed:>={since.astimezone(timezone.utc):%Y-%m-%dT%H:%M:%SZ}"


def activity_window(
    cal: BusinessCalendar, now: datetime
) -> tuple[datetime, datetime, str]:
    """The time since this hour on the previous business day.

    Back-to-back weekday digests leave no gaps, and Monday's covers the weekend.
    """
    end = now.astimezone(cal.tz).replace(microsecond=0)
    start = cal.shift(end, -1, "business_days")
    label = "Last 24 hours" if _one_day(start, end) else f"Since {start:%A}"
    return start, end, f"{label} ({describe_time(start)} to {describe_time(end)})"


def _one_day(start: datetime, end: datetime) -> bool:
    return start.date() == end.date() - timedelta(days=1)


def describe_time(at: datetime) -> str:
    return f"{at:%a %b} {at.day}, {at.hour}:{at:%M %Z}"


def activity_queries(
    repo: str, start: datetime, end: datetime
) -> list[tuple[str, str]]:
    span = f"{start.isoformat()}..{end.isoformat()}"
    base = f"repo:{repo}"
    return [
        (ISSUES_CLOSED, f"{base} is:issue is:closed closed:{span}"),
        (PRS_MERGED, f"{base} is:pr is:merged merged:{span}"),
        (PRS_CLOSED, f"{base} is:pr is:closed is:unmerged closed:{span}"),
    ]


def search_ref(item: dict) -> Ref:
    kind = "PR" if "pull_request" in item else "Issue"
    return Ref(f"{kind} #{item['number']}", item["html_url"])


def search_term(value: str) -> str:
    return f'"{value}"' if " " in value or "," in value else value


def field_qualifier(cfg: Config) -> str:
    return f"field.{search_term(cfg.priority_field.lower())}"


def field_values_for(cfg: Config, levels: Iterable[str]) -> list[str]:
    wanted = set(levels)
    return [v for v, level in cfg.field_priorities.items() if level in wanted]


def field_query(cfg: Config, levels: Iterable[str]) -> str:
    """A search qualifier for the issues at any of `levels`."""
    values = ",".join(map(search_term, field_values_for(cfg, levels)))
    return f"{field_qualifier(cfg)}:{values}"


def fix_levels(cfg: Config) -> list[str]:
    return [p for p in cfg.priority_levels if p in cfg.fix_targets]


def unset_query(cfg: Config) -> str:
    """Issues whose priority field is empty or set to a value in no level."""
    return f"-{field_query(cfg, cfg.priority_levels)}"


ISSUES_CLOSED = "Issues closed"
PRS_MERGED = "PRs merged"
PRS_CLOSED = "PRs closed without merging"
NEW_WAITING = "New in queue"


def build_report(
    cfg: Config,
    repo: str,
    now: datetime,
    since: datetime,
    window: str,
    priorities: list[IssuePriority],
    open_prs: int,
    drafts: int,
    queue: list[QueueItem],
    priority: list[PriorityItem],
    activity: list[Tally],
    server_url: str = "https://github.com",
    pr_counts: PRCounts = PRCounts(),
    external: ExternalStats | None = None,
    stale: Iterable[StaleItem] = (),
) -> Report:
    local = now.astimezone(cfg.calendar.tz)
    title = cfg.title or repo
    counts = [
        (p, sum(x.level == p for x in priorities), field_query(cfg, [p]))
        for p in cfg.priority_levels
    ]
    counts.append(
        ("no priority", sum(x.level is None for x in priorities), unset_query(cfg))
    )
    with_deadline = fix_levels(cfg)

    def queue_order(q: QueueItem) -> tuple:
        return (q.due is None, q.due or q.entered, q.entered)

    ordered = sorted(queue, key=queue_order)
    waiting = [replace(q, new=since <= q.entered <= now) for q in ordered]
    new = [Ref(q.ref, q.url) for q in waiting if q.new]
    activity = activity + [Tally(NEW_WAITING, tuple(new), len(new))]
    return Report(
        title=title,
        heading=f"{title} daily digest: {local:%a %b} {local.day}",
        now=now,
        tz=cfg.calendar.tz,
        window=window,
        since=since,
        web_url=f"{server_url.rstrip('/')}/{repo}",
        issue_counts=tuple(counts),
        open_prs=open_prs,
        drafts=drafts,
        pr_counts=pr_counts,
        exempt_logins=tuple(sorted(cfg.exempt_authors)),
        queue=tuple(waiting),
        has_fix_targets=bool(with_deadline),
        priority=tuple(sorted(priority, key=lambda p: p.due)),
        activity=tuple(activity),
        max_items=cfg.max_items,
        priority_within=cfg.priority_due_within,
        priority_query=field_query(cfg, with_deadline) if with_deadline else "",
        external=external,
        stale=tuple(sorted(stale, key=lambda x: x.opened)),
        stale_after_days=cfg.stale_after_days,
    )


@dataclass(frozen=True)
class Style:
    link: Callable[[str, str], str]
    text: Callable[[str], str]


def slack_escape(text: str) -> str:
    return text.replace("&", "&amp;").replace("<", "&lt;").replace(">", "&gt;")


def markdown_escape(text: str) -> str:
    return (
        text.replace("[", "\\[")
        .replace("]", "\\]")
        .replace("<", "&lt;")
        .replace(">", "&gt;")
    )


SLACK = Style(lambda ref, url: f"<{url}|{ref}>", slack_escape)
MARKDOWN = Style(lambda ref, url: f"[{ref}]({url})", markdown_escape)


def shorten(text: str, limit: int = 90) -> str:
    return text if len(text) <= limit else text[: limit - 1].rstrip() + "…"


def short_date(at: datetime, r: Report) -> str:
    local = at.astimezone(r.tz)
    if local.year == r.now.astimezone(r.tz).year:
        return f"{local:%m-%d}"
    return f"{local:%Y-%m-%d}"


def days_until(at: datetime, r: Report) -> int:
    return (at.astimezone(r.tz).date() - r.now.astimezone(r.tz).date()).days


def search_url(r: Report, page: str, query: str) -> str:
    return f"{r.web_url}/{page}?q={urllib.parse.quote_plus(query)}"


def issues_link(r: Report, s: Style, text: str, qualifier: str = "") -> str:
    query = f"is:issue is:open {qualifier}".strip()
    return s.link(text, search_url(r, "issues", query))


def prs_link(r: Report, s: Style, text: str, qualifier: str = "") -> str:
    query = f"is:pr is:open {qualifier}".strip()
    return s.link(text, search_url(r, "pulls", query))


def author_term(login: str) -> str:
    # Search names app accounts app/<name>, not <name>[bot].
    if login.endswith("[bot]"):
        return f"author:app/{login.removesuffix('[bot]')}"
    return f"author:{login}"


def author_qualifiers(r: Report) -> tuple[str, str]:
    """Search qualifiers for non-draft PRs by exempt authors ("" when there are
    none) and by everyone else."""
    terms = [author_term(login) for login in r.exempt_logins]
    exempt = f"-is:draft ({' OR '.join(terms)})" if terms else ""
    return exempt, " ".join(["-is:draft", *(f"-{t}" for t in terms)])


def bots_part(r: Report, s: Style, exempt_q: str) -> str:
    """The exempt-author PR count, or "" when no authors are exempt."""
    if not exempt_q:
        return ""
    return prs_link(r, s, plural(r.pr_counts.exempt, "bot"), exempt_q)


def open_now_line(r: Report, s: Style) -> str:
    issues = sum(n for _, n, _ in r.issue_counts)
    by_priority = " · ".join(
        issues_link(r, s, f"{name} {n}", qualifier) if qualifier else f"{name} {n}"
        for name, n, qualifier in r.issue_counts
    )
    c = r.pr_counts
    exempt_q, ready_q = author_qualifiers(r)
    groups = [prs_link(r, s, plural(r.drafts, "draft"), "is:draft")]
    if bots := bots_part(r, s, exempt_q):
        groups.append(bots)
    ready = prs_link(r, s, f"{c.awaiting + c.feedback} ready for review", ready_q)
    # The reply-based groups have no GitHub search equivalent, so no links.
    standing = (
        f"{c.awaiting} awaiting first reply · {c.feedback} with reviewer feedback"
    )
    groups.append(f"{ready}: {standing}")
    return (
        f"{issues_link(r, s, f'Issues {issues}')} ({by_priority}) · "
        f"{prs_link(r, s, f'PRs {r.open_prs}')} ({' · '.join(groups)}) · "
        f"Total {issues + r.open_prs}"
    )


def activity_lines(r: Report, s: Style) -> list[str]:
    lines = [" · ".join(f"{t.name} {t.total}" for t in r.activity)]
    for t in r.activity:
        if not t.total:
            continue
        lines.append(f"{t.name}: {ref_list(t, r.max_items, s, x_ref)}")
    return lines


def x_ref(x: Ref) -> str:
    return x.ref


def ref_list(t: Tally, limit: int, s: Style, text: Callable[[Ref], str]) -> str:
    refs = [s.link(text(x), x.url) for x in t.items[:limit]]
    if t.total > len(refs):
        refs.append(f"+{t.total - len(refs)} more")
    return ", ".join(refs)


def slack_time(at: datetime) -> str:
    return f"{at:%a %b} {at.day} {at:%H:%M}"


def slack_window(r: Report) -> str:
    start, end = r.since.astimezone(r.tz), r.now.astimezone(r.tz)
    return f"{slack_time(start)} → {slack_time(end)} {end:%Z}"


# Marks for the configured priorities, most urgent first.
PRIORITY_MARKS = ("🔴", "🟠", "🟡")


def slack_open_now(r: Report) -> str:
    s = SLACK
    issues = sum(n for _, n, _ in r.issue_counts)
    marks = list(PRIORITY_MARKS[: len(r.issue_counts) - 1]) + ["⚪"]
    names = [name for name, _, _ in r.issue_counts[:-1]] + ["not prioritized"]
    by_priority = [
        f"{mark} " + (issues_link(r, s, f"{n} {name}", q) if q else f"{n} {name}")
        for mark, name, (_, n, q) in zip(marks, names, r.issue_counts)
    ]
    c = r.pr_counts
    exempt_q, ready_q = author_qualifiers(r)
    ready = prs_link(r, s, f"{c.awaiting + c.feedback} ready for review", ready_q)
    by_author = [
        f"📝 {prs_link(r, s, plural(r.drafts, 'draft'), 'is:draft')}",
        f"👀 {ready}",
    ]
    if bots := bots_part(r, s, exempt_q):
        by_author.append(f"🤖 {bots}")
    total_issues = issues_link(r, s, plural(issues, "issue"))
    total_prs = prs_link(r, s, plural(r.open_prs, "PR"))
    return "\n".join(
        (
            f"*Open now: {issues + r.open_prs}*",
            "  ·  ".join([f"*{total_issues}*", *by_priority]),
            "  ·  ".join([f"*{total_prs}*", *by_author]),
        )
    )


def slack_activity(r: Report) -> str:
    by_name = {t.name: t for t in r.activity}

    def total(name: str) -> int:
        return by_name[name].total if name in by_name else 0

    heading = (
        "Last 24h"
        if _one_day(r.since.astimezone(r.tz), r.now.astimezone(r.tz))
        else f"Since {r.since.astimezone(r.tz):%A}"
    )
    span = (
        f"{r.since.astimezone(r.tz).isoformat()}.."
        f"{r.now.astimezone(r.tz).replace(microsecond=0).isoformat()}"
    )
    closed = SLACK.link(
        f"Closed issues {total(ISSUES_CLOSED)}",
        search_url(r, "issues", f"is:issue is:closed closed:{span}"),
    )
    merged = SLACK.link(
        f"Merged PRs {total(PRS_MERGED)}",
        search_url(r, "pulls", f"is:pr is:merged merged:{span}"),
    )
    new = by_name[NEW_WAITING].items if NEW_WAITING in by_name else ()
    new_prs = sum(x.ref.startswith("PR ") for x in new)
    links = dict(r.new_links)

    def new_count(kind: str, n: int) -> str:
        text = plural(n, kind.lower() if kind == "Issue" else kind)
        return SLACK.link(text, links[kind]) if kind in links else text

    return (
        f"*{heading}* ({slack_window(r)})\n"
        f"✅ {closed}   🚀 {merged}   "
        f"🆕 {NEW_WAITING} {len(new)} "
        f"({new_count('Issue', len(new) - new_prs)} · {new_count('PR', new_prs)})"
    )


def pr_links(prs: Iterable[LinkedPR], s: Style) -> str:
    return ", ".join(s.link(f"PR #{p.number}", p.url) for p in prs)


def queue_line(q: QueueItem, r: Report, s: Style) -> str:
    parts = [f"{s.link(q.ref, q.url)} {s.text(shorten(q.title))}", q.missing]
    if q.no_reply:
        parts.append(NO_REPLY)
    if q.due:
        due = f"SLA due {short_date(q.due, r)}"
        parts.append(f"{due} ({q.status})" if q.status else due)
    parts += [f"owner: {s.text(q.owner)}", f"author: {s.text(q.author)}"]
    if q.open_prs:
        parts.append(f"open PRs: {pr_links(q.open_prs, s)}")
    return " · ".join(parts)


def fix_due(p: PriorityItem, r: Report) -> str:
    days = days_until(p.due, r)
    if p.due <= r.now:
        left = f"overdue by {plural(-days, 'day')}" if days < 0 else "overdue"
    else:
        left = f"{plural(days, 'day')} left"
    return f"fix due {short_date(p.due, r)} ({left})"


def linked_detail(p: LinkedPR, r: Report, s: Style) -> str:
    detail = [p.state, plural(p.comments, "comment")]
    if p.updated:
        detail.append(f"last activity {short_date(p.updated, r)}")
    return f"{s.link(f'PR #{p.number}', p.url)} ({', '.join(detail)})"


def linked_summary(prs: tuple[LinkedPR, ...], r: Report, s: Style) -> str:
    """Open pull requests first, then the most recently active."""
    oldest = datetime.min.replace(tzinfo=timezone.utc)
    ordered = sorted(
        prs, key=lambda p: (not p.is_open, -(p.updated or oldest).timestamp())
    )
    shown = [linked_detail(p, r, s) for p in ordered[:LINKED_LIMIT]]
    if len(prs) > LINKED_LIMIT:
        shown.append(f"+{len(prs) - LINKED_LIMIT} more")
    return ", ".join(shown) or "none"


def priority_line(p: PriorityItem, r: Report, s: Style) -> str:
    reply = short_date(p.last_reply, r) if p.last_reply else "none"
    linked = linked_summary(p.linked, r, s)
    return " · ".join(
        [
            p.priority,
            f"{s.link(p.ref, p.url)} {s.text(shorten(p.title))}",
            f"owner: {s.text(p.owner)}",
            f"priority set {short_date(p.set_at, r)}",
            fix_due(p, r),
            f"last team reply {reply}",
            f"linked PRs: {linked}",
        ]
    )


def capped(lines: list[str], limit: int) -> list[str]:
    if len(lines) <= limit:
        return lines
    return lines[:limit] + [f"…and {len(lines) - limit} more"]


def window_label(days: int) -> str:
    """For example "last 2 weeks" or "last 10 days"."""
    if days % 7 == 0:
        return f"last {plural(days // 7, 'week')}"
    return f"last {plural(days, 'day')}"


def external_title(r: Report) -> str:
    assert r.external is not None
    return f"External PRs — {window_label(r.external.window_days)}"


def external_line(r: Report) -> str:
    """For example "16 of 22 resolved (14 merged · 2 closed) · 11.2 days on average
    to resolve"."""
    x = r.external
    assert x is not None
    if not x.resolved:
        return f"0 of {x.total} resolved" if x.total else "None resolved."
    average = f"{x.average_days:.1f}" if x.average_days is not None else BLANK
    return (
        f"{x.resolved} of {x.total} resolved ({x.merged} merged · {x.closed} closed)"
        f" · {average} days on average to resolve"
    )


def still_open_line(r: Report) -> str:
    """For example "6 (1 awaiting first reply · 5 with reviewer feedback)"."""
    x = r.external
    assert x is not None
    if not x.still_open:
        return "None"
    return (
        f"{x.still_open} ({x.open_awaiting} awaiting first reply"
        f" · {x.open_feedback} with reviewer feedback)"
    )


def stale_title(r: Report) -> str:
    return f"Stale external PRs (>{r.stale_after_days} days) ({len(r.stale)})"


def stale_note(r: Report) -> str:
    return (
        f"PRs from outside the team open more than {r.stale_after_days} days,"
        " drafts excluded, oldest first."
    )


def age_days(start: datetime, r: Report) -> int:
    return (r.now - start).days


def stale_line(x: StaleItem, r: Report, s: Style) -> str:
    return (
        f"{s.link(x.ref, x.url)} {s.text(shorten(x.title))} · author: {s.text(x.author)}"
        f" · {age_days(x.opened, r)}d old · quiet {age_days(x.last_activity, r)}d"
        f" · owner: {s.text(x.owner)}"
    )


def report_sections(r: Report, s: Style) -> list[tuple[str, list[str]]]:
    queue = [queue_line(q, r, s) for q in r.queue] or ["Nothing needs action."]
    sections = [
        ("Open now", [open_now_line(r, s)]),
        (r.window, activity_lines(r, s)),
        (f"Needs action ({len(r.queue)})", capped(queue, r.max_items)),
    ]
    if r.has_fix_targets:
        lines = [priority_line(p, r, s) for p in r.priority_shown]
        sections.append(
            (PRIORITY_TITLE, [priority_summary(r, s), *capped(lines, r.max_items)])
        )
    if r.external is not None:
        sections.append(
            (external_title(r), [external_line(r), f"Still open: {still_open_line(r)}"])
        )
        stale = [stale_line(x, r, s) for x in r.stale] or ["None."]
        sections.append((stale_title(r), [stale_note(r), *capped(stale, r.max_items)]))
    return sections


PRIORITY_TITLE = "Fix deadlines"


def priority_summary(r: Report, s: Style) -> str:
    """For example "2 overdue · None due within 30 calendar days · 8 due later · View issues"."""
    if not r.priority:
        return "No open issues with a fix deadline."
    if r.priority_within:
        overdue = sum(p.status == BREACHED for p in r.priority_shown)
        due = len(r.priority_shown) - overdue
        within = plural(r.priority_within, "calendar day")
        parts = [f"{overdue} overdue"] if overdue else []
        parts.append(f"{due or 'None'} due within {within}")
        if r.priority_later:
            parts.append(f"{r.priority_later} due later")
    else:
        parts = [f"{len(r.priority)} open"]
    query = f"is:issue is:open {r.priority_query}"
    parts.append(s.link("View issues", search_url(r, "issues", query)))
    return " · ".join(parts)


ALL_CLEAR = "✅ Nothing is waiting on the team, and every fix is on track."


def mrkdwn(text: str) -> dict:
    return {"type": "section", "text": {"type": "mrkdwn", "text": text}}


def raw_cell(text: str) -> dict:
    return {"type": "raw_text", "text": text or BLANK}


def rich_cell(*parts: str | tuple[str, str]) -> dict:
    """Plain strings are text; (text, url) pairs are links."""
    elements = [
        {"type": "link", "text": p[0], "url": p[1]}
        if isinstance(p, tuple)
        else {"type": "text", "text": p}
        for p in parts
        if p
    ] or [{"type": "text", "text": BLANK}]
    return {
        "type": "rich_text",
        "elements": [{"type": "rich_text_section", "elements": elements}],
    }


def table(header: tuple[str, ...], rows: list[list[dict]], wrap: int = -1) -> dict:
    block: dict = {"type": "table", "rows": [[raw_cell(h) for h in header]] + rows}
    if wrap >= 0:
        # Slack rejects null here, though its docs show it; {} gives a column the default.
        block["column_settings"] = [{}] * wrap + [{"is_wrapped": True}]
    return block


def status_marker(status: str) -> str:
    return {BREACHED: "🔴", DUE_SOON: "🟡"}.get(status, "")


def number_link(ref: str, url: str) -> tuple[str, str]:
    return f"#{ref.rsplit('#', 1)[-1]}", url


def pr_number_links(prs: Iterable[LinkedPR]) -> list[str | tuple[str, str]]:
    parts: list[str | tuple[str, str]] = []
    for i, p in enumerate(prs):
        parts += ([" "] if i else []) + [(f"#{p.number}", p.url)]
    return parts


WAITING_FOR = {NO_REPLY: "First reply", NO_PRIORITY: "Priority"}


def waiting_for(q: QueueItem) -> str:
    if q.missing.startswith(MISPRIORITIZED):
        text = "Fix priority"
    else:
        text = WAITING_FOR.get(q.missing, q.missing)
    return f"{text} + first reply" if q.no_reply else text


def queue_row(q: QueueItem, r: Report) -> list[dict]:
    kind = q.ref.split()[0]
    due = short_date(q.due, r) if q.due else ""
    marks = status_marker(q.status) + ("🆕" if q.new else "")
    return [
        raw_cell(kind),
        rich_cell(f"{marks} " if marks else "", number_link(q.ref, q.url)),
        raw_cell(shorten(q.title, 60)),
        raw_cell(waiting_for(q)),
        raw_cell(due),
        raw_cell(q.author),
        raw_cell("" if q.owner == "none" else q.owner),
        rich_cell(*pr_number_links(q.open_prs)),
    ]


def days_left(p: PriorityItem, r: Report) -> str:
    if p.due > r.now:
        return str(days_until(p.due, r))
    days = days_until(p.due, r)
    return f"overdue {-days}d" if days < 0 else "overdue"


def compact_linked(prs: tuple[LinkedPR, ...], merged_url: str = "") -> dict:
    """Open pull requests as links, then a count of the merged ones."""
    open_prs = [p for p in prs if p.is_open]
    parts = pr_number_links(open_prs[:3])
    if len(open_prs) > 3:
        parts.append(f" · +{len(open_prs) - 3} open")
    merged = sum(p.state == "merged" for p in prs)
    if merged:
        if parts:
            parts.append(" · ")
        text = f"{merged} merged"
        parts.append((text, merged_url) if merged_url else text)
    return rich_cell(*parts) if parts else raw_cell("none")


def priority_row(p: PriorityItem, r: Report) -> list[dict]:
    priority = f"{status_marker(p.status)} {p.priority}".strip()
    return [
        raw_cell(priority),
        rich_cell(number_link(p.ref, p.url)),
        raw_cell(shorten(p.title, 50)),
        raw_cell(p.owner),
        raw_cell(short_date(p.due, r)),
        raw_cell(days_left(p, r)),
        raw_cell(short_date(p.last_reply, r) if p.last_reply else "⚠️ none"),
        compact_linked(p.linked, dict(r.merged_links).get(p.ref, "")),
    ]


def stale_row(x: StaleItem, r: Report) -> list[dict]:
    return [
        rich_cell(number_link(x.ref, x.url)),
        raw_cell(shorten(x.title, 60)),
        raw_cell(x.author),
        raw_cell(f"{age_days(x.opened, r)}d"),
        raw_cell("" if x.owner == "none" else x.owner),
        raw_cell(f"{age_days(x.last_activity, r)}d"),
    ]


STALE_HEADER = ("PR", "Title", "Author", "Age", "Owner", "Quiet")


QUEUE_HEADER = (
    "Type",
    "Item",
    "Title",
    "Waiting for",
    "Due",
    "Author",
    "Owner",
    "Open PRs",
)
PRIORITY_HEADER = (
    "Priority",
    "Issue",
    "Title",
    "Owner",
    "Fix due",
    "Calendar days left",
    "Last team reply",
    "Linked PRs",
)


def table_blocks(r: Report, limit: int) -> list[dict]:
    """The Needs action, Fix deadlines and stale external PR tables, at most
    `limit` rows per group."""
    return queue_and_priority_blocks(r, limit) + stale_blocks(r, limit)


def stale_blocks(r: Report, limit: int) -> list[dict]:
    if r.external is None:
        return []
    blocks = [
        {"type": "divider"},
        mrkdwn(
            f"*{external_title(r)}:* {external_line(r)}\n"
            f"*Still open:* {still_open_line(r)}"
        ),
        mrkdwn(f"*{stale_title(r)}*\n_{stale_note(r)}_"),
    ]
    limit = min(limit, SLACK_TABLE_ROWS)
    if not r.stale:
        return blocks + [mrkdwn("None.")]
    rows = [stale_row(x, r) for x in r.stale[:limit]]
    blocks.append(table(STALE_HEADER, rows, wrap=1))
    if len(r.stale) > limit:
        blocks.append(mrkdwn(f"…and {len(r.stale) - limit} more not shown."))
    return blocks


def queue_and_priority_blocks(r: Report, limit: int) -> list[dict]:
    s = SLACK
    blocks = [mrkdwn(f"*Needs action ({len(r.queue)})*")]
    shown = list(r.queue[: min(limit, SLACK_TABLE_ROWS)])
    if shown:
        blocks.append(table(QUEUE_HEADER, [queue_row(q, r) for q in shown], wrap=2))
    else:
        blocks.append(mrkdwn("Nothing needs action."))
    hidden = len(r.queue) - len(shown)
    if hidden:
        issues = search_url(r, "issues", "is:issue is:open")
        pulls = search_url(r, "pulls", "is:pr is:open")
        blocks.append(
            mrkdwn(
                f"…and {hidden} more. Full lists: {s.link('open issues', issues)}"
                f" · {s.link('open PRs', pulls)}"
            )
        )
    if not r.has_fix_targets:
        return blocks
    blocks += [
        {"type": "divider"},
        mrkdwn(f"*{PRIORITY_TITLE}*"),
        mrkdwn(priority_summary(r, s)),
    ]
    limit = min(limit, SLACK_TABLE_ROWS)
    shown = r.priority_shown
    if shown:
        rows = [priority_row(p, r) for p in shown[:limit]]
        blocks.append(table(PRIORITY_HEADER, rows))
    if len(shown) > limit:
        blocks.append(mrkdwn(f"…and {len(shown) - limit} more not shown."))
    return blocks


def table_chars(blocks: list[dict]) -> int:
    """Characters in table cells, counting link URLs to stay on the safe side."""

    def count(node: object) -> int:
        if isinstance(node, dict):
            return sum(
                len(v) if k in ("text", "url") and isinstance(v, str) else count(v)
                for k, v in node.items()
            )
        if isinstance(node, list):
            return sum(count(v) for v in node)
        return 0

    return sum(count(b["rows"]) for b in blocks if b["type"] == "table")


def to_slack(r: Report, header: bool = True) -> dict:
    """The digest as a Slack message; without `header` when the thread names it."""
    blocks: list[dict] = []
    if header:
        local = r.now.astimezone(r.tz)
        title = f"📊 {r.title} — Daily Summary · {local:%a %b} {local.day}"
        blocks += [
            {"type": "header", "text": {"type": "plain_text", "text": title}},
            {"type": "divider"},
        ]
    if not r.needs_attention:
        blocks.append(mrkdwn(ALL_CLEAR))
    blocks += [mrkdwn(slack_open_now(r)), mrkdwn(slack_activity(r))]
    limit = r.max_items
    tables = table_blocks(r, limit)
    while limit > 1 and table_chars(tables) > SLACK_TABLE_LIMIT:
        limit -= 1
        tables = table_blocks(r, limit)
    blocks += tables
    if r.on_call:
        blocks += [{"type": "divider"}, mrkdwn(on_call_line(r, SLACK))]
    return {"text": r.heading, "blocks": blocks}


def on_call_line(r: Report, s: Style) -> str:
    """For example "📟 On call: @Jane (until Mon Dec 14 08:00 PST)"."""
    oc = r.on_call
    assert oc is not None
    who = f"<@{oc.slack_id}>" if s is SLACK and oc.slack_id else s.text(oc.name)
    until = ""
    if oc.until:
        local = oc.until.astimezone(r.tz)
        until = f" (until {slack_time(local)} {local:%Z})"
    return f"📟 On call: {who}{until}"


def to_markdown(r: Report) -> str:
    out = [f"## {r.heading}", ""]
    if not r.needs_attention:
        out += [ALL_CLEAR, ""]
    for heading, lines in report_sections(r, MARKDOWN):
        out.append(f"### {heading}")
        out += [f"- {line}" for line in lines]
        out.append("")
    if r.on_call:
        out += [on_call_line(r, MARKDOWN), ""]
    return "\n".join(out)


class GitHubClient:
    def __init__(self, api_url: str, token: str) -> None:
        self.api_url = api_url.rstrip("/")
        self.headers = {
            "Accept": "application/vnd.github+json",
            "Authorization": f"Bearer {token}",
            "User-Agent": "sla-digest",
            "X-GitHub-Api-Version": "2022-11-28",
        }

    def _get(self, url: str) -> tuple[object, str]:
        request = urllib.request.Request(url, headers=self.headers)
        with urllib.request.urlopen(request, timeout=30) as response:
            return json.load(response), response.headers.get("Link", "")

    def paginate(self, path: str, params: dict[str, str]) -> Iterator[dict]:
        url: str | None = f"{self.api_url}{path}?{urllib.parse.urlencode(params)}"
        while url:
            data, link = self._get(url)
            yield from data  # type: ignore[misc]
            match = re.search(r'<([^>]+)>;\s*rel="next"', link)
            url = match.group(1) if match else None

    def search(self, query: str, limit: int) -> tuple[list[dict], int]:
        """Return the oldest `limit` matches (at most 100) and the total count."""
        params = urllib.parse.urlencode(
            {
                "q": query,
                "sort": "created",
                "order": "asc",
                "per_page": str(max(1, min(limit, 100))),
            }
        )
        data, _ = self._get(f"{self.api_url}/search/issues?{params}")
        return data["items"][:limit], int(data["total_count"])  # type: ignore[index]

    def search_all(self, query: str) -> list[dict]:
        """Every match, up to the 1,000 that search returns."""
        items: list[dict] = []
        for page in range(1, 11):
            params = urllib.parse.urlencode(
                {"q": query, "per_page": "100", "page": str(page)}
            )
            data, _ = self._get(f"{self.api_url}/search/issues?{params}")
            batch = data["items"]  # type: ignore[index]
            items += batch
            if len(batch) < 100:
                break
        return items

    def matches(self, query: str) -> set[int] | None:
        """Numbers matched by `query` as the web search runs it, or None."""
        params = urllib.parse.urlencode(
            {"q": query, "advanced_search": "true", "per_page": "100"}
        )
        try:
            data, _ = self._get(f"{self.api_url}/search/issues?{params}")
        except (urllib.error.URLError, OSError, ValueError):
            return None
        items = data["items"]  # type: ignore[index]
        if int(data["total_count"]) != len(items):  # type: ignore[index]
            return None
        return {int(i["number"]) for i in items}


def exact_search_url(
    client: GitHubClient,
    repo: str,
    r: Report,
    page: str,
    qualifier: str,
    numbers: list[int],
) -> str:
    """A search URL for exactly `numbers`, or "" if GitHub search can't give one.

    Search has no number qualifier, and bare numbers also match text, so a
    number-list search is used only after it returns exactly those items.
    """
    if not numbers or len(numbers) > 50:
        return ""
    query = f"{qualifier} {' '.join(map(str, numbers))}"
    if client.matches(f"repo:{repo} {query}") != set(numbers):
        return ""
    return search_url(r, page, query)


def new_item_links(
    client: GitHubClient, repo: str, r: Report
) -> tuple[tuple[str, str], ...]:
    """Links to exactly the new issues and PRs, where GitHub search finds them."""
    new = next((t.items for t in r.activity if t.name == NEW_WAITING), ())
    links = []
    for kind, page, qualifier in (
        ("Issue", "issues", "is:issue is:open"),
        ("PR", "pulls", "is:pr is:open"),
    ):
        numbers = [
            int(x.ref.rsplit("#", 1)[-1]) for x in new if x.ref.startswith(f"{kind} ")
        ]
        if url := exact_search_url(client, repo, r, page, qualifier, numbers):
            links.append((kind, url))
    return tuple(links)


# Most searches spent on "N merged" links; GitHub allows 30 searches a minute.
MERGED_SEARCHES = 20


def merged_links(
    client: GitHubClient, repo: str, r: Report
) -> tuple[tuple[str, str], ...]:
    """(issue ref, link to its merged PRs) for the Fix deadlines rows shown.

    Falls back to the issue itself, which lists its linked PRs, when no search
    finds exactly the merged ones.
    """
    links = []
    searches = 0
    for p in r.priority_shown[: r.max_items]:
        merged = [x for x in p.linked if x.state == "merged"]
        if not merged:
            continue
        url = merged[0].url if len(merged) == 1 else ""
        if not url and searches < MERGED_SEARCHES:
            searches += 1
            numbers = sorted(x.number for x in merged)
            url = exact_search_url(client, repo, r, "pulls", "is:pr is:merged", numbers)
        links.append((p.ref, url or p.url))
    return tuple(links)


def collect(
    client: GitHubClient,
    repo: str,
    cfg: Config,
    now: datetime,
    server_url: str = "https://github.com",
) -> Report:
    page = {"state": "open", "per_page": "100"}
    start, end, window = activity_window(cfg.calendar, now)

    def timeline(number: int, pull: bool = False) -> list[Activity]:
        params = {"per_page": "100"}
        events = list(
            client.paginate(f"/repos/{repo}/issues/{number}/timeline", params)
        )
        if pull:
            # The timeline leaves out reviews that only reply in an existing thread.
            seen = {e.get("id") for e in events if e.get("event") == "reviewed"}
            events += [
                {**r, "event": "reviewed"}
                for r in client.paginate(
                    f"/repos/{repo}/pulls/{number}/reviews", params
                )
                if r.get("id") not in seen
            ]
        return parse_timeline(events, repo)

    queue: list[QueueItem] = []
    priority: list[PriorityItem] = []
    stale: list[StaleItem] = []
    open_external = {"awaiting": 0, "feedback": 0}
    open_prs = drafts = 0
    standing = {"awaiting": 0, "feedback": 0, "exempt": 0}
    for pr in client.paginate(f"/repos/{repo}/pulls", page):
        open_prs += 1
        if pr.get("draft"):
            drafts += 1
            continue
        if cfg.is_exempt(login_of(pr)):
            standing["exempt"] += 1
            continue
        acts = timeline(pr["number"], pull=True)
        if old := stale_item(pr, acts, cfg, now):
            stale.append(old)
        item = evaluate_pr(pr, acts, cfg, now)
        if cfg.is_external(pr):
            open_external["awaiting" if item else "feedback"] += 1
        if item:
            queue.append(item)
            standing["awaiting"] += 1
        else:
            standing["feedback"] += 1

    priorities: list[IssuePriority] = []
    for issue in client.paginate(f"/repos/{repo}/issues", page):
        if "pull_request" in issue:
            continue
        acts = timeline(issue["number"])
        priorities.append(issue_priority(issue, cfg))
        queued, prioritized = evaluate_issue(issue, acts, cfg, now)
        if queued and not cfg.is_exempt(login_of(issue)):
            queue.append(queued)
        if prioritized:
            priority.append(prioritized)

    activity = []
    for name, query in activity_queries(repo, start, end):
        items, total = client.search(query, cfg.max_items)
        activity.append(Tally(name, tuple(search_ref(i) for i in items), total))
    resolved_since = now - timedelta(days=cfg.external_window_days)
    external = replace(
        external_stats(client.search_all(resolved_query(repo, resolved_since)), cfg),
        open_awaiting=open_external["awaiting"],
        open_feedback=open_external["feedback"],
    )
    report = build_report(
        cfg,
        repo,
        now,
        start,
        window,
        priorities,
        open_prs,
        drafts,
        queue,
        priority,
        activity,
        server_url,
        PRCounts(**standing),
        external,
        stale,
    )
    return replace(
        report,
        new_links=new_item_links(client, repo, report),
        merged_links=merged_links(client, repo, report),
    )


def post_slack(webhook_url: str, payload: dict) -> None:
    request = urllib.request.Request(
        webhook_url,
        data=json.dumps(payload).encode(),
        headers={"Content-Type": "application/json"},
        method="POST",
    )
    with urllib.request.urlopen(request, timeout=30) as response:
        if response.status != 200:
            raise RuntimeError(f"Slack webhook returned HTTP {response.status}")


class SlackClient:
    """The few Slack Web API methods the digest uses, with a bot token."""

    def __init__(self, token: str, api_url: str = "https://slack.com/api") -> None:
        self.api_url = api_url.rstrip("/")
        self.token = token

    def call(self, method: str, payload: dict, read: bool = False) -> dict:
        headers = {"Authorization": f"Bearer {self.token}"}
        url = f"{self.api_url}/{method}"
        if read:
            url += f"?{urllib.parse.urlencode(payload)}"
            data = None
        else:
            headers["Content-Type"] = "application/json; charset=utf-8"
            data = json.dumps(payload).encode()
        request = urllib.request.Request(url, data=data, headers=headers)
        with urllib.request.urlopen(request, timeout=30) as response:
            body = json.load(response)
        if not body.get("ok"):
            needed = f" (needs {body['needed']})" if body.get("needed") else ""
            raise RuntimeError(f"Slack {method} failed: {body.get('error')}{needed}")
        return body


# Most history pages read while looking for the thread; Slack returns up to 200
# messages per page.
THREAD_SEARCH_PAGES = 10


def thread_title(cfg: Config, now: datetime) -> tuple[str, datetime | None]:
    """The thread's title for `now`, and the earliest time its parent can be from.

    "{date}" in the title starts a new thread each day, so only today's
    messages are searched.
    """
    if "{date}" not in cfg.thread_title:
        return cfg.thread_title, None
    local = now.astimezone(cfg.calendar.tz)
    start = local.replace(hour=0, minute=0, second=0, microsecond=0)
    return cfg.thread_title.replace("{date}", f"{local:%a %b} {local.day}"), start


def find_thread(
    slack: SlackClient, channel: str, text: str, bot_id: str, oldest: datetime | None
) -> dict | None:
    """This bot's top-level message `text` in `channel`, if there is one."""
    params = {"channel": channel, "limit": "200"}
    if oldest:
        params["oldest"] = f"{oldest.timestamp():.6f}"
    for _ in range(THREAD_SEARCH_PAGES):
        page = slack.call("conversations.history", params, read=True)
        for m in page.get("messages", []):
            if m.get("bot_id") == bot_id and m.get("text") == text:
                return m
        cursor = page.get("response_metadata", {}).get("next_cursor")
        if not cursor:
            break
        params["cursor"] = cursor
    return None


# Slack API failures: an `ok: false` reply, or a timeout, HTTP error, or bad body.
SLACK_ERRORS = (RuntimeError, urllib.error.URLError, OSError, ValueError, KeyError)


def post_in_thread(
    slack: SlackClient, channel: str, cfg: Config, now: datetime, payload: dict
) -> bool:
    """Reply with `payload` in the digest thread, starting it if needed.

    Returns whether a new thread was started.
    """
    title, oldest = thread_title(cfg, now)
    text = slack_escape(title)
    bot_id = slack.call("auth.test", {})["bot_id"]
    parent = find_thread(slack, channel, text, bot_id, oldest)
    if parent:
        ts = parent["ts"]
    else:
        ts = slack.call("chat.postMessage", {"channel": channel, "text": text})["ts"]
    slack.call("chat.postMessage", {**payload, "channel": channel, "thread_ts": ts})
    return parent is None


def fetch_on_call(
    key: str, schedule: str, api_url: str = "https://api.pagerduty.com"
) -> OnCall | None:
    """Who is on call in `schedule` now, or None if nobody is."""
    params = urllib.parse.urlencode(
        [("schedule_ids[]", schedule), ("earliest", "true"), ("include[]", "users")]
    )
    request = urllib.request.Request(
        f"{api_url.rstrip('/')}/oncalls?{params}",
        headers={
            "Accept": "application/vnd.pagerduty+json;version=2",
            "Authorization": f"Token token={key}",
        },
    )
    with urllib.request.urlopen(request, timeout=30) as response:
        oncalls = json.load(response).get("oncalls") or []
    if not oncalls:
        return None
    # One entry per escalation policy level that uses the schedule.
    first = min(oncalls, key=lambda o: o.get("escalation_level") or 1)
    user = first["user"]
    end = first.get("end")
    return OnCall(
        name=user.get("name") or user.get("summary", ""),
        until=parse_time(end) if end else None,
        email=user.get("email", ""),
    )


def find_on_call(key: str, schedule: str, slack: SlackClient | None) -> OnCall | None:
    """The on-call person with their Slack ID, warning rather than failing."""
    try:
        on_call = fetch_on_call(key, schedule)
    except (urllib.error.URLError, OSError, ValueError, KeyError) as e:
        print(f"::warning::Couldn't read the PagerDuty on-call: {e}")
        return None
    if on_call and on_call.email and slack:
        try:
            user = slack.call(
                "users.lookupByEmail", {"email": on_call.email}, read=True
            )["user"]
            on_call = replace(on_call, slack_id=user["id"])
        except SLACK_ERRORS as e:
            print(f"::warning::Couldn't find the on-call person in Slack: {e}")
    return on_call


def status_line(r: Report) -> str:
    """The digest's counts, without any item or login."""
    parts = [f"{len(r.queue)} need action"]
    if r.has_fix_targets:
        parts.append(f"{len(r.priority)} with a fix deadline")
    if r.external is not None:
        x = r.external
        parts.append(f"{x.resolved} of {plural(x.total, 'external PR')} resolved")
        parts.append(f"{x.still_open} still open")
        parts.append(plural(len(r.stale), "stale external PR"))
    return f"{r.heading}: {', '.join(parts)}"


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    parser.add_argument("--config", default=".github/sla.toml")
    parser.add_argument(
        "--dry-run", action="store_true", help="build the digest without posting it"
    )
    args = parser.parse_args(argv)

    # Actions logs and job summaries are public, and team membership may be
    # private: in Actions, hide the logins and show counts only.
    in_actions = os.environ.get("GITHUB_ACTIONS") == "true"
    team = [u for u in re.split(r"[\s,]+", os.environ.get(TEAM_USERS_ENV, "")) if u]
    if in_actions:
        for login in sorted({v for u in team for v in (u, u.lower())}):
            print(f"::add-mask::{login}")

    with open(args.config, "rb") as f:
        cfg = parse_config(tomllib.load(f))
    cfg = replace(cfg, users=cfg.users | {u.lower() for u in team})
    if not cfg.users:
        print(
            f"No maintainers: set {TEAM_USERS_ENV} or maintainers.users in "
            f"{args.config}.",
            file=sys.stderr,
        )
        return 2
    now = datetime.now(timezone.utc)

    bot_token = os.environ.get("SLACK_BOT_TOKEN", "")
    channel = os.environ.get("SLACK_CHANNEL_ID", "")
    if bot_token and not channel and not args.dry_run:
        print("SLACK_CHANNEL_ID must be set with SLACK_BOT_TOKEN.", file=sys.stderr)
        return 2

    repo = os.environ.get("GITHUB_REPOSITORY", "")
    token = os.environ.get("GITHUB_TOKEN", "")
    if not repo or not token:
        print("GITHUB_REPOSITORY and GITHUB_TOKEN must be set.", file=sys.stderr)
        return 2
    client = GitHubClient(
        os.environ.get("GITHUB_API_URL", "https://api.github.com"), token
    )
    server_url = os.environ.get("GITHUB_SERVER_URL", "https://github.com")
    report = collect(client, repo, cfg, now, server_url)
    slack = SlackClient(bot_token) if bot_token else None
    pd_key = os.environ.get("PAGERDUTY_API_KEY", "")
    schedule = os.environ.get("PAGERDUTY_SCHEDULE_ID", "")
    if pd_key and schedule:
        report = replace(report, on_call=find_on_call(pd_key, schedule, slack))

    webhook = os.environ.get("SLACK_WEBHOOK_URL", "")
    if args.dry_run:
        outcome = "Dry run: not posted to Slack."
    elif not report.needs_attention and not cfg.post_when_empty:
        outcome = "Nothing needs attention: not posted to Slack."
    elif slack:
        if cfg.thread_title:
            payload = to_slack(report, header=False)
            started = post_in_thread(slack, channel, cfg, now, payload)
            title, _ = thread_title(cfg, now)
            verb = "Started" if started else "Replied in"
            outcome = f"{verb} the Slack thread {title!r}."
        else:
            slack.call("chat.postMessage", {**to_slack(report), "channel": channel})
            outcome = "Posted to Slack."
    elif webhook:
        if cfg.thread_title:
            print("::warning::thread_title needs SLACK_BOT_TOKEN; posted unthreaded.")
        post_slack(webhook, to_slack(report))
        outcome = "Posted to Slack."
    else:
        print(
            "::warning::Neither SLACK_BOT_TOKEN nor SLACK_WEBHOOK_URL is set; "
            "the digest was not posted."
        )
        outcome = "Not posted: no Slack credentials are set."

    body = status_line(report) if in_actions else to_markdown(report)
    text = f"{body}\n\n{outcome}\n"
    print(text)
    summary = os.environ.get("GITHUB_STEP_SUMMARY")
    if summary:
        with open(summary, "a", encoding="utf-8") as f:
            f.write(text)
    return 0


if __name__ == "__main__":
    sys.exit(main())
