# Runs rclamp-deploy in a VM against a local deploy branch. With no branch it
# does nothing; a good release is switched to; the same branch again is left
# alone; a release whose health check fails is switched back from, and not
# retried. The releases are specialisations of the VM's own system, so they
# keep the test driver's hooks.
{ testers, deployModule }:
testers.runNixOSTest {
  name = "rclamp-deploy-vm";

  nodes.machine =
    { lib, pkgs, ... }:
    {
      imports = [ deployModule ];
      services.rclamp-deploy = {
        enable = true;
        repo = "/srv/remote.git";
        cache.url = null;
        healthUnits = [ "canary.service" ];
        # The test runs it by hand.
        interval = "1h";
      };
      environment.systemPackages = [ pkgs.git ];

      systemd.services.canary = {
        wantedBy = [ "multi-user.target" ];
        serviceConfig = {
          Type = "oneshot";
          RemainAfterExit = true;
          ExecStart = "${pkgs.coreutils}/bin/true";
        };
      };
      environment.etc.release.text = "base";

      specialisation.good.configuration.environment.etc.release.text = lib.mkForce "good";
      specialisation.bad.configuration = {
        environment.etc.release.text = lib.mkForce "bad";
        systemd.services.canary.serviceConfig.ExecStart = lib.mkForce "${pkgs.coreutils}/bin/false";
      };
    };

  testScript = ''
    machine.wait_for_unit("multi-user.target")
    current = lambda: machine.succeed("readlink -f /run/current-system").strip()
    base = current()
    good = machine.succeed(f"readlink -f {base}/specialisation/good").strip()
    bad = machine.succeed(f"readlink -f {base}/specialisation/bad").strip()

    def publish(system, rev):
        machine.succeed(
            "rm -rf /tmp/pub && mkdir /tmp/pub && cd /tmp/pub && git init -q -b deploy"
            f" && echo {system} > system && echo {rev} > rev && git add system rev"
            " && git -c user.name=ci -c user.email=ci@ci commit -qm deploy"
            " && git push -qf /srv/remote.git deploy"
        )

    machine.succeed("git init -q --bare /srv/remote.git")

    with subtest("no deploy branch: nothing happens"):
        machine.succeed("systemctl start rclamp-deploy")
        assert current() == base

    with subtest("a good release is switched to"):
        publish(good, "good1")
        machine.succeed("systemctl start rclamp-deploy")
        assert current() == good, current()
        machine.succeed("grep -qx good /etc/release")
        assert machine.succeed("readlink -f /nix/var/nix/profiles/system").strip() == good

    with subtest("the same branch again is left alone"):
        machine.succeed("systemctl start rclamp-deploy")
        assert current() == good

    with subtest("a release that fails its health check is switched back"):
        publish(bad, "bad1")
        machine.fail("systemctl start rclamp-deploy")
        assert current() == good, current()
        machine.succeed("grep -qx good /etc/release")
        machine.succeed("systemctl is-active canary.service")
        assert machine.succeed("readlink -f /nix/var/nix/profiles/system").strip() == good
        print(machine.succeed("journalctl -u rclamp-deploy --no-pager | tail -12"))

    with subtest("and isn't retried"):
        machine.succeed("systemctl start rclamp-deploy")
        assert current() == good
  '';
}
