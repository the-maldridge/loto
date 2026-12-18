"""Runs real ansible-playbook against a real loto server and checks the locks.

It is meant for the Containerfile next to it: it expects `loto` and
`ansible-playbook` on the PATH, and writes under /work.
"""
import base64
import hashlib
import json
import os
import pathlib
import shutil
import subprocess
import sys
import threading
import time
import urllib.request

HERE = pathlib.Path(__file__).resolve().parent
PLUGINS = HERE.parent / "strategy_plugins"
WORK = pathlib.Path("/work")
URL = "http://127.0.0.1:18080"
ADMIN, PASSWORD = "admin", "correct-horse-battery-staple"
TOKEN = "e2e-bot-token"

failures = []


def check(ok, what, detail=""):
    print(("  ok    " if ok else "  FAIL  ") + what, flush=True)
    if not ok and detail:
        print("        " + detail.strip().replace("\n", "\n        ")[-1500:], flush=True)
    if not ok:
        failures.append(what)


def api(path, body=None):
    req = urllib.request.Request(URL + path, method="POST" if body is not None else "GET")
    req.add_header("Authorization", "Basic " + base64.b64encode(f"{ADMIN}:{PASSWORD}".encode()).decode())
    if body is not None:
        req.add_header("Content-Type", "application/json")
        req.data = json.dumps(body).encode()
    with urllib.request.urlopen(req) as resp:
        return json.load(resp)


def loto(*args, env=None):
    e = {**os.environ, "LOTO_SERVER": URL, "LOTO_USER": ADMIN, "LOTO_PASSWORD": PASSWORD, **(env or {})}
    return subprocess.run(["loto", *args], capture_output=True, text=True, env=e)


def held():
    """machine -> mode for every lock that exists, from the admin's view."""
    return {l["machine"]: l["mode"] for l in api("/api/v1/locks")["locks"]}


def play(playbook, *args, env=None, wrap="linear", timeout=None):
    e = {**os.environ,
         "ANSIBLE_STRATEGY_PLUGINS": str(PLUGINS), "ANSIBLE_STRATEGY": "loto",
         "ANSIBLE_HOST_KEY_CHECKING": "False", "ANSIBLE_LOCALHOST_WARNING": "False",
         "ANSIBLE_INVENTORY_UNPARSED_WARNING": "False", "ANSIBLE_NOCOLOR": "1",
         "LOTO_ANSIBLE_WRAP": wrap, "LOTO_ANSIBLE_BIN": "loto",
         "LOTO_SERVER": URL, "LOTO_USER": ADMIN, "LOTO_PASSWORD": PASSWORD, **(env or {})}
    return subprocess.run(
        ["ansible-playbook", "-i", str(HERE / "inventory.ini"), str(HERE / playbook), *args],
        capture_output=True, text=True, env=e, cwd=WORK, timeout=timeout)


def fresh():
    shutil.rmtree(WORK, ignore_errors=True)
    WORK.mkdir()


def during(host):
    path = WORK / f"during-{host}.txt"
    return path.read_text() if path.exists() else None


def start_server():
    tokens = pathlib.Path("/tmp/tokens")
    tokens.write_text(hashlib.sha256(TOKEN.encode()).hexdigest() + " bot LOTO:LOCK\n")
    env = {**os.environ, "LOTO_DB": "/tmp/loto.db", "LOTO_ADDR": "127.0.0.1:18080",
           "LOTO_COOKIE_SECURE": "false", "LOTO_BOOTSTRAP_IDENTITY": ADMIN,
           "LOTO_BOOTSTRAP_PASSWORD": PASSWORD, "LOTO_APITOKEN_FILE": str(tokens)}
    proc = subprocess.Popen(["loto", "serve"], env=env, stdout=subprocess.DEVNULL, stderr=subprocess.STDOUT)
    for _ in range(100):
        try:
            urllib.request.urlopen(URL + "/login")
            return proc
        except Exception:
            time.sleep(0.1)
    raise SystemExit("loto serve did not start")


def configure():
    for name in ("web1", "web2", "web3", "web4"):
        api("/api/v1/machines", {"name": name, "labels": {"fleet": "test"}})
    api("/api/v1/classes", {"name": "patching"})
    api("/api/v1/scopes", {"name": "fleet", "selectors": [{"matchLabels": {"fleet": "test"}}],
                           "write_limit": {"percent": False, "value": 2}})


def main():
    server = start_server()
    try:
        configure()

        print("a play too big for its scope is refused whole")
        fresh()
        r = play("site.yml")
        check(r.returncode != 0 and "refused" in (r.stdout + r.stderr),
              "four hosts against a limit of two are refused before anything runs")
        check(during("web1.example.com") is None, "no task ran")
        check(held() == {}, "a refused play leaves no locks")

        print("serial batches lock only the batch that is running")
        fresh()
        r = play("serial.yml")
        check(r.returncode == 0, "serial: 2 runs", r.stdout + r.stderr)
        first, last = during("web1.example.com") or "", during("WEB4") or ""
        check("web1" in first and "web2" in first and "web3" not in first,
              "the first batch holds web1 and web2 and not web3")
        check("web3" in last and "web4" in last and "web1" not in last,
              "the second batch holds web3 and web4, with the first released (loto_machine honoured)")
        check("ansible: " in first and "patching" not in first, "the reason names ansible and the user")
        check(held() == {}, "nothing is held afterwards")

        print("a failing play still releases")
        fresh()
        r = play("fails.yml", "--limit", "web1.example.com,web2")
        check(r.returncode != 0, "the failing play fails")
        check(held() == {}, "its locks are gone")

        print("an unknown host is refused")
        ghost = HERE / "ghost.ini"
        fresh()
        r = subprocess.run(["ansible-playbook", "-i", str(ghost), str(HERE / "site.yml")],
                           capture_output=True, text=True, cwd=WORK,
                           env={**os.environ, "ANSIBLE_STRATEGY_PLUGINS": str(PLUGINS), "ANSIBLE_STRATEGY": "loto",
                                "ANSIBLE_NOCOLOR": "1", "LOTO_SERVER": URL, "LOTO_USER": ADMIN,
                                "LOTO_PASSWORD": PASSWORD})
        check(r.returncode != 0 and during("web1.example.com") is None,
              "a play naming a machine loto does not know runs nothing")
        check(held() == {}, "and holds nothing")

        print("check mode takes read locks")
        fresh()
        r = play("serial.yml", "--check")
        check(r.returncode == 0, "check mode runs")
        check("read" in (during("web1.example.com") or "") and "write" not in (during("web1.example.com") or ""),
              "the locks are read locks")
        check(held() == {}, "released afterwards")

        print("check mode goes on without loto")
        fresh()
        r = play("noop.yml", "--check", "--limit", "web2", env={"LOTO_SERVER": "http://127.0.0.1:1"})
        check(r.returncode == 0 and "going on without" in (r.stdout + r.stderr),
              "an unreachable loto is a warning for --check", f"rc={r.returncode}\n{r.stdout}\n{r.stderr}")
        fresh()
        r = play("noop.yml", "--limit", "web2", env={"LOTO_SERVER": "http://127.0.0.1:1"})
        check(r.returncode != 0 and "ran" not in r.stdout,
              "and fails a write run before anything runs", r.stdout + r.stderr)

        print("host_pinned releases hosts as they finish")
        fresh()
        r = play("early.yml", "--limit", "web1.example.com,web2", wrap="host_pinned")
        check(r.returncode == 0, "host_pinned runs", r.stdout + r.stderr)
        early = (WORK / "early.txt").read_text() if (WORK / "early.txt").exists() else ""
        check("web2" in early and "web1" not in early,
              "web1, already finished, was released while web2 was still working")
        check(held() == {}, "nothing is held afterwards")

        print("a token's lock is renewed while the play runs")
        fresh()
        r = play("long.yml", env={"LOTO_USER": "", "LOTO_PASSWORD": "", "LOTO_TOKEN": TOKEN,
                                   "LOTO_ANSIBLE_TTL": "3s"})
        check(r.returncode == 0, "a play longer than the TTL runs", r.stdout + r.stderr)
        check("web2" in (WORK / "long.txt").read_text() if (WORK / "long.txt").exists() else False,
              "the lock was still held at the end of the TTL's third lifetime")
        check(held() == {}, "released afterwards")

        print("host_pinned admits hosts as the scope has room")
        peak, seen, stop = [0], set(), threading.Event()

        def sample():
            while not stop.is_set():
                try:
                    now = held()
                    peak[0] = max(peak[0], len(now))
                    seen.update(now)
                except Exception:
                    pass
                time.sleep(0.1)

        sampler = threading.Thread(target=sample)
        sampler.start()
        fresh()
        pinned = {"LOTO_ANSIBLE_POLL": "1s"}
        r = play("slow.yml", env=pinned, wrap="host_pinned")
        stop.set()
        sampler.join()
        check(r.returncode == 0, "four hosts against a limit of two all run", r.stdout + r.stderr)
        check(len(list(WORK.glob("ran-*"))) == 4, "every host ran")
        check(peak[0] == 2, "never more than two held at once", f"peak {peak[0]}")
        check(seen == {"web1", "web2", "web3", "web4"}, "each machine was locked in its turn", str(seen))
        check(held() == {}, "nothing is held afterwards")

        fresh()
        r = play("slow.yml", "-f", "1", env=pinned, wrap="host_pinned")
        check(r.returncode == 0 and len(list(WORK.glob("ran-*"))) == 4, "one fork runs them one at a time",
              r.stdout + r.stderr)

        print("host_pinned gives up on a host that is never admitted")
        loto("lock", "web1", "web2", "--mode", "write", "--reason", "blocker")
        fresh()
        r = play("slow.yml", env={**pinned, "LOTO_ANSIBLE_WAIT": "5s"}, wrap="host_pinned")
        check(r.returncode != 0 and "was not admitted" in r.stdout + r.stderr, "the run fails, saying why",
              r.stdout + r.stderr)
        for m in ("web1", "web2"):
            loto("unlock", "--machine", m, "--reason", "blocker")
        check(held() == {}, "and holds nothing")

        print("host_pinned does not wait for what waiting cannot fix")
        fresh()
        t0 = time.time()
        r = subprocess.run(["ansible-playbook", "-i", str(ghost), str(HERE / "slow.yml")],
                           capture_output=True, text=True, cwd=WORK,
                           env={**os.environ, "ANSIBLE_STRATEGY_PLUGINS": str(PLUGINS), "ANSIBLE_STRATEGY": "loto",
                                "LOTO_ANSIBLE_WRAP": "host_pinned", "ANSIBLE_NOCOLOR": "1", "LOTO_SERVER": URL,
                                "LOTO_USER": ADMIN, "LOTO_PASSWORD": PASSWORD, **pinned})
        check(r.returncode != 0 and "cannot lock ghost" in r.stdout + r.stderr and time.time() - t0 < 20,
              "an unknown machine fails the run at once", r.stdout + r.stderr)
        check(held() == {}, "and holds nothing")

        print("host_pinned ends when the play is ended under waiting hosts")
        fresh()
        try:
            r = play("end_play.yml", env=pinned,
                     wrap="host_pinned", timeout=90)
            check(r.returncode == 0, "the run ends", r.stdout + r.stderr)
        except subprocess.TimeoutExpired:
            check(False, "the run ends", "it was still waiting after 90 seconds")
        check(held() == {}, "and holds nothing")

        print("host_pinned releases a failed host")
        fresh()
        r = play("fails.yml", env=pinned, wrap="host_pinned")
        check(r.returncode != 0 and held() == {}, "a failing host's lock is gone", r.stdout + r.stderr)

        print("host_pinned check mode")
        fresh()
        r = play("serial.yml", "--check", env=pinned, wrap="host_pinned")
        check(r.returncode == 0 and "read" in (during("web1.example.com") or ""),
              "takes read locks, which the limit does not count against", r.stdout + r.stderr)
        check(held() == {}, "released afterwards")
        r = play("noop.yml", "--check", "--limit", "web2", env={**pinned, "LOTO_SERVER": "http://127.0.0.1:1"},
                 wrap="host_pinned")
        check(r.returncode == 0 and "going on without" in r.stdout + r.stderr,
              "goes on without loto, with a warning", r.stdout + r.stderr)

        print("host_pinned renews a token's lock")
        fresh()
        r = play("long.yml", env={**pinned, "LOTO_USER": "", "LOTO_PASSWORD": "", "LOTO_TOKEN": TOKEN,
                                   "LOTO_ANSIBLE_TTL": "3s"}, wrap="host_pinned")
        check(r.returncode == 0 and "web2" in ((WORK / "long.txt").read_text() if (WORK / "long.txt").exists() else ""),
              "still held at the end of a play longer than the TTL", r.stdout + r.stderr)
        check(held() == {}, "released afterwards")

        print("SIGTERM releases")
        fresh()
        e = {**os.environ, "ANSIBLE_STRATEGY_PLUGINS": str(PLUGINS), "ANSIBLE_STRATEGY": "loto",
             "ANSIBLE_NOCOLOR": "1", "LOTO_SERVER": URL, "LOTO_USER": ADMIN, "LOTO_PASSWORD": PASSWORD}
        p = subprocess.Popen(["ansible-playbook", "-i", str(HERE / "inventory.ini"), str(HERE / "long.yml")],
                             env=e, cwd=WORK, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
        for _ in range(100):
            if "web2" in held():
                break
            time.sleep(0.1)
        check("web2" in held(), "the lock is held while the play runs")
        p.terminate()
        p.wait(timeout=30)
        time.sleep(0.5)
        check(held() == {}, "terminating the controller released it")
    finally:
        server.terminate()
        server.wait(timeout=10)

    print()
    if failures:
        print(f"{len(failures)} FAILED")
        sys.exit(1)
    print("all passed")


if __name__ == "__main__":
    main()
