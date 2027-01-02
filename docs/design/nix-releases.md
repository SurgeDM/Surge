# Nix packaging and updates

## Normal installs: use Nixpkgs

Surge is packaged in Nixpkgs as [`surge-downloader`](https://github.com/NixOS/nixpkgs/blob/master/pkgs/by-name/su/surge-downloader/package.nix).
The command is `surge`; the Nixpkgs package named `surge` is unrelated. See the
[installation guide](../getting-started.md#nix-installation-and-updates) for
profile, NixOS, and migration commands.

Nixpkgs builds Surge from the tagged Go source. Its package recipe pins the
source and Go dependencies and uses `nix-update` to propose updates; for example,
[Nixpkgs PR #598368](https://github.com/NixOS/nixpkgs/pull/598368) updated the
recipe to v0.13.1. A Nixpkgs maintainer reviews the update and Nixpkgs builds and
distributes it. Publishing a normal `v*` tag is all the Surge release process
needs to do. Availability depends on the Nixpkgs branch and its update/backport
schedule. If an update gets stuck, check the package recipe and coordinate with
its Nixpkgs maintainer rather than reviving a second updater here.

## Compatibility flake and modules

The direct `github:SurgeDM/Surge` package and overlay remain available as a
compatibility snapshot. The snapshot in `nix/release.json` pins v0.13.1 and its
official release archives for Linux and macOS, on x86_64 and ARM64. It is not a
rolling release feed. Its Nixpkgs 26.05 input retains Intel Mac support; newer
Nixpkgs branches have dropped Intel Mac support. Use Nixpkgs directly for ongoing
package updates where supported.

The optional Home Manager and NixOS modules prefer the caller's
`pkgs.surge-downloader` starting at v0.12.3, and fall back to the compatibility
snapshot on older package sets. v0.12.3 is the minimum for the current Home
Manager managed-service command. `programs.surge.package` overrides the choice
in either module. The NixOS module installs the package; Home Manager can also
configure the user service.

Surge's **Nix** CI now tests changes to the flake, compatibility package, and
modules. It keeps the four native package checks but does not gate releases or
need permission to open PRs.

## Why the extra updater was removed

Surge originally built its own source with a manually maintained Go
`vendorHash`. [Surge PR #752](https://github.com/SurgeDM/Surge/pull/752) switched
the project flake to verified release binaries and a bot that opened PRs to
refresh the archive hashes. That left Surge maintaining a second distribution
path, with a PR-creation permission requirement and four native runner slots for
every update. Nixpkgs already handles the source builds and hash updates, so new
releases no longer need a Nix metadata PR in this repository.
