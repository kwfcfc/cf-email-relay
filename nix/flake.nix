{
  description = "Email router relay with Cloudflare wrapper and Go relay";
  inputs = {
    nixpkgs.url = "github:NixOS/nixpkgs/nixos-26.11";
    flake-utils.url = "github:numtide/flake-utils";
  };

  outputs = { nixpkgs, flake-utils, ... }:
  with flake-utils.lib; eachSystem ["x86_64-linux" "aarch64-darwin"] (system:
  let
    pkgs = import nixpkgs { inherit system; };      
  in {
    devShells.default = pkgs.mkShellNoCC {
      packages = with pkgs; [
        go
        wrangler
      ];
    };
  });
}
