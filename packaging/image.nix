let
  flake = builtins.getFlake (toString ../.);
  pkgs = flake.inputs.nixpkgs.legacyPackages.${builtins.currentSystem};
  inherit (pkgs) dockerTools lib;
  runtime = with pkgs; [ ffmpeg-headless yt-dlp deno curl ];
  application = pkgs.runCommand "vrcvh-runtime" {} ''
    install -Dm755 ${../bin/vrcvh} $out/bin/vrcvh
    mkdir -p $out/etc
    echo 'vrcvh:x:10001:10001:VRChat Video Helper:/tmp:/sbin/nologin' > $out/etc/passwd
    echo 'vrcvh:x:10001:' > $out/etc/group
  '';
in dockerTools.buildLayeredImage {
  name = "vrcvh";
  tag = "local";
  maxLayers = 10;
  contents = [ application dockerTools.caCertificates ];
  extraCommands = ''
    mkdir -p etc/vrcvh var/lib/vrcvh var/cache/vrcvh var/tmp/vrcvh run/vrcvh-key tmp
    cat > etc/vrcvh/config.toml <<'TOML'
    [storage]
    data = "/var/lib/vrcvh"
    cache = "/var/cache/vrcvh"
    temp = "/var/tmp/vrcvh"
    key_file = "/run/vrcvh-key/master.key"
    TOML
    chmod 1777 tmp
  '';
  fakeRootCommands = ''
    chmod 0700 var/lib/vrcvh var/cache/vrcvh var/tmp/vrcvh run/vrcvh-key
    chown 10001:10001 var/lib/vrcvh var/cache/vrcvh var/tmp/vrcvh run/vrcvh-key
  '';
  config = {
    Labels."org.opencontainers.image.source" = "https://github.com/x3ps/vrcvh";
    User = "10001:10001";
    Entrypoint = [ "/bin/vrcvh" ];
    Cmd = [ "serve" "--config" "/etc/vrcvh/config.toml" ];
    Env = [
      "PATH=/bin:${lib.makeBinPath runtime}"
      "HOME=/tmp"
      "SSL_CERT_FILE=/etc/ssl/certs/ca-bundle.crt"
    ];
  };
}
