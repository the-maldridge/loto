# Copyright 2026 M. Aldridge. ISC licensed; see the LICENSE at the repository root.
"""Ansible strategy that holds loto locks on the hosts a play changes.

Enable it with ``strategy = loto`` in ansible.cfg (or ``ANSIBLE_STRATEGY=loto``)
and point ``strategy_plugins`` at this directory. See contrib/ansible/README.md.
"""

from __future__ import annotations

DOCUMENTATION = """
    name: loto
    short_description: Hold loto locks on the hosts a play changes
    description:
        - With C(LOTO_ANSIBLE_WRAP=host_pinned), wraps C(host_pinned) and admits each host through loto as
          it starts. A host loto refuses waits and tries again instead of failing, so the scope limits
          govern how many hosts the run works on at once. A host's lock is released as soon as it finishes.
        - Otherwise wraps C(linear), which runs every host in lockstep and so cannot wait on one host.
          It takes one all-or-nothing lock on the whole batch (what C(serial) and C(--limit) leave of the
          play) before it starts, so a batch has to fit the scope limits, and refuses the play if it does not.
        - Either way locks are released however the run ends, including on Ctrl-C and SIGTERM.
        - C(--check) runs take read locks, and go on without them, with a warning, if loto cannot be used.
    author: loto contributors
    notes:
        - Configuration is by environment, because a strategy plugin cannot be given options by a play.
        - LOTO_ANSIBLE_WRAP is C(linear) (default) or C(host_pinned).
        - LOTO_ANSIBLE_BIN is the loto command, C(loto) by default. Sign in the way the CLI does,
          with LOTO_SERVER and LOTO_USER with LOTO_PASSWORD or LOTO_PASSWORD_FILE, or LOTO_TOKEN.
        - LOTO_ANSIBLE_TTL, such as C(30m), is required with a token, which holds machine locks that
          expire. The plugin renews them every third of that while the run goes. Leave it unset for a
          person, whose locks live until released.
        - With host_pinned, LOTO_ANSIBLE_WAIT (default C(30m)) is how long a host may wait to be admitted
          before the run fails, LOTO_ANSIBLE_POLL (default C(5s)) how long before a refused host asks
          again, LOTO_ANSIBLE_ATTEMPTS_PER_SECOND (default 20) caps how fast the controller asks, and
          LOTO_ANSIBLE_CONCURRENCY (default 8) how many requests to loto are in flight at once.
        - A host is the loto machine named by its C(loto_machine) variable, else its inventory name
          cut at the first dot and lowercased. The class comes from the play variable C(loto_class).
        - localhost is never locked.
"""

import getpass
import os
import random
import signal
import subprocess
import threading
import time
import uuid
from concurrent.futures import ThreadPoolExecutor

from ansible import context
from ansible.errors import AnsibleError
from ansible.utils.display import Display

_WRAP = os.environ.get("LOTO_ANSIBLE_WRAP", "linear").strip() or "linear"
if _WRAP == "linear":
    from ansible.plugins.strategy.linear import StrategyModule as _Base
elif _WRAP == "host_pinned":
    from ansible.plugins.strategy.host_pinned import StrategyModule as _Base
else:
    raise AnsibleError("LOTO_ANSIBLE_WRAP must be linear or host_pinned, not %r" % _WRAP)

display = Display()

_LOCAL = frozenset(("localhost", "127.0.0.1", "::1"))

# The loto command's exit codes: see cmd/exit.go.
_REFUSED = 3     # refused, and waiting may change that
_IMPOSSIBLE = 4  # refused, and waiting cannot


def machine_name(name, variables):
    """The loto machine a host is: an explicit variable, else its short lowercase name."""
    explicit = variables.get("loto_machine")
    if explicit:
        return str(explicit).strip().lower()
    return name.split(".", 1)[0].lower()


def parse_duration_seconds(text):
    """Seconds in a Go-style duration made of h, m and s parts, such as 1h30m."""
    total, number = 0, ""
    units = {"h": 3600, "m": 60, "s": 1}
    for ch in text.strip():
        if ch.isdigit():
            number += ch
        elif ch in units and number:
            total += int(number) * units[ch]
            number = ""
        else:
            raise ValueError("not a duration: %r" % text)
    if number or total <= 0:
        raise ValueError("not a duration: %r" % text)
    return total


def _duration_setting(name, default):
    text = os.environ.get(name, "").strip() or default
    try:
        return parse_duration_seconds(text)
    except ValueError as err:
        raise AnsibleError("%s: %s" % (name, err))


class _Loto:
    """What both strategies share: talking to loto, and naming what is locked."""

    def _loto_setup(self):
        self._loto_bin = os.environ.get("LOTO_ANSIBLE_BIN", "loto")
        self._loto_run = uuid.uuid4().hex[:8]
        self._loto_ttl = os.environ.get("LOTO_ANSIBLE_TTL", "").strip()
        self._loto_ttl_seconds = _duration_setting("LOTO_ANSIBLE_TTL", "0s") if self._loto_ttl else 0

    def _loto(self, *args):
        try:
            return subprocess.run(
                [self._loto_bin, *args], capture_output=True, text=True, timeout=120)
        except (OSError, subprocess.SubprocessError) as err:
            return subprocess.CompletedProcess(args, 127, "", "running %s: %s" % (self._loto_bin, err))

    @staticmethod
    def _problem(proc):
        return (proc.stderr or proc.stdout or "no output").strip()

    def _describe(self, play):
        """mode, work class and reason for this play's locks."""
        play_vars = self._variable_manager.get_vars(play=play)
        check = bool(context.CLIARGS.get("check", False) or play.check_mode)
        mode = "read" if check else "write"
        work_class = "" if check else str(play_vars.get("loto_class") or "")
        reason = "ansible: %s: %s [%s]" % (getpass.getuser(), play.get_name(), self._loto_run)
        return check, mode, work_class, reason

    def _machines(self, play):
        """host name -> loto machine, for the hosts this run will touch."""
        self._set_hosts_cache(play, refresh=False)
        machines = {}
        for name in self.get_hosts_remaining(play):
            if name in _LOCAL:
                continue
            host = self._inventory.get_host(name)
            machines[name] = machine_name(name, self._variable_manager.get_vars(play=play, host=host))
        return machines

    def _lock_argv(self, machines, mode, work_class, reason):
        argv = ["lock", *machines, "--mode", mode, "--reason", reason]
        if work_class:
            argv += ["--class", work_class]
        if self._loto_ttl:
            argv += ["--ttl", self._loto_ttl]
        return argv

    def _release(self, machine, reason, held):
        if machine not in held:
            return
        proc = self._loto("unlock", "--machine", machine, "--reason", reason)
        if proc.returncode != 0:
            display.warning("loto: could not release %s (%s); it expires or needs "
                            "'loto unlock --machine %s --reason %r'" %
                            (machine, self._problem(proc), machine, reason))
            return
        held.discard(machine)

    def _start_renewing(self, reason, held, stop):
        """Keep a token's expiring locks alive for as long as the run goes."""
        if not self._loto_ttl_seconds:
            return None
        interval = max(self._loto_ttl_seconds // 3, 1)

        def renew():
            while not stop.wait(interval):
                for machine in sorted(held.copy()):
                    proc = self._loto("renew", "--machine", machine, "--reason", reason,
                                      "--ttl", self._loto_ttl)
                    if proc.returncode != 0:
                        display.warning("loto: could not renew the lock on %s: %s"
                                        % (machine, self._problem(proc)))

        thread = threading.Thread(target=renew, name="loto-renew", daemon=True)
        thread.start()
        return thread

    @staticmethod
    def _release_on_sigterm():
        """Turn SIGTERM into the interrupt Ansible already handles, so locks are released."""
        def interrupted(signum, frame):
            raise KeyboardInterrupt()
        try:
            previous = signal.signal(signal.SIGTERM, interrupted)
        except ValueError:  # not the main thread
            return lambda: None
        return lambda: signal.signal(signal.SIGTERM, previous)


class _Batch(_Loto, _Base):
    """linear: one all-or-nothing lock on the batch."""

    def __init__(self, tqm):
        super().__init__(tqm)
        self._loto_setup()

    def run(self, iterator, play_context):
        play = iterator._play
        machines = self._machines(play)
        if not machines:
            return super().run(iterator, play_context)

        check, mode, work_class, reason = self._describe(play)
        proc = self._loto(*self._lock_argv(sorted(set(machines.values())), mode, work_class, reason))
        if proc.returncode != 0:
            if not check:
                raise AnsibleError("loto refused the lock for this play; nothing was run.\n%s"
                                   % self._problem(proc))
            display.warning("loto could not take read locks for this check run; going on without: %s"
                            % self._problem(proc))
            return super().run(iterator, play_context)
        display.vv("loto: %s lock held on %d machines [%s]" % (mode, len(machines), self._loto_run))

        held = set(machines.values())
        stop = threading.Event()
        renewer = self._start_renewing(reason, held, stop)
        restore = self._release_on_sigterm()
        try:
            return super().run(iterator, play_context)
        finally:
            stop.set()
            if renewer:
                renewer.join(timeout=5)
            for machine in sorted(held.copy()):
                self._release(machine, reason, held)
            restore()


class _Pinned(_Loto, _Base):
    """host_pinned: each host is admitted through loto as it starts, and let go as it finishes."""

    def __init__(self, tqm):
        super().__init__(tqm)
        self._loto_setup()
        self._wait = _duration_setting("LOTO_ANSIBLE_WAIT", "30m")
        self._poll = _duration_setting("LOTO_ANSIBLE_POLL", "5s")
        try:
            self._rate = float(os.environ.get("LOTO_ANSIBLE_ATTEMPTS_PER_SECOND", "20"))
            self._concurrency = int(os.environ.get("LOTO_ANSIBLE_CONCURRENCY", "8"))
            if self._rate <= 0 or self._concurrency < 1:
                raise ValueError
        except ValueError:
            raise AnsibleError("LOTO_ANSIBLE_ATTEMPTS_PER_SECOND must be a positive number and "
                               "LOTO_ANSIBLE_CONCURRENCY a positive integer")
        self._machines_by_host = {}
        self._admitted = set()
        self._finished = set()

    # The tripwire. A host is only ever handed a task once admitted; if a change in
    # Ansible's scheduler ever lets one through, stop rather than change it unlocked.
    def _queue_task(self, host, task, task_vars, play_context):
        if host.name in self._machines_by_host and host.name not in self._admitted:
            raise AnsibleError("loto: Ansible queued a task on %s before it was admitted. The "
                               "loto strategy no longer matches this Ansible version; refusing to "
                               "run unlocked." % host.name)
        return super()._queue_task(host, task, task_vars, play_context)

    def run(self, iterator, play_context):
        play = iterator._play
        machines = self._machines(play)
        if not machines:
            return super().run(iterator, play_context)
        check, mode, work_class, reason = self._describe(play)

        self._machines_by_host = machines
        self._admitted, self._finished = set(), set()
        held = set()            # machines with a lock of ours
        nolock = set()          # hosts let through without one (check mode, loto unusable)
        asking = {}             # host -> future of its admission attempt
        releasing = []          # futures of releases in flight, kept so they are not forgotten
        waiting_since, next_try = {}, {}
        rate = {"tokens": self._rate, "at": time.monotonic()}
        announced = [0.0]
        original = iterator.get_next_task_for_host
        stop = threading.Event()
        guard = threading.Lock()
        # Talking to loto takes time, and the scheduler must never wait on it: while it
        # does, no host's results are collected and no slot is handed on. So every call
        # happens on a worker, and the scheduler only looks at whether it has finished.
        # Asking and letting go have pools of their own, so a queue of hosts being told "not yet"
        # never delays the releases that make room for them.
        asker = ThreadPoolExecutor(max_workers=self._concurrency, thread_name_prefix="loto-ask")
        letter = ThreadPoolExecutor(max_workers=self._concurrency, thread_name_prefix="loto-release")

        def ask(name):
            proc = self._loto(*self._lock_argv([machines[name]], mode, work_class, reason))
            if proc.returncode == 0:
                with guard:
                    held.add(machines[name])
            return proc

        credits = [0]   # releases that landed: each is room for one host to try again early

        def let_go(machine):
            with guard:
                self._release(machine, reason, held)
                credits[0] = min(credits[0] + 1, self._concurrency)

        def early():
            with guard:
                if credits[0] > 0:
                    credits[0] -= 1
                    return True
            return False

        def release(name):
            if name not in self._admitted or name in self._finished:
                return
            self._finished.add(name)
            if name in nolock:
                return
            # Another host may be the same machine; keep the lock until none needs it.
            machine = machines[name]
            if any(machines[n] == machine and n in self._admitted and n not in self._finished
                   for n in machines):
                return
            releasing.append(letter.submit(let_go, machine))

        def sweep():
            """Hosts Ansible stopped asking about, which gated() never sees finish."""
            for name in list(self._admitted - self._finished):
                if name in self._tqm._unreachable_hosts:
                    release(name)

        def settle(name, proc):
            """The outcome of an attempt: True admitted, False try again later."""
            if proc.returncode == 0:
                return True
            if proc.returncode == _REFUSED:
                next_try[name] = time.monotonic() + self._poll * (0.5 + random.random())
                return False
            if check:
                display.warning("loto could not take a read lock on %s; going on without: %s"
                                % (name, self._problem(proc)))
                nolock.add(name)
                return True
            raise AnsibleError("loto: cannot lock %s: %s" % (name, self._problem(proc)))

        def admit(name):
            now = time.monotonic()
            waiting_since.setdefault(name, now)
            future = asking.get(name)
            if future is not None:
                if not future.done():
                    return False
                del asking[name]
                return settle(name, future.result())
            if now - waiting_since[name] > self._wait:
                raise AnsibleError("loto: %s was not admitted in %ds; gave up. Something is holding "
                                   "its scope's budget." % (name, self._wait))
            if now < next_try.get(name, 0) and not early():
                return False
            if len(self._admitted - self._finished) + len(asking) >= len(self._workers):
                return False  # no fork to run it on, so no lock for it either
            if len(asking) >= self._concurrency:
                return False
            rate["tokens"] = min(self._rate, rate["tokens"] + (now - rate["at"]) * self._rate)
            rate["at"] = now
            if rate["tokens"] < 1:
                return False
            rate["tokens"] -= 1
            asking[name] = asker.submit(ask, name)
            return False

        def gated(host, peek=False):
            state, task = original(host, peek=peek)
            name = host.name
            if name not in machines:
                return state, task
            now = time.monotonic()
            if now - announced[0] > 30:
                announced[0] = now
                waiting = len([n for n in machines if n not in self._admitted and n not in self._finished])
                if waiting:
                    display.display("loto: %d hosts running, %d waiting to be admitted"
                                    % (len(self._admitted - self._finished), waiting))
                sweep()
            if name in self._admitted:
                if task is None and not self._blocked_hosts.get(name, False):
                    release(name)
                return state, task
            if task is None:
                # Nothing left to run for a host that was never admitted: the play was ended, or
                # the host had no tasks. It must stop counting as busy, or the run never ends.
                self._blocked_hosts.pop(name, None)
                return state, task
            if not peek:
                return state, task      # only advancing the iterator
            if admit(name):
                self._admitted.add(name)
                self._blocked_hosts.pop(name, None)
                return state, task
            self._blocked_hosts[name] = True    # not done, only not yet
            return state, None

        renewer = self._start_renewing(reason, held, stop)
        restore = self._release_on_sigterm()
        iterator.get_next_task_for_host = gated
        try:
            return super().run(iterator, play_context)
        finally:
            iterator.get_next_task_for_host = original
            stop.set()
            if renewer:
                renewer.join(timeout=5)
            # Attempts still in flight may yet be granted; let them land, then let go of everything.
            asker.shutdown(wait=True)
            letter.shutdown(wait=True)
            for machine in sorted(held.copy()):
                self._release(machine, reason, held)
            restore()


StrategyModule = _Pinned if _WRAP == "host_pinned" else _Batch
