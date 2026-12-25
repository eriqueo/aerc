{
  description = "aerc — eriqueo fork (which-key + tweaks backlog)";

  inputs = {
    nixpkgs.url = "github:NixOS/nixpkgs/nixos-unstable";
    flake-utils.url = "github:numtide/flake-utils";
  };

  outputs = { self, nixpkgs, flake-utils }:
    flake-utils.lib.eachDefaultSystem (system:
      let pkgs = import nixpkgs { inherit system; };
      in {
        # Bind the fork before buildGoModule constructs its dependency cache.
        # Overriding the completed package can retain an upstream source's
        # goModules output, including the wrong proxy/vendor cache layout.
        # Keep the upstream install/wrapper recipe, but hash this fork's deps.
        packages.default = pkgs.aerc.override {
          buildGoModule = recipe: pkgs.buildGoModule (finalAttrs:
            let base = if builtins.isFunction recipe then recipe finalAttrs else recipe;
            in base // {
              src = self;
              version = "0.21.0";
              vendorHash = "sha256-E/DnfiHoDDNNoaNGZC/nvs8DiJ8F2+H2FzxpU7nK+bE=";
              nativeCheckInputs = (base.nativeCheckInputs or [ ]) ++ [ pkgs.python3 pkgs.notmuch ];
              postCheck = (base.postCheck or "") + ''
                python3 contrib/test_mail_outcome.py
              '';
            });
        };

        # Iterate without a rebuild: nix develop → make → ./aerc
        # Test everything before a merge: nix develop -c ./check
        devShells.default = pkgs.mkShell {
          packages = with pkgs; [ go gnumake scdoc notmuch tmux ripgrep python3 ];
        };
      });
}
