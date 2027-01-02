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

  # A kind whose projects are git repositories that many sessions work on, through the relay. `sections` holds the
  # family's parts, and `extra` the variant's own values, which win. A capability with a section of its own is on
  # when the kind has that section, so `extra.cache` also turns `cache` on.
  gitKind =
    {
      server,
      endpoints,
      env,
      capabilities ? [ ],
      sections,
      extra,
    }:
    let
      serverOf = command: {
        inherit command;
        env = {
          HOME = "{home}";
        }
        // env;
      };
      kind = lib.foldl' lib.recursiveUpdate {
        workspace = "git";
        projects = true;
        server = serverOf server;
        endpoints = lib.mapAttrs (_: command: { server = serverOf command; }) endpoints;
      } (sections ++ [ extra ]);
    in
    {
      capabilities = [
        "workspace"
        "relay"
        "units"
      ]
      ++ capabilities
      ++ lib.filter (c: kind ? ${c}) [
        "shared"
        "cache"
        "records"
        "sidecars"
        "view"
      ];
    }
    // kind;

  # The part of `units` that every family takes from the variant.
  claimRules =
    { claims, readOnly }:
    lib.optionalAttrs (claims != [ ]) { inherit claims; }
    // lib.optionalAttrs (readOnly != [ ]) { inherit readOnly; };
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

  # A reverse engineering server, such as REA: agents share the samples of a project, and each sample is a unit with
  # a folder of notes in git. It gives only `kind`, as a git workspace cannot run on a remote runner (docs/gateway.md,
  # section 16.3). See docs/nixos.md, section 4.3.
  reverseEngineering =
    {
      # The server of the project's own endpoint: an absolute path, then the arguments.
      server,
      # More endpoints, by name, each with its own server.
      endpoints ? { },
      # The server's environment. The preset adds HOME.
      env ? { },
      # The tools whose argument a claim must cover, and the tools that change nothing (docs/gateway.md, section 11).
      claims ? [ ],
      readOnly ? [ ],
      # The tools whose calls become records (docs/gateway.md, section 11.5: records.tools).
      records ? [ ],
      # How to build the analysis cache of a sample (docs/gateway.md, section 9.1).
      cache ? null,
      # More values of the kind, such as maxSessions. They win over the preset's.
      extra ? { },
    }:
    let
      # A folder for each sample, by its content: a sample's name can hold characters that a path cannot.
      notes = "notes/{sha8}/";
    in
    {
      kind = gitKind {
        inherit
          server
          endpoints
          env
          extra
          ;
        capabilities = [ "store" ];
        sections = [
          {
            # The samples are the owner's: a scope with them cannot read the web.
            data = true;
            units = {
              samples.paths = [ notes ];
            }
            // claimRules { inherit claims readOnly; };
          }
          (lib.optionalAttrs (records != [ ]) {
            records = {
              dir = notes;
              tools = records;
            };
          })
          (lib.optionalAttrs (cache != null) { inherit cache; })
        ];
      };
    };

  # An EDA server, such as KiCad's: each board is a unit, and the interface files between boards are shared state with
  # an owner and change requests. It gives only `kind`, as `reverseEngineering` does. See docs/nixos.md, section 4.4.
  eda =
    {
      # As for reverseEngineering.
      server,
      endpoints ? { },
      env ? { },
      claims ? [ ],
      readOnly ? [ ],
      # The headless engine that the server edits boards through, as a sidecar: its command, and env, ready or
      # startTimeout. Its socket is {sidecar.engine.socket}.
      engine ? null,
      # Patterns of the board files, such as "boards/*/*.kicad_pcb". A board's unit is its whole folder.
      boards ? [ ],
      # Patterns of the interface files, such as "interfaces/*.json". Each file is a shared unit.
      interfaces ? [ ],
      # The server's tools that must pass before a board is ready, such as a DRC (docs/gateway.md, section 11.3).
      checks ? [ ],
      # How to draw the images of a commit: command, env and version (docs/gateway.md, section 10.3).
      render ? null,
      extra ? { },
    }:
    {
      kind = gitKind {
        inherit
          server
          endpoints
          env
          extra
          ;
        sections = [
          {
            units = {
              discover =
                map (match: {
                  inherit match;
                  id = "board:{stem}";
                  paths = [ "{dir}/" ];
                }) boards
                ++ map (match: {
                  inherit match;
                  id = "iface:{stem}";
                  paths = [ "{dir}/{name}" ];
                }) interfaces;
            }
            // claimRules { inherit claims readOnly; }
            // lib.optionalAttrs (checks != [ ]) { submit = { inherit checks; }; };
          }
          (lib.optionalAttrs (interfaces != [ ]) {
            shared = {
              units = [ "iface:*" ];
              requires = [
                {
                  unit = "board:*";
                  needs = [ "iface:*" ];
                }
              ];
            };
          })
          (lib.optionalAttrs (engine != null) {
            sidecars.engine = lib.recursiveUpdate { env.HOME = "{home}"; } engine;
          })
          (lib.optionalAttrs (render != null) {
            view = {
              type = "render";
            }
            // render;
          })
        ];
      };
    };
}
