---
title: OSTree/bootc integration
parent: Distributor notes
nav_order: 1
---

# OSTree/bootc Integration

> **Note:** `ignition-integration` will land as a subpackage in Ignition v2.29.0.

The `ignition-integration` subpackage (built when `WITH_INTEGRATION=1`) adds ostree/bootc-oriented dracut modules and systemd units on top of the core `30ignition` initramfs module. It is intended for distributions that ship Ignition in an ostree or bootc image (for example fedora-bootc).

Installing `ignition`, `ignition-grub` and `ignition-integration` is not enough to produce a bootable image. Disk layout, the `ignition.firstboot` kernel argument, a real-root `/boot` mount, and any initramfs logic needed after Ignition rewrites disks are **not** in these packages. The image or distro overlay must provide them.

This page covers what the subpackage ships and what the image builder must add. For generic distributor topics (config directories, the kargs helper), see [Distributor Notes]({{ "/distributor-notes/" | relative_url }}). For how Ignition finds a user config, see [Getting Started]({{ "/getting-started/" | relative_url }}).

s390x needs additional bootloader and disk work before an image built from this page will boot. That work is not covered here.

## Packages

Install it in the image. `ignition-integration` depends on `ignition` and `ignition-grub`.

```
dnf install -y ignition-integration
```

| Package | Role |
| --- | --- |
| `ignition` | Initramfs binary and `30ignition` (fetch, disks, files, kargs) |
| `ignition-grub` | GRUB snippet that sets `$ignition_firstboot` when the boot filesystem's `/ignition.firstboot` stamp exists |
| `ignition-integration` | ostree transposefs, ostree `/var` mount, network helper, kmsg logging |

Consumer dracut modules and `dracut.conf.d` snippets must be in the image **before** `dracut -f`. Until that rebuild, neither `ignition-integration` nor your own modules are in the initramfs. Regenerate the initramfs **after** these packages and any extra dracut modules are installed:

```
kver=$(ls /usr/lib/modules)
env DRACUT_NO_XATTR=1 dracut -vf /usr/lib/modules/$kver/initramfs.img "$kver"
```

## What `ignition-integration` provides

| Path | Role |
| --- | --- |
| `/usr/lib/dracut/modules.d/40ignition-ostree` | Copy root, boot, and ESP into RAM (`transposefs`) when the config triggers save; see [Disk layout and filesystem labels](#disk-layout-and-filesystem-labels). Mount and populate ostree `/var` |
| `/usr/lib/dracut/modules.d/41ignition-network` | Enable networking for Ignition fetch when NetworkManager is in the initramfs |
| `/usr/lib/dracut/modules.d/01ignition-scsi-rules` | SCSI udev rules needed on some multipath disks |
| `/usr/lib/dracut/modules.d/99ignition-log-kmsg` | Send Ignition unit stdout/stderr to kmsg |
| `/usr/lib/dracut/dracut.conf.d/60-omit-nfs.conf` | Omit NFS from the initramfs (conflicts with `/var` handling) |
| `/usr/lib/systemd/system/ignition-write-issues.service` | Console/issue files from `/etc/.ignition-result.json` |
| `/usr/lib/systemd/system-preset/40-ignition.preset` | Enable `ignition-write-issues.service` and `ignition-delete-config.service` |
| `/usr/libexec/ignition-write-issues` | Helper for the issues unit |
| `/usr/lib/tmpfiles.d/run-issued.conf` | Create `/run/issue.d` before `ignition-write-issues` writes there |

`99ignition-log-kmsg` only captures Ignition's standard output/error, so logs land in kmsg only if Ignition is actually writing to stdout. Consumers who want logs in kmsg can add the karg `systemd.setenv=IGNITION_ARGS=--log-to-stdout`.

The `40ignition-ostree` and `41ignition-network` units are added to `ignition-complete.target` with `systemctl add-requires`. `ignition-write-issues.service` is installed on the real root and is `WantedBy=multi-user.target`, so it is not part of that target. None of these define partition tables, a real-root `/boot` mount, first-boot kernel arguments, or how to find root and boot again after Ignition has changed the disks.

## What the image must provide

The following is not packaged. Each item is required unless noted.

### Disk layout and filesystem labels

`40ignition-ostree` and Ignition look up filesystems by label:

- `root` — root filesystem (typically XFS)
- `boot` — boot filesystem (typically ext4, XBOOTLDR)
- `EFI-SYSTEM` — ESP (vfat)

Transposefs saves root and boot when `wipeFilesystem` is true for a filesystem with that label. It saves ESP, BIOS-BOOT, and PReP when any partition entry has the matching type GUID, whether that entry creates a partition or only references one by number. Moving the ESP to a blank region requires a vfat filesystem entry so Ignition formats that partition before restore. The ESP type GUID and a valid partition `label` alone do not provide a mountable filesystem.

For every ESP, BIOS-BOOT, and PReP partition entry:

- **On-disk names at save:** ESP via filesystem label `EFI-SYSTEM`; BIOS-BOOT via GPT name `BIOS-BOOT` when a BIOS type GUID entry exists; PReP via GPT name `PowerPC-PReP-boot` when a PReP type GUID entry exists (ppc64le). Restore writes ESP, BIOS-BOOT, and PReP using each entry’s config `label` as the GPT partition name at `/dev/disk/by-partlabel/${label}` (not a filesystem label).
- **`detect` rejects:** a missing `label`, or the same `label` repeated within one type (ESP, BIOS-BOOT, and PReP are checked separately). The same `label` on two different types still passes `detect`; restore can then open the wrong partition.
- **Restore cannot open:** a `by-partlabel` path when udev escapes characters in the config `label` (for example a space as `\x20`), or when the `label` is empty (`""`), which leaves the bare directory `/dev/disk/by-partlabel/`. `detect` accepts both: it only requires each `label` to be non-null and unique within its type, and Ignition itself rejects a `label` only when it exceeds 36 characters or contains `:`. Image layouts should use non-empty names that udev does not escape.

The BIOS boot partition carries no filesystem. When any config entry has the BIOS type GUID (`21686148-6449-6E6F-744E-656564454649`), the save step reads `/dev/disk/by-partlabel/BIOS-BOOT`; otherwise it does not read that device (config `label` rules are in the bullets above). A missing on-disk name fails `ignition-ostree-transposefs-save.service` with `cat: /dev/disk/by-partlabel/BIOS-BOOT: No such file or directory` and isolates `emergency.target`. Save copies three things: the partition contents, the first 440 bytes of the disk that holds it — the boot sector — and the partition’s start offset (`ignition-ostree-transposefs.sh`'s `save` branch). Because that boot sector hardcodes where the partition starts, a replacement BIOS-BOOT partition must keep the original start offset and be at least as large as the original. The `restore` branch compares each BIOS-BOOT entry’s start to that one saved offset and writes only after the check matches (`ignition-ostree-transposefs.sh`). With more than one BIOS-BOOT entry, it writes that same saved partition image and boot sector to each entry’s partition and to the disk that holds it, replacing what was there. Every entry must start at that saved offset; a different offset fails restore, after any earlier matching entry has already been overwritten. A smaller partition fails the write even when the offset matches. Failures in save or restore isolate `emergency.target`.

A PReP partition also has no filesystem. When any config entry has the PReP type GUID (`9E1A2D38-C612-4316-AA26-8B49521E5A8B`), the save step reads `/dev/disk/by-partlabel/PowerPC-PReP-boot` (config `label` rules are in the bullets above). Another on-disk GPT name fails the save step and isolates `emergency.target`. The replacement must be at least as large as the original; restore does not check start offset. A smaller partition fails the write and `ignition-ostree-transposefs-restore.service` isolates `emergency.target`.

A GPT layout that matches Fedora CoreOS-style images:

| Partition | Size (example) | Type | Filesystem | Label |
| --- | --- | --- | --- | --- |
| BIOS-BOOT | 1 MiB | `21686148-6449-6E6F-744E-656564454649` | — | `BIOS-BOOT` (GPT partition name) |
| ESP | 127 MiB | `C12A7328-F81F-11D2-BA4B-00A0C93EC93B` | vfat | `EFI-SYSTEM` (filesystem label) |
| boot (XBOOTLDR) | 384 MiB | `BC13C2FF-59E6-4262-A352-B275FD6F7172` | ext4 | `boot` (filesystem label) |
| root | remainder | `4F68BCE3-E8CD-4DB1-96E7-FBCAF984B709` (x86_64) | xfs | `root` (filesystem label) |

With `image-builder-cli`, put this in `/usr/lib/image-builder/bootc/disk.yaml` inside the container. Other image builders need an equivalent partition table. Each filesystem partition needs an explicit `payload.mountpoint`; without one, `image-builder` cannot tell which partition is root and fails with `failed to initialize bootc distro: missing required info: DefaultRootFs` instead of reading the root filesystem type from `disk.yaml`. The BIOS-BOOT partition needs the partition-level `label` field (the GPT partition name) — not `payload.label`, which only sets a filesystem label and does not apply here since this partition has no filesystem. `mount_configuration: "none"` keeps `image-builder` from baking its own fstab/mount units, since `/boot` gets a static fstab/`boot.mount` only from your own unit (below) and the ESP is mounted on demand rather than persistently. This example is an x86_64 BIOS/UEFI layout. ppc64le layouts require a PReP partition with type GUID `9E1A2D38-C612-4316-AA26-8B49521E5A8B` and GPT name `PowerPC-PReP-boot`:

```yaml
mount_configuration: "none"
partition_table:
  type: "gpt"
  partitions:
    - size: "1 MiB"
      type: "21686148-6449-6E6F-744E-656564454649"
      bootable: true
      label: "BIOS-BOOT"
    - size: "127 MiB"
      type: "C12A7328-F81F-11D2-BA4B-00A0C93EC93B"
      payload_type: "filesystem"
      payload:
        type: "vfat"
        label: "EFI-SYSTEM"
        mountpoint: "/boot/efi"
    - size: "384 MiB"
      type: "BC13C2FF-59E6-4262-A352-B275FD6F7172"
      payload_type: "filesystem"
      payload:
        type: "ext4"
        label: "boot"
        mountpoint: "/boot"
    - type: "4F68BCE3-E8CD-4DB1-96E7-FBCAF984B709"
      payload_type: "filesystem"
      payload:
        type: "xfs"
        label: "root"
        mountpoint: "/"
```

If Ignition may rewrite `/boot`, do not bake a static fstab/`boot.mount` from the installer for that filesystem. For bootc:

```toml
[install]
root-mount-spec = "LABEL=root"
boot-mount-spec = ""
```

Write that to `/usr/lib/bootc/install/10mount-spec.toml` (or the equivalent install config). Provide your own `/boot` mount unit on the real root instead (below).

### First-boot kernel argument and stamp

Ignition runs only when `ignition.firstboot` is on the kernel command line. The initrd generator queues `ignition-complete.target` (fetch, disks, files, and the integration units attached to that target) only in that case. Without the argument, the initrd takes `ignition-subsequent.target` and Ignition does not run.

Neither `ignition` nor `ignition-integration` writes that argument. `ignition-grub` does not write a literal `ignition.firstboot` into BLS either. It defines the GRUB variable `$ignition_firstboot`, which is set only when a stamp file exists on the boot filesystem. GRUB's root is that filesystem, so the snippet checks `/ignition.firstboot`. From the OS, when `/boot` is that filesystem, the same file is `/boot/ignition.firstboot`.

Put `$ignition_firstboot` on the installed kernel command line. bootc-image-builder writes the first-boot stamp from this customization. Ignition runs because GRUB expands `$ignition_firstboot` when that stamp exists:

```toml
[customizations.kernel]
append = "$ignition_firstboot ignition.platform.id=qemu systemd.gpt_auto=0"

[customizations.ignition.firstboot]
empty = true
```

`qemu` in that append line is a placeholder. Replace it with the platform ID for the target image; see [supported platforms]({{ "/supported-platforms/" | relative_url }}).

`[customizations.ignition.firstboot]` is a bootc-image-builder customization, not an Ignition config field. `empty = true` creates `/boot/ignition.firstboot`. Do not create that file with `touch` while building the container.

- `$ignition_firstboot` — when `/ignition.firstboot` exists on the boot filesystem, GRUB sources that stamp and expands this to `ignition.firstboot` followed by any kernel arguments the stamp assigned to `ignition_network_kcmdline`. That variable carries static networking into the first boot. If the stamp does not set it, the expansion is only `ignition.firstboot`.
- `ignition.platform.id` — required; see [supported platforms]({{ "/supported-platforms/" | relative_url }})
- `systemd.gpt_auto=0` — recommended with XBOOTLDR + composefs (see GPT auto-mount below)
- `ostree` — required by `ignition-ostree-transposefs-detect`, `-save`, and `-restore` (`ConditionKernelCommandLine=ostree`). An ostree or bootc bootloader entry already sets `ostree=/ostree/boot.N/...`, which matches. Do not add a bare `ostree` token to the image-builder append.

After a successful first boot, stop passing `ignition.firstboot`. When the bootloader adds that argument because the stamp exists, remove the stamp and `/boot/ignition`. A typical unit:

```ini
[Unit]
Description=Mark Ignition Boot Complete
ConditionKernelCommandLine=ignition.firstboot
ConditionPathExists=!/run/ostree-live
# A soft reboot keeps the first-boot kernel command line. The stamp check
# keeps the unit from failing once the stamp is gone.
ConditionPathExists=/boot/ignition.firstboot
RequiresMountsFor=/boot

[Service]
Type=oneshot
RemainAfterExit=yes
MountFlags=slave
# /boot/ignition may include a baked config:
# https://github.com/coreos/fedora-coreos-tracker/issues/889
# set -euo pipefail: a failed remount or removal exits before later commands.
# rm of the stamp has no -f, so a stamp that cannot be removed fails the unit
# instead of leaving it for the next boot.
ExecStart=/bin/bash -c 'set -euo pipefail; mount -o remount,rw /boot; rm -rf /boot/ignition; rm /boot/ignition.firstboot'

[Install]
# Early in first boot. WantedBy= is a Wants= dependency of basic.target.
WantedBy=basic.target
```

Nothing in `ignition` or `ignition-integration` ships this unit. Enable it from a systemd preset, as Fedora CoreOS does for `coreos-ignition-firstboot-complete.service`. That unit runs the same sequence from `/usr/libexec/coreos-ignition-firstboot-complete` (`set -euo pipefail`, then the remount, `rm -rf /boot/ignition`, and `rm` of the stamp) and is also `WantedBy=basic.target`. On s390x, after the stamp is removed, Fedora CoreOS runs `rdcore zipl`. A failed remount or removal fails the unit and leaves the stamp when that command never ran, so the next boot runs Ignition again. `WantedBy=basic.target` still lets `basic.target` start, so boot continues. `MountFlags=slave` runs the service in its own mount namespace with slave propagation: mount events still propagate from the host into the service, but mounts the service makes — here the read-write remount of `/boot` — do not propagate back, so `/boot` stays read-only for the rest of the system ([ostree#1265](https://github.com/ostreedev/ostree/issues/1265)).

### Persistent `/boot` mount

If the installer does not emit a `/boot` fstab entry, the real root will not mount `/boot` unless you add a unit. Firstboot-complete, bootupd, and BLS edits need `/boot`.

Ship it as `/usr/lib/systemd/system/boot.mount`. The filename must match `Where=`: `/boot` is `boot.mount`. A different name fails to load, and the journal records `Where= setting doesn't match unit name. Refusing.`

```ini
[Unit]
Description=Boot partition

[Mount]
What=/dev/disk/by-label/boot
Where=/boot
Type=ext4
Options=ro

[Install]
WantedBy=local-fs.target
```

Adjust `Type=` if `/boot` is not ext4.

The `[Install]` section only takes effect once the unit is enabled. Enable it in the image with a systemd preset, the same way as the firstboot-complete unit:

```
# /usr/lib/systemd/system-preset/50-boot-mount.preset
enable boot.mount
```

Presets apply at image build time via `systemctl preset-all`; alternatively run `systemctl enable boot.mount` while building the container.

### systemd-gpt-auto-generator

An XBOOTLDR boot partition causes systemd to automount the ESP at `/efi`. That directory is often missing on a composefs root, so `efi.automount` fails. If Ignition recreates the ESP, the original `EFI-SYSTEM` label may also be gone.

fedora-coreos-config does not keep a persistent `/boot/efi` mount; bootupd mounts ESPs on demand. In a bootc image, remove or mask the generator and pass `systemd.gpt_auto=0`:

```
rm -f /usr/lib/systemd/system-generators/systemd-gpt-auto-generator
```

### After Ignition rewrites disks

`40ignition-ostree` transposefs saves into RAM before Ignition repartitions and restores afterward for the rest of first boot. Whenever `detect` finds anything to save — a root or boot wipe, or any ESP, BIOS-BOOT, or PReP partition entry — it creates a zram-backed XFS store with 10 GiB capacity and sets `mem_limit` to 90% of `MemAvailable` read at that time. That includes a partition-only save with no root or boot wipe: an ESP, BIOS-BOOT, or PReP entry alone still builds the store, and its saved contents count against the same two limits. A copy larger than 90% of `MemAvailable` may still fit when compressed; save fails if the saved data exceeds the 10 GiB filesystem or `mem_limit`, and everything saved in one run shares both limits. Plan total zram RAM against that 90% conservatively. When the config wipes root, `detect` also requires `MemAvailable` of at least 1 GiB and exits with `Root reprovisioning requires at least 3G of RAM` before creating the zram device if it is lower. Every ESP, BIOS-BOOT, and PReP entry needs a non-null `label` unique within its type (see [Disk layout and filesystem labels](#disk-layout-and-filesystem-labels)). Replacing the root partition entry without a labeled wipe preserves nothing—that is only the first-boot hand-off. Replacing an ESP entry without the ESP `typeGuid` does not preserve its contents, and the wipe discards them.

Anything that must still mount after the disks change is the image’s responsibility, via **consumer dracut modules** (not this subpackage):

- Remaining initramfs mounts (`sysroot`, `/sysroot/boot`, and any ESP the later stages need) must resolve on the devices Ignition just created.
- Subsequent boots must find the same filesystems (by label, UUID, or whatever your cmdline uses) so `/`, `/boot`, and related mounts succeed.

If the new layout needs extra assembly or kernel arguments (device-mapper, RAID, LUKS, multipath, and so on), inject or enable that from the initramfs after Ignition’s disk stage and persist whatever the next boot needs (for example BLS `options`). Fedora CoreOS does this with `rdcore rootmap` in `coreos-boot-edit`; that helper is not part of `ignition-integration`.

Do not assume `/sysroot/boot` is already the boot filesystem after transposefs restore; it is often only a directory on the restored root until something mounts the boot device there.

## Boot sequence

1. Image contains `ignition`, `ignition-integration`, `ignition-grub`, disk labels, `$ignition_firstboot` in BLS, the `/boot/ignition.firstboot` stamp, `/boot` mount unit, consumer dracut modules for post-disk mounts, and a rebuilt initramfs.
2. First boot: GRUB expands `$ignition_firstboot`; Ignition runs; transposefs detect/save/restore run only when `ostree` is on the cmdline ([First-boot kernel argument and stamp](#first-boot-kernel-argument-and-stamp), [Disk layout and filesystem labels](#disk-layout-and-filesystem-labels), [After Ignition rewrites disks](#after-ignition-rewrites-disks)). Consumer dracut modules mount the new layout.
3. Real root: firstboot-complete removes the stamp (and `/boot/ignition`).
4. Later boots: consumer-provided initramfs logic still locates root and boot on the layout Ignition left behind.

## Checklist

- [ ] Install `ignition-integration`
- [ ] Filesystem labels `root`, `boot`, and `EFI-SYSTEM`, plus the GPT partition names any BIOS-BOOT or PReP entries need ([Disk layout and filesystem labels](#disk-layout-and-filesystem-labels))
- [ ] ESP, BIOS-BOOT, and PReP entries have a label that `detect` accepts and restore can open ([Disk layout and filesystem labels](#disk-layout-and-filesystem-labels))
- [ ] Enough RAM for everything transposefs saves in one run ([After Ignition rewrites disks](#after-ignition-rewrites-disks))
- [ ] Root mounted by `LABEL=root`; no installer-generated `/boot` fstab if Ignition may rewrite boot
- [ ] `$ignition_firstboot` on the kernel command line and the firstboot stamp on the boot filesystem ([First-boot kernel argument and stamp](#first-boot-kernel-argument-and-stamp))
- [ ] Bootloader `ostree=` argument on the kernel command line, so transposefs detect, save, and restore run
- [ ] `ignition.platform.id` set for the target platform
- [ ] `boot.mount` unit for the real root, enabled ([Persistent `/boot` mount](#persistent-boot-mount))
- [ ] Disable systemd GPT auto-mount if using XBOOTLDR + composefs
- [ ] Firstboot cleanup `WantedBy=basic.target` that removes the stamp after a successful remount (a failed removal fails the unit; boot still continues)
- [ ] Consumer dracut modules so root, boot, and related mounts still work after Ignition rewrites disks (first boot and later boots)
- [ ] Run `dracut` after all dracut content is in the image
