# The presets of kinds (docs/design.md, section 14d). A preset is a function: it takes the few values of a variant and
# gives the kind. The module offers them as `services.switchboard.presets`.
{ pkgs, lib }:

let
  # The display helper of a browser session (docs/gateway.md, section 10.3). `sidecar <socket>` starts Xvnc on a free
  # display of the session's private /tmp, with an X cookie, then websockify on the sidecar's socket. `run <command>`
  # waits for the display, then runs the command with DISPLAY and XAUTHORITY set.
  display = pkgs.writeShellApplication {
    name = "switchboard-display";
    runtimeInputs = [
      pkgs.coreutils
      pkgs.tigervnc
      pkgs.xauth
      pkgs.util-linux
      pkgs.python3Packages.websockify
    ];
    text = ''
      # The files of the display. /tmp is the session's own: the kind needs sharedTmp.
      dir=/tmp/.switchboard-display
      geometry="''${SWITCHBOARD_DISPLAY_GEOMETRY:-1280x800}"

      sidecar() {
        local socket="$1"
        mkdir -m 0700 "$dir" 2>/dev/null || chmod 0700 "$dir"
        rm -f "$dir/number" "$dir/vnc.sock"
        touch "$dir/Xauthority"
        exec {numfd}>"$dir/number.part"
        # No TCP and no abstract socket: only the socket file in the session's /tmp. The cookie also guards it.
        Xvnc -displayfd "$numfd" -nolisten tcp -nolisten local -auth "$dir/Xauthority" \
          -SecurityTypes None -rfbport -1 -rfbunixpath "$dir/vnc.sock" -rfbunixmode 0600 \
          -geometry "$geometry" -depth 24 &
        local xvnc=$!
        exec {numfd}>&-
        for _ in $(seq 100); do
          [ -s "$dir/number.part" ] && [ -S "$dir/vnc.sock" ] && break
          kill -0 "$xvnc" || exit 1
          sleep 0.1
        done
        local number
        number="$(tr -dc 0-9 <"$dir/number.part")"
        [ -n "$number" ] || exit 1
        xauth -f "$dir/Xauthority" add ":$number" . "$(mcookie)"
        mv "$dir/number.part" "$dir/number"
        websockify --unix-listen="$socket" --unix-listen-mode=0660 --unix-target="$dir/vnc.sock" &
        local ws=$!
        trap 'kill "$xvnc" "$ws" 2>/dev/null' EXIT TERM INT
        wait -n "$xvnc" "$ws"
      }

      run() {
        for _ in $(seq 300); do
          [ -s "$dir/number" ] && break
          sleep 0.1
        done
        [ -s "$dir/number" ] || {
          echo "switchboard-display: no display after 30 s" >&2
          exit 1
        }
        DISPLAY=":$(cat "$dir/number")"
        XAUTHORITY="$dir/Xauthority"
        export DISPLAY XAUTHORITY
        exec "$@"
      }

      case "''${1:-}" in
      sidecar)
        shift
        sidecar "$@"
        ;;
      run)
        shift
        run "$@"
        ;;
      *)
        echo "usage: switchboard-display sidecar <socket> | run <command>..." >&2
        exit 2
        ;;
      esac
    '';
  };

  wrap =
    command:
    [
      (lib.getExe display)
      "run"
    ]
    ++ command;
in
{
  inherit display;

  # A browser that agents drive, such as Playwright's MCP server, with a live view of each session. It gives:
  # - kind: the whole kind, for the gateway's own runner. It reads the web, so it cannot reach the local network
  #   (docs/nixos.md, section 4).
  # - gateway and runner: its two halves, for a remote runner (docs/nixos.md, section 4.1).
  browser =
    {
      # The server of the project's own endpoint: an absolute path, then the arguments.
      server,
      # More endpoints, by name, each with its own server, such as { firefox = [ ... ]; }.
      endpoints ? { },
      # The size of the display.
      geometry ? "1280x800",
      # The server's environment. The preset adds HOME, DISPLAY and XAUTHORITY.
      env ? { },
      # More values of the gateway's half, such as maxSessions or idleTimeout.
      extra ? { },
    }:
    let
      serverEnv = {
        HOME = "{home}";
      }
      // env;
      gateway = lib.recursiveUpdate {
        capabilities = [
          "workspace"
          "sidecars"
          "view"
        ];
        workspace = "scratch";
        projects = true;
        # The browser reads untrusted pages: a scope with it cannot hold data or git.
        web = true;
        endpoints = lib.mapAttrs (_: _: { }) endpoints;
        view = {
          type = "vnc";
          sidecar = "display";
          web = "${pkgs.novnc}/share/webapps/novnc";
        };
      } extra;
      runner = {
        server = {
          command = wrap server;
          env = serverEnv;
        };
        endpoints = lib.mapAttrs (_: command: {
          server = {
            command = wrap command;
            env = serverEnv;
          };
        }) endpoints;
        sidecars.display = {
          command = [
            (lib.getExe display)
            "sidecar"
            "{sidecar.display.socket}"
          ];
          env = {
            SWITCHBOARD_DISPLAY_GEOMETRY = geometry;
          };
        };
        sharedTmp = true;
      };
    in
    {
      inherit gateway runner;
      kind = lib.recursiveUpdate gateway runner;
    };
}
