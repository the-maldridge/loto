# Ansible

A strategy plugin that takes loto locks on the hosts a play is about to
change, and lets go of them when it is done. A refusal stops the play
before any task has run, with loto's whole report of what was wrong.

> [!WARNING]
> Since ansible-core 2.22, using a strategy plugin that is not part of
> ansible.builtin prints a deprecation warning: "No alternative for third
> party strategy plugins is currently planned. This feature will be removed
> from ansible-core in a future release." Pin your ansible-core version, and
> expect to rework this when that release arrives.

## Use

```ini
# ansible.cfg
[defaults]
strategy_plugins = /path/to/loto/contrib/ansible/strategy_plugins
strategy = loto
```

Sign in the way the CLI does (`LOTO_SERVER`, then `LOTO_USER` with
`LOTO_PASSWORD` or `LOTO_PASSWORD_FILE`, or `LOTO_TOKEN`). The plugin runs
the `loto` command, so it must be on the controller's path, or named by
`LOTO_ANSIBLE_BIN`.

## What it does

Two modes, chosen with `LOTO_ANSIBLE_WRAP`:

**`host_pinned`** (the one to use at scale). Each host is admitted through
loto as it starts and released as soon as it finishes.

- A host loto refuses waits and asks again, instead of failing. The scope
  limits therefore decide how many hosts the run works on at once: a
  datacenter-wide `--limit` against a scope that allows ten writers runs ten
  hosts at a time, and the rest wait their turn.
- A host is only asked about when there is a fork to run it on, so a run
  never holds locks on hosts that are only queued behind others.
- Waiting is not forever: after `LOTO_ANSIBLE_WAIT` (30 minutes) the run
  fails and says which host was never admitted. A refusal that waiting cannot
  fix, such as a machine loto does not know, fails the run at once.
- If a future Ansible stops handing hosts to the strategy the way this one
  expects, a host cannot slip through unlocked: the plugin stops the run
  instead of queueing a task on a host it has not admitted.

**`linear`** (the default, matching Ansible's). Every host runs each task in
lockstep, so the plugin cannot wait on one host, and takes one all-or-nothing
write lock on the whole batch before it starts. A batch is what `serial:` and
`--limit` leave of a play, so the batch has to fit the scope limits, or the
play is refused whole before any task runs. Use it for small rolling updates
with `serial:`.

In both:

- Locks are released however the run ends: success, failure, Ctrl-C, or
  SIGTERM. A killed controller (SIGKILL, power) cannot release, and a
  person's lock lives until released: use `loto unlock --any` to clear it.
- `--check` runs take read locks instead, and go on with a warning if loto
  cannot be used. Check mode only reads, so loto being down should not stop
  it.
- A write run fails closed. If loto is unreachable, or the credential is
  wrong, nothing runs.
- The controller never waits on loto while it schedules: every request to
  loto is made on a worker thread.

## Naming and settings

A host is the loto machine named by its `loto_machine` variable, or else its
inventory name cut at the first dot and lowercased. The work class comes from
the play variable `loto_class`. `localhost` is never locked.

The lock's reason reads `ansible: <user>: <play name> [<run id>]`. The run id
makes it unique, so releasing by machine and reason can never touch another
run's lock.

Settings are environment variables, because a strategy plugin cannot be given
options by a play:

- `LOTO_ANSIBLE_WRAP`: `linear` (default) or `host_pinned`.
- `LOTO_ANSIBLE_BIN`: the loto command. Defaults to `loto`.
- `LOTO_ANSIBLE_TTL`: a duration such as `30m`. Needed with a token, whose
  locks expire; the plugin renews them every third of it while the run
  goes. Leave it unset for a person, whose locks do not expire.

With `host_pinned` there are four more:

- `LOTO_ANSIBLE_WAIT`: how long a host may wait to be admitted. Default `30m`.
- `LOTO_ANSIBLE_POLL`: how long before a refused host asks again, give or take
  half. Default `5s`. A host also asks again at once whenever a release has
  landed, so room is not left idle for a whole interval.
- `LOTO_ANSIBLE_ATTEMPTS_PER_SECOND`: a cap on how fast the controller asks
  loto. Default `20`.
- `LOTO_ANSIBLE_CONCURRENCY`: how many requests to loto are in flight at
  once, for asking and for releasing each. Default `8`.

## Scale

`test/scale.py` runs a generated fleet through `host_pinned` against a scope
that allows ten writers, with every host on the local connection and one
second of work each. On one 16-core machine:

- 1000 hosts, forks 50, token credential: 252s, with never more than ten
  locks held. Stock `host_pinned` with ten forks, which is the best a
  ten-writer limit allows with no loto at all, takes 130s. The difference is
  the cost of asking loto, about 120ms of controller time per host.
- 100 hosts with a password instead of a token: about five times the stock
  time. Every request signs in again, and the server spends about 185ms of
  bcrypt on each of the three per host.

So for runs of thousands of hosts, prefer a token (and `LOTO_ANSIBLE_TTL`) to
a password until a person's credential can be reused across requests.

Every `loto` invocation also pays about 185ms at start, which comes from the
webapp authentication package doing a bcrypt at package initialization. The
plugin runs the command three times per host, and the cost is paid by the
CPU of the controller, not the server.

## Limits

- Only the hosts a play targets are locked, not `delegate_to` targets.
- `linear` locking all of a batch up front means a play over many hosts
  needs a `serial:` that fits the scope limits. `host_pinned` has no such
  need.
- There is deliberately no switch to skip locking. Running with the stock
  `linear` strategy is the same bypass, and it leaves no pretence.

## Tests

`test/` holds an end-to-end test: real ansible-core against a real loto
server, with every host on the local connection. From the repository root:

```sh
podman build -f contrib/ansible/test/Containerfile -t loto-ansible-test .
podman run --rm loto-ansible-test
```

`--build-arg ANSIBLE_CORE='ansible-core==2.18.*'` picks another version. It
passes on 2.18, 2.19 and 2.22.
