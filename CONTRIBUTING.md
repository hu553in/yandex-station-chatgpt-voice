# Contributing

## Scope and hardware

The tested hardware and firmware setup is documented in
[README.md](README.md#1-check-the-station-and-chatgpt). This project stays a focused ChatGPT Voice
bridge that preserves native Alice priority.

Use English for issues, pull requests, and documentation.

## Before you write code

For new features, support for other Station models, or protocol and architecture changes, open a
short issue before you write code. Small bug fixes and documentation fixes can go straight to a pull
request.

## Pull request bar

- Send one focused, reviewed change per pull request. Keep diffs small and avoid board-specific
  subsystems that the maintainer cannot verify on hardware.
- Preserve core invariants: native Alice always takes priority, credentials and session tokens stay
  private and out of logs, and new code paths or build variants have automated checks in
  `make check`.
- AI-assisted code is welcome when reviewed and trimmed to the smallest clean diff. State which
  Station model and firmware you tested on and what remains untested. Have coding agents follow
  [AGENTS.md](AGENTS.md).
- Pull requests are squash-merged, so use a Conventional Commit title such as `fix: ...` or
  `docs: ...`.

The maintainer may close pull requests outside project scope and implement a reported finding
separately with credit. Large or board-specific extras belong in a fork.

## Checks and hygiene

Run `make check` on macOS or Linux before you open a pull request. That target requires `/bin/bash`
and the tools listed in [computer setup](README.md#2-prepare-the-computer) and
[Development](README.md#development). External contributors need maintainer approval before CI runs.
The maintainer expects `make check` to pass before merging.

Run `lefthook install` if you want local Git hooks. The `commit-msg` hook uses `cocogitto` (`cog`)
to check Conventional Commit messages, and the `pre-commit` hook runs `make check-static-fix` and
re-stages the affected staged files.

Never commit or post `config.mk`, `session.json`, cookies, tokens, local paths, or local IPs in pull
requests, issues, or logs. Report security vulnerabilities privately per [SECURITY.md](SECURITY.md).
