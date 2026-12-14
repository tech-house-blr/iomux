# Security Policy

IOMux can edit your bootloader config, bind a GPU to `vfio-pci` and run `virsh`, often with elevated rights. It has not been independently audited, so treat it with the same care you would any tool that changes boot settings.

## Supported versions

Only the latest release gets fixes. Please update before reporting.

## Reporting a vulnerability

Please do not open a public issue. Use GitHub's private vulnerability reporting (Security tab, "Report a vulnerability") on this repository. Include steps to reproduce and the affected version or commit.

You can expect an acknowledgement within a few days. Fixes are made on a best-effort basis by a small team.

## Scope

In scope: how IOMux writes boot and modprobe config, how it calls `pkexec`, `virsh` and the bootloader tools, the JSON export, and the release binaries.
Out of scope: bugs in your bootloader, libvirt or the kernel, and attacks that need an already-compromised machine.

## What to know before using it

- IOMux only runs helper tools from trusted system paths (`/usr/sbin`, `/usr/bin`, `/sbin`, `/bin`).
- Exported JSON reports are written with owner-only permissions, and IOMux will not write through a symlink.
- Steps that change system files ask for permission through Polkit (`pkexec`), or run as root if you started IOMux with `sudo`.
- Release binaries come with SHA-256 sums but no signatures. Download only from this repository's releases page and check the sums.
