# Contributing

## Scope and hardware

The maintainer develops and tests this project on a Station Mini 2 (`YNDX-00020`) with firmware
`0.369.1.46.4778262943.20261013.299`. This project stays a focused ChatGPT Voice bridge that
preserves native Alice priority.

Use English for issues, pull requests, and documentation.

## Before you write code

For new features, support for other Station models, or protocol and architecture changes, open a
short issue before you write code. Small bug fixes and documentation fixes can go straight to a pull
request.

## Pull request bar

Every pull request must meet these requirements:

- Send one focused change per pull request. Do not combine unrelated audio, transport, hardware, and
  documentation changes.
- Prefer the simplest clean solution. Keep diffs small and avoid large board-specific subsystems or
  unconfigurable single-board workarounds that the maintainer cannot verify on hardware.
- Preserve core invariants. Native Alice always takes priority. Credentials and session tokens stay
  private and out of logs. Any new code path or build variant must have matching automated checks in
  `make check`.
- AI-assisted code is welcome, and unreviewed or bloated diffs are not. Review the whole diff,
  simplify it to the smallest clean change, and state which Station model and firmware you tested
  on, plus what remains untested. If you use a coding agent, have it follow [AGENTS.md](AGENTS.md).
- Pull requests are squash-merged, so use a Conventional Commit pull request title such as
  `fix: ...` or `docs: ...`.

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
requests, issues, or logs. Report security vulnerabilities privately through
[GitHub Security Advisories](https://github.com/hu553in/yandex-station-chatgpt-voice/security/advisories/new),
not in public issues.
