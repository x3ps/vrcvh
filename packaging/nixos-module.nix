{ self }:
{ config, lib, pkgs, utils, ... }:

let
  cfg = config.services.vrcvh;
  runtimePath = lib.types.addCheck lib.types.str (s:
    builtins.match "(/[^/[:cntrl:]]+)+" s != null
    && !lib.any (part: part == "." || part == "..") (lib.splitString "/" s)
    && s != builtins.storeDir && !lib.hasPrefix "${builtins.storeDir}/" s);
  format = pkgs.formats.toml { };
  home = "/var/lib/vrcvh";
  defaults.storage = {
    data = "${home}/data";
    cache = "${home}/cache";
    temp = "${home}/temp";
    key_file = "${home}/secrets/master.key";
  };
  configPath = if cfg.configFile != null then cfg.configFile
    else format.generate "vrcvh.toml" (lib.recursiveUpdate defaults cfg.settings);
in {
  options.services.vrcvh = {
    enable = lib.mkEnableOption "VRChat Video Helper";

    package = lib.mkOption {
      type = lib.types.package;
      default = self.packages.${pkgs.stdenv.hostPlatform.system}.vrcvh;
      defaultText = lib.literalExpression ''self.packages.''${pkgs.stdenv.hostPlatform.system}.vrcvh'';
      description = "VRCVH package to run and install system-wide.";
    };

    environmentFile = lib.mkOption {
      # EnvironmentFile accepts glob patterns, unlike the literal ExecStart argument.
      type = lib.types.addCheck runtimePath (s:
        !lib.any (char: lib.hasInfix char s) [ "*" "?" "[" "\\" ]);
      example = "/run/secrets/vrcvh.env";
      description = ''
        Normalized absolute path outside the Nix store to one required systemd
        environment file. Wildcards and backslashes are not allowed.
        Set `VRCVH_TOKEN=` followed by 32 random bytes in hex.
        systemd reads it as root; use mode 0600. Restart after changing it.
      '';
    };

    configFile = lib.mkOption {
      type = lib.types.nullOr runtimePath;
      default = null;
      example = "/etc/vrcvh/config.toml";
      description = ''
        Normalized absolute path outside the Nix store to an existing TOML file
        instead of `settings`. Give vrcvh read-only access and configure writable
        storage in the file. Relative paths resolve from its directory.
        Restart the service after changing the file.
      '';
    };

    settings = lib.mkOption {
      type = format.type;
      default = { };
      example.storage.data = "/var/lib/vrcvh/library";
      description = ''
        VRCVH settings merged with storage defaults under `/var/lib/vrcvh`.
        Use absolute storage paths. The generated TOML is public in the Nix
        store: reference secrets, cookies and proxy credentials only by paths
        to private external files. Cannot be combined with `configFile`.
      '';
    };
  };

  config = lib.mkIf cfg.enable {
    assertions = [ {
      assertion = cfg.configFile == null || cfg.settings == { };
      message = "services.vrcvh.configFile and services.vrcvh.settings are mutually exclusive.";
    } ];

    environment.systemPackages = [ cfg.package ];
    users.groups.vrcvh = { };
    users.users.vrcvh = {
      isSystemUser = true;
      group = "vrcvh";
      inherit home;
    };

    systemd.services.vrcvh = {
      description = "VRChat Video Helper";
      after = [ "network.target" ];
      wantedBy = [ "multi-user.target" ];
      environment.HOME = home;
      serviceConfig = {
        Type = "exec";
        User = "vrcvh";
        Group = "vrcvh";
        StateDirectory = "vrcvh";
        StateDirectoryMode = "0700";
        WorkingDirectory = home;
        EnvironmentFile = lib.replaceStrings [ "%" ] [ "%%" ] cfg.environmentFile;
        ExecStart = utils.escapeSystemdExecArgs [
          (lib.getExe cfg.package) "serve" "--config" (toString configPath)
        ];
        UMask = "0077";
        NoNewPrivileges = true;
        PrivateTmp = true;
        ProtectSystem = "full";
        ProtectKernelTunables = true;
        ProtectKernelModules = true;
        ProtectControlGroups = true;
        CapabilityBoundingSet = "";
        Restart = "on-failure";
        RestartSec = "5s";
        KillMode = "mixed";
        TimeoutStopSec = "45s";
      };
    };
  };
}
