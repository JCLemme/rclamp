# rclamp-deploy: the host's half of CI/CD, as Argo CD is for vibes on kokuzo.
# CI (.github/workflows/deploy.yaml) builds the system, pushes it to Attic,
# and points a one-commit `deploy` branch at it. Every 30 s this checks that
# branch; a new system is downloaded from Attic (its signature checked),
# switched to and health-checked, and switched back if the check fails. A new
# kernel waits for the reboot window.
{
  config,
  lib,
  pkgs,
  ...
}:
let
  cfg = config.services.rclamp-deploy;
  state = "/var/lib/rclamp-deploy";
  profile = "/nix/var/nix/profiles/system";

  deploy = pkgs.writeShellApplication {
    name = "rclamp-deploy";
    runtimeInputs = [
      pkgs.coreutils
      pkgs.git
      pkgs.openssh
      pkgs.systemd
      config.nix.package
    ];
    text = ''
      # The deploy key, and GitHub's host key from programs.ssh.knownHosts.
      export GIT_SSH_COMMAND="ssh -i ${state}/id_ed25519 -o IdentitiesOnly=yes -o StrictHostKeyChecking=yes"

      want=$(git ls-remote ${lib.escapeShellArg cfg.repo} refs/heads/${cfg.branch} | cut -f1)
      if [ -z "$want" ]; then
        echo "no ${cfg.branch} branch yet"
        exit 0
      fi
      if [ "$want" = "$(cat ${state}/seen 2>/dev/null || true)" ]; then
        exit 0
      fi

      git init -q --bare ${state}/repo.git
      git -C ${state}/repo.git fetch -q --depth 1 ${lib.escapeShellArg cfg.repo} refs/heads/${cfg.branch}
      system=$(git -C ${state}/repo.git show FETCH_HEAD:system)
      rev=$(git -C ${state}/repo.git show FETCH_HEAD:rev 2>/dev/null || echo "$want")
      if ! [[ $system =~ ^/nix/store/[0-9a-z]{32}-nixos-system-[^/]+$ ]]; then
        echo "${cfg.branch} $want names no system: $system" >&2
        echo "$want" > ${state}/seen
        exit 1
      fi

      if [ "$system" = "$(readlink -f /run/current-system)" ]; then
        echo "$rev is already running"
        echo "$want" > ${state}/seen
        exit 0
      fi

      echo "deploying $rev: $system"
      nix-store --realise "$system" > /dev/null
      previous=$(readlink -f ${profile})

      # Every unit in healthUnits stays active through two checks, 10 s apart.
      units=(${lib.escapeShellArgs cfg.healthUnits})
      healthy() {
        for _ in 1 2; do
          sleep 10
          for unit in "''${units[@]}"; do
            if ! systemctl is-active --quiet "$unit"; then
              echo "$unit is $(systemctl is-active "$unit" || true)" >&2
              return 1
            fi
          done
        done
      }

      nix-env -p ${profile} --set "$system"
      if "$system/bin/switch-to-configuration" switch && healthy; then
        echo "$want" > ${state}/seen
        echo "deployed $rev"
        booted=$(readlink -f /run/booted-system/{initrd,kernel,kernel-modules})
        built=$(readlink -f "$system"/{initrd,kernel,kernel-modules})
        if [ "$booted" != "$built" ]; then
          echo "$rev has a new kernel; rebooting at ${cfg.rebootAt}"
        fi
      else
        echo "$rev failed; back to $previous" >&2
        nix-env -p ${profile} --set "$previous"
        "$previous/bin/switch-to-configuration" switch || true
        # Not retried: a fix comes as a new push, so a new deploy commit.
        echo "$want" > ${state}/seen
        exit 1
      fi
    '';
  };

  # Reboots into the deployed system if its kernel isn't the one running.
  reboot = pkgs.writeShellApplication {
    name = "rclamp-deploy-reboot";
    runtimeInputs = [
      pkgs.coreutils
      pkgs.systemd
    ];
    text = ''
      booted=$(readlink -f /run/booted-system/{initrd,kernel,kernel-modules})
      built=$(readlink -f /run/current-system/{initrd,kernel,kernel-modules})
      if [ "$booted" = "$built" ]; then
        exit 0
      fi
      echo "rebooting into $(readlink -f /run/current-system)'s kernel"
      systemctl reboot
    '';
  };
in
{
  options.services.rclamp-deploy = {
    enable = lib.mkEnableOption "deploying whatever the repo's deploy branch names";

    repo = lib.mkOption {
      type = lib.types.str;
      default = "git@github.com:JCLemme/rclamp.git";
    };

    branch = lib.mkOption {
      type = lib.types.str;
      default = "deploy";
    };

    interval = lib.mkOption {
      type = lib.types.str;
      default = "30s";
      description = "How long to wait after one check before the next.";
    };

    healthUnits = lib.mkOption {
      type = lib.types.listOf lib.types.str;
      default = [
        "sshd.service"
        "tailscaled.service"
      ];
      description = "Units that must stay active after a switch, or it's switched back.";
    };

    rebootAt = lib.mkOption {
      type = lib.types.str;
      default = "05:00";
      description = "When a deployed new kernel is rebooted into (daily, systemd OnCalendar time).";
    };

    cache = {
      url = lib.mkOption {
        type = lib.types.nullOr lib.types.str;
        default = "http://attic.tailc38f.ts.net/rclamp";
        description = "Attic cache that CI pushes systems to; null to only use what's in the store.";
      };
      publicKey = lib.mkOption {
        type = lib.types.str;
        default = "rclamp:qfD7fJIEOxhogRy2Fl9Io+0p0iy9bz3DqCVmNSkb57s=";
      };
    };
  };

  config = lib.mkIf cfg.enable {
    # The cache's read token is in ${state}/netrc, placed by hand (Rose's
    # 1Password, "rclamp: Attic"), next to the deploy key.
    nix.settings = lib.mkIf (cfg.cache.url != null) {
      extra-substituters = [ cfg.cache.url ];
      extra-trusted-public-keys = [ cfg.cache.publicKey ];
      netrc-file = "${state}/netrc";
    };

    # From https://api.github.com/meta.
    programs.ssh.knownHosts."github.com".publicKey =
      "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIOMqqnkVzrm0SdG6UOoqKLsabgH5C9okWi0dh2l9GKJl";

    systemd.tmpfiles.rules = [ "d ${state} 0700 root root -" ];

    systemd.services.rclamp-deploy = {
      description = "Deploy the system rclamp's deploy branch names";
      after = [ "network-online.target" ];
      wants = [ "network-online.target" ];
      # It switches the system itself, so a switch mustn't restart or stop it.
      restartIfChanged = false;
      unitConfig.X-StopOnRemoval = false;
      serviceConfig = {
        Type = "oneshot";
        ExecStart = lib.getExe deploy;
      };
    };
    systemd.timers.rclamp-deploy = {
      wantedBy = [ "timers.target" ];
      timerConfig = {
        OnBootSec = "1min";
        OnUnitInactiveSec = cfg.interval;
        AccuracySec = "1s";
      };
    };

    systemd.services.rclamp-deploy-reboot = {
      description = "Reboot into a deployed new kernel";
      restartIfChanged = false;
      serviceConfig = {
        Type = "oneshot";
        ExecStart = lib.getExe reboot;
      };
    };
    systemd.timers.rclamp-deploy-reboot = {
      wantedBy = [ "timers.target" ];
      # Missed windows (the box was off) aren't caught up on boot.
      timerConfig = {
        OnCalendar = "*-*-* ${cfg.rebootAt}:00";
        Persistent = false;
      };
    };
  };
}
