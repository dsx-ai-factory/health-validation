# Daily SLA digest

`sla_digest.py` posts a daily summary of open pull requests and issues to Slack,
measured against the targets in [`.github/sla.toml`](../../.github/sla.toml). The
[daily digest workflow](../../.github/workflows/daily-digest.yml) runs it on weekdays.

## Definitions

- **Team.** The logins in the team secret plus `maintainers.users`. A comment
  or review counts as a team reply only when its author is on the team.
- **External PR.** A pull request whose author is not on the team, is not a bot,
  is not in `maintainers.exempt_authors`, and has none of the
  `maintainers.associations`.
- **Resolved.** An external PR merged or closed without merging in the last
  `external_prs.window_days` calendar days (14 by default). The digest shows
  "N of M resolved", where M also counts the external PRs still open.
- **Time to resolve.** Calendar days from when the PR was opened to when it was
  merged or closed. The digest shows the average across the resolved PRs.
- **Still open.** An open, non-draft external PR. The digest splits them into
  those awaiting a first reply from the team and those with reviewer feedback,
  meaning the team has replied.
- **Stale external PR.** An open, non-draft external PR more than
  `external_prs.stale_after_days` whole days old (14 by default), so the
  youngest one listed is 15 days old. The table lists them oldest first, with
  their age, owner (assignees), and how long they have been quiet.
- **Quiet.** Calendar days since the PR's last comment, review, ready-for-review
  event or commit by a person. Bot comments don't count.

## Running it locally

```shell
GITHUB_REPOSITORY=<owner>/<repo> GITHUB_TOKEN=<token> SLA_TEAM_USERS="<login> <login>" \
  python3 tools/sla_digest/sla_digest.py --dry-run
```

`--dry-run` prints the digest as Markdown and posts nothing.
