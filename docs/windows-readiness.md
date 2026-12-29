# Windows readiness: why the plugin waits for a stable SSH port

## The problem

A new Windows VM goes through vCD guest customization. VMware Tools first applies the
network settings and the Administrator password from `connector_config`, then runs
Windows Sysprep, which ends by **rebooting the VM**.

The OpenSSH server in the template starts on the first boot, before any of this. In
measurements SSH answered about 35 seconds after boot, the password was set about 85
seconds after boot, and Sysprep was started a few seconds later. So SSH can answer, and
accept a login with the configured password, while a reboot is still coming.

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

The login in step 3 is retried until `create_timeout` ends the create. It used to give up
after 5 minutes, which was too short for a template where Sysprep succeeds, see below.
A refused login is repeated after 4 minutes, or as soon as SSH has gone away and come
back. Trying more often locked the Administrator account on a hardened template, which
allows 5 wrong logins in 15 minutes.

The whole create, including this wait, is bounded by `create_timeout`.

## What has been measured

Nine creates from one Windows 11 template were watched for 25 to 40 minutes each, reading
the guest's boot records and the customization and Sysprep logs.

- **On that template Sysprep fails, so the reboot never happens.** Sysprep refuses to run
  because the OS volume has BitLocker device encryption on. Every VM booted exactly once.
  The password had already been set, but the computer name was not changed and vCD's
  customization status stayed `GC_PENDING`.
- **Healthy VMs sometimes miss a port check.** With the port checked every 5 seconds, 3 of
  4 VMs missed one or more checks for 5 to 15 seconds within 25 minutes, with no reboot
  and no restart of the SSH service. SSH sessions that were already open kept working.

So on a template where Sysprep fails, the window protects against nothing and costs
about 5 minutes per VM, and a missed check costs up to 5 more. A Windows create takes
about 10 minutes from create to ready, occasionally up to about 17, where a create
without the window took 5 to 8. The README suggests `create_timeout = "30m"` for Windows
runners, and `"40m"` for templates like the next one.

A template where Sysprep succeeds does reboot. On a Windows Server 2022 template (2 CPUs,
8 GB, three creates) SSH answered soon after boot and stayed up, so the window passed
about 6 minutes after power-on. The password was still refused then. In the two
creates that lasted long enough to see it, the VM went away for the reboot 9 and 13
minutes after power-on, and the one that was allowed to wait accepted the login after 19
minutes. There the window ends long before the reboot, and it is
the refused login that keeps the VM from being offered too early. That only works if the
configured password differs from the one already in the template.

To see which case a template is in, look at a VM created from it: if it still has the
template's computer name, read `C:\Windows\System32\Sysprep\Panther\setuperr.log`.

## Why not a more direct signal

- **vCD's customization status** (`GC_COMPLETE`) is the obvious signal, but when Sysprep
  fails it never leaves `GC_PENDING`, even though the password has been applied and the
  VM works. Waiting for it would block those VMs forever.
- **The hostname changing** to the customized computer name is unreliable for the same
  reason.
- **A successful login with the configured password** proves the password has been
  applied, but not that the reboot is over: the password is set before Sysprep starts.

## Possible refinement

Report a VM ready as soon as the login works and one of these holds:

- vCD reports `GC_COMPLETE`: customization finished, so its reboot is over.
- The guest shows that Sysprep has failed: no reboot is coming.

That would remove the fixed 5 minutes in both cases. Before changing the rule, measure a
template where Sysprep succeeds: when the reboot happens, whether there is more than one,
and when vCD reports `GC_COMPLETE`. Until then the conservative window stays.
