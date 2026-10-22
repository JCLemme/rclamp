# Boots the arclamp module in a VM: down while it has no key, then up once a
# key exists and arclamp-token has minted into the registry; serves that token
# and stays up through a reload.
{
  testers,
  curl,
  openssl,
  arclampModule,
}:
testers.runNixOSTest {
  name = "arclamp-vm";

  nodes.machine = {
    imports = [ arclampModule ];
    services.arclamp.enable = true;
    environment.systemPackages = [
      curl
      openssl
    ];
  };

  testScript = ''
    machine.wait_for_unit("multi-user.target")
    machine.succeed("systemctl show arclamp -p ConditionResult | grep -q =no")
    machine.succeed("test -d /var/lib/arclamp")

    machine.succeed(
        "openssl rand -hex 32 > /var/lib/arclamp/token.key",
        "chown arclamp /var/lib/arclamp/token.key",
        "chmod 0600 /var/lib/arclamp/token.key",
    )
    token = machine.succeed("arclamp-token mint vm | grep '^arclamp-'").strip()

    machine.succeed("systemctl start arclamp")
    machine.wait_for_open_port(8080)
    lights = f"curl -sf -H 'Authorization: Bearer {token}' http://127.0.0.1:8080/v1/lights"
    machine.succeed(lights + " | grep -q couches")

    machine.succeed("systemctl reload arclamp")
    machine.succeed(lights)
    machine.succeed("systemctl is-active arclamp")
  '';
}
