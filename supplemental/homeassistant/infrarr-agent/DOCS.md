# infrarr-agent

A monitoring agent that answers the program that queries it over SSH: system
load, memory, disks, network, temperatures, containers, S.M.A.R.T., and the
host's services and timers.

## Configuration

- `key` — public key(s) of the program allowed to query the agent (one per
  line). Required: the add-on stops at once while it is empty.
- `port` — port the agent listens on, on the host's network (default 45877).
- `settings` — other agent settings as `name` / `value` pairs, for example
  `LOG_LEVEL` / `debug`. The full list is in the
  [README](https://github.com/nathan71370/infrarr-agent#settings).

## What the add-on can reach

- The host's network and name (it listens there and measures the host's
  interfaces).
- The host's D-Bus, to read systemd services and timers.

With **Protection mode** switched off (Info tab), and only then:

- the Docker socket, to list containers and their use;
- raw commands to the disks, for S.M.A.R.T. health. The add-on then runs with
  full access to the host's devices.

With protection on, containers and S.M.A.R.T. are reported as unavailable and
everything else works.

Only a caller holding the private half of `key` can query the agent.
