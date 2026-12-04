#!/usr/bin/env bash
set -euo pipefail
# Wait a bounded time for a first-boot package manager to release dpkg's lock;
# the lock is never removed. A failure leaves the marker the host reads.
cage_setup_packages='locales tzdata iproute2 iptables tigervnc-standalone-server openbox xdg-utils x11-xserver-utils tigervnc-tools novnc websockify fonts-noto-cjk fonts-noto-color-emoji python3-xlib xsettingsd'
# shellcheck disable=SC2086
cage_setup_status=0
sudo env DEBIAN_FRONTEND=noninteractive APT_CONFIG="${CAGE_APT_CONFIG:-/dev/null}" apt-get -o DPkg::Lock::Timeout=300 install -y --no-install-recommends $cage_setup_packages </dev/null || cage_setup_status=$?
if [ "$cage_setup_status" != 0 ]; then
  printf 'APT_FAILED exit=%s command=apt-get install -y --no-install-recommends %s\n' "$cage_setup_status" "$cage_setup_packages" >&2
  exit "$cage_setup_status"
fi
unset cage_setup_packages cage_setup_status
if ! id cage-browser >/dev/null 2>&1; then
  sudo useradd --create-home --shell /bin/bash cage-browser
fi
python3 - <<'CAGE_BROWSER_ACCOUNT'
import os, pwd
account = pwd.getpwnam('cage-browser')
if account.pw_uid < 1000 or account.pw_uid == os.getuid() or account.pw_dir != '/home/cage-browser':
    raise SystemExit('The browser requires its own ordinary account and home directory.')
CAGE_BROWSER_ACCOUNT
