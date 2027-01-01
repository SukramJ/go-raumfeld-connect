# Resilience profile

What a resilience audit of this service starts from. It is the input of the
owner's `resilience-audit` method, which several repositories share and which
is kept outside this one. The page describes structure, promises and
decisions. It never names an open finding.

go-raumfeld-connect is one process, `raumfeld-connect`, as a systemd service
on Debian. For each listed room it starts a receiver as a child process:
shairport-sync for AirPlay, librespot for Spotify. While somebody plays, it
takes over the room's zone on the Raumfeld system and sends the sound over
HTTP. nqptp and avahi run as services of their own. "Not stated" means that
neither the documentation nor the code answers the question. Read at v0.5.0.

## What a user would lose

AirPlay and Spotify in the rooms. The Raumfeld system goes on without the
service. During a session the room's former source, volume and standby state
are known to the service only, in memory and in one file per room.

## State

| State | Where it is kept | Written when | Can it be recreated | Version mark | Code |
| --- | --- | --- | --- | --- | --- |
| Configuration: host, rooms, flags | `/etc/go-raumfeld-connect/raumfeld-connect.env` | first run of the installer, then only by the user | by the user | none | `script/install.sh` |
| systemd unit | `/etc/systemd/system`; the former one as `.bak` | every run of the installer | yes | none | `script/install.sh` |
| Programs | `/opt/go-raumfeld-connect`, sources in `/usr/local/src/go-raumfeld-connect` | every run of the installer | yes | release tag | `script/install.sh` |
| Former source, volume and standby of a room | memory, and `room-*.json` (0600) in `/var/lib/go-raumfeld-connect`; replaced as a whole, a damaged one is logged and removed | before the first change of a takeover; deleted when the room has it back | no | none; unknown to releases up to 0.5.0 | `saved` in `play.go`, `keeper.go` |
| Which receiver holds a zone, and which waits | memory | at take-over and hand-over | yes | none | `zones.go` |
| Stream address, volume and a zone made for the room | the Raumfeld system | at take-over; put back at the end | from the saved state | belongs to the system | `start`, `restore` in `play.go` |
| Receiver configuration and hook socket | a temporary directory per child | at each start of a child | yes | none | `internal/airplay`, `internal/spotify` |
| Shared Spotify names and announcements | memory | every 30 s | yes | none | `internal/announce` |

Without `STATE_DIRECTORY`, as when started by hand, or when the file cannot be
written, that state is in memory only.

## Supported upgrades

An update is another run of the installer. It leaves the configuration alone.

| From | To | Way back | Where it is promised |
| --- | --- | --- | --- |
| any | latest, or a named release | an older release with the same installer; the former program is kept as `.bak` | `README.md`, `script/install.sh` |
| before 0.2.2 on 32-bit ARM | no build | not stated | `changelog.md` |
| before 0.3.0 | `RAUMFELD_SPOTIFY_ROOMS` must be added by hand to offer Spotify | not stated | `changelog.md` |
| before 0.4.0 | the service announces Spotify of speakers with shared names; a room that is also listed for librespot then appears twice | not stated | `changelog.md` |

The oldest version an upgrade starts from is not stated.

## Decided by the owner

Decided on 2027-01-01. Where a table on this page says "not stated" on one of these
points, the documentation does not state it yet and this decision counts.

- **Upgrade:** from every release. Versions may be skipped. A step by hand is allowed
  where the documentation names it, for example a renamed option.
- **Way back:** only with a copy made before the update. An older release must not
  silently damage newer data. Ways back that are already documented stay valid.
- **Power cut, full disk, missing peer:** the service goes on without a person or a
  restart once the cause is gone; what was confirmed stays, files stay readable.

## Dependencies

| Needs | If it is gone at start | If it goes while running | Code |
| --- | --- | --- | --- |
| Raumfeld host and speaker | the service starts; a session looks for its zone every 5 s while it lasts | looked at every 5 s; after an outage the room is taken again; putting back is repeated, after 5 s and up to every minute | `look` in `bridge.go`, `keeper.go` |
| Receiver programs | tried again like a child that ended; the process ends when none runs | a child that ends is started again after 1 s, growing to 5 min; when the last one is gone the process ends with an error | `runBridges`, `supervised.run` |
| Stream port 59317 | the process ends with an error, systemd tries again | does not apply | `serve` in `play.go` |
| avahi, nqptp | systemd starts them first | `Wants=` in the unit: the service goes on. Whether the receivers register with a new avahi-daemon is not verified; an announcement that ends is made again in a later round | `script/install.sh`, `internal/announce` |
| Fixed addresses of host and machine | the documentation asks for them | a changed address: not stated | `README.md` |
| systemd | | `Restart=on-failure` after 5 s | `script/install.sh` |

On a stop the rooms are put back (10 s) and the children end (5 s). systemd
waits 20 s.

## Promises

| Event | What the documentation promises | Where |
| --- | --- | --- |
| A session ends | the room gets its former source, volume and standby back | `changelog.md`, `notes/handover.md` |
| A receiver ends by itself | it is started again; with none left, systemd starts the service again | `changelog.md`, 0.5.0 |
| AirPlay and Spotify want the same room | the second waits for the first | `README.md` |
| Update | the configuration is not changed | `script/install.sh` |
| Crash or power cut while a room plays | the next start puts the room back | `README.md` |
| Host or speaker away during a session | the bridge takes the room again | `README.md` |
| Stop or another source in the Raumfeld app | left alone until the next session | `README.md` |
| A changed address, months of running, backup | not stated | |

## Growth

| What grows with time or use | Limit | Code |
| --- | --- | --- |
| Sound waiting for a speaker | the buffer option, 500 ms by default | `internal/stream/live.go` |
| Connections to the stream port | 128, idle ones end after 30 s | `conns.go` |
| Names, ports, records and queries of the announcer | each bounded; an unseen name is forgotten | `internal/announce` |
| Child processes | one per listed room and kind, two per announcement | `bridge.go`, `avahiPublish` |
| Log | journal; the service writes no log file | |

## Checks that already run

The tests use a simulated host and shell scripts as receivers. None runs the
whole installer, a real receiver program or hours of play in CI.

| Check | Covers | Does not cover |
| --- | --- | --- |
| `test` job: `TestReceiverIsStartedAgainWhileOthersRun`, `TestLastReceiverGoneIsAnError` | a killed child, alone and among others | the restart by systemd |
| `test` job: `TestStopIsCleanWhenTheReceiverEndsFirst`, `TestRestartEndsAClientOfTheOldProcess` | order at a stop, a stream over a child's restart | a stop while a room plays on a real speaker |
| `test` job: `TestTakeoverIsTriedAgainWhileTheSessionLasts`, `TestTakeoverIsTriedAgainAfterAnyStep` | one failed step of a take-over | |
| `test` job: `TestRoomPlaysAgainAfterAnOutage`, `TestRoomIsPutBackAfterAnOutage`, `TestTheAppWins` | host away and back, the app in between | what a real host shows as source and state after its restart |
| `test` job: `TestRoomIsPutBackAfterACrash` | the file of a process that put nothing back | a power cut; the file is synced, its directory not |
| `test` job: `TestUnitFitsTheInstalledRelease`, `TestInstallerKeepsAWorkingProgram`, `TestUpdateLeavesIPv6Alone` | parts of `install.sh` | the whole installer, systemd |
| `test` job: `TestBridgeGivesUpZoneThatDoesNotResume` | a failed resume: zone free, room put back | a speaker that does not answer then |
| `test` job: `TestReceiversOfOneRoomShareTheZone`, `TestZoneOwnersHandOff`, `TestZoneOwnersOrphanedHandOff` | hand-over between two receivers | a crash in between |
| `test` job: `TestStartWakesRoomThatRefusesPlay` | a room that must be woken twice | |
| `test` job: `TestServeBoundsConnections` | the limit of connections | hours of streaming |
| `lint`, `build`, `audit` jobs, weekly `macos` | static checks, known vulnerabilities | behaviour in an outage |

## Accepted by decision

| Limit | Where it is recorded |
| --- | --- |
| Receivers are separate programs, fetched by fixed release tags | `script/install.sh` |
| The installer switches IPv6 off unless `KEEP_IPV6=1` | `README.md`, `script/install.sh` |
| A zone passes from one receiver to the next without being put back in between | comment of `zoneOwners` in `zones.go` |

## Not verified

- What a real host shows after its restart: source, state, zones and ports.
- What `GetMediaInfo` shows while our stream plays and after a change in the
  app. The bridge notes what it shows right after the start and compares.
- Whether a zone stops after 6 h 45 min, the size in the WAV header. It would
  look like a stop in the app.
- Whether receivers register again with a restarted avahi-daemon.

## Slices

The topic letters are those of the method's catalogue: A upgrade, C interrupted
and refused writes, D start and stop, E lost dependencies, F long runs, G locks
and callbacks, H load, I notice and repair, J delivery.

| # | Slice (event, process) | Files | Catalogue topics | Last audit |
| --- | --- | --- | --- | --- |
| 1 | The service is updated, stopped or crashes while a room plays | `cmd/raumfeld-connect/bridge.go`, `play.go`, `zones.go`, `script/install.sh` | A, C, D, J | 2027-01-01, on 2c33a05 |
| 2 | The host, a speaker, a receiver program or avahi goes and comes back | `cmd/raumfeld-connect/`, `internal/host/`, `internal/upnp/`, `internal/airplay/`, `internal/spotify/`, `internal/announce/` | E, I | 2027-01-01, on 2c33a05 |
| 3 | Months of running, with many sessions and clients that wait | `internal/stream/`, `internal/announce/`, `cmd/raumfeld-connect/` | F, G, H | 2027-01-01, on 2c33a05 |
