#!/bin/sh
# The Station manager uses this in place of adb for a rooted Station with SSH.
set -eu
umask 077

die() { echo "$*" >&2; exit 2; }

[ "$#" -ge 3 ] && [ "$1" = -s ] || die 'Expected -s IPv4:5555 and a Station command.'
serial=$2
shift 2
case "$serial" in
  *:5555) address=${serial%:5555} ;;
  *) die 'Invalid Station target.' ;;
esac
case "$address" in
  '' | *[!0-9.]*) die 'STATION_IP must be an IPv4 address.' ;;
esac
case "${STATION_SSH:-}" in
  '' | -* | *[!A-Za-z0-9_.-]*) die 'Set STATION_SSH to an SSH config alias for the Station.' ;;
esac

tty=-T
station_ssh() {
  ssh "$tty" -S none -o BatchMode=yes -o ConnectTimeout=5 -o StrictHostKeyChecking=yes \
    -o UpdateHostKeys=no -o ClearAllForwardings=yes -o ForwardAgent=no -o ForwardX11=no \
    -o RemoteCommand=none -o "HostName=$address" "$STATION_SSH" "$@"
}

check_remote_path() {
  case "$1" in
    '' | *[!A-Za-z0-9./-]*) die 'Invalid Station transfer path.' ;;
  esac
  if ! printf '%s\n' "$1" | LC_ALL=C grep -Exq \
    '(/tmp/voice-script-[A-Za-z0-9]+|/data/yandex-station-chatgpt-voice/\.(auth|candidate)-[a-f0-9]+)'; then
    die 'Invalid Station transfer path.'
  fi
}

case "$1" in
  connect)
    [ "$#" -eq 2 ] && [ "$2" = "$serial" ] || die 'Station target mismatch.'
    [ "$(station_ssh 'id -u')" = 0 ] || die 'Root SSH is required.'
    printf 'connected to %s\n' "$serial"
    ;;
  shell)
    [ "$#" -le 2 ] || die 'Expected one remote shell command.'
    shift
    if [ "$#" -eq 0 ]; then tty=-t; fi
    station_ssh "$@"
    ;;
  push)
    [ "$#" -eq 3 ] || die 'Expected local and remote transfer paths.'
    check_remote_path "$3"
    station_ssh "set -eu; umask 077; test ! -L '$3'; cat > '$3'" < "$2"
    ;;
  pull)
    [ "$#" -eq 3 ] || die 'Expected remote and local transfer paths.'
    check_remote_path "$2"
    station_ssh "set -eu; test -f '$2'; test ! -L '$2'; cat '$2'" > "$3"
    ;;
  *) die 'Unsupported Station command.' ;;
esac
