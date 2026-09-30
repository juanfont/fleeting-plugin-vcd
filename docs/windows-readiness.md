# Windows readiness: why the plugin waits for a stable SSH port

## The problem

A new Windows VM goes through vCD guest customization: vCD hands VMware Tools the
settings to apply (the Administrator password from `connector_config`, the SID when
`ChangeSid` is on, network settings), and applying them **reboots the VM**.

The OpenSSH server in the template starts on every boot, including the boot *before*
customization has rebooted the VM. So SSH can answer, and even accept a login, while a
reboot is still coming.

If the plugin reported the VM as running at that moment, taskscaler could hand it a job
and the customization reboot would kill that job mid-run.

## What the plugin does

On Windows only, after the VM is powered on and before the SSH login check
(`waitForWindowsStability` in `windows.go`):

1. Check the SSH port every **20 seconds**.
2. Count consecutive successful checks. **Any failed check resets the count to zero**
   and is logged as `Windows VM SSH port dropped, restarting stability count`, with how
   many checks had passed and how long the wait had been running.
3. When **15 checks in a row** succeed (about 5 minutes of the port being continuously
   up), continue: log in with the configured password, run `before_ready_script`, and
   report the VM running.
4. Give up after **50 checks** (about 17 minutes). The create then fails like any other
   create: the VM is deleted and the create retried with backoff.

Linux VMs skip this wait: no reboot after SSH first answers has been observed on Linux
templates.

The whole create, including this wait, is bounded by `create_timeout`.

## Why these numbers

The 5-minute window is long enough to cover the gap between SSH first answering and the
customization reboot in every case observed so far. The observations on a Windows 11
template (four creates in the integration tests, plus longer probes):

| Case | What the port did | Stability wait |
|---|---|---|
| Common | Not up for the first ~1.5 minutes (the VM was rebooting for customization before SSH ever answered), then up continuously | ~6.3 minutes |
| Occasional | Answered, then **dropped** inside the window, then came back | ~11 minutes |

In the occasional case, a VM declared ready on its first successful SSH login would have
been handed a job just before rebooting. That is the case this wait exists for.

A Windows create therefore takes about 10 minutes from create to ready, occasionally
up to about 17. The README suggests `create_timeout = "30m"` for Windows runners.

## Why not a more direct signal

- **vCD's customization status** (`GC_COMPLETE`) is the obvious signal, but on some
  templates it never leaves `GC_PENDING`, even though the password has been applied and
  the VM works. Waiting for it would block those VMs forever.
- **The hostname changing** to the customized computer name is equally unreliable for the
  same templates.
- **A successful login with the configured password** proves the password has been
  applied, but not that the reboot is over: the password has been seen working as soon as
  SSH first answers.

## Possible refinement

If customization always reboots **exactly once**, readiness can be decided directly
instead of by a timer: after login, compare the guest's uptime with the time since vCD
powered the VM on. If the guest has rebooted since power-on, the customization reboot is
behind it and the VM can be used after a short confirmation; if not, wait for the drop.
Both values are durations, so clock differences between the guest and the plugin do not
matter.

That would cut the typical Windows create from ~10 to ~5–7 minutes, but it is only safe
if there is never a second reboot (for example with `ChangeSid` / sysprep). Before
changing the rule, measure how many reboots happen and when: the drop log above, plus
several creates sampled for 30+ minutes after SSH first answers. Until then the
conservative window stays.
