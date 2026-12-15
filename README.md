<h1 align="center">IOMux</h1>

<p align="center">
  A GPU manager for people running more than one instance.<br>
  See what your machine can pass through, set it up, and hand a GPU to a VM, all from one window.
</p>

<p align="center">
  <a href="https://github.com/tech-house-blr/iomux/actions/workflows/ci.yml"><img src="https://github.com/tech-house-blr/iomux/actions/workflows/ci.yml/badge.svg" alt="CI"></a>
  <a href="https://github.com/tech-house-blr/iomux/releases/latest"><img src="https://img.shields.io/github/v/release/tech-house-blr/iomux" alt="Latest release"></a>
  <a href="LICENSE"><img src="https://img.shields.io/badge/license-Apache--2.0-blue" alt="License: Apache-2.0"></a>
</p>

IOMux is a desktop app that checks whether your computer is ready for GPU passthrough, and on Linux it also does the fiddly setup for you. It looks at your CPU, your GPUs, your monitors and whatever virtualization you have installed, then tells you in plain terms what works, what is in the way, and what to change.

> **Status: 1.0.** First stable release, for Linux and Windows (x86_64). On Linux, IOMux can edit your bootloader config and bind a GPU away from the host, so read what it is about to do before you confirm. A wrong IOMMU or VFIO setup can leave you without a display after a reboot, so keep a second way into the machine (SSH or a second GPU) the first time.

## What it does

- **Passthrough check.** Shows each GPU (NVIDIA, AMD, Intel, or virtual), its driver, its PCI slot and the devices that have to travel with it, and whether it can be passed to a VM. On Windows it also looks at Hyper-V GPU partitioning and DDA.
- **Display wiring.** Finds out if your laptop or desktop has a hardware MUX or a dynamic dMUX, which GPU actually drives which monitor, and whether a GPU is free to give away or is the one holding your screen.
- **What is running underneath.** Detects bare metal, WSL, Hyper-V, VBS, VMware, VirtualBox, KVM and Virt Manager, and warns you when two of them are fighting over the same hardware.
- **IOMMU setup (Linux).** Detects your bootloader (GRUB, systemd-boot, Limine, UKI or Proxmox) and turns IOMMU on or off in the right file.
- **VFIO binding (Linux).** Binds a GPU to `vfio-pci` early in boot so the host never grabs it, or gives it back later. It also sorts out the initramfs side.
- **Attach to a VM (Linux).** Attaches or detaches a GPU, and its companion devices, to a Virt Manager / libvirt VM. If the VM is on `qemu:///system`, it asks for permission once for the whole job.
- **Export.** Saves the whole report as JSON, handy for bug reports or for asking someone else why your setup is acting up.

## Using it

The window has four tabs:

| Tab | What it is for |
|---|---|
| Overview | The summary: who controls virtualization, display routing, and the main problems found. Binding a GPU to VFIO starts here. |
| GPUs | Every GPU in detail, with its readiness checks and the reasons behind them |
| IOMMU | Bootloader, config file, current flags, and the switch to enable or disable IOMMU |
| VMs | Your VMs, and the attach / detach buttons for a GPU |

A normal first run on Linux goes like this:

1. Open IOMux and read the Overview. Fix anything it flags in your BIOS first (VT-x / AMD-V, and VT-d / AMD-Vi).
2. In the **IOMMU** tab, enable IOMMU and reboot.
3. Back in **Overview**, pick the GPU you want to give away and choose **Bind to VFIO**, then confirm and reboot again.
4. In the **VMs** tab, choose your VM and **Attach GPU**.

Steps that change system files ask for your password through Polkit (`pkexec`), or you can start IOMux with `sudo` instead. IOMux needs one of the two.

## Install

Grab the binary for your system from the [releases page](https://github.com/tech-house-blr/iomux/releases):

- `iomux-gui` for Linux x86_64
- `iomux-gui.exe` for Windows x86_64

Each release has a `SHA256SUMS` file. Check the download before you run it:

```sh
sha256sum -c SHA256SUMS-v1.0.0.txt
```

On Linux, make it executable and run it:

```sh
chmod +x iomux-gui
./iomux-gui
```

The Windows build is a single `.exe`, no installer. It is not code-signed, so SmartScreen may ask you to confirm on first run (More info, then Run anyway).

## Build from source

You need Go (the version in `go.mod`). On Linux you also need the Gio build dependencies:

```sh
sudo apt-get install pkg-config libwayland-dev libxkbcommon-dev libxkbcommon-x11-dev \
  libegl1-mesa-dev libgles2-mesa-dev libx11-dev libx11-xcb-dev libxcursor-dev \
  libxfixes-dev libxxf86vm-dev
```

Then:

```sh
make build          # Linux, writes bin/iomux-gui
make build-windows  # Windows, writes bin/iomux-gui.exe (no CGO needed)
make run            # build and start it
```

The Linux build uses the `novulkan` tag by default. To build with Vulkan, run `make build GUI_TAGS=''`.

## Development

```sh
make ci         # gofmt check, vet (Linux and Windows), tests, and both builds
make security   # govulncheck on both targets, plus gosec if you have it
```

CI runs the same checks on every push and pull request, and there is a separate security workflow for known vulnerabilities.

## Repository layout

| Path | What it is |
|---|---|
| `cmd/iomux-gui` | The app's entry point |
| `internal/ui` | The window, tabs and theme (Gio) |
| `internal/probe` | Hardware and hypervisor detection for Linux and Windows, including raw CPUID |
| `internal/analyzer` | Turns what the probes found into findings and advice |
| `internal/bootcfg` | IOMMU and VFIO boot configuration, and libvirt GPU attach / detach (Linux) |
| `internal/model` | The report format and the safe JSON export |
| `internal/assets` | Fonts and icons |

## Contributing

Issues and pull requests are welcome. Please open an issue first for anything large. Work happens on a feature branch with conventional commit messages, and `make ci` should pass before you open a PR. See [CONTRIBUTING.md](CONTRIBUTING.md), and please follow the [Code of Conduct](CODE_OF_CONDUCT.md).

## Security

Because IOMux can write to boot config and run `virsh` as root, it only calls tools from trusted system paths and refuses to follow symlinks when it writes files. If you find a security problem, please don't open a public issue. Report it privately through GitHub's private vulnerability reporting (Security tab, "Report a vulnerability"). See [SECURITY.md](SECURITY.md).

## License

[Apache-2.0](LICENSE). Made by [Tech House BLR](https://github.com/tech-house-blr).
