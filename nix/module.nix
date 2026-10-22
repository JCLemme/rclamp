# arclamp as a NixOS service. Mirrors scripts/systemd/arclamp.service (same
# user, groups, flags and hardening). The config files come from deploy/ in the
# Nix store; the live token registry and its signing key live in
# /var/lib/arclamp, because minting writes to them.
{
  config,
  lib,
  pkgs,
  ...
}:
let
  cfg = config.services.arclamp;
  stateDir = "/var/lib/arclamp";

  # `sudo arclamp-token mint|list|revoke [flags] [name]` against this host's
  # registry. Follow a mint or revoke with `sudo systemctl reload arclamp`.
  arclampToken = pkgs.writeShellScriptBin "arclamp-token" ''
    sub="''${1:?usage: arclamp-token mint|list|revoke [flags] [name]}"
    shift
    exec ${pkgs.util-linux}/bin/runuser -u arclamp -- ${lib.getExe cfg.package} token "$sub" \
      -tokens ${stateDir}/service_tokens.json -token-key ${stateDir}/token.key "$@"
  '';
in
{
  options.services.arclamp = {
    enable = lib.mkEnableOption "the arclamp lighting orchestrator";

    package = lib.mkOption {
      type = lib.types.package;
      default = pkgs.callPackage ./arclamp.nix { };
      defaultText = lib.literalExpression "pkgs.callPackage ./arclamp.nix { }";
      description = "arclamp, with sandbox and radioctl alongside it in bin/.";
    };

    deployDir = lib.mkOption {
      type = lib.types.path;
      default = ../deploy;
      description = "Directory holding lights.json, radios.json, prelude.js and auth.json.";
    };

    port = lib.mkOption {
      type = lib.types.port;
      default = 8080;
    };
  };

  config = lib.mkIf cfg.enable {
    users.users.arclamp = {
      isSystemUser = true;
      group = "arclamp";
      # dialout owns /dev/ttyACM*, the radio base station.
      extraGroups = [ "dialout" ];
    };
    users.groups.arclamp = { };

    environment.systemPackages = [
      cfg.package
      arclampToken
    ];

    # Exists from boot, so the key and registry can be copied in before the
    # service has ever started.
    systemd.tmpfiles.rules = [ "d ${stateDir} 0750 arclamp dialout -" ];

    systemd.services.arclamp = {
      description = "Arclamp lighting orchestrator";
      after = [ "network-online.target" ];
      wants = [ "network-online.target" ];
      wantedBy = [ "multi-user.target" ];

      # A new host has no registry or key until they're copied in from the
      # host it replaces. Until then the service stays down instead of
      # crash-looping.
      unitConfig.ConditionPathExists = [
        "${stateDir}/token.key"
        "${stateDir}/service_tokens.json"
      ];

      serviceConfig = {
        User = "arclamp";
        Group = "dialout";
        SupplementaryGroups = [ "arclamp" ];
        StateDirectory = "arclamp";
        StateDirectoryMode = "0750";
        # audit.log (and prelude-url.js, if present) resolve relative to here.
        WorkingDirectory = stateDir;

        ExecStart = lib.escapeShellArgs [
          (lib.getExe cfg.package)
          "--config"
          "${cfg.deployDir}/lights.json"
          "--tokens"
          "${stateDir}/service_tokens.json"
          "--token-key"
          "${stateDir}/token.key"
          "--prelude"
          "${cfg.deployDir}/prelude.js"
          "--sandbox"
          "${cfg.package}/bin/sandbox"
          "--radios"
          "${cfg.deployDir}/radios.json"
          "--auth"
          "${cfg.deployDir}/auth.json"
          "--addr"
          "0.0.0.0:${toString cfg.port}"
        ];
        # SIGHUP reloads the token registry and prelude without a restart.
        ExecReload = "${pkgs.coreutils}/bin/kill -HUP $MAINPID";

        Restart = "on-failure";
        RestartSec = 3;
        TimeoutStopSec = 8;

        NoNewPrivileges = true;
        ProtectSystem = "strict";
        ProtectHome = true;
        PrivateTmp = true;
        CapabilityBoundingSet = "";
      };
    };
  };
}
