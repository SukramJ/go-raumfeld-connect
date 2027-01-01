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
are known to the service only.

## State

| State | Where it is kept | Written when | Can it be recreated | Version mark | Code |
| --- | --- | --- | --- | --- | --- |
| Configuration: host, rooms, flags | `/etc/go-raumfeld-connect/raumfeld-connect.env` | first run of the installer, then only by the user | by the user | none | `script/install.sh` |
| systemd unit | `/etc/systemd/system`; the former one as `.bak` | every run of the installer | yes | none | `script/install.sh` |
| Programs | `/opt/go-raumfeld-connect`, sources in `/usr/local/src/go-raumfeld-connect` | every run of the installer | yes | release tag | `script/install.sh` |
| Former source, volume and standby of a room | memory | when a session takes the zone | no | none | `save`, `saved` in `play.go` |
| Which receiver holds a zone, and which waits | memory | at take-over and hand-over | yes | none | `zones.go` |
| Stream address, volume and a zone made for the room | the Raumfeld system | at take-over; put back at the end | from the saved state | belongs to the system | `start`, `restore` in `play.go` |
| Receiver configuration and hook socket | a temporary directory per child | at each start of a child | yes | none | `internal/airplay`, `internal/spotify` |
| Shared Spotify names and announcements | memory | every 30 s | yes | none | `internal/announce` |

The service writes no file that must survive a restart.

## Supported upgrades

An update is another run of the installer. It leaves the configuration alone.

| From | To | Way back | Where it is promised |
| --- | --- | --- | --- |
| any | latest, or a named release | the installer can take an older release; whether that is supported is not stated | `README.md`, `script/install.sh` |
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
- **Power cut, full disk, missing peer:** not decided.

## Dependencies

| Needs | If it is gone at start | If it goes while running | Code |
| --- | --- | --- | --- |
| Raumfeld host and speaker | the service starts; a session looks for its zone every 5 s while it lasts | a request ends after 5 s; a failed resume gives the zone up and takes it again; putting back is tried once, within 10 s | `bridge.go`, `play.go` |
| Receiver programs | the first failed launch ends the process | a child that ends is started again after 1 s, growing to 5 min; when the last one is gone the process ends with an error | `runBridges`, `supervised.run` |
| Stream port 59317 | the failure is logged | does not apply | `serve` in `play.go` |
| avahi, nqptp | systemd starts them first | `Requires=` in the unit; an announcement that ends is made again in a later round | `script/install.sh`, `internal/announce` |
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
| Crash or power cut while a room plays, a changed address, months of running, backup | not stated | |

## Growth

| What grows with time or use | Limit | Code |
| --- | --- | --- |
| Sound waiting for a speaker | the buffer option, 500 ms by default | `internal/stream/live.go` |
| Connections to the stream port | 128, idle ones end after 30 s | `conns.go` |
| Names, ports, records and queries of the announcer | each bounded; an unseen name is forgotten | `internal/announce` |
| Child processes | one per listed room and kind, two per announcement | `bridge.go`, `avahiPublish` |
| Log | journal; the service writes no log file | |

## Checks that already run

The tests use a simulated host and shell scripts as receivers. None was found
that runs the installer, a real receiver program or hours of play in CI.

| Check | Covers | Does not cover |
| --- | --- | --- |
| `test` job: `TestReceiverIsStartedAgainWhileOthersRun`, `TestLastReceiverGoneIsAnError` | a killed child, alone and among others | the restart by systemd |
| `test` job: `TestStopIsCleanWhenTheReceiverEndsFirst`, `TestRestartEndsAClientOfTheOldProcess` | order at a stop, a stream over a child's restart | a stop while a room plays on a real speaker |
| `test` job: `TestTakeoverIsTriedAgainWhileTheSessionLasts` | one failed take-over | a host that is away for long |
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

## Slices

The topic letters are those of the method's catalogue: A upgrade, C interrupted
and refused writes, D start and stop, E lost dependencies, F long runs, G locks
and callbacks, H load, I notice and repair, J delivery.

| # | Slice (event, process) | Files | Catalogue topics | Last audit |
| --- | --- | --- | --- | --- |
| 1 | The service is updated, stopped or crashes while a room plays | `cmd/raumfeld-connect/bridge.go`, `play.go`, `zones.go`, `script/install.sh` | A, C, D, J | |
| 2 | The host, a speaker, a receiver program or avahi goes and comes back | `cmd/raumfeld-connect/`, `internal/host/`, `internal/upnp/`, `internal/airplay/`, `internal/spotify/`, `internal/announce/` | E, I | |
| 3 | Months of running, with many sessions and clients that wait | `internal/stream/`, `internal/announce/`, `cmd/raumfeld-connect/` | F, G, H | |
