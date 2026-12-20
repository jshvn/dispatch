# The scheduler as a NixOS service: a timer every five minutes starting one oneshot tick.
# It takes three file paths and knows nothing of where they come from; the host renders them
# (jshvn/jgrid.net: jgrid.secretTemplates into /run/secrets).
self:
{
  config,
  lib,
  pkgs,
  ...
}:
let
  cfg = config.services.jshvn-dispatch;
  package = self.packages.${pkgs.stdenv.hostPlatform.system}.default;
  # A string, never a Nix path: a path literal would copy the secret into the world-readable store.
  secretPath =
    description:
    lib.mkOption {
      type = lib.types.strMatching "/.+";
      inherit description;
    };
in
{
  options.services.jshvn-dispatch = {
    enable = lib.mkEnableOption "the jshvn workflow scheduler";
    appIdFile = secretPath "File holding the jshvn GitHub App's id.";
    privateKeyFile = secretPath "File holding the App's private key, PKCS#1 or PKCS#8 PEM.";
    healthcheckUrlFile = secretPath "File holding the scheduler's healthchecks.io ping URL.";
  };

  config = lib.mkIf cfg.enable {
    systemd.timers.jshvn-dispatch = {
      description = "jshvn-dispatch tick, every five minutes";
      wantedBy = [ "timers.target" ];
      # :02, :07 .. :42 .. :57, so the slot minute is always a tick. UTC whatever the host's
      # zone. No Persistent=: every tick reconciles from the state, so a missed tick is
      # caught up by the next one.
      timerConfig.OnCalendar = "*:02/5 UTC";
    };

    systemd.services.jshvn-dispatch = {
      description = "fire due jshvn workflows, then ping the scheduler's healthcheck";
      after = [ "network-online.target" ];
      wants = [ "network-online.target" ];
      serviceConfig = {
        Type = "oneshot";
        ExecStart = "${package}/bin/jshvn-dispatch";
        TimeoutStartSec = "4min";
        DynamicUser = true;
        # The state lives in the runtime directory, in memory, so a disk that stalls cannot
        # make a dispatch late. systemd keeps it between ticks; a boot empties it, and the
        # tick then asks GitHub for each job's last run.
        RuntimeDirectory = "jshvn-dispatch";
        RuntimeDirectoryPreserve = true;
        LoadCredential = [
          "app-id:${cfg.appIdFile}"
          "private-key:${cfg.privateKeyFile}"
          "healthcheck-url:${cfg.healthcheckUrlFile}"
        ];
        ProtectSystem = "strict";
        ProtectHome = true;
        # "disconnected" gives the unit a /tmp in memory; `true` has systemd make two
        # directories on the host's disk at every tick.
        PrivateTmp = "disconnected";
        PrivateDevices = true;
        NoNewPrivileges = true;
        CapabilityBoundingSet = "";
        RestrictAddressFamilies = [
          "AF_UNIX"
          "AF_INET"
          "AF_INET6"
        ];
        ProtectHostname = true;
        ProtectClock = true;
        ProtectProc = "invisible";
        ProcSubset = "pid";
        RestrictSUIDSGID = true;
        ProtectKernelTunables = true;
        ProtectKernelModules = true;
        ProtectControlGroups = true;
        LockPersonality = true;
        MemoryDenyWriteExecute = true;
        RestrictNamespaces = true;
        RestrictRealtime = true;
        SystemCallArchitectures = "native";
        SystemCallFilter = [ "@system-service" ];
        UMask = "0077";
      };
    };
  };
}
