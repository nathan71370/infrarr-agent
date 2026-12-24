# Changelog

infrarr-agent keeps its own version numbers. The history of the Beszel agent it is
derived from (up to Beszel 0.21.2) is in the
[Beszel repository](https://github.com/henrygd/beszel/blob/main/supplemental/CHANGELOG.md).

## Unreleased

- Hub watch: each message opens its own connection, so the second message of a
  pair is no longer delayed by a minute when the first one's connection went stale.

## 0.3.0

- New request 103 (checks run for the caller): up to 100 HTTP or TCP checks
  run from the agent's machine, answered with a verdict, a duration, a short
  error and the certificate's expiry; never with what the target answered.
  Request 100 reports the feature `probes`; new setting `SKIP_PROBES`.
- Hub watch: with `WATCH_TELEGRAM_TOKEN` and `WATCH_TELEGRAM_CHAT`, the agent
  sends one Telegram message when the hub has asked nothing for `WATCH_AFTER`
  (5 minutes by default), and one when it asks again. Settings `WATCH_NAME`,
  `WATCH_MESSAGE_DOWN`, `WATCH_MESSAGE_UP`.

- Home Assistant add-on: the repository is an add-on repository
  (`repository.yaml`, `supplemental/homeassistant/infrarr-agent`), built on the
  machine from the Alpine image of the same version. Options `key`, `port` and
  `settings`. Containers and S.M.A.R.T. need its protection mode switched off.

## 0.2.0

- New request 101 (cron jobs): the jobs, commented-out jobs and environment
  lines of `/etc/crontab`, `/etc/cron.d`, users' crontabs
  (`/var/spool/cron/crontabs`, `/var/spool/cron`, `/etc/crontabs`) and the
  scripts of `/etc/cron.hourly`, `daily`, `weekly` and `monthly` (by name only).
  No symbolic link is followed; values of secret-looking environment lines are
  hidden; the answer is bounded. New settings `SKIP_CRON` and `HOST_ROOT`.
- New request 102 (systemd timers): each timer's unit, next and last run, last
  result, state and description, read over D-Bus; `SKIP_SYSTEMD=true` turns it
  off too.
- Request 100 reports the features `cron` and `timers`.
- Install script: `--read-user-crontabs` grants the unit `CAP_DAC_READ_SEARCH` so
  the agent can read users' crontabs (systemd only); the OpenRC script exports
  `SKIP_CRON` and `HOST_ROOT`.
- `supplemental/fixtures`: a program (build tag `fixtures`) that prints sample
  answers as CBOR hex, for callers' tests.

## 0.1.0

- First version, derived from the Beszel 0.21.2 agent; see `NOTICE.md` for what was
  removed and changed.
- The agent only serves its SSH server; `HUB_URL`, `TOKEN` and `DISABLE_SSH` are
  ignored with a warning.
- Settings are read as `INFRARR_AGENT_<NAME>`, then `BESZEL_AGENT_<NAME>`, then
  `<NAME>`.
- SSH identification `infrarr-agent_<version>`; the wire protocol is Beszel 0.21.2.
- `update` installs releases of the repository the binary was built from only.
- Default data directory `/var/lib/infrarr-agent`; binary, service and user
  `infrarr-agent`.
- `version` subcommand (same output as `--version`).
- New request 100 (capabilities): the agent's name, version and protocol, the
  optional features it can report (containers, GPU, S.M.A.R.T., systemd) and,
  for each unavailable one, why.
- Releases are built by CI from a `vX.Y.Z` tag on `main`: archives for linux
  amd64 (plus a glibc build), arm64 and armv7, `.deb` packages, `checksums.txt`,
  and images `<version>`, `<version>-alpine`, `<version>-nvidia`, `<version>-intel`.
