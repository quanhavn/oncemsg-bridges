# oncemsg-bridges

Runs several [mautrix](https://github.com/mautrix) bridgev2 bridges inside **one** Go process.
This saves memory and disk compared with one binary per network: in our tests, 5 idle bridges used
48 MB RSS together versus 147 MB as separate processes, and the binary is 81 MB versus about 204 MB.

Included networks:

| id | upstream |
|---|---|
| `whatsapp` | [mautrix/whatsapp](https://github.com/mautrix/whatsapp) |
| `facebook` | [mautrix/meta](https://github.com/mautrix/meta) (`cmd/mautrix-meta`) |
| `instagram` | [mautrix/meta](https://github.com/mautrix/meta) (`cmd/mautrix-instagram`) |
| `telegram` | [mautrix/telegram](https://github.com/mautrix/telegram) |
| `slack` | [mautrix/slack](https://github.com/mautrix/slack) |
| `gmessages` | [mautrix/gmessages](https://github.com/mautrix/gmessages) |
| `gvoice` | [mautrix/gvoice](https://github.com/mautrix/gvoice) |
| `linkedin` | [mautrix/linkedin](https://github.com/mautrix/linkedin) |
| `twitter` | [mautrix/twitter](https://github.com/mautrix/twitter) |
| `signal` | [mautrix/signal](https://github.com/mautrix/signal), only with `-tags signal` (needs `libsignal_ffi`) |

The exact upstream versions are pinned in `go.mod` / `go.sum`. This module contains the glue
(`main.go`, `networks.go`, `signal.go`, `host.go`, `deleteportals.go`); the upstream code is
used as released, except for the patches listed under [Patches](#patches).

## Usage

```
oncemsg-bridges networks                                   # JSON list of compiled-in networks
oncemsg-bridges <network> -e -c config.yaml                # write example config
oncemsg-bridges <network> -g -c config.yaml -r reg.yaml    # generate appservice registration
oncemsg-bridges <network> -c config.yaml                   # run one bridge, like mautrix-<network>
oncemsg-bridges run [--control] [<network>=<config.yaml> ...]
```

Each bridge keeps its own config, database, registration, listener port and log file,
exactly as the standalone binary would. Configs and databases are interchangeable with
the upstream binaries.

### `run` mode

Status lines on stdout, prefixed with `@oncemsg `:

```
@oncemsg {"event":"host_ready"}
@oncemsg {"event":"starting","id":"whatsapp"}
@oncemsg {"event":"running","id":"whatsapp","version":"v0.2611.0"}
@oncemsg {"event":"failed","id":"telegram","error":"..."}
@oncemsg {"event":"stopped","id":"whatsapp"}
```

With `--control`, the host reads one JSON command per line on stdin:

```
{"op":"start","id":"whatsapp","config":"/path/to/config.yaml"}   # (re)start
{"op":"stop","id":"whatsapp"}
```

When stdin closes, the host stops every bridge and exits. This means the parent dying takes the host with it.
SIGINT and SIGTERM do the same.

Bridges start one at a time. If loading a bridge's config is fatal, upstream code calls
`os.Exit`. The bridge in the `starting` state at that moment is the one at fault, so
supervisors can keep it out and restart the others.

## Build

```
CGO_ENABLED=1 go build -tags goolm -trimpath -o oncemsg-bridges .
# with Signal (after building libsignal_ffi, see mautrix/signal docs):
LIBRARY_PATH=/path/to/libsignal/target/release CGO_ENABLED=1 go build -tags "goolm signal" -o oncemsg-bridges .
```

Go does not inherit `replace` directives from dependencies, so `go.mod` repeats the
bridges' own replaces (`beeper/req`, `beeper/slackgo`). When you update the bridges,
copy any new replaces as well (`scripts/build-bridges.sh --update` in the OnceMsg repo does this).
In the OnceMsg repo the "Sidecar updates" workflow runs that daily and opens a PR
when a bridge has a new release, so versions only change after review.

## Patches

OnceMsg builds some upstream code with small fixes on top. Every patch it ships is in
`patches/<project>/`, applied in lexical order with `git apply` to a clean checkout:

| directory | applied to | upstream version |
|---|---|---|
| `patches/meta/` | [mautrix/meta](https://github.com/mautrix/meta), linked into this binary | the version in `go.mod`; build with `go mod edit -replace go.mau.fi/mautrix-meta=<patched checkout>` |
| `patches/discord/` | [mautrix/discord](https://github.com/mautrix/discord), shipped as its own `mautrix-discord` binary | `DISCORD_BRANCH` / `DISCORD_COMMIT` in `versions.env` |
| `patches/continuwuity/` | [Continuwuity](https://forgejo.ellis.link/continuwuation/continuwuity) (Apache-2.0), the homeserver | `CONTINUWUITY_REF` in `versions.env` |

`versions.env` is a copy of the pins OnceMsg builds from, so each release's binaries can be rebuilt
from this repository plus the upstream sources.

## License

AGPL-3.0-or-later (see `LICENSE`), the same as the mautrix bridges it links.
If you distribute a binary or run a modified version as a network service, you must offer the
corresponding source of this whole module.
