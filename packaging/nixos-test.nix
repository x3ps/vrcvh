{ pkgs, module }:

let
  envFile = "/run/vrcvh test%u.env";
in
pkgs.testers.runNixOSTest {
  name = "vrcvh";
  requiredFeatures.kvm = false;

  defaults = {
    imports = [ module ];
    services.vrcvh = {
      enable = true;
      environmentFile = envFile;
    };
    environment.systemPackages = [ pkgs.curl ];
    systemd.services.vrcvh-test-env = {
      requiredBy = [ "vrcvh.service" ];
      before = [ "vrcvh.service" ];
      serviceConfig = {
        Type = "oneshot";
        RemainAfterExit = true;
      };
      script = ''
        umask 077
        {
          printf 'VRCVH_TOKEN='
          od -An -N32 -tx1 /dev/urandom | tr -d ' \n'
          printf '\n'
        } > '${envFile}'
      '';
    };
  };

  nodes.generated = { options, ... }:
    let
      inherit (options.services.vrcvh) environmentFile configFile;
      invalidPaths = [
        "relative" "/run/bad\nfile" "/run//file" "/run/./file" "/run/../file" "/run/file/"
        "/nix/store/example" "//nix/store/example" "/nix/./store/example" "/run/../nix/store/example"
      ];
    in {
      services.vrcvh.settings.storage.data = "/var/lib/vrcvh/library";
      assertions = map (path: {
        assertion = !environmentFile.type.check path && !configFile.type.check path;
        message = "VRCVH accepted invalid runtime path ${builtins.toJSON path}";
      }) invalidPaths ++ map (path: {
        assertion = !environmentFile.type.check path && configFile.type.check path;
        message = "Only EnvironmentFile should reject ${builtins.toJSON path}";
      }) [ "/run/vrcvh*.env" "/run/vrcvh?.env" "/run/vrcvh[12].env" "/run/vrcvh\\test.env" ];
    };
  nodes.external = {
    services.vrcvh.configFile = "/etc/vrcvh/external config.toml";
    environment.etc."vrcvh/external config.toml".text = ''
      [server]
      listen = "127.0.0.1:17655"
      [storage]
      data = "/var/lib/vrcvh/data"
      cache = "/var/lib/vrcvh/cache"
      temp = "/var/lib/vrcvh/temp"
      key_file = "/var/lib/vrcvh/secrets/master.key"
    '';
  };

  testScript = ''
    import json

    start_all()
    state = "/var/lib/vrcvh"
    key = f"{state}/secrets/master.key"
    for node, port, data in [(generated, 17654, "library"), (external, 17655, "data")]:
        base = f"http://127.0.0.1:{port}"
        health = f"curl -fsS {base}/healthz | grep -Fx ready"
        status = f"{base}/api/v1/status"
        node.wait_for_unit("vrcvh.service")
        node.wait_until_succeeds(health)
        assert node.succeed(f"curl -sS -o /dev/null -w '%{{http_code}}' {status}").strip() == "401"
        code = node.succeed(
            "set +x; . '${envFile}'; "
            "printf 'Authorization: Bearer %s\\n' \"$VRCVH_TOKEN\" | "
            f"curl -fsS -H @- -o /run/status.json -w '%{{http_code}}' {status}"
        )
        assert code.strip() == "200"
        assert json.loads(node.succeed("cat /run/status.json"))["ready"] is True

        db = f"{state}/{data}/media.db"
        assert node.succeed(f"stat -c '%U:%G %a' {state}").strip() == "vrcvh:vrcvh 700"
        node.succeed(f"test -s {db}")
        assert node.succeed(f"stat -c %U {db}").strip() == "vrcvh"
        assert node.succeed(f"stat -c '%U %a %s' {key}").strip() == "vrcvh 600 32"
        node.succeed(f"install -m 600 {key} /run/saved.key")
        node.succeed("systemctl restart vrcvh")
        node.wait_until_succeeds(health)
        node.succeed(f"cmp -s /run/saved.key {key}")

    external.succeed("rm '${envFile}'")
    external.fail("systemctl restart vrcvh")
    external.fail("systemctl is-active --quiet vrcvh")
    external.fail("curl -sS http://127.0.0.1:17655/healthz")
  '';
}
