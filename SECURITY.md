# Security policy

## Reporting a vulnerability

Report security vulnerabilities privately through
[GitHub Security Advisories](https://github.com/hu553in/yandex-station-chatgpt-voice/security/advisories/new).
Private vulnerability reporting is enabled. Do not open public issues or pull requests for
undisclosed security bugs.

Include reproduction steps, affected files or commands, and impact. Never include `session.json`,
browser cookies, access tokens, `config.mk`, local paths, or local IPs.

Submit non-security bugs and feature requests through the regular
[issue forms](https://github.com/hu553in/yandex-station-chatgpt-voice/issues/new/choose). Use
[yandex-station-root](https://github.com/hu553in/yandex-station-root) for root ADB setup or firmware
compatibility topics.

## Out of scope

- Unauthenticated network ADB on port 5555. That behavior comes from the tested Yandex Station
  firmware and is documented in [README.md](README.md). Keep port 5555 inside a trusted LAN.
- Third-party service changes or vulnerabilities in ChatGPT, OpenAI endpoints, or Yandex Station
  firmware.
- Security issues introduced by local forks or unsupported Station modifications.
