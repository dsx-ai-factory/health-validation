# SPDX-FileCopyrightText: Copyright (c) 2026, NVIDIA CORPORATION & AFFILIATES. All rights reserved.
# SPDX-License-Identifier: Apache-2.0

"""Close issues whose reporter has not answered a request for information in 30 days."""

from __future__ import annotations

import argparse
import json
import os
import re
import sys
import urllib.error
import urllib.parse
import urllib.request
from collections.abc import Iterator, Sequence
from dataclasses import dataclass
from datetime import datetime, timedelta, timezone
from typing import Protocol

LABEL = "waiting on author"
# Maintainers already use this label to keep an issue away from the stale
# workflow; it keeps this job from closing the issue too.
FROZEN_LABEL = "lifecycle/frozen"
WAIT = timedelta(days=30)

# The reply job in waiting-on-author.yml reopens an issue only when the bot's
# last comment on it carries this. The stale workflow also closes as
# github-actions[bot] after a comment of its own, and its closes stay closed.
CLOSE_MARKER = "<!-- waiting-on-author:close -->"

# Outside reporters cannot reopen an issue that someone else closed, so the
# comment asks for a reply, which the waiting-on-author workflow turns into a
# reopen. Only the reporter's comment does that, hence "if you opened it".
CLOSE_MESSAGE = (
    f"We asked for more information and have not heard back in {WAIT.days} "
    "days, so we are closing this issue for now. If you opened it and can "
    "still provide the details, add a comment and the issue will reopen "
    f"automatically. Thank you for the report.\n\n{CLOSE_MARKER}"
)

CLOSE = "close"
UNLABEL = "unlabel"
REOPENED = "reopened"
WAITING = "waiting"
SKIP = "skip"
FAILED = "failed"

# What each action reads as in the log and job summary: (done, dry run).
ACTION_TEXT = {
    CLOSE: ("Closed", "Would close"),
    UNLABEL: ("Removed the label", "Would remove the label"),
    REOPENED: ("Reopened", "Would reopen"),
    WAITING: ("Waiting", "Waiting"),
    SKIP: ("Skipped", "Skipped"),
    FAILED: ("Failed", "Failed"),
}


@dataclass(frozen=True)
class Decision:
    number: int
    action: str
    reason: str


class Client(Protocol):
    def paginate(self, path: str, params: dict[str, str]) -> Iterator[dict]: ...

    def send(self, method: str, path: str, body: dict | None = None) -> None: ...


def parse_time(value: str) -> datetime:
    return datetime.fromisoformat(value.replace("Z", "+00:00"))


def login_of(user: dict | None) -> str:
    return ((user or {}).get("login") or "").lower()


def is_label(e: dict) -> bool:
    return ((e.get("label") or {}).get("name") or "").lower() == LABEL


def label_applied_at(events: Sequence[dict]) -> datetime | None:
    """When the label was last applied, which starts the reporter's 30 days."""
    times = [
        parse_time(e["created_at"])
        for e in events
        if e.get("event") == "labeled" and is_label(e)
    ]
    return max(times, default=None)


def label_removed(events: Sequence[dict]) -> bool:
    """Whether the label's latest change took it off the issue."""
    # sorted() is stable, so changes in the same second keep the timeline's order.
    changes = sorted(
        (
            e
            for e in events
            if e.get("event") in ("labeled", "unlabeled") and is_label(e)
        ),
        key=lambda e: parse_time(e["created_at"]),
    )
    return bool(changes) and changes[-1]["event"] == "unlabeled"


def replied_since(events: Sequence[dict], reporter: str, since: datetime) -> bool:
    """Whether the reporter commented on or reopened the issue after `since`."""
    for e in events:
        event = e.get("event")
        if event == "commented":
            who = login_of(e.get("user"))
        elif event == "reopened":
            who = login_of(e.get("actor"))
        else:
            continue
        if who == reporter and parse_time(e["created_at"]) > since:
            return True
    return False


def wait_started(events: Sequence[dict], applied: datetime) -> datetime:
    """The later of the label and any reopen after it.

    A maintainer who reopens an issue this job closed, and leaves the label on,
    gives the reporter a fresh 30 days instead of seeing it closed again the
    next morning.
    """
    reopens = [
        parse_time(e["created_at"]) for e in events if e.get("event") == "reopened"
    ]
    return max([applied, *reopens])


def decide(issue: dict, events: Sequence[dict], now: datetime) -> Decision:
    number = int(issue["number"])
    applied = label_applied_at(events)
    if applied is None:
        return Decision(number, SKIP, "no record of when the label was applied")
    # The issue list is read before any timeline, so a label removed since
    # then shows only here.
    if label_removed(events):
        return Decision(number, SKIP, "the label was removed")
    # Normally the workflow removes the label as soon as the reporter replies.
    # This catches replies it missed, such as a failed run, so the label
    # stays accurate.
    if replied_since(events, login_of(issue.get("user")), applied):
        return Decision(number, UNLABEL, "the reporter replied")
    labels = {(lb.get("name") or "").lower() for lb in issue.get("labels") or []}
    if FROZEN_LABEL in labels:
        return Decision(number, SKIP, f"has the {FROZEN_LABEL} label")
    started = wait_started(events, applied)
    due = started + WAIT
    if now < due:
        return Decision(number, WAITING, f"due {due:%Y-%m-%d %H:%M} UTC")
    # Only collaborators can comment on a locked issue, and a close with no
    # explanation is worse than leaving it for a maintainer.
    if issue.get("locked"):
        return Decision(number, SKIP, "the conversation is locked")
    return Decision(number, CLOSE, f"no reply since {started:%Y-%m-%d}")


def timeline(client: Client, repo: str, number: int) -> list[dict]:
    return list(
        client.paginate(f"/repos/{repo}/issues/{number}/timeline", {"per_page": "100"})
    )


def remove_label(client: Client, path: str) -> None:
    try:
        client.send("DELETE", f"{path}/labels/{urllib.parse.quote(LABEL, safe='')}")
    except urllib.error.HTTPError as err:
        # The reply job removed it between our read and this request.
        if err.code != 404:
            raise


def apply(client: Client, repo: str, d: Decision) -> None:
    path = f"/repos/{repo}/issues/{d.number}"
    if d.action == CLOSE:
        # Comment first: if the close then fails, the next run retries it, and a
        # repeated comment is better than a close with no explanation.
        client.send("POST", f"{path}/comments", {"body": CLOSE_MESSAGE})
        client.send("PATCH", path, {"state": "closed", "state_reason": "not_planned"})
    elif d.action == UNLABEL:
        remove_label(client, path)


def recheck(
    client: Client, repo: str, issue: dict, d: Decision, now: datetime
) -> Decision:
    """Reopen a just-closed issue if anything changed during the close.

    A reporter comment between the timeline read and the close lets the reply
    job see an open issue and only remove the label. The close then lands, and
    no later run lists the issue again.
    """
    path = f"/repos/{repo}/issues/{d.number}"
    try:
        events = timeline(client, repo, d.number)
        applied = label_applied_at(events)
        unlabel = True
        if applied and replied_since(events, login_of(issue.get("user")), applied):
            reason = "the reporter replied during the close"
        elif label_removed(events):
            reason = "the label was removed during the close"
        elif applied and wait_started(events, applied) + WAIT > now:
            # A maintainer reapplied the label or reopened the issue: the
            # reporter gets the new 30 days, so the label stays.
            reason = "the 30 days restarted during the close"
            unlabel = False
        else:
            return d
        client.send("PATCH", path, {"state": "open"})
        if unlabel:
            remove_label(client, path)
    except OSError as err:
        raise OSError(f"closed, but checking for a late reply failed: {err}") from err
    return Decision(d.number, REOPENED, reason)


def run(client: Client, repo: str, now: datetime, dry_run: bool) -> list[Decision]:
    # Read the whole list before changing anything: each close drops an issue
    # out of the open list, which would shift later pages and skip issues.
    issues = list(
        client.paginate(
            f"/repos/{repo}/issues",
            {"state": "open", "labels": LABEL, "per_page": "100"},
        )
    )
    decisions = []
    for issue in issues:
        if "pull_request" in issue:
            continue
        number = int(issue["number"])
        # One issue's failure must not stop the others; main reports it.
        try:
            d = decide(issue, timeline(client, repo, number), now)
            if not dry_run:
                apply(client, repo, d)
                if d.action == CLOSE:
                    d = recheck(client, repo, issue, d, now)
        except OSError as err:
            d = Decision(number, FAILED, str(err))
        print(f"#{d.number}: {action_text(d, dry_run)}: {d.reason}", flush=True)
        decisions.append(d)
    return decisions


def action_text(d: Decision, dry_run: bool) -> str:
    done, would = ACTION_TEXT[d.action]
    return would if dry_run else done


def summary(decisions: Sequence[Decision], dry_run: bool) -> str:
    lines = [f"### Open issues labeled `{LABEL}`", ""]
    if dry_run:
        lines += ["Dry run: no issue was changed.", ""]
    if not decisions:
        return "\n".join([*lines, "None."]) + "\n"
    lines += ["| Issue | Action | Reason |", "| --- | --- | --- |"]
    lines += [
        f"| #{d.number} | {action_text(d, dry_run)} | {d.reason} |" for d in decisions
    ]
    return "\n".join(lines) + "\n"


class GitHubClient:
    def __init__(self, api_url: str, token: str) -> None:
        self.api_url = api_url.rstrip("/")
        self.headers = {
            "Accept": "application/vnd.github+json",
            "Authorization": f"Bearer {token}",
            "User-Agent": "waiting-on-author",
            "X-GitHub-Api-Version": "2022-11-28",
        }

    def _open(self, request: urllib.request.Request) -> tuple[object, str]:
        with urllib.request.urlopen(request, timeout=30) as response:
            body = response.read()
            return (json.loads(body) if body else None), response.headers.get(
                "Link", ""
            )

    def paginate(self, path: str, params: dict[str, str]) -> Iterator[dict]:
        url: str | None = f"{self.api_url}{path}?{urllib.parse.urlencode(params)}"
        while url:
            data, link = self._open(urllib.request.Request(url, headers=self.headers))
            yield from data  # type: ignore[misc]
            match = re.search(r'<([^>]+)>;\s*rel="next"', link)
            url = match.group(1) if match else None

    def send(self, method: str, path: str, body: dict | None = None) -> None:
        headers = dict(self.headers)
        data = None
        if body is not None:
            data = json.dumps(body).encode()
            headers["Content-Type"] = "application/json"
        self._open(
            urllib.request.Request(
                f"{self.api_url}{path}", data=data, headers=headers, method=method
            )
        )


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    parser.add_argument(
        "--dry-run",
        action="store_true",
        help="report what would change without changing any issue",
    )
    args = parser.parse_args(argv)

    repo = os.environ.get("GITHUB_REPOSITORY", "")
    token = os.environ.get("GITHUB_TOKEN", "")
    if not repo or not token:
        print("GITHUB_REPOSITORY and GITHUB_TOKEN must be set.", file=sys.stderr)
        return 2
    client = GitHubClient(
        os.environ.get("GITHUB_API_URL", "https://api.github.com"), token
    )
    decisions = run(client, repo, datetime.now(timezone.utc), args.dry_run)

    text = summary(decisions, args.dry_run)
    path = os.environ.get("GITHUB_STEP_SUMMARY")
    if path:
        with open(path, "a", encoding="utf-8") as f:
            f.write(text)
    else:
        print(text)
    return 1 if any(d.action == FAILED for d in decisions) else 0


if __name__ == "__main__":
    sys.exit(main())
