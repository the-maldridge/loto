"""How the host_pinned strategy behaves with a lot of hosts waiting on a small scope.

Not part of the default test: run it with
    podman run --rm loto-ansible-test python /ansible/test/scale.py [hosts] [limit] [forks]
It reports timings; it passes if every host ran, never more than `limit` were held
at once, and nothing is left held.
"""
import pathlib
import sys
import threading
import time

sys.path.insert(0, str(pathlib.Path(__file__).resolve().parent))
import os
import subprocess
import e2e  # noqa: E402
from e2e import *  # noqa: E402,F401,F403

hosts = int(sys.argv[1]) if len(sys.argv) > 1 else 1000
limit = int(sys.argv[2]) if len(sys.argv) > 2 else 10
forks = int(sys.argv[3]) if len(sys.argv) > 3 else 50
task_seconds = 1


def main():
    server = e2e.start_server()
    try:
        t_setup = time.time()
        for i in range(hosts):
            e2e.api("/api/v1/machines", {"name": f"h{i:04d}", "labels": {"fleet": "scale"}})
        e2e.api("/api/v1/scopes", {"name": "scale", "selectors": [{"matchLabels": {"fleet": "scale"}}],
                                   "write_limit": {"percent": False, "value": limit}})
        print(f"setup took {time.time() - t_setup:.0f}s", flush=True)
        inv = pathlib.Path("/tmp/scale.ini")
        inv.write_text("".join(f"h{i:04d} ansible_connection=local\n" for i in range(hosts)))
        play = pathlib.Path("/tmp/scale.yml")
        play.write_text("- hosts: all\n  gather_facts: false\n  tasks:\n"
                        f"    - ansible.builtin.command: sleep {task_seconds}\n      changed_when: false\n")

        peak, stop = [0], threading.Event()

        def sample():
            while not stop.is_set():
                try:
                    peak[0] = max(peak[0], len(e2e.held()))
                except Exception:
                    pass
                time.sleep(0.2)

        threading.Thread(target=sample, daemon=True).start()
        env = {**os.environ, "ANSIBLE_STRATEGY_PLUGINS": str(e2e.PLUGINS), "ANSIBLE_STRATEGY": "loto",
               "LOTO_ANSIBLE_WRAP": "host_pinned", "ANSIBLE_NOCOLOR": "1", "ANSIBLE_HOST_KEY_CHECKING": "False",
               "LOTO_SERVER": e2e.URL, "LOTO_USER": e2e.ADMIN, "LOTO_PASSWORD": e2e.PASSWORD,
               "LOTO_ANSIBLE_WAIT": "2h", **{k: v for k, v in os.environ.items() if k.startswith("LOTO_ANSIBLE_")}}
        if os.environ.get("SCALE_AUTH") == "token":   # a token costs the server far less than a password
            env.update(LOTO_USER="", LOTO_PASSWORD="", LOTO_TOKEN=e2e.TOKEN, LOTO_ANSIBLE_TTL="30m")
        nforks = forks
        if os.environ.get("SCALE_BASELINE"):   # stock host_pinned with as many forks as the limit allows
            env["ANSIBLE_STRATEGY"] = "host_pinned"
            nforks = limit
        e2e.fresh()
        t0 = time.time()
        r = subprocess.run(["ansible-playbook", "-i", str(inv), str(play), "-f", str(nforks)],
                           capture_output=True, text=True, env=env, cwd=e2e.WORK)
        took = time.time() - t0
        stop.set()
        ok = r.returncode == 0 and f"ok={1}" in r.stdout
        ideal = hosts / min(limit, forks) * task_seconds
        print(f"{hosts} hosts, limit {limit}, forks {nforks}: {took:.0f}s (ideal {ideal:.0f}s, "
              f"{took / ideal:.2f}x), peak held {peak[0]}")
        check(r.returncode == 0, "the run succeeded", r.stdout[-800:] + r.stderr[-800:])
        check(peak[0] <= limit, f"never more than {limit} held at once", f"peak {peak[0]}")
        check(e2e.held() == {}, "nothing is held afterwards")
        recap = [l for l in r.stdout.splitlines() if "ok=" in l]
        check(len(recap) == hosts, f"every host reported ({len(recap)}/{hosts})")
    finally:
        server.terminate()
        server.wait(timeout=10)
    print("FAILED" if e2e.failures else "all passed")
    sys.exit(1 if e2e.failures else 0)


main()
