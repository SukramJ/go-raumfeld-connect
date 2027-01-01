# Version 0.6.0 (2027-01-01)

## What's Changed

### Changed

- **A room is taken again after an outage** (tested with a simulated host; the
  restart of a real one is not measured). While a session lasts, the bridge
  looks at the zone every 5 s. When the host or the speaker was away and the
  zone no longer plays, the room is taken over again; before, it stayed
  silent until the session was started anew.
- **The Raumfeld app wins.** When somebody stops the room or chooses another
  source in the app during a session, the bridge leaves it at that until the
  next session, or until Spotify is paused and resumed. The end of the session no longer stops that source or sets
  the volume.
- **A room gets back what it had before a session, also later.** If the
  speaker does not answer at the end of a session, the bridge tries again
  until it does. What the room had is kept in a file of mode 0600 in the
  service's state directory while the session lasts, so that a crash or a
  power cut no longer loses it: the next start puts the room back.
- A takeover that fails at any step is tried again every 5 s while the
  session lasts, not only when the zone cannot be looked up. A receiver that
  waits for a zone follows its room into another one.
- A stream port that is taken ends the program with an error that names it,
  so that systemd tries again. Before, the rooms appeared and stayed silent.
- A receiver program that cannot be started no longer stops the other
  rooms; it is tried again like one that ended.
- Bridging with an empty `--host` (`RAUMFELD_HOST`) is an error and no longer
  ends with status 0.
- Installer: the unit has `Wants=` instead of `Requires=` for nqptp and
  avahi-daemon, so that trouble with one of them does not take the service
  down for good. An update tries the new program before it replaces the old
  one, keeps that as `raumfeld-connect.bak`, and leaves IPv6 as it is. An
  empty settings file starts the questions again.

### Fixed

- Installing a release before 0.4.0 wrote a unit with options it does not
  know, and the service did not start.
- A zone formed for a room is dissolved when the takeover fails after that.
- A Spotify session that ended for lack of audio returns with the audio. A
  change of the wall clock no longer ends a session or hides a silence.
- A room in standby that is played to again within seconds of a session goes
  back to standby afterwards.
- Volume changes that come while a speaker does not answer are merged, so
  that the end of the session does not wait for each.
- `--spotify-announce` renews its announcements while the host is away, and
  asks it in one session instead of a new one every 30 s.

# Version 0.5.0 (2026-12-31)

## What's Changed

### Changed

- **A receiver that ends by itself is started again.** When the
  shairport-sync or librespot process of one room ends while others run,
  the log names the room at once and the process is restarted after 1 s,
  then after a pause that doubles up to 5 min. When the last running
  receiver ends, raumfeld-connect exits with an error, so that systemd
  restarts the service. Before, the room stayed silent without a log entry,
  and with a single room the service stayed down.
- A room listed for AirPlay and Spotify is played to by one of them at a
  time: the second session waits until the first one ends, and the room then
  gets back the source, volume, standby and zone it had before the first.
- A room named twice in one list gets one receiver.
- When the zone cannot be looked up at the start of a session, the bridge
  tries again every 5 s while the session lasts.

### Fixed

- A client that stopped reading a room's stream kept the next one waiting
  without a limit. It now loses the stream after 0.5 s at most; until
  somebody else asks for the stream, it may stay as long as it likes.
- The stream server closes a new connection without a request after 5 s, as
  before, and a kept-alive one after 30 s, and keeps 128 at most. A request that waits for the stream ends when its
  client leaves.
- `--spotify-announce` limits what one round takes in, asks and probes, so
  that a network with many or wrong mDNS records does not hold it up.
  Names nobody answers for any more are forgotten. A TXT record that cannot
  be announced no longer keeps a speaker's other record from being used.
- A failed connection to a receiver's event socket no longer ends the
  session events of that room, and a very long log line of shairport-sync or
  librespot no longer blocks it.

# Version 0.4.0 (2026-12-28)

## What's Changed

### Added

- **One S no longer hide each other in the Spotify app**
  (`--spotify-announce`, on in the installed service). The speakers have Spotify Connect of their own, but
  announce it under one shared mDNS name, so the app listed them
  alternately. The bridge queries mDNS every 30 s, asks each speaker which
  service is its own, and announces it under a separate name through
  `avahi-publish`. The app talks to the speaker directly: no librespot, no
  audio through the bridge. Nothing is changed on the speakers.
  Rooms listed in `RAUMFELD_SPOTIFY_ROOMS` then appear twice; empty the
  setting and restart the service.

### Changed

- `script/install.sh` builds librespot only when `RAUMFELD_SPOTIFY_ROOMS`
  names a room, and installs `avahi-utils`. The build ran out of memory in
  a container with 256 MB. After adding the first room, run the installer
  again instead of only restarting the service.

### Known issues

- Spotify refuses some accounts the audio keys librespot needs (`error
  audio key 0 1`, librespot issue #1649): tracks are skipped without sound.
  The speakers' own Spotify Connect does not involve librespot.

# Version 0.3.0 (2026-12-28)

## What's Changed

### Added

- **Spotify Connect for rooms without it** (`--spotify <room,…>`): one
  librespot 0.8.0 instance per room, named after the room, streams to the
  room's zone the way `--airplay` does — the zone is taken over when audio
  starts and restored `--spotify-idle` (10 s) after a pause, stop or
  disconnect. librespot's stdout is read at playback pace (read
  unthrottled, it ran through tracks far faster than real time). The app's
  volume sets the zone volume (`--max-volume`), and librespot's linear
  software volume is undone so the zone gets full scale. A room whose
  renderer the host reports with Spotify Connect of its own is warned
  about in the log and offered anyway. `--airplay` and `--spotify` run in
  one process and share the stream port and the zones.
- `script/install.sh` builds librespot from its `v0.8.0` tag with Debian's
  Rust toolchain and asks for the Spotify rooms. An existing config is left
  untouched: to use Spotify after an update, add
  `RAUMFELD_SPOTIFY_ROOMS=<room,…>` to
  `/etc/go-raumfeld-connect/raumfeld-connect.env` and restart the service.

### Changed

- **Pausing in Spotify pauses the zone.** The zone played out its buffer
  first; now it gets `Pause`, and `Play` when the app resumes. What the
  zone had buffered is probably skipped on resume.
- Volume changes and pauses right after the start take effect once the
  zone plays; the bridge watched the zone for 5 s before it handled them.

### Fixed

- **The bridge retries when the zone ignores `Play` because of standby.**
  The room stayed silent before. The zone answers 200 but reports "Please
  turn on a device."; the bridge now checks the transport after `Play` and repeats
  `LeaveStandby` and `Play` for up to 15 s, instead of relying on the
  host's `powerState`. Applies to AirPlay, Spotify and the test tone.

# Version 0.2.2 (2026-12-13)

## What's Changed

### Changed

- Go 1.27.5.

### Removed

- **The `linux/arm` (ARMv7) release archive and installer support.** The
  release builds `linux/amd64`, `linux/arm64` and `darwin/arm64` only;
  `script/install.sh` rejects an `armv7l` machine.

# Version 0.2.1 (2026-10-15)

## What's Changed

### Fixed

- **A room the bridge put into a zone returns to standby.** Its power
  state from before is restored at the end; once it read empty and the
  room stayed `ACTIVE`. The bridge now falls back to the state read in the
  new zone and logs `play.power_unknown`.

# Version 0.2.0 (2026-10-15)

## What's Changed

### Added

- **Rooms grouped in one Raumfeld zone share it.** The first AirPlay
  session takes the zone over; another receiver of the same zone waits
  (`airplay.zone_busy`). When the owner's session ends while another one
  is active, the zone is handed over as it is and restored only at the
  very end — restoring it and taking it over again at once had left the
  zone hanging in `TRANSITIONING`.
- **Dropped audio is logged.** `airplay.dropped` (info level) reports
  audio discarded beyond `--airplay-buffer` while a zone plays it, to
  measure how often gaps happen before the buffer is changed.

### Changed

- A takeover that has not reached `PLAYING` after 5 s logs
  `airplay.not_playing`.

# Version 0.1.1 (2026-10-15)

## What's Changed

### Fixed

- **AirPlay plays in a container with IPv6.** An iPhone connected over IPv6
  but sent its PTP clock over IPv4; shairport-sync only accepts the clock
  from the control connection's address, so nothing played while volume
  and start/stop still worked. `script/install.sh` now disables IPv6 in the
  container (`/etc/sysctl.d/90-go-raumfeld-connect-ipv6.conf`;
  `KEEP_IPV6=1` keeps it).
- **The installer downloads the right release on Debian.** Sourcing
  `/etc/os-release` overwrote the version with Debian's "13 (trixie)" and
  broke the download URL (#13).

# Version 0.1.0 (2026-10-15)

## What's Changed

### Changed

- Licence changed from MIT to Apache-2.0, matching `go-fabric`: `LICENSE`,
  new `NOTICE`, and the SPDX header of every source file;
  `license_header_test.go` enforces the header on every Go file.

### Added

- Project scaffold: Makefile, golangci-lint config, git hooks, CI (lint,
  test matrix, build, audit), CodeQL, Dependabot with auto-merge, release
  workflow. The `raumfeld-connect` binary reports its build info and exits.
- Read-only Raumfeld client: `internal/host` (host API session handling,
  `getZones`, `listDevices`) and `internal/upnp` (device descriptions, SOAP
  calls with UPnP fault decoding, `GetVolume`, `GetMute`,
  `GetTransportInfo`, `GetPositionInfo`, `GetMediaInfo`). Tests run against
  scrubbed captures from real devices.
- Write wrappers in `internal/upnp`, each measured on a zone renderer
  first: `SetVolume` (0..100 per SCPD), `SetAVTransportURI`, `Play`,
  `Stop`, `LeaveStandby`, `EnterAutomaticStandby`. A `live`-tagged test
  round-trips a real renderer's volume (`RAUMFELD_LIVE_RENDERER`).
- `internal/stream`: endless PCM-as-WAV HTTP handler (one client at a time,
  a new request takes over) and a paced sine-tone Source; `internal/zone`
  resolves a room to its zone renderer.
- `raumfeld-connect --host <addr> --play-tone <room>` streams a test tone
  to the room's zone (`--tone-duration`, `--stream-port` default 59317,
  `--advertise`, `--volume`) and restores URI, metadata, volume and
  standby afterwards.
- `raumfeld-connect --host <addr>` prints the zone configuration and each
  zone renderer's volume, mute, transport state and current URI.
- AirPlay 2 input: `raumfeld-connect --host <addr> --airplay "<room>,…"`
  runs one shairport-sync (AirPlay 2, stdout backend) per room and streams
  it to the room's zone (`internal/airplay`, `stream.Live` with silence for
  pauses). The zone is taken over only while an AirPlay session is active
  and restored afterwards (URI, metadata, volume, automatic or manual
  standby); the sender's volume drives the zone (`--max-volume`). A room in
  no zone gets a zone of its own for the session (`connectRoomsToZone`,
  `dropRoomJob`). Flags: `--airplay-port`, `--airplay-idle`,
  `--airplay-buffer`, `--shairport-sync`, `--debug`.
- `script/install.sh`: Debian/LXC installer — builds nqptp 1.2.9 and
  shairport-sync 5.6, installs a release (or `BINARY=`) under
  `/opt/go-raumfeld-connect`, asks host and rooms, and registers a hardened
  systemd service; README quickstart with the one-liner.
