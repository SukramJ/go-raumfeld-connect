# Security audit profile

What a security audit of this bridge starts from. It is the input of the
owner's `security-audit` method, which several repositories share and which is
kept outside this one. The page describes structure, assumptions and decisions.
It never names an open finding. Report a vulnerability through GitHub's private
vulnerability reporting of this repository, not in an issue.

go-raumfeld-connect lets AirPlay and Spotify Connect play on Teufel Raumfeld
speakers. It starts shairport-sync and librespot as child processes, serves
their audio as an endless WAV over HTTP, and tells the speakers over UPnP to
fetch it. It can also announce the speakers' own Spotify Connect services over
mDNS. What was measured about the devices is in [`CLAUDE.md`](../../CLAUDE.md).

## What is worth protecting

1. **The machine the bridge runs on.** Foreign network input reaches it, and the
   installer runs as root.
2. **Control of the speakers**: what plays, how loud, and at what time. The
   bridge wakes rooms, sets their volume and restores the previous state.
3. **Privacy**: the audio being played, listening history, room names, network
   addresses, and the MAC address some stream URIs carry.
4. **Availability**: each room can be played to, and gets its zone back afterwards.

The bridge itself stores no passwords, tokens or keys. Beyond temporary files it
keeps one file per room that plays in its state directory (`STATE_DIRECTORY`), mode
0600: source address and metadata, volume, standby and zone from before the session.
It is deleted once the room has that back. Decided by the owner on 2027-01-01.

## Attackers

| Attacker | Has | In scope |
| --- | --- | --- |
| Device on the local network | the stream port, the ports of the receivers, mDNS in both directions | yes, the reference attacker |
| AirPlay or Spotify sender | audio, volume, play and pause, metadata | yes: for what goes beyond playing |
| Speaker, Raumfeld host, or a device in its place | the answers to HTTP, UPnP and host API requests | yes: crash, resource use, chosen addresses |
| Web page in a browser on the network | cross-site requests, DNS rebinding | yes, for the stream port |
| Reader of a log attached to an issue | the file | yes |
| Local user on the machine | process list, temporary directory | yes for permissions |
| Operator | flags, the environment file | no |

## Entry points

| Entry point | Default | Protection | Code |
| --- | --- | --- | --- |
| HTTP stream server, `--stream-port` (59317), paths `/airplay/<n>.wav`, `/spotify/<n>.wav`; any path during a test tone | on with `--airplay`, `--spotify`, `--spotify-announce` or `--play-tone`; all interfaces | no authentication; GET and HEAD only; one client per path, the newest wins, also over one that does not read; header read and idle timeouts; at most 128 connections, the oldest unused one makes room | `serve` in `cmd/raumfeld-connect/play.go`, `connLimit` in `cmd/raumfeld-connect/conns.go`, `Handler` in `internal/stream/stream.go` |
| AirPlay receiver, one shairport-sync per room, `--airplay-port` (7000) and up | off in the binary (`--airplay`); the installer asks for the rooms | shairport-sync's own; the generated configuration sets no password | `Start` and `config` in `internal/airplay/airplay.go` |
| Spotify Connect receiver, one librespot per room, port chosen by librespot | off (`--spotify`) | librespot's own; started without audio or credential cache | `Start` in `internal/spotify/spotify.go` |
| Audio and log output of the children | with the receivers | buffer limit for audio | `Live` and `Paced` in `internal/stream/`, `gain` in `internal/spotify/gain.go`, `logStderr` in both receivers |
| Session events of the children: hook command, Unix socket | with the receivers | private temporary directory, fixed event names, read deadline | `SendEvent`, `acceptEvents`, `parseEvent` in both receivers |
| mDNS packets on UDP 5353 | off in the binary (`--spotify-announce`), on in the installed service | none by protocol; bounds checks in the parser; only addresses the Raumfeld host lists are asked; records kept, queries and probes per round are bounded | `browse`, `collect`, `prober` in `internal/announce/announce.go`, `parseResponse` in `internal/announce/dns.go` |
| Answers of the Raumfeld host | with `--host` | 1 MiB limit, timeout, session taken from the redirect | `internal/host/client.go` |
| Device descriptions and SOAP answers | with `--host` | 1 MiB limit, timeout, required arguments checked | `internal/upnp/` |
| Flags, `raumfeld-connect.env` | - | operator only; file mode 0640 | `main` in `cmd/raumfeld-connect/main.go`, `script/install.sh` |

## Outbound connections

| To | Trust | Code |
| --- | --- | --- |
| Raumfeld host, TCP 47365 | plain HTTP, the address is the operator's `--host`; redirects not followed | `Client` in `internal/host/client.go` |
| Renderers, for description and SOAP | plain HTTP; the addresses come from the host's device list and the descriptions | `FetchDevice` and `Call` in `internal/upnp/` |
| Spotify service on the speakers | plain HTTP; address from the host's device list, port and path from mDNS; 64 KiB limit | `getInfo` in `internal/announce/announce.go` |
| mDNS group, and avahi through `avahi-publish` | arguments without a shell | `browse`, `avahiPublish` in `internal/announce/announce.go` |
| Spotify's servers | librespot's own | librespot |

## Expected from libraries

The Go module has no dependencies outside the standard library. The external
programs carry the network-facing protocols and the decoding of audio.

| Program | Expectation |
| --- | --- |
| shairport-sync, nqptp | safe parsing of AirPlay, RTSP, PTP and audio; passes only event and volume to the hook |
| librespot | safe parsing and login of Spotify Connect; no credentials on disk with the flags used |
| avahi-daemon, `avahi-publish` | treat names and TXT entries as data |
| Go standard library | limits in `net/http` and the nesting depth of `encoding/xml` |

## Checks that already run

| Check | Covers | Does not cover |
| --- | --- | --- |
| CodeQL (Go), govulncheck, go-licenses, in CI | data flow in Go, advisories for the standard library | shell scripts, the external programs |
| golangci-lint with gosec, `make lint` | Go code outside `cmd/` | `cmd/`; runs locally, not in CI |
| Tests with the race detector, in CI | takeover of a stream, also from a client that does not read; connection limit; hook round trips; zone ownership per receiver; restart of a receiver; limits of the mDNS announcer; SOAP escaping | other hostile peers |
| `FuzzParseResponse` in `internal/announce` | the mDNS parser; CI runs its seed inputs | the other parsers |
| Workflow and shell lint | none | `.github/`, `script/` |

`main` takes changes through a pull request with the CI jobs above as required
checks.

## Accepted by decision

| Decision | Where it is recorded |
| --- | --- |
| Every device in the home network may play to the rooms and fetch the stream | the owner, 2026-12-31; this page |
| AirPlay, Spotify and any audio decoding stay in separate processes, no C code in the bridge | "Decisions" in [`notes/handover.md`](../handover.md) |
| The sender address of an mDNS answer does not identify the speaker, because a repeater replaces it | "mDNS query port" in `CLAUDE.md` |
| Logs attached to an issue are not redacted automatically; the reporter may redact them | [`AI_POLICY.md`](../../AI_POLICY.md) |
| IPv6 is switched off on the machine by the installer unless `KEEP_IPV6=1` | `script/install.sh`, `README.md` |
| nqptp, shairport-sync and librespot are built from fixed release tags | `script/install.sh` |

## Slices

Topic letters are those of the method's catalogue: A authentication, B
authorization, C browsers, D network position, E parsers, F injection, G files,
H outbound requests, I secrets, J concurrency, K supply chain. Lines are without
tests.

| # | Slice | Files | Lines | Topics | Last audit |
| --- | --- | --- | --- | --- | --- |
| 1 | Stream server, receivers and zone takeover: what a device on the network can send or fetch | `internal/stream/`, `internal/airplay/`, `internal/spotify/`, `cmd/raumfeld-connect/` | 2,751 | A, B, C, D, E, F, G, I, J | 2026-12-31, 7769ad9 |
| 2 | mDNS announcer: packets from anyone, probes and announcements that follow from them | `internal/announce/` | 739 | D, E, F, H, J | 2026-12-31, 7769ad9 |
| 3 | Answers of the Raumfeld host and the renderers | `internal/host/`, `internal/upnp/`, `internal/zone/`; the caller `cmd/raumfeld-connect/play.go` is counted in slice 1 | 799 | D, E, F, H, I | 2026-12-31, 7769ad9 |
| 4 | Delivery: pipeline, release, installer, systemd unit | `.github/`, `script/`, `Makefile`, `.githooks/`, `.golangci.yaml` | about 1,300 | F, G, K | 2026-12-31, 7769ad9 |

In no slice: `internal/version/` and `doc.go` (36 lines: build information and a
package comment), and `.claude/` (instructions for development agents, not
shipped). Not applicable: L (no MQTT) and M (Matter is not implemented).
