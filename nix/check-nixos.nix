# Evaluate the integration without building an entire NixOS system.
let
  flake = builtins.getFlake (toString ../.);
  system = "x86_64-linux";
  lib = flake.inputs.nixpkgs.lib;
  evaluate =
    extraModule:
    lib.nixosSystem {
      inherit system;
      modules = [
        flake.nixosModules.default
        {
          system.stateVersion = "26.05";
          programs.surge.enable = true;
        }
        extraModule
      ];
    };
  withSurgeVersion = version: {
    nixpkgs.overlays = [
      (_: prev: {
        surge-downloader = prev.runCommand "surge-downloader-test-${version}" { inherit version; } ''
          mkdir -p "$out"
        '';
      })
    ];
  };
  compatibility = evaluate (withSurgeVersion "0.12.1");
  current = evaluate (withSurgeVersion "0.13.2");
  overridden = evaluate ({ pkgs, ... }: { programs.surge.package = pkgs.hello; });
  installed =
    nixos:
    builtins.any (
      p: p.drvPath == nixos.config.programs.surge.package.drvPath
    ) nixos.config.environment.systemPackages;
  snapshot = flake.packages.${system}.surge;
in
assert builtins.all installed [ compatibility current overridden ];
assert compatibility.config.programs.surge.package.version == snapshot.version;
assert current.config.programs.surge.package.drvPath == current.pkgs.surge-downloader.drvPath;
assert overridden.config.programs.surge.package.drvPath == overridden.pkgs.hello.drvPath;
assert !(current.config.systemd.services ? surge);
{
  version = snapshot.version;
}
