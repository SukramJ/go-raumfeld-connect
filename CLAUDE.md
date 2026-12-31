# CLAUDE.md — AI Assistant Guide for go-raumfeld-connect

## Project Overview

**go-raumfeld-connect** is a pure-Go bridge for **Teufel Raumfeld**
multiroom speakers. It controls them locally over UPnP AV and the Raumfeld
host's HTTP API, and is meant to expose them to other ecosystems: AirPlay
(audio in) and Matter via `github.com/SukramJ/go-fabric` (control only —
Matter carries no audio for speakers). The repository is at the scaffold
stage.

## Key Characteristics

- **Language**: Go 1.27+ (see `go.mod` / CI `GO_VERSION`).
- **Module path**: `github.com/SukramJ/go-raumfeld-connect`.
- **License: Apache-2.0**, the same licence as `go-fabric`, which this
  project will embed. Every Go source file starts with the two lines below,
  enforced by `license_header_test.go`; Makefile and scripts carry the same
  lines as `#` comments:
  ```go
  // SPDX-License-Identifier: Apache-2.0
  // Copyright (C) 2026 SukramJ.
  ```
- **Deployment**: one static binary (`CGO_ENABLED=0`), `raumfeld-connect`.

## Repository Structure

```
doc.go                 module doc; license_header_test.go guards the licence header
cmd/raumfeld-connect/  entry point; --host prints zones/renderer state; --play-tone <room> streams a test tone, --airplay <room,…> bridges AirPlay 2 per room (zone formed if needed), --spotify <room,…> Spotify Connect via librespot, together or alone; all restore the zone; --spotify-announce separates speakers sharing one Spotify mDNS name
internal/airplay/      shairport-sync subprocess (stdout PCM) and its volume hook
internal/spotify/      librespot subprocess (pipe PCM, paced), its --onevent hook and the softvol undo
internal/announce/     mDNS query + avahi-publish: a name each for speakers whose own Spotify Connect shares one
internal/host/         Raumfeld host HTTP API client (session handling, getZones, listDevices)
internal/upnp/         UPnP device description + SOAP client, measured read and write wrappers
internal/stream/       live PCM-as-WAV HTTP handler (one client at a time), a paced test-tone Source, Live (paced, gap-filling) and Paced (reads a producer at playback pace)
internal/zone/         room name → zone renderer (getZones + listDevices + description)
internal/version/      build-info package (Version/Commit/BuildDate, set via ldflags)
script/                extract-release-notes.sh; install.sh (Debian/LXC: builds nqptp + shairport-sync + librespot, installs the service)
notes/handover.md      state, decisions, open items and next steps (handover of 2026-10-15)
notes/security/        audit-profile.md: what a security audit starts from (entry points, assumptions, accepted decisions, slices)
.github/workflows/     ci.yml (lint/test/build/audit), codeql.yml, release-on-tag.yml, dependabot-auto-merge.yml
```

## Development Commands

All defined in the `Makefile` (`make help` lists them):

```sh
make build          # build bin/raumfeld-connect
make run            # build then run
make test           # go test -race -count=1 -timeout=60s ./... (CGO_ENABLED=1 for race detector)
make test-cover     # tests + coverage report (coverage.out)
make vet            # go vet ./...
make fmt            # gofumpt -w . && goimports -w -local <module> .
make fmt-check      # fail if gofumpt would rewrite anything (CI gate)
make lint           # golangci-lint run ./...
make vuln           # govulncheck ./...
make licenses       # go-licenses check, forbids GPL/AGPL/LGPL(reciprocal)/MPL deps
make check          # vet + fmt-check + lint + test — the pre-commit/pre-push gate
make release        # cross-compile linux/amd64, linux/arm64, darwin/arm64 archives into dist/
make setup          # install gofumpt/goimports/golangci-lint/govulncheck/go-licenses + git hooks
make tidy           # go mod tidy
make clean          # remove bin/, dist/, coverage.out
```

## Code Conventions

- **No CGo** in the default build; CGo is only re-enabled transiently for
  the race detector during `make test`.
- **`golangci-lint` v2** config in `.golangci.yaml`; formatting is
  `gofumpt` + `goimports -local github.com/SukramJ/go-raumfeld-connect`.
- **Structured logging**: `log/slog` (enforced by `sloglint`).
- **Git hooks**: `make setup` (or `make hooks`) points `core.hooksPath` at
  `.githooks/`, which blocks direct commits on `main`/`master`. Work on a
  feature branch and open a PR.
- **Commit style**: Conventional Commits with a scope, e.g.
  `feat(upnp): ...`, `fix(host): ...`, `chore(deps): ...`.
- **Release bookkeeping**: a version bump touches
  `internal/version/version.go` and adds a `# Version X.Y.Z (date)` section
  to `changelog.md` in the same commit; `make release` and the release
  workflow read both.

## Which model does which work

Set by the owner for the go-fabric family on 2026-10-10 (go-fabric's
`CLAUDE.md`); the review split of 2026-11-08 (go-fabric #456) likewise.
Adopted here on 2026-11-08; re-cut by the owner on 2026-11-15, mirrored from
go-fabric #529 and openccu-loom #1108 ("Wichtig ist, dass die Qualität hoch
ist, aber Fable gezielt für die Dinge eingesetzt wird, die es wirklich
besser kann"). The bar is unchanged: a statement about the Raumfeld protocol
that lands in this repo is cited later as fact — a comment that names a
caller or a consumer, a docstring that states what the other side does, a
`changelog.md` line — so it comes from the strongest model. But the
strongest model does only the part that needs it: reading the reference and
judging. The writing, the mechanics and the code review are Opus. The agents
in [Sub-Agent Delegation](#sub-agent-delegation) carry a default model each;
the rows below decide when a call overrides it (`model:` on the Agent
tool). Implementation defaults to Opus.

| Work | Model |
| --- | --- |
| **Coordination** of a slice: starting agents, integrating, guards, pull requests, status. Every device write (owner go-ahead for a named room) is the coordinating session's own call, never an agent's ([Token use](#token-use)) | **Opus**, in a fresh session per slice (the state is in the notes and the memory, never in a long context) |
| **Planning and decisions:** the slice plan; the decision briefs for the owner; *which* guard gets built and its bite line; the verdict where a new capture and the measured-protocol section of `CLAUDE.md` contradict each other | **Fable**, as a targeted agent |
| **Reading the reference and judging:** what the measured captures (`/captures/`, scrubbed into `testdata/`) and [the measured-protocol section](#raumfeld-protocol--what-has-been-measured) show about a Raumfeld device, UPnP or host-API behaviour; and what this repo's own wiring does (who consumes a value, who calls a seam) — for `changelog.md`, `notes/`, the measured-protocol section itself and every comment or docstring that names a consumer, a caller or a Raumfeld device, UPnP or host-API behaviour; the adversarial read of the `hunt` agent | **Fable** gives the verdict with the lines as a short fact note; **Opus** writes the entry or the comment in the file's form; **Fable** reads the finished text once against its note. Every reference statement comes from Fable |
| **Implementation**, also on the paths the next section keeps out of an agent's hands (the protocol facts in `CLAUDE.md`, the capture scrubbing before `testdata/`); a UPnP action once the pattern exists; tests on a scrubbed capture; `changelog.md` and docs; rebases and merge conflicts | **Opus** (the `impl` default; also what fast mode runs on) — with the Fable read of the next row before it merges where it touches one of those paths or mirrors a reference |
| **Review** of a slice's pull request | **Opus** does the code review — correctness, concurrency, error paths, tests, the fixed report shape. **Fable** reads on top, bounded: behaviour against the measured captures and the measured-protocol section of `CLAUDE.md`, the paths of the row above, and every finding of high or medium severity for confirmation before it reaches an implementer |
| **Citations** | **Opus** checks every range (the file, the lines, the construct the sentence names). **Fable** reads every citation that is the reason for behaviour ("measured", "as the host does"), every doubtful one and a sample of the rest |
| Work a test or generator checks immediately: `make fmt`, a table case; search and first reading of a tree whose result a stronger model or the owner reads again | **Sonnet** (the `guard` default; `impl` with `model: "sonnet"`) |
| Mechanical inventories whose answer is a list the caller can re-grep: which files reference X, which links are dead, which entries lack a counterpart | **Haiku** (`sweep` default) |

Sonnet never writes a claim about a Raumfeld device, UPnP or host-API
behaviour into the repo. Opus does not either: it writes what Fable's fact
note states. Haiku returns lists, never verdicts. When in doubt whether a
statement is a reference fact, it is one.

---

## Sub-Agent Delegation

As go-fabric's and openccu-loom's rule (owner, 2026-10-10). The main
conversation coordinates: integration, guards, sub-agent steering, final
verification, and push / pull request / tag. Planning, contract and wire
decisions and guard specifications come from Fable (the planning row of
[Which model does which work](#which-model-does-which-work)) and reach the
coordinator as a plan or a fact note. It still does not own typing.

**Delegate what a gate can prove; keep what only a reader can accept.**
Delegate freely: table cases, fakes, scaffolding, fixture updates, doc and
link cleanups, version bumps across the changelog set, inventories and grep
sweeps. Never delegate to an agent: device writes, the protocol facts in
`CLAUDE.md`, the capture scrubbing — those are done in the coordinating
session, and the stop conditions of `impl` (`.claude/agents/impl.md`) keep
them out; *which* guard gets built is Fable's. Locating is delegable;
reading is not.

| Agent | Default model | Use for |
|---|---|---|
| `impl` | Opus | scoped implementation with a stated acceptance command |
| `guard` | Sonnet | tests from a caller-written guard spec, plus the bite proof |
| `sweep` | Haiku | read-only inventories and grep sweeps, high fan-out |
| `hunt` | Fable | adversarial read-only defect hunt, ranked candidates |

Each default is one row of
[Which model does which work](#which-model-does-which-work); a call that
falls into another row passes `model:` on the Agent tool — `impl` with
`model: "sonnet"` for work a generator or formatter checks immediately.

**Size CPU-bound fan-out from the host, never from a constant** — the owner
works from a 4-core box and a 14-core box:

```sh
cores=$(nproc); agents=$(( (cores - 1) / share ))   # share = cores per agent
```

Check the 1-minute load first; if it is at or above the core count, run one
CPU-bound agent and queue the rest. Eight concurrent agents is a practical
ceiling whatever the core count. Every CPU-bound agent must **pin** its share
in the command it runs (`GOMAXPROCS=<share> go test -p <share> ./internal/x/...`, `golangci-lint run --concurrency=<share>`) — handing out a number without
pinning it changes nothing. Read-only agents cost no core worth counting;
6–8 is a practical ceiling there.

Two hard rules: **no sub-agent runs the full gate (`make check`) or a
repo-wide lint** — the full gate runs once, in the main conversation, at the
end of the slice — and **no two writing agents in the same package**
(disjoint file sets, or `isolation: "worktree"`).

Every brief carries five things: the files and public surface plus one style
reference; the acceptance command the agent runs itself; the invariants it
touches; **stop conditions** (new dependency, API or wire change, credential
handling, an ADR-shaped decision — a stop is a successful outcome); and a
report format ≤ 250 words, large artefacts to the scratchpad as a path.

**A report is a claim.** Read the diff, run the gate yourself. For `guard`,
the acceptance artefact is not a green test but the **bite proof**: the named
production line removed, the test observed red with its message, the line
restored, green again.

---

## Token use

Set by the owner on 2026-10-14 ("Gehe effektiv mit den Token um"),
modelled on go-fabric's rules (SukramJ/go-fabric#116).

- **Read slices, not files.** `sed -n a,bp`, `grep -n` with a tight
  pattern and `head`; a whole file only when the task is the file. Never
  re-read what is already in context; cite the earlier read.
- **Reference repos are read by name.** go-mtec2mqtt (project setup) and
  go-fabric (licence, Matter) are the specification for what they cover:
  read the named file or the `grep` hit, not the tree.
- **Probe devices once, then work from captures.** A measurement goes to
  the git-ignored `/captures/` with one scripted call and is cited from
  there; probe again only when the question is new or the device state
  may have changed. Read-only probes need no confirmation; anything that
  changes device state needs the owner's go-ahead for a named room.
- **Logs by their summary.** `make check` and CI are read through a
  filter (`grep -v` the known noise, `tail`); open a full log only on
  failure, with `grep` for `FAIL`, `DATA RACE`, `_test.go:` and the
  error strings — never `cat`. A CI job log is fetched once to a file
  and grepped.
- **One turn, every independent call.** Reads, checks and background
  starts that do not depend on each other go out together; a wait is
  `gh pr checks --watch` or an `until` loop, not polling by hand.
- **Short artefacts.** Commit messages and PR bodies name what changed
  and how it was verified, not prose; status messages to the owner are
  short, outcome first, in German.
- **Skip what cannot have changed.** No `make check` rerun for a
  docs-only change, no device probe for a code change that does not
  touch the wire — say what was skipped and why.
- **Edit by script.** Several replacements in several files are one
  scripted call with asserted anchors, not a chain of interactive edits.
- **The strongest model for the part that needs it.** Set by the owner on
  2026-11-15. Fable reads references, judges and plans (the table above);
  it does not coordinate, format, write prose or run mechanics. A Fable
  agent's brief is bounded: the lines to read, the question to answer, a
  fact note back.
- **Few turns in a long session.** A coordinator waits for several agents
  at once and integrates them together; a status message carries new
  information or is not sent; a slice starts in a fresh session.
- **The assistant says when to clear the context.** Set by the owner on
  2026-11-15. It does not wait to be asked: it proposes a fresh session
  when a slice or a pull request is merged; when the context has been
  summarised once and the work that remains is of another kind; or when
  what it still needs fits in a short hand-over and the turns are mostly
  waiting for agents or pipelines. It does NOT propose one while agents of
  the session are running or a decision of the owner is open. The proposal
  comes with the hand-over already written — the state, the open points
  with where each goes, the next step, the lessons — into the memory file
  and the notes (never only into the chat), and with the exact way to go
  on: `/clear`, the model to switch to (`/model`), and the first message
  to send, which names the files to read.
- **The pipeline's guards before the pull request, not after.** The local
  guard set is `make check` (vet, fmt-check, lint, test) plus `make build`,
  `./bin/raumfeld-connect --version`, `make vuln` and `make licenses` —
  together what the jobs of `.github/workflows/ci.yml` run. A red pipeline
  costs a round of coordinator turns.
- **Agents read what the brief names.** A delegated agent gets the file
  list and the sources in the brief, reads those, and reports in a fixed
  shape; it does not survey the tree. Two agents only on disjoint paths.
- **Push, pull request and tag are the session's own calls.** An
  implementing agent works locally — branch, commits, guards — and
  reports; the owner's session reads the diff, runs the gate, pushes,
  opens the pull request and tags the merge commit; the owner merges. A
  delegated push, pull request or tag is refused by the auto-mode
  classifier ("Create Public Surface", 2026-11-07), and the review in
  [Which model does which work](#which-model-does-which-work) sits
  between the agent's report and the push anyway.

## Raumfeld protocol — what has been measured

Read-only probes on 2026-10-14 against a Cinebar Lux acting as host, with
three One S on the network. Everything below was read from the devices;
anything not listed here is unverified and must be measured or read from the
device before code depends on it.

- **Host HTTP API on tcp/47365** (only open on the host device).
  `GET /` answers `307` to `/<session-uuid>/`; calls live under that prefix.
  `getZones` returns `<zoneConfig>` XML (zones → rooms → renderers, with
  `powerState` and `spotifyConnect`), `listDevices` returns every UPnP device
  with its `location` URL. Every response carries an `updateID` header.
  A request without the prefix answers `307` to an absolute URL
  `/<new-session>/<path>`; an arbitrary, never-issued UUID as prefix is
  accepted (200).
  An unknown call answers `307` with `Location: PageMissing` (→ 404).
  **Zone membership** (measured 2026-10-15 on an unassigned room):
  `connectRoomsToZone?roomUDNs=<room UDN>` (colon raw or `%3A`) answers
  200 with an empty body and the room appears in a new zone (renderer
  found ~0.75 s later); `dropRoomJob?roomUDN=<room UDN>` answers 200,
  empty, and the room is unassigned again. Standby goes through the zone
  renderer, so `EnterManualStandby` before `dropRoomJob`.
  Not yet tested: long-polling with `updateID`, `connectRoomsToZone` with
  `zoneUDN` or several rooms.
- **UPnP ports are dynamic.** Discover via `listDevices` or SSDP; never
  hard-code a port. Unicast `M-SEARCH` to the host answered; the One S did
  not answer unicast `M-SEARCH`.
- **Two renderer kinds** (`urn:schemas-upnp-org:device:MediaRenderer:1`):
  - *Zone renderer* (`modelDescription` "Virtual Media Player"), hosted on
    the host. AVTransport includes `SetAVTransportURI`, `Play`, `Pause`,
    `Stop`, `Seek`, `Next`, `Previous`, sleep timer, `EnterManualStandby`,
    `LeaveStandby`; RenderingControl includes `SetVolume`, `SetMute`,
    `SetRoomVolume`, `SetRoomMute`, `ChangeVolume`.
  - *Room renderer* ("Digital Media Player"), on each device. Adds
    `SetNextAVTransportURI`, `SetVolumeDB`, balance, filter,
    `GetLineInStreamURL`, `SetDeviceSetting`, and a
    `urn:schemas-raumfeld-com:service:RaumfeldGenerator:1` service.
- **Control URLs differ per renderer kind** (zone: `/RenderingService/Control`,
  `/TransportService/Control`; room: `/RenderingControl/ctrl`,
  `/AVTransport/ctrl`) and descriptions carry no `URLBase`, with SCPD paths
  both with and without a leading slash. Always resolve URLs from the
  description; a guessed room control URL answered `501`.
- **Room renderer `GetPositionInfo`** declares only `TrackDuration` and
  `RelTime` in its SCPD and answers `NOT_IMPLEMENTED` for both.
  `GetMediaInfo` exists only on the zone renderer.
- **SOAP faults** arrive as HTTP 500 with `s:Fault` / `UPnPError`
  (unknown action: `401 Invalid Action`). `CurrentMute` reads `0` and,
  after `SetMute`, `1`.
- **Write actions on the zone renderer** (measured 2026-10-15, zone with one
  One S): `SetVolume`, `SetAVTransportURI`, `Play`, `Stop` answer 200 and
  take effect. Empty `CurrentURIMetaData` is accepted; the renderer then
  builds its own metadata. `LeaveStandby` / `EnterAutomaticStandby` take
  `Room` = the room UDN; verified through `powerState` in `getZones`
  (`EnterAutomaticStandby` showed after ~10 s).
- **The host fetches stream URLs**, not the room's device: connections came
  from the host's address for a zone playing on a One S. The fetch starts at
  `SetAVTransportURI`, before `Play`. Requests send `Icy-MetaData: 1` and no
  User-Agent; MP4/AAC is read with `Range` requests (file end first).
- **Unreachable stream URL fails silently**: with the daemon's port blocked,
  `SetAVTransportURI` and `Play` still answered 200 and the transport stayed
  `TRANSITIONING` with no error. The speakers' network must be able to open
  TCP connections to the daemon's (configurable) stream port.
- **Formats**: MP3, WAV (PCM 16 bit), FLAC, AAC/m4a files and an endless
  live WAV stream (no Content-Length) all reached `PLAYING`; `Play` →
  `PLAYING` took ~1.5 s for MP3 and ~0.6 s for the others. The zone
  renderer's `GetProtocolInfo` sink list includes `audio/mpeg`, `audio/wav`,
  `audio/flac`, `audio/mp4`. Files end in `STOPPED` on their own.
- **Chunked live stream works**: the host requests with HTTP/1.1, so Go's
  `net/http` answers an endless stream with `Transfer-Encoding: chunked`;
  the zone plays it. `Play` → `PLAYING` took ~1.7 s (two runs) against
  ~0.6 s for the unchunked Python test server — cause not investigated.
- **Read-ahead**: fed as fast as it reads, the renderer pulled audio until it
  held ~15.5 s ahead of real time, then read at real-time rate; `PLAYING`
  after ~1.5 s. Fed at real-time pace it cannot read ahead, and `PLAYING`
  came after ~0.6 s. The audible delay was not measured — `PLAYING` is a
  transport state, not sound.
- **shairport-sync stdout** (measured 2026-10-15, shairport-sync 5.6 built
  with `--with-airplay-2 --with-stdout`, nqptp 1.2.9, iPhone as source):
  configured `output_rate = 44100; output_format = "S16_LE";
  output_channels = 2;`, it transcoded AirPlay 2 input `AAC/48000/F24/2` to
  that format. stdout arrives at playback pace (0.97–1.03 × 176400 B/s per
  second) after a 1.8× first second; resuming from pause gave one 1.6×
  second. During pause it writes **nothing** (no silence), and after
  "Playback stopped" stdout stays open with no EOF. Two instances with
  distinct names and ports ran concurrently on one nqptp, each with its own
  clock `/nqptp-<name>`.
- **shairport-sync volume**: by default it attenuates in software; with
  `default airplay volume is -24` the output peaked at 352/32767
  (~-39 dBFS), inaudible at zone volume 27. With
  `ignore_volume_control = "yes"` the output stays full scale and
  `run_this_when_volume_is_set` still runs with the AirPlay volume
  (-30..0, -144 mute; called in `player.c` before the ignore check).
- **AirPlay → zone end to end** (`--airplay`, 2026-10-15, iPhone → One S):
  music audible; delay from a track change on the iPhone to sound in the
  room ~2 s by ear (owner's estimate, not measured); volume changes via the
  hook → `SetVolume` heard "immediately". The zone is taken over on
  shairport-sync's active state and restored after `active_state_timeout`
  (10 s) without play; `Play` → `PLAYING` 1.6–1.9 s per takeover.
- **Manual standby** (measured 2026-10-15, zone renderer): in
  `MANUAL_STANDBY`, `Play` leaves the transport `STOPPED` with status
  "Please turn on a device." and the stream is never fetched — also when
  sent ~50 ms after `LeaveStandby`. `getZones` showed `ACTIVE` ~0.8–0.9 s
  after `LeaveStandby`; `Play` after that works. `EnterManualStandby`
  (`InstanceID`, `Room` = room UDN) answers 200 and restores
  `MANUAL_STANDBY`. `AUTOMATIC_STANDBY` wakes on `Play` alone.
  `ACTIVE` is not sufficient (2026-12-19): on one One S a `Play` ~0.3 s
  after `ACTIVE` still ended in "Please turn on a device."; in another
  room `powerState` read empty and 60 s of repeated `Play` alone stayed
  there. `LeaveStandby`, 1 s, `Play` recovered from that status in both
  of two forced runs (2026-12-28: `Play` in `MANUAL_STANDBY` without
  waking first; `PLAYING` 2.0–2.4 s after the first `Play`). Recovery from
  the two 2026-12-19 cases is not measured: the room that refused after
  `ACTIVE` was not retried, and `powerState` did not read empty again.
- **Pause on a live stream** (measured 2026-12-28, zone renderer, one
  One S, paced tone): `Pause` answers 200 and `GetTransportInfo` shows
  `PAUSED_PLAYBACK` after 0.25–0.32 s; `Play` resumes to `PLAYING` in
  ~0.8 s and the host drops the old stream connection and fetches the URI
  again; audio fetched but not yet played is presumably skipped (amount
  not measured). Restore from `PAUSED_PLAYBACK` works. A stream the server
  ends reached `STOPPED` 0.8–1.8 s after its last byte. `SetMute`
  also answers 200; `GetMute` ~30 ms later still read the old value.
- **Zone UDNs change**: re-forming a room's zone in the app gave it a new
  zone UDN; resolve the zone per use, never cache it.
- **AirPlay 2 and IPv6** (measured 2026-10-15, Debian 13 LXC in another
  IPv6 /64 than the iPhone): RTSP came over IPv6, PTP over IPv4 (tcpdump);
  shairport-sync passes nqptp only the RTSP peer address
  (`set_client_as_ptp_clock`, rtsp.c), so it logged "No NQPTP master
  clock", output nothing, and the zone played silence while volume hooks
  worked. Disabling IPv6 in the container fixed it; the sysctl.d setting
  survives a reboot of the unprivileged LXC. On the dev host (same
  /64 as the iPhone) it worked with IPv6 on — cause of the difference not
  verified.
- **librespot 0.8.0 pipe backend** (measured 2026-12-19, macOS Homebrew
  build, iPhone app as client; `captures/librespot_probe_2026-12-19`, `…b`):
  `-B pipe` logs "Using StdoutSink (pipe) with format: S16" and writes
  176.4 B per ms of track time (rate × channels not logged separately).
  librespot does **not pace**: read as fast as possible it delivered up to
  263× real time — 6153 s of audio (28 tracks ended) in 75 s — and then hit "error audio key"
  and `unavailable` tracks; read at 176400 B/s the position kept wall time
  (+59.4 s in 59.0 s), no key errors. Paused: nothing is written. stdout
  stayed open across the disconnect of a session that had not played (EOF
  after a disconnect while playing, on SIGTERM or a closed pipe not
  measured). Unpaced, a run ended in a `loading`/`unavailable` loop after
  `playing`, with no bytes and no pause or stop event.
- **librespot `--onevent`** (same runs; env, one call per event, calls can
  overlap — merged log lines): `session_connected` first; audio followed
  0.3 s later, 15.2 s later (session arrived `paused`) or never; with `-Q`, `sink`
  `SINK_STATUS=running` coincides with the first bytes and `closed` comes
  on every pause, at the end of the queue and on disconnect; pause `sink closed` + `paused`, resume `sink running` +
  `playing` (either order); skip `play_request_id_changed`, `loading`,
  `track_changed`, `playing` without a sink event; queue end
  `end_of_track`, `stopped`; disconnect `session_disconnected`, `stopped`.
  `VOLUME` (0..65535) only on `volume_changed`, the third event of a
  session (32767 by default, 65535 with `-R 100`); `POSITION_MS` only on
  `playing`/`paused`, `DURATION_MS` only on `track_changed`.
- **librespot volume**: the software volume scales the samples linearly,
  also with `-E fixed` — peak = 32768·V/65535 + ~1 LSB for five volumes;
  `-E log -e 0` logs "using linear mapping instead"; held there were only
  65535 (peak 32768) and 0 (peak 1), consistent with linear.
  At V = 0 the output still runs with peak 1 (dither "tpdf" is logged).
  F32 output is not measured.
- **One S have Spotify Connect of their own and share its mDNS name**
  (measured 2026-12-28, three One S;
  `captures/spotify_mdns_2026-12-28`): `GET :<port>/zc?action=getInfo`
  answers 200, `statusString` "OK", with the room as `remoteName`; the
  port differs per device. All three announce the instance `one-s` on the host
  `one-s.local`; that host resolves to all three addresses, and
  resolving the instance gave now one port, now another. In the app two
  of the rooms alternated (owner). Announced additionally under a name each
  (`dns-sd -P` on the Mac: own host name, IP, port, same TXT), the app
  listed all of them, and sound was confirmed in one of Terrassendach and
  Wannenbad and in at least one of the two Melanie entries (owner).
  `getZones` does not mark these rooms with `spotifyConnect`
  (`captures/spotify_native_2026-12-28`), so `warnNativeSpotify` stays
  silent for them.
- **mDNS query port** (same capture, Debian LXC behind a UniFi mDNS
  repeater): queried from source port 5353, all three speakers' SRV
  records arrived within 0.25 s in 4 of 4 rounds; from an ephemeral
  port, none in 4 rounds. The repeater replaces the source address, so a
  reply does not tell which speaker sent it.
- **librespot depends on the Spotify account** (2026-12-28): one account
  got `error audio key 0 1` for every track and no PCM; another played
  the same day. librespot issue #1649 (maintainer, 2026-11-07) reports
  the same for "an increasing number of Spotify accounts" and knows no
  workaround.
- **Vendor devices**: `RaumfeldDevice:1` (SetupService: info, network,
  firmware update), `ConfigDevice:1` (ConfigService: preferences), and a
  `MediaServer:1` with an extended ContentDirectory (queues, station
  buttons).
- **Privacy**: device descriptions carry room names, IP addresses and the
  MAC address (`serialNumber`); TuneIn stream URIs carry the MAC as
  `serial=`, and transport metadata reflects listening history. Scrub captures before they go into
  `testdata/`; raw captures belong in the git-ignored `/captures/`.
