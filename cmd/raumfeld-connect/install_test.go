// SPDX-License-Identifier: Apache-2.0
// Copyright (C) 2026 SukramJ.

package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// installerPart runs the part of script/install.sh from the line that
// starts with from up to the one that starts with to, on a directory of its
// own, and returns that directory and the output.
func installerPart(t *testing.T, from, to, before string) (dir, out string, err error) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("needs bash")
	}
	b, err := os.ReadFile(filepath.Join("..", "..", "script", "install.sh"))
	if err != nil {
		t.Fatal(err)
	}
	_, part, ok := strings.Cut(string(b), "\n"+from)
	part, _, ok2 := strings.Cut(part, "\n"+to)
	if !ok || !ok2 {
		t.Fatalf("install.sh has no part from %q to %q", from, to)
	}
	dir = t.TempDir()
	script := `set -euo pipefail
info() { echo "$*"; }; ok() { echo "$*"; }; warn() { echo "! $*"; }; die() { echo "x $*"; exit 1; }
install() { # without the owner
	local a=(); while [ $# -gt 0 ]; do case "$1" in -o|-g) shift 2 ;; *) a+=("$1"); shift ;; esac; done
	command install "${a[@]}"
}
sysctl() { :; }
REPO=r PREFIX="$D/opt" CONFIG_FILE="$D/env" SYSTEMD_UNIT="$D/unit" SYSCTL_FILE="$D/sysctl" BIN_LINK_DIR="$D" STAGE="$D/stage"
SERVICE_NAME=s SERVICE_USER=u SERVICE_GROUP=g VERSION=9 KEEP_IPV6=
mkdir -p "$PREFIX" "$STAGE"
` + before + "\n" + from + part
	cmd := exec.CommandContext(t.Context(), "bash", "-c", script) //nolint:gosec // the repository's own installer
	cmd.Env = append(os.Environ(), "D="+dir)
	o, err := cmd.CombinedOutput()
	return dir, string(o), err
}

// fakeProgram writes a program that knows only the given flags, as Go's
// flag package behaves.
func fakeProgram(flags string) string {
	return fmt.Sprintf(`cat > "$PREFIX/raumfeld-connect" <<'P'
#!/usr/bin/env bash
for a in "$@"; do
	n="${a#--}"; n="${n%%%%=*}"
	if [ "$n" = help ]; then for f in %[1]s; do printf '  -%%s string\n    \ttext\n' "$f" >&2; done; exit 0; fi
	case " %[1]s " in *" $n "*) ;; *) echo "flag provided but not defined: -$n" >&2; exit 2 ;; esac
done
P
chmod +x "$PREFIX/raumfeld-connect"`, flags)
}

// The installer can put any release in place: the unit it writes must fit
// the program. The flags are those of the releases' main.go.
func TestUnitFitsTheInstalledRelease(t *testing.T) {
	t.Parallel()
	const first = "version host play-tone tone-duration stream-port advertise volume airplay shairport-sync airplay-port max-volume airplay-hook airplay-idle debug airplay-buffer"
	for _, c := range []struct {
		release, flags string
		want           []string
	}{
		{"0.1.0 to 0.2.2", first, []string{"--host=", "--airplay="}},
		{"0.3.0", first + " spotify librespot spotify-idle spotify-buffer spotify-hook", []string{"--spotify=", "--librespot="}},
		{"from 0.4.0", first + " spotify librespot spotify-idle spotify-buffer spotify-hook spotify-announce avahi-publish", []string{"--spotify=", "--librespot=", "--spotify-announce"}},
	} {
		t.Run(c.release, func(t *testing.T) {
			t.Parallel()
			dir, out, err := installerPart(t, "# --- systemd unit", `chmod 0644 "$SYSTEMD_UNIT"`, fakeProgram(c.flags))
			if err != nil {
				t.Fatalf("%v\n%s", err, out)
			}
			unit, err := os.ReadFile(filepath.Join(dir, "unit"))
			if err != nil {
				t.Fatal(err)
			}
			_, line, _ := strings.Cut(string(unit), "\nExecStart=")
			line, _, _ = strings.Cut(line, "\n")
			args := strings.Fields(strings.NewReplacer("${RAUMFELD_HOST}", "h", "${RAUMFELD_ROOMS}", "a", "${RAUMFELD_SPOTIFY_ROOMS}", "", "$RAUMFELD_ARGS", "").Replace(line))
			if out, err := exec.CommandContext(t.Context(), args[0], args[1:]...).CombinedOutput(); err != nil { //nolint:gosec // the fake program
				t.Errorf("%s: %v %s", line, err, out)
			}
			for _, w := range c.want {
				if !strings.Contains(line, " "+w) {
					t.Errorf("no %s in %s", w, line)
				}
			}
			// A required unit that fails or is stopped would take the service
			// down, and nothing would start it again.
			if strings.Contains(string(unit), "\nRequires=") || !strings.Contains(string(unit), "\nWants=network-online.target nqptp.service avahi-daemon.service\n") {
				t.Errorf("unit requires other services:\n%s", unit)
			}
		})
	}
}

func TestInstallerKeepsAWorkingProgram(t *testing.T) {
	t.Parallel()
	program := func(where, version string, rc int) string {
		return fmt.Sprintf("printf '#!/bin/sh\\necho %s\\nexit %d\\n' > \"$%s/raumfeld-connect\"; chmod +x \"$%s/raumfeld-connect\"\n", version, rc, where, where)
	}
	for _, c := range []struct {
		name         string
		rc           int
		now, bak     string
		wantInstalls bool
	}{{"runs", 0, "new", "old", true}, {"does not run", 1, "old", "", false}} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			dir, out, err := installerPart(t, `info "installing to`, "for doc in", program("PREFIX", "old", 0)+program("STAGE", "new", c.rc))
			if (err == nil) != c.wantInstalls {
				t.Errorf("installer: %v\n%s", err, out)
			}
			for file, want := range map[string]string{"raumfeld-connect": c.now, "raumfeld-connect.bak": c.bak} {
				b, _ := os.ReadFile(filepath.Join(dir, "opt", file))
				if want == "" && len(b) > 0 || !strings.Contains(string(b), want) {
					t.Errorf("%s is %q, want %q", file, b, want)
				}
			}
		})
	}
}

// An update leaves IPv6 as it is: the choice was made at the first install.
func TestUpdateLeavesIPv6Alone(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name, before string
		written      bool
	}{
		{"first install", "", true},
		{"first install, keep", "KEEP_IPV6=1", false},
		{"update, IPv6 was kept", `echo x > "$CONFIG_FILE"`, false},
		{"update, IPv6 was off", `echo x > "$CONFIG_FILE"; echo old > "$SYSCTL_FILE"`, true},
		{"update, off is asked for", `echo x > "$CONFIG_FILE"; KEEP_IPV6=0`, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			dir, out, err := installerPart(t, `if [ "$KEEP_IPV6" = "1" ]`, "# --- nqptp", c.before)
			if err != nil {
				t.Fatalf("%v\n%s", err, out)
			}
			b, _ := os.ReadFile(filepath.Join(dir, "sysctl"))
			if got := strings.Contains(string(b), "disable_ipv6"); got != c.written {
				t.Errorf("sysctl file written = %v, want %v\n%s", got, c.written, out)
			}
		})
	}
}
