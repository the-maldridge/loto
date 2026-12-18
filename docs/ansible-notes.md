# Ansible integration: working notes

Notes from building and testing the strategy plugin in
`contrib/ansible/strategy_plugins/loto.py`, and from a spike on what
replaces strategy plugins. DESIGN.md has the decisions; this file has the
reasoning, measurements and dead ends behind them. Written December 2026.

## Why the far end, and why a strategy plugin

The goal is that locks get pulled when people run ansible against hosts.
Hooking SSH or PAM on the target only sees a login, not a play, and gives no
control over ordering. The controller sees the whole run, so the integration
sits there.

A strategy plugin is the only public extension point that can decide when a
host may start work. A callback plugin sees events but cannot hold a host
back. So the plugin wraps the stock `linear` or `host_pinned` strategy and
takes a lock before a host is allowed to run.

## Two wrapping modes

`LOTO_ANSIBLE_WRAP` selects the mode.

- `linear` (default): `strategy.run()` is called once per `serial` batch. The
  plugin locks the whole batch all-or-nothing, runs it, and releases it.
- `host_pinned`: the plugin admits hosts one at a time. A fixed batch lock was
  the wrong shape here. At thousands of hosts, a `--limit` is often a whole
  datacenter running with `host_pinned`, so hosts must acquire and release
  individually and wait their turn against scope limits.

Per-host admission works by shadowing `iterator.get_next_task_for_host`. For a
host that is not admitted it returns `(state, None)` and sets
`_blocked_hosts[name] = True`, so the scheduler treats the host as busy and
does not finish the play. A tripwire in `_queue_task` fails loudly if a task
ever reaches an unadmitted host.

## Design points

- Naming: the `loto_machine` variable, else the short lowercase inventory
  name. `loto_class` is a play variable. Localhost is never locked.
- Reason string: `ansible: <user>: <play name> [<run id>]`. This is what
  `renew --reason` and the audit log use.
- `--check` takes read locks. If loto is unusable it warns and carries on.
- Renewal runs in a thread when `LOTO_ANSIBLE_TTL` is set. SIGTERM becomes
  KeyboardInterrupt so locks are released.
- Requests to loto run on worker threads with separate ask and release pools,
  so a slow server never blocks the scheduler.
- A token bucket (`LOTO_ANSIBLE_ATTEMPTS_PER_SECOND`, default 20) limits ask
  rate. Waiting hosts poll with jitter (`LOTO_ANSIBLE_POLL`). A landed release
  grants a credit so a waiting host retries early instead of sleeping.
- Exit codes from the CLI: 0 ok, 1 other failure, 3 refused (retry), 4 refused
  with `permanent` set (unknown machine, host locking another). The plugin
  retries on 3 and gives up on 4 straight away. The wire field is
  `permanent` on the refusal.

Environment: `LOTO_ANSIBLE_BIN`, `_TTL`, `_WAIT` (30m), `_POLL` (5s),
`_ATTEMPTS_PER_SECOND` (20), `_CONCURRENCY` (8).

## Holder kind and credentials

The server decides holder kind from the credential. Bearer token or client
cert means machine. HTTP Basic or a session means human. Human locks never
expire; machine locks need a TTL and renewal.

The CLI uses Basic for people (`--user`/`LOTO_USER`, password from
`LOTO_PASSWORD`, `--password-file` or a tty prompt, never a flag) rather than
a session, because sessions expire (1h default) and human locks do not.
HTTPS is not required; that is the operator's choice.

Consequence: a person running ansible takes human locks, which a SIGKILLed run
leaks until someone releases them. See "Not done".

## Bugs found, with causes

- **end_play hang.** A `meta: end_play` while hosts waited for admission never
  finished. The waiting hosts stayed in `_blocked_hosts`, so they counted as
  busy forever. Fix: in the shadowed `get_next_task_for_host`, when the real
  iterator returns no task for a host that was never admitted, drop it from
  `_blocked_hosts`. Test: `test/end_play.yml` plus the e2e scenario
  "host_pinned ends when the play is ended under waiting hosts". It hung (90s
  timeout) before the fix and passes after.
- **Scheduler stalls.** The first version ran the `loto` subprocess
  synchronously in the scheduler loop. Moved to worker threads.
- **Basic auth cost.** The server spends about 185ms of bcrypt per Basic
  request; token auth is about 1ms. At 100 hosts with a password the run took
  about 5x stock (66-73s against a 14s baseline); with a token, 28-32s. Use a
  token or cert for large runs.
- **CLI startup cost.** Every `loto` command paid about 185ms because webapp
  computed a bcrypt hash at package init. Fixed in webapp commit `d3950e2`
  (`sync.OnceValue`). `loto --help` went from 190ms to 6ms. loto does not get
  this until webapp cuts a release and loto requires it.

## Test and scale results

E2E (`contrib/ansible/test/e2e.py`, real ansible-core against a real loto
server in a container; `ARG ANSIBLE_CORE` picks the version):

- Full matrix passed on 2.16, 2.17, 2.18, 2.19, 2.20, 2.21, 2.22 before the
  end_play fix.
- After the fix: 2.16, 2.19, 2.22 passed. 2.17, 2.18, 2.20, 2.21 were not
  rerun.

Scale (`test/scale.py`, 1000 generated hosts, scope limit 10, forks 50, token
auth): 252s, peak held 10, every host ran, none left held. Stock `host_pinned`
with 10 forks and no loto took 130s, so the cost is roughly 2x at this limit,
mostly waiting on the scope rather than overhead.

Test-writing traps: ansible 2.22 prints a deprecation for third-party strategy
plugins; inventory names must match (`web2`, not `web1` vs `web1.example.com`);
a static musl loto binary is needed for the test image.

## What "execution manager" means, and the migration question

Ansible 2.22 prints: "No alternative for third party strategy plugins is
currently planned". The question was whether an "execution manager" is the
replacement.

Findings (second-hand from one fetch each, worth re-reading before relying on
exact wording):

- ansible/ansible#84725 (closed Feb 2025): custom strategy plugins "should be
  deprecated, and later removed", because the interface is "deeply tied to the
  internals of ansible-core". Built-in strategies stay. "A new mechanism may be
  provided ... but there are no immediate plans for doing so". The issue never
  says "execution manager".
- mitogen-hq/mitogen#1278: the phrase appears once, in a comment attributed to
  bcoca. He personally wants to bring back something simpler, so users get "the
  main things they want vs having to implement an execution manager". So an
  execution manager is what a strategy-plugin author writes today, not a
  planned replacement.
- His wish list: constructing the iterator, host targeting, choosing an
  execution model (but not building one), host sorting, batching, failure
  conditions. No design, owner or date.
- Mitogen, also a strategy plugin, concluded it must find another integration
  path.

Verdict: not a path to plan around. There is no API to spike against.

If something shipped, our needs map unevenly. Batching and host targeting could
drive wave-style admission. Wait-and-retry per host is not on the list. Releasing
a host as it finishes would need a per-host completion signal, also not listed.

Maintenance cost of the current plugin: it reaches into scheduler internals
(`get_next_task_for_host`, `_blocked_hosts`, `_queue_task`, `_host_pinned`).
Those held across 2.16 to 2.22. Removal would arrive after a deprecation
period, so we would get warning. Budget a re-check against each new ansible-core
release by running the e2e matrix.

## Fallbacks if strategy plugins go away

None tested.

1. **Connection plugin.** Public and stable. Admission could wait at a host's
   first connection, which runs in a worker process, so the scheduler is not
   blocked. Weakness: no host-finished event, so release is late (end of play)
   or guessed by a callback. The late release is what decides whether it is
   usable at scale, and is the thing to spike.
2. **Callback plus a role.** A per-host lock task at the top of each play and a
   release callback. Loses enforcement: a play that omits the role runs
   unlocked.
3. **Coarse lock.** One lock around the whole `ansible-playbook` run, or taken
   by AWX/AAP before launch. Works on any version but locks per run, not per
   host.

## Not done

- Human locks leak if the run is SIGKILLed. Needs TTL support for human locks.
- Reusing a person's credential at scale (Basic bcrypt cost). Token or cert is
  the workaround.
- `delegate_to` targets are not locked.
- Untested: `serial` with `host_pinned`, roles, includes, handlers, `throttle`,
  `run_once`, `async`, `any_errors_fatal`, the `free` strategy.
- AWX/AAP has not been tried.
- Postgres tests were not rerun after the latest core change (only
  `Refusal.Permanent`).
- The branch `ansible-integration` is not merged to master and not pushed.

## Sources

- https://github.com/ansible/ansible/issues/84725
- https://github.com/mitogen-hq/mitogen/issues/1278
