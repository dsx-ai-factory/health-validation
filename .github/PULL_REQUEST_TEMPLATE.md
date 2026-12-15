## Summary

<!-- What does this PR do? Why? Link the issue it closes: "Closes #123" -->

## Changes

<!-- Bullet list of meaningful changes. Skip if obvious from the diff. -->

## Type

<!-- Tick the type your PR title starts with. The types are listed in CONTRIBUTING.md: https://github.com/dsx-ai-factory/health-validation/blob/main/CONTRIBUTING.md#commit-and-pr-titles -->

- [ ] `build`: build system or dependency update
- [ ] `chore`: tooling or other maintenance
- [ ] `ci`: CI workflows and repository automation
- [ ] `docs`: documentation only
- [ ] `feat`: new check, check enhancement, or other new behavior
- [ ] `fix`: bug fix
- [ ] `perf`: performance improvement
- [ ] `refactor`: code change with no behavior change
- [ ] `revert`: reverts an earlier change
- [ ] `style`: formatting only
- [ ] `test`: tests only

## Test plan

- [ ] `bazel test //...` passes
- [ ] `bazel run //tools/format` passes (no diff)
- [ ] New/changed checks have table-driven tests covering PASS and CRITICAL cases
- [ ] Tested on hardware (if applicable; released GPU models only: ___)

## Checklist

- [ ] PR title follows Conventional Commits (`type(scope): subject`)
- [ ] `!` in the title only if the change breaks a [guaranteed surface](https://github.com/dsx-ai-factory/health-validation/blob/main/RELEASE.md#compatibility)
- [ ] Commit messages are self-contained and describe *why*, not just *what*
- [ ] Every commit has a DCO `Signed-off-by` trailer
- [ ] Every commit is cryptographically signed and shows Verified on GitHub
- [ ] No internal tooling references, URLs, or credentials in the diff
- [ ] `CHANGELOG.md` entry added under Unreleased, or the change needs none (see [Changelog](https://github.com/dsx-ai-factory/health-validation/blob/main/CONTRIBUTING.md#changelog))
- [ ] `bazel run //tools/go -- mod tidy` run
- [ ] Struct fields ordered for minimal padding (nogo `fieldalignment` gating CI)
