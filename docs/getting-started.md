# Get started with Surge

This guide gets a download running, then helps you choose whether the
interactive TUI, a headless server, or a user service is the right fit.

## Install Surge

Use the package manager or release artifact that suits your platform:

| Platform | Command or source |
| --- | --- |
| Windows Setup (recommended) | [Download Setup from Releases](https://github.com/SurgeDM/Surge/releases/latest) and run `Surge_<version>_windows_setup.exe`. Setup selects the right build for your PC, adds Surge to `PATH`, and helps set up the bundled Nerd Font. |
| Windows package managers | `winget install surge-downloader.surge`, `scoop install surge`, or `choco install surge` |
| macOS / Linux | `brew install SurgeDM/tap/surge` |
| Arch Linux | `yay -S surge` |
| Nix / NixOS | `nix profile install nixpkgs#surge-downloader` |
| Linux / macOS (no package manager) | `curl -fsSL https://surgedm.github.io/install \| sh` |
| Any supported platform | [Download a release](https://github.com/SurgeDM/Surge/releases/latest) |

The install script detects your OS and architecture (including Linux ARM64,
e.g. Alpine/postmarketOS), downloads the matching release asset, verifies its
checksum, installs the binary to `~/.local/bin` (override with
`SURGE_INSTALL_DIR`), and sets up shell completion for zsh/bash/fish.
Run the same command again to update an existing installation; it reports the
installed and target versions before replacing the binary.

Run `surge --version` after installing to confirm that your shell can find the
binary.

### Nix installation and updates

Install [`surge-downloader` from Nixpkgs](https://search.nixos.org/packages?query=surge-downloader).
The package is named `surge-downloader`; the executable is `surge`. Enable
`nix-command` and `flakes` if they are not already enabled.

```bash
nix profile install nixpkgs#surge-downloader
surge --version
```

Use `nix profile upgrade surge-downloader` to update it, or
`nix run nixpkgs#surge-downloader` to try it without installing. The available version
follows the Nixpkgs revision you use. Stable branches can lag behind Surge
releases. To check the version on the rolling Nixpkgs branch without installing:

```bash
nix run github:NixOS/nixpkgs/nixpkgs-unstable#surge-downloader -- --version
```

On NixOS, add `pkgs.surge-downloader` to `environment.systemPackages` and
rebuild. To upgrade, update your system's Nixpkgs input or channel. You do not need
a separate Surge flake input unless you use Surge's modules.

**Switching from `github:SurgeDM/Surge`:** check the Nixpkgs version first, and
use `nix profile list` to find the old entry (usually `Surge`). Remove that
entry with `nix profile remove Surge` (use the name shown on your system), then
install from Nixpkgs as above. This only changes your profile; it does not remove
Surge settings or downloads.

The old install command, `nix profile install github:SurgeDM/Surge`, remains a
checksum-pinned compatibility snapshot, including for Intel Macs on Nixpkgs
26.05. It does not track new Surge releases. See the [Nix packaging notes](design/nix-releases.md).

## Make your first download

Pass a URL to `surge` to open the TUI with that download queued:

```bash
surge https://example.com/archive.zip
```

By default, the file is saved in the directory from which you ran the command.
Use `--output` to choose a destination:

```bash
surge https://example.com/archive.zip --output ~/Downloads
```

On Windows, use a PowerShell path such as `--output "$HOME\\Downloads"`.

## Choose a mode

Use the **TUI** when you want to watch and manage downloads in a terminal:

```bash
surge
```

Use the **headless server** for a machine without an interactive terminal, or
when commands and the browser extension should control a single background
download manager:

```bash
surge server
```

Use a **user service** when the server should start with your login session:

```bash
surge service install
```

`install` starts the service immediately. Run it as your normal user without
`sudo` or an Administrator terminal.

See [TUI, server, and remote modes](concepts/modes.md) for the differences and
[Run Surge as a service](guides/run-as-a-service.md) before installing a
service.

## Next steps

- [Add, inspect, pause, resume, and remove downloads](guides/download-files.md)
- [Learn the TUI controls](guides/use-the-tui.md)
- [Read the CLI reference](reference/cli.md)

#### Home Manager

Import `inputs.surge.homeModules.default` into your Home Manager configuration:

```nix
{
  imports = [ inputs.surge.homeModules.default ];
  programs.surge = {
    enable = true;
    headless.enable = true;
    # Optional: a protected runtime path managed by sops-nix or another secret manager.
    # headless.tokenFile = "/run/secrets/surge-token";
    settings.general.default_download_dir = "/home/alice/Downloads";
  };
}
```

Headless mode creates a systemd user service on Linux and a LaunchAgent on macOS.
Without `tokenFile`, Surge uses its persisted or auto-generated token (`surge token`).
Keep an override token file readable only by the account running Surge. Changing
its contents requires restarting the service.

Settings and keymaps are optional. When declared, Home Manager owns those files
and replaces runtime edits at the next activation. Back up existing configuration
before switching. Settings changes restart the headless service; keymap changes
do not. On macOS with XDG disabled, configuration and token files use
`~/Library/Application Support/surge`.

The Home Manager module and the optional NixOS module prefer the caller's
`pkgs.surge-downloader` when it is at least v0.12.3 (the first release with the
current managed-service flag). Otherwise they use the compatibility snapshot.
Use `programs.surge.package` to select a different package explicitly.

The NixOS module installs the package only. Configure the user service through
Home Manager rather than the old `programs.surge.systemd.enable` option.
