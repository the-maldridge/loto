# contrib

## Rebooting after unattended upgrades

These units reboot a host once `/var/run/reboot-required` appears, and
only while the host holds a `write_exclusive` loto lock on itself. It is
all systemd unit logic around the `loto` command; there are no scripts.

1. `loto-reboot.path` notices the file.
2. `loto-reboot.service` asks for the lock, and reboots if it gets it.
   A refusal (a limit, another lock, the health check, an unreachable
   server) is retried every five minutes, indefinitely.
3. After boot, `loto-reboot-done.service` releases the lock.

The health check answers only whether the host is safe to take down
now. A host it keeps refusing stays up until a person looks at it,
including one that a reboot would have fixed.

The lock is not a health check after the reboot: it is released as
soon as the host is up, and expires after `LOTO_REBOOT_TTL` if the
host never returns. The health service is what holds back the rest of
the fleet in either case.

### Requirements

- systemd; tested with 257.
- A host certificate the server accepts, and a machine record in loto
  under the host's short name.
- Hosts that were updated together all ask at once. The limits decide
  which go first; the rest ask again every five minutes.
- Nothing else may reboot the host on its own. With unattended-upgrades,
  leave `Unattended-Upgrade::Automatic-Reboot` set to `"false"`.

### Install

```sh
install -D -m 0755 loto /usr/local/bin/loto
install -D -m 0644 agent.env.example /etc/loto/agent.env   # then edit
install -m 0644 loto-reboot.path loto-reboot.service \
	loto-reboot-done.service /etc/systemd/system/
systemctl daemon-reload
systemctl enable --now loto-reboot.path
systemctl enable loto-reboot-done.service
```

`journalctl -u loto-reboot` shows why a reboot is being refused.
